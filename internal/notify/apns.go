package notify

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// APNs hosts per device environment. Development (Xcode-signed) builds get
// sandbox tokens; TestFlight and App Store builds get production tokens.
var apnsHosts = map[string]string{
	EnvProduction:  "https://api.push.apple.com",
	EnvDevelopment: "https://api.sandbox.push.apple.com",
}

// Provider tokens are valid for an hour and must not be refreshed more often
// than every 20 minutes.
const providerTokenTTL = 40 * time.Minute

// apnsExpiry is how long APNs keeps retrying an undelivered push (a phone that
// is off or out of coverage).
const apnsExpiry = 24 * time.Hour

// maxAlertBody bounds the alert text; maxAPNsPayload is APNs's limit on the
// encoded payload.
const (
	maxAlertBody   = 1500
	maxAPNsPayload = 4096
)

// APNsConfig is a resolved APNs sink configuration.
type APNsConfig struct {
	KeyID  string
	TeamID string
	Topic  string
	Key    string // .p8 PEM; header lines and newlines optional
}

// apnsSink delivers pushes to every registered device.
type apnsSink struct {
	keyID, teamID, topic string
	key                  *ecdsa.PrivateKey
	devices              *Devices
	client               *http.Client
	hosts                map[string]string
	now                  func() time.Time

	mu      sync.Mutex
	jwt     string
	jwtTime time.Time
}

func newAPNsSink(cfg APNsConfig, devices *Devices) (*apnsSink, error) {
	if cfg.KeyID == "" || cfg.TeamID == "" || cfg.Topic == "" {
		return nil, errors.New("key id, team id and topic are required")
	}
	key, err := ParseAPNsKey(cfg.Key)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = true
	return &apnsSink{
		keyID:   cfg.KeyID,
		teamID:  cfg.TeamID,
		topic:   cfg.Topic,
		key:     key,
		devices: devices,
		client:  &http.Client{Timeout: sendTimeout, Transport: transport, CheckRedirect: noRedirect},
		hosts:   apnsHosts,
		now:     time.Now,
	}, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// ParseAPNsKey parses an APNs .p8 signing key: a PKCS#8 P-256 key in PEM, or
// the same PEM flattened onto one line (as `ycc token set` stores it).
func ParseAPNsKey(s string) (*ecdsa.PrivateKey, error) {
	if strings.TrimSpace(s) == "" {
		return nil, errors.New("no APNs signing key")
	}
	var der []byte
	if block, _ := pem.Decode([]byte(s)); block != nil {
		der = block.Bytes
	} else {
		body := s
		for _, marker := range []string{"-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----"} {
			body = strings.ReplaceAll(body, marker, "")
		}
		body = strings.Join(strings.Fields(body), "")
		var err error
		if der, err = base64.StdEncoding.DecodeString(body); err != nil {
			return nil, errors.New("APNs signing key is not a PEM or base64 PKCS#8 key")
		}
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errors.New("APNs signing key is not a PKCS#8 private key")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve.Params().Name != "P-256" {
		return nil, errors.New("APNs signing key is not a P-256 ECDSA key")
	}
	return key, nil
}

// providerToken returns a cached ES256 provider JWT, minting a new one when
// the cached token is older than providerTokenTTL.
func (a *apnsSink) providerToken() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.jwt != "" && now.Sub(a.jwtTime) < providerTokenTTL {
		return a.jwt, nil
	}
	tok, err := signProviderToken(a.key, a.keyID, a.teamID, now)
	if err != nil {
		return "", err
	}
	a.jwt, a.jwtTime = tok, now
	return tok, nil
}

// expireProviderToken forces the next push to mint a fresh provider token.
func (a *apnsSink) expireProviderToken(used string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.jwt == used {
		a.jwt = ""
	}
}

func signProviderToken(key *ecdsa.PrivateKey, keyID, teamID string, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": keyID})
	claims, _ := json.Marshal(map[string]any{"iss": teamID, "iat": now.Unix()})
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + enc.EncodeToString(sig), nil
}

// apnsPayload is the JSON body of one push.
type apnsPayload struct {
	APS     apnsAPS `json:"aps"`
	URL     string  `json:"url,omitempty"`
	Kind    string  `json:"kind,omitempty"`
	Project string  `json:"project,omitempty"`
}

type apnsAPS struct {
	Alert             apnsAlert `json:"alert"`
	Sound             string    `json:"sound,omitempty"`
	InterruptionLevel string    `json:"interruption-level,omitempty"`
	ThreadID          string    `json:"thread-id,omitempty"`
}

type apnsAlert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// interruptionLevel maps a message priority to an iOS interruption level.
func interruptionLevel(priority string) string {
	switch priority {
	case PriorityUrgent, PriorityHigh:
		return "time-sensitive"
	case PriorityLow:
		return "passive"
	default:
		return "active"
	}
}

// buildAPNsPayload renders msg for one device. server, when set, names the
// daemon in the device's app so the link opens that connection.
func buildAPNsPayload(msg Message, server string) ([]byte, error) {
	link := msg.Link
	if link != "" && server != "" {
		if u, err := url.Parse(link); err == nil {
			q := u.Query()
			q.Set("server", server)
			// Percent-encode spaces: Foundation's URLComponents does not
			// decode "+" as a space.
			u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
			link = u.String()
		}
	}
	p := apnsPayload{
		APS: apnsAPS{
			Alert:             apnsAlert{Title: truncate(msg.Title, 200), Body: truncate(msg.Body, maxAlertBody)},
			InterruptionLevel: interruptionLevel(msg.Priority),
			ThreadID:          msg.Project,
		},
		URL:     link,
		Kind:    msg.Kind,
		Project: msg.Project,
	}
	if msg.Sound {
		p.APS.Sound = "default"
	}
	b, err := json.Marshal(p)
	if err != nil || len(b) <= maxAPNsPayload {
		return b, err
	}
	// JSON escaping can grow the text several times over: keep the longest
	// body prefix whose encoded payload fits, and the route.
	body := p.APS.Alert.Body
	var best []byte
	lo, hi := 0, len(body)
	for lo <= hi {
		mid := (lo + hi) / 2
		p.APS.Alert.Body = truncate(body, mid)
		cand, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		if len(cand) <= maxAPNsPayload {
			best, lo = cand, mid+1
		} else {
			hi = mid - 1
		}
	}
	if best == nil {
		return nil, errors.New("payload too large")
	}
	return best, nil
}

// truncate shortens s to at most n bytes on a rune boundary, marking the cut.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= len("…") {
		return ""
	}
	cut := n - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// send pushes msg to every registered device concurrently, so one slow or
// dead device never delays the others.
func (a *apnsSink) send(msg Message, wg *sync.WaitGroup) {
	for _, dev := range a.devices.List() {
		wg.Add(1)
		go func(dev Device) {
			defer wg.Done()
			a.push(msg, dev)
		}(dev)
	}
}

// apnsResult is the outcome of one push attempt.
type apnsResult struct {
	status        int
	reason        string
	invalidatedAt time.Time // 410: when APNs learned the token was invalid
}

func (a *apnsSink) push(msg Message, dev Device) {
	res, err := a.post(msg, dev)
	if err == nil && res.status == http.StatusForbidden && res.reason == "ExpiredProviderToken" {
		res, err = a.post(msg, dev)
	}
	label := deviceLabel(dev)
	if err != nil {
		log.Printf("ycc: notify: APNs push to %s: %v", label, err)
		return
	}
	if res.status == http.StatusOK {
		return
	}
	if deadToken(res) {
		if removed, rerr := a.devices.RemoveDead(dev, res.invalidatedAt); rerr != nil {
			log.Printf("ycc: notify: APNs: dropping %s: %v", label, rerr)
		} else if removed {
			log.Printf("ycc: notify: APNs: dropped %s (%d %s)", label, res.status, res.reason)
		}
		return
	}
	log.Printf("ycc: notify: APNs push to %s: status %d %s", label, res.status, res.reason)
}

// deadToken reports whether APNs rejected the device token itself, so it can
// never succeed again: unregistered (410), malformed, or for another app.
func deadToken(res apnsResult) bool {
	if res.status == http.StatusGone {
		return true
	}
	return res.status == http.StatusBadRequest &&
		(res.reason == "BadDeviceToken" || res.reason == "DeviceTokenNotForTopic")
}

func deviceLabel(dev Device) string {
	if dev.Name != "" {
		return fmt.Sprintf("device %s (%s)", dev.ID, dev.Name)
	}
	return "device " + dev.ID
}

func (a *apnsSink) post(msg Message, dev Device) (apnsResult, error) {
	host, ok := a.hosts[dev.Environment]
	if !ok {
		return apnsResult{}, fmt.Errorf("unknown environment %q", dev.Environment)
	}
	body, err := buildAPNsPayload(msg, dev.Server)
	if err != nil {
		return apnsResult{}, err
	}
	jwt, err := a.providerToken()
	if err != nil {
		return apnsResult{}, fmt.Errorf("sign provider token: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/3/device/"+dev.Token, bytes.NewReader(body))
	if err != nil {
		return apnsResult{}, errors.New("invalid request")
	}
	req.Header.Set("Authorization", "bearer "+jwt)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("apns-topic", a.topic)
	req.Header.Set("apns-push-type", "alert")
	priority := "10"
	if msg.Priority == PriorityLow {
		priority = "5"
	}
	req.Header.Set("apns-priority", priority)
	req.Header.Set("apns-expiration", strconv.FormatInt(a.now().Add(apnsExpiry).Unix(), 10))
	resp, err := a.client.Do(req)
	if err != nil {
		// Client errors embed the URL, which holds the device token.
		return apnsResult{}, errors.New("request failed")
	}
	defer resp.Body.Close()
	res := apnsResult{status: resp.StatusCode}
	if resp.StatusCode != http.StatusOK {
		var reply struct {
			Reason    string `json:"reason"`
			Timestamp int64  `json:"timestamp"` // ms since the epoch
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&reply)
		res.reason = reply.Reason
		if reply.Timestamp > 0 {
			res.invalidatedAt = time.UnixMilli(reply.Timestamp)
		}
		if res.reason == "ExpiredProviderToken" {
			a.expireProviderToken(jwt)
		}
	}
	return res, nil
}
