package notify

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/whyrusleeping/ycc/internal/config"
)

func testKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func verifyProviderToken(tok string, key *ecdsa.PublicKey) bool {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	return ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
}

func TestParseAPNsKeyAcceptsPEMAndFlattenedPEM(t *testing.T) {
	_, pemKey := testKey(t)
	if _, err := ParseAPNsKey(pemKey); err != nil {
		t.Fatalf("PEM: %v", err)
	}
	flat := strings.ReplaceAll(pemKey, "\n", "")
	if _, err := ParseAPNsKey(flat); err != nil {
		t.Fatalf("flattened PEM: %v", err)
	}
	if _, err := ParseAPNsKey("not a key"); err == nil {
		t.Fatal("garbage key parsed")
	}
	if _, err := ParseAPNsKey(""); err == nil {
		t.Fatal("empty key parsed")
	}
}

func TestBuildAPNsPayload(t *testing.T) {
	msg := Message{
		Kind: KindQuestion, Project: "wheeler", Title: "ycc wheeler: question",
		Body: "Which host?", Priority: PriorityHigh, Sound: true, Link: "ycc://session/s_1",
	}
	b, err := buildAPNsPayload(msg, "home daemon")
	if err != nil {
		t.Fatal(err)
	}
	var p apnsPayload
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.APS.Alert.Title != msg.Title || p.APS.Alert.Body != msg.Body {
		t.Fatalf("alert = %+v", p.APS.Alert)
	}
	if p.APS.Sound != "default" || p.APS.InterruptionLevel != "time-sensitive" || p.APS.ThreadID != "wheeler" {
		t.Fatalf("aps = %+v", p.APS)
	}
	if p.URL != "ycc://session/s_1?server=home%20daemon" {
		t.Fatalf("url = %q", p.URL)
	}
	if strings.Contains(string(b), "bearer") || strings.Contains(string(b), "token") {
		t.Fatalf("payload carries a credential-like field: %s", b)
	}

	msg = Message{Kind: KindAlert, Title: "t", Body: strings.Repeat("é", 2000), Priority: PriorityLow}
	b, _ = buildAPNsPayload(msg, "")
	p = apnsPayload{}
	_ = json.Unmarshal(b, &p)
	if p.APS.Sound != "" || p.APS.InterruptionLevel != "passive" || p.URL != "" {
		t.Fatalf("low payload aps = %+v url %q", p.APS, p.URL)
	}
	if len(p.APS.Alert.Body) > maxAlertBody || !strings.HasSuffix(p.APS.Alert.Body, "…") {
		t.Fatalf("body not truncated: %d bytes", len(p.APS.Alert.Body))
	}
	if len(b) > 4096 {
		t.Fatalf("payload %d bytes exceeds APNs limit", len(b))
	}
}

func TestInterruptionLevels(t *testing.T) {
	for priority, want := range map[string]string{
		PriorityUrgent: "time-sensitive", PriorityHigh: "time-sensitive",
		PriorityDefault: "active", PriorityLow: "passive",
	} {
		if got := interruptionLevel(priority); got != want {
			t.Errorf("%s → %s, want %s", priority, got, want)
		}
	}
}

// apnsReq records one push received by the fake APNs server.
type apnsReq struct {
	path, auth, topic, pushType, priority string
	payload                               apnsPayload
}

// fakeAPNs is an APNs stand-in answering per device token.
type fakeAPNs struct {
	*httptest.Server
	mu     sync.Mutex
	reqs   []apnsReq
	status map[string]int    // token -> status (default 200)
	reason map[string]string // token -> reason
	expire bool              // answer the next push 403 ExpiredProviderToken
}

func newFakeAPNs(t *testing.T) *fakeAPNs {
	t.Helper()
	f := &fakeAPNs{status: map[string]int{}, reason: map[string]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var p apnsPayload
		_ = json.Unmarshal(b, &p)
		token := strings.TrimPrefix(r.URL.Path, "/3/device/")
		f.mu.Lock()
		f.reqs = append(f.reqs, apnsReq{
			path: r.URL.Path, auth: r.Header.Get("Authorization"), topic: r.Header.Get("apns-topic"),
			pushType: r.Header.Get("apns-push-type"), priority: r.Header.Get("apns-priority"), payload: p,
		})
		status, reason := f.status[token], f.reason[token]
		if f.expire {
			f.expire = false
			status, reason = http.StatusForbidden, "ExpiredProviderToken"
		}
		f.mu.Unlock()
		if status == 0 || status == http.StatusOK {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"reason": reason})
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAPNs) all() []apnsReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]apnsReq(nil), f.reqs...)
}

func tokenOf(b byte) string { return strings.Repeat(string("0123456789abcdef"[b%16]), 64) }

// newAPNsNotifier builds a notifier whose APNs sink posts to fake for both
// environments, with an optional webhook URL.
func newAPNsNotifier(t *testing.T, fake *fakeAPNs, webhook string, devices *Devices) (*Notifier, *ecdsa.PrivateKey) {
	t.Helper()
	key, pemKey := testKey(t)
	t.Setenv("YCC_TEST_APNS_KEY", pemKey)
	n := New(config.Notify{URL: webhook, APNs: config.NotifyAPNs{
		KeyID: "KEY123", TeamID: "TEAM456", KeyEnv: "YCC_TEST_APNS_KEY",
	}}, devices)
	if !n.APNsEnabled() {
		t.Fatal("APNs sink not configured")
	}
	n.apns.hosts = map[string]string{EnvProduction: fake.URL, EnvDevelopment: fake.URL}
	return n, key
}

func TestAPNsSendKindPriorityMapping(t *testing.T) {
	fake := newFakeAPNs(t)
	devices, _ := OpenDevices("")
	if _, err := devices.Register(Device{ID: "phone", Token: tokenOf(1), Environment: EnvProduction, Server: "home"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	n, key := newAPNsNotifier(t, fake, "", devices)

	n.Send(KindQuestion, "wheeler", "s_q", "Which host?")
	n.Flush()
	n.Send(KindIdle, "wheeler", "s_i", "done")
	n.Flush()
	reqs := fake.all()
	if len(reqs) != 2 {
		t.Fatalf("got %d pushes, want 2", len(reqs))
	}
	q, idle := reqs[0], reqs[1]
	if q.path != "/3/device/"+tokenOf(1) || q.topic != config.DefaultAPNsTopic || q.pushType != "alert" || q.priority != "10" {
		t.Fatalf("question request = %+v", q)
	}
	jwt, ok := strings.CutPrefix(q.auth, "bearer ")
	if !ok || !verifyProviderToken(jwt, &key.PublicKey) {
		t.Fatalf("authorization %q is not a valid ES256 provider token", q.auth)
	}
	if q.payload.APS.InterruptionLevel != "time-sensitive" || q.payload.APS.Sound != "default" ||
		q.payload.URL != "ycc://session/s_q?server=home" || q.payload.APS.Alert.Body != "Which host?" {
		t.Fatalf("question payload = %+v", q.payload)
	}
	if idle.payload.APS.InterruptionLevel != "active" || idle.payload.Kind != KindIdle {
		t.Fatalf("idle payload = %+v", idle.payload)
	}
	if idle.auth != q.auth {
		t.Fatal("provider token not reused between pushes")
	}
}

func TestAPNsDropsDeadTokensWithoutBlockingOthers(t *testing.T) {
	fake := newFakeAPNs(t)
	fake.status[tokenOf(1)] = http.StatusGone
	fake.reason[tokenOf(1)] = "Unregistered"
	fake.status[tokenOf(2)] = http.StatusBadRequest
	fake.reason[tokenOf(2)] = "BadDeviceToken"
	fake.status[tokenOf(3)] = http.StatusInternalServerError
	fake.reason[tokenOf(3)] = "InternalServerError"
	devices, _ := OpenDevices("")
	for i := byte(1); i <= 4; i++ {
		if _, err := devices.Register(Device{ID: string('a' + i), Token: tokenOf(i), Environment: EnvDevelopment}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	hook := newSink(t)
	n, _ := newAPNsNotifier(t, fake, hook.URL, devices)

	n.Send(KindError, "p", "s_1", "boom")
	n.Flush()

	if got := len(fake.all()); got != 4 {
		t.Fatalf("APNs got %d pushes, want one per device (4)", got)
	}
	if got := len(hook.all()); got != 1 {
		t.Fatalf("webhook got %d posts, want 1", got)
	}
	var left []string
	for _, d := range devices.List() {
		left = append(left, d.Token)
	}
	if len(left) != 2 || left[0] != tokenOf(3) || left[1] != tokenOf(4) {
		t.Fatalf("remaining tokens = %v, want the 500 and the healthy device", left)
	}
}

func TestAPNsRetriesExpiredProviderToken(t *testing.T) {
	fake := newFakeAPNs(t)
	devices, _ := OpenDevices("")
	_, _ = devices.Register(Device{ID: "phone", Token: tokenOf(5), Environment: EnvProduction}, time.Now())
	n, _ := newAPNsNotifier(t, fake, "", devices)
	fake.expire = true
	// Make the second signature differ from the first.
	base := time.Now()
	calls := 0
	n.apns.now = func() time.Time { calls++; return base.Add(time.Duration(calls) * time.Second) }

	n.Send(KindQuestion, "p", "s", "q")
	n.Flush()
	reqs := fake.all()
	if len(reqs) != 2 {
		t.Fatalf("got %d attempts, want a retry after ExpiredProviderToken", len(reqs))
	}
	if reqs[0].auth == reqs[1].auth {
		t.Fatal("retry reused the rejected provider token")
	}
	if len(devices.List()) != 1 {
		t.Fatal("device dropped for an expired provider token")
	}
}

func TestNewWithUnusableAPNsKeepsWebhook(t *testing.T) {
	hook := newSink(t)
	n := New(config.Notify{URL: hook.URL, APNs: config.NotifyAPNs{
		KeyID: "K", TeamID: "T", KeyEnv: "YCC_TEST_APNS_MISSING",
	}}, nil)
	if n == nil || n.APNsEnabled() {
		t.Fatalf("notifier = %v, APNs enabled = %v; want webhook only", n, n.APNsEnabled())
	}
	n.Send(KindQuestion, "p", "s", "q")
	n.Flush()
	if len(hook.all()) != 1 {
		t.Fatal("webhook not delivered")
	}
	if New(config.Notify{APNs: config.NotifyAPNs{KeyID: "K", TeamID: "T", KeyEnv: "YCC_TEST_APNS_MISSING"}}, nil) != nil {
		t.Fatal("notifier with no usable sink should be nil")
	}
}

func TestAPNsPayloadFitsAfterEscaping(t *testing.T) {
	msg := Message{
		Kind: KindAlert, Project: "example", Title: "LargeAlert (1 firing)",
		Body: strings.Repeat("<br>", 400), Priority: PriorityUrgent, Sound: true, Link: "ycc://project/example",
	}
	b, err := buildAPNsPayload(msg, "home")
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxAPNsPayload {
		t.Fatalf("encoded payload is %d bytes", len(b))
	}
	var p apnsPayload
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.URL != "ycc://project/example?server=home" || !strings.HasSuffix(p.APS.Alert.Body, "…") {
		t.Fatalf("route lost or body not shortened: url %q body %d bytes", p.URL, len(p.APS.Alert.Body))
	}
}

func TestAPNsLateUnregisteredKeepsNewerRegistration(t *testing.T) {
	received, reply := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(received)
		<-reply
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"reason":"Unregistered","timestamp":1700000000000}`))
	}))
	defer srv.Close()
	devices, _ := OpenDevices("")
	dev := Device{ID: "phone", Token: tokenOf(1), Environment: EnvProduction}
	if _, err := devices.Register(dev, time.Unix(1699999999, 0)); err != nil {
		t.Fatal(err)
	}
	n, _ := newAPNsNotifier(t, &fakeAPNs{Server: srv}, "", devices)
	n.Send(KindQuestion, "p", "s", "q")
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		close(reply)
		t.Fatal("push never arrived")
	}
	// The app re-registers the same token while the push is in flight.
	_, err := devices.Register(dev, time.Unix(1700000001, 0))
	close(reply)
	n.Flush()
	if err != nil {
		t.Fatal(err)
	}
	if len(devices.List()) != 1 {
		t.Fatal("a late 410 removed the newer registration")
	}
}

func TestAPNsUnregisteredAfterRegistrationDrops(t *testing.T) {
	fake := newFakeAPNs(t)
	devices, _ := OpenDevices("")
	if _, err := devices.Register(Device{ID: "phone", Token: tokenOf(1), Environment: EnvProduction}, time.Unix(1600000000, 0)); err != nil {
		t.Fatal(err)
	}
	fake.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"reason":"Unregistered","timestamp":1700000000000}`))
	})
	n, _ := newAPNsNotifier(t, fake, "", devices)
	n.Send(KindQuestion, "p", "s", "q")
	n.Flush()
	if len(devices.List()) != 0 {
		t.Fatal("token invalidated after its registration was kept")
	}
}

func TestAPNsTruncationKeepsSummaryBeforeDenseEscapes(t *testing.T) {
	const summary = "CPU threshold breached"
	msg := Message{
		Kind: KindAlert, Project: "example", Title: "HighCPU (1 firing)",
		Body: summary + "\n" + strings.Repeat("<p>", 600), Priority: PriorityUrgent, Link: "ycc://project/example",
	}
	b, err := buildAPNsPayload(msg, "home")
	if err != nil {
		t.Fatal(err)
	}
	var p apnsPayload
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if len(b) > maxAPNsPayload || len(b) < maxAPNsPayload-64 || !strings.HasPrefix(p.APS.Alert.Body, summary) {
		t.Fatalf("payload %d bytes, body %q", len(b), p.APS.Alert.Body)
	}
}

func TestAPNsNeedsDeviceRegistry(t *testing.T) {
	_, pemKey := testKey(t)
	t.Setenv("YCC_TEST_APNS_KEY", pemKey)
	cfg := config.Notify{APNs: config.NotifyAPNs{KeyID: "K", TeamID: "T", KeyEnv: "YCC_TEST_APNS_KEY"}}
	if n := New(cfg, nil); n != nil {
		t.Fatal("APNs-only notifier built without a device registry")
	}
	cfg.URL = "https://example.invalid"
	if n := New(cfg, nil); n == nil || n.APNsEnabled() {
		t.Fatal("want webhook only when the device registry is unavailable")
	}
}
