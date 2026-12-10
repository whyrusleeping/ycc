package upload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newStore() *Store {
	s := New()
	s.freeBytes = func(*os.File) (int64, error) { return 1 << 40, nil }
	return s
}

func TestUploadResumeAndFinish(t *testing.T) {
	root := t.TempDir()
	s := newStore()
	data := bytes.Repeat([]byte("0123456789"), 1000)
	sum := sha256.Sum256(data)
	id, err := s.Begin(root, "../../etc/report.zip", int64(len(data)), hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Write(root, id, 0, data[:4000]); err != nil || got != 4000 {
		t.Fatalf("first chunk: %d, %v", got, err)
	}
	// A gap is refused and reports what was received.
	if got, err := s.Write(root, id, 5000, data[5000:6000]); !errors.Is(err, ErrOffset) || got != 4000 {
		t.Fatalf("gap: %d, %v", got, err)
	}
	// A retried, overlapping chunk is accepted.
	if got, err := s.Write(root, id, 3000, data[3000:7000]); err != nil || got != 7000 {
		t.Fatalf("overlap: %d, %v", got, err)
	}
	if _, err := s.Finish(context.Background(), root, id); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("early finish: %v", err)
	}
	// A restarted daemon (fresh Store) resumes from the stored prefix.
	s = newStore()
	st, err := s.Status(root, id)
	if err != nil || st.Received != 7000 || st.Name != "report.zip" {
		t.Fatalf("status: %+v, %v", st, err)
	}
	if _, err := s.Write(root, id, 7000, append(data[7000:], 'x')); !errors.Is(err, ErrInvalid) {
		t.Fatalf("past declared size: %v", err)
	}
	if _, err := s.Write(root, id, 7000, data[7000:]); err != nil {
		t.Fatal(err)
	}
	res, err := s.Finish(context.Background(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != ".ycc/uploads/report.zip" || res.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("result %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(root, res.Path))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("finished file differs: %v", err)
	}
	if _, err := s.Status(root, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finished upload still present: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, ".ycc/uploads/.partial")); len(entries) != 0 {
		t.Fatalf("partial files left: %v", entries)
	}
}

func TestFinishNeverReplacesExistingFile(t *testing.T) {
	root := t.TempDir()
	s := newStore()
	for i, want := range []string{".ycc/uploads/a.tar", ".ycc/uploads/a-2.tar"} {
		id, err := s.Begin(root, "a.tar", 1, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write(root, id, 0, []byte{byte('0' + i)}); err != nil {
			t.Fatal(err)
		}
		res, err := s.Finish(context.Background(), root, id)
		if err != nil || res.Path != want {
			t.Fatalf("upload %d: %+v, %v", i, res, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(root, ".ycc/uploads/a.tar")); string(b) != "0" {
		t.Fatalf("first upload overwritten: %q", b)
	}
}

func TestChecksumMismatchDiscards(t *testing.T) {
	root := t.TempDir()
	s := newStore()
	id, err := s.Begin(root, "x.bin", 3, hex.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(root, id, 0, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Finish(context.Background(), root, id); !errors.Is(err, ErrChecksum) {
		t.Fatalf("finish: %v", err)
	}
	if _, err := s.Status(root, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mismatched upload kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".ycc/uploads/x.bin")); !os.IsNotExist(err) {
		t.Fatalf("mismatched upload placed: %v", err)
	}
}

func TestBeginRefusals(t *testing.T) {
	root := t.TempDir()
	s := newStore()
	s.MaxSize = 100
	for _, name := range []string{"", ".", "..", "a/..", "...", "\x00\x01"} {
		if _, err := s.Begin(root, name, 1, ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("name %q: %v", name, err)
		}
	}
	if _, err := s.Begin(root, "a", 101, ""); !errors.Is(err, ErrTooLarge) {
		t.Errorf("oversize: %v", err)
	}
	s.freeBytes = func(*os.File) (int64, error) { return freeReserve + 50, nil }
	if _, err := s.Begin(root, "a", 60, ""); !errors.Is(err, ErrNoSpace) {
		t.Errorf("low disk: %v", err)
	}
	for _, id := range []string{"../x", "ABC", ""} {
		if _, err := s.Status(root, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("id %q: %v", id, err)
		}
	}
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"photos.zip":          "photos.zip",
		"/tmp/x/../evil.sh":   "evil.sh",
		`C:\Users\me\a b.zip`: "a b.zip",
		".bashrc":             "bashrc",
		"..partial":           "partial",
		"tab\tname.txt":       "tabname.txt",
		"a/ .hidden":          "hidden",
		"\t.x":                "x",
	} {
		if got, err := CleanName(in); err != nil || got != want {
			t.Errorf("CleanName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestUploadDirSymlinkOutsideRootRefused(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".ycc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, ".ycc", "uploads")); err != nil {
		t.Fatal(err)
	}
	if _, err := newStore().Begin(root, "a.zip", 1, ""); err == nil {
		t.Fatal("Begin wrote through a symlink leaving the project")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote outside the project: %v", entries)
	}
}

func TestStalePartialUploadsReaped(t *testing.T) {
	root := t.TempDir()
	s := newStore()
	old, err := s.Begin(root, "old.zip", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-25 * time.Hour)
	for _, p := range []string{partPath(old), metaPath(old)} {
		if err := os.Chtimes(filepath.Join(root, p), past, past); err != nil {
			t.Fatal(err)
		}
	}
	fresh, err := s.Begin(root, "new.zip", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Status(root, old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale upload kept: %v", err)
	}
	if _, err := s.Status(root, fresh); err != nil {
		t.Fatalf("fresh upload reaped: %v", err)
	}
}

func TestTamperedSidecarRefused(t *testing.T) {
	root := t.TempDir()
	s := newStore()
	id, err := s.Begin(root, "a.zip", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(root, id, 0, []byte("a")); err != nil {
		t.Fatal(err)
	}
	bad := `{"name":"../../escape","size":1}`
	if err := os.WriteFile(filepath.Join(root, metaPath(id)), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Finish(context.Background(), root, id); err == nil {
		t.Fatal("finished an upload with a tampered name")
	}
	if len(s.locks) != 0 {
		t.Fatalf("lock map leaked %d entries", len(s.locks))
	}
}

// TestFinishCrashRecovery simulates a daemon dying inside Finish: before the
// data was published the upload resumes; after, it is gone and the published
// file is untouched.
func TestFinishCrashRecovery(t *testing.T) {
	root := t.TempDir()
	s := newStore()
	begin := func(name string) string {
		id, err := s.Begin(root, name, 1, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write(root, id, 0, []byte("z")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(root, metaPath(id)), filepath.Join(root, finishingPath(id))); err != nil {
			t.Fatal(err)
		}
		return id
	}

	before := begin("a.bin")
	if res, err := s.Finish(context.Background(), root, before); err != nil || res.Path != ".ycc/uploads/a.bin" {
		t.Fatalf("finish after crash before publish: %+v, %v", res, err)
	}

	after := begin("b.bin")
	published := filepath.Join(root, ".ycc/uploads/b.bin")
	if err := os.Link(filepath.Join(root, partPath(after)), published); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(root, after, 0, []byte("y")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("write after crash past publish: %v", err)
	}
	if b, _ := os.ReadFile(published); string(b) != "z" {
		t.Fatalf("published file changed: %q", b)
	}
	if entries, _ := os.ReadDir(filepath.Join(root, partialDir)); len(entries) != 0 {
		t.Fatalf("leftovers: %v", entries)
	}
}

func TestCancel(t *testing.T) {
	root := t.TempDir()
	s := newStore()
	id, err := s.Begin(root, "a.zip", 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Cancel(root, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write(root, id, 0, []byte("a")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("write after cancel: %v", err)
	}
}
