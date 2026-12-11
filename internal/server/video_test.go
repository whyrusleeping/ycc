package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/projectfs"
	"github.com/whyrusleeping/ycc/internal/session"
	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
)

func TestPrivateVideoPlayback(t *testing.T) {
	root := t.TempDir()
	s := New(session.NewManager(config.NewRegistry(&config.Config{}), ""))
	t.Cleanup(s.mgr.ReclaimAll)
	if _, err := s.mgr.AddProject(root, "demo"); err != nil {
		t.Fatal(err)
	}
	path := "recording #1.mp4"
	data := append([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00isommp42"), bytes.Repeat([]byte{42}, 1024)...)
	if err := os.WriteFile(filepath.Join(root, path), data, 0600); err != nil {
		t.Fatal(err)
	}
	read, err := s.ReadFile(context.Background(), connect.NewRequest(&v1.ReadFileRequest{Project: "demo", Path: path, MaxBytes: 8}))
	if err != nil {
		t.Fatal(err)
	}
	url := read.Msg.VideoUrl
	if !strings.HasPrefix(url, "/file-video?") || len(read.Msg.Data) != 0 {
		t.Fatal("expected a private playback URL and no inline video bytes")
	}
	fetch := func(method, url, byteRange string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, url, nil)
		if byteRange != "" {
			r.Header.Set("Range", byteRange)
		}
		s.ServeVideo(w, r)
		return w
	}
	if w := fetch("HEAD", url, ""); w.Code != http.StatusOK || w.Body.Len() != 0 || w.Header().Get("Accept-Ranges") != "bytes" || w.Header().Get("Content-Type") != "video/mp4" {
		t.Errorf("HEAD: status %d, headers %v", w.Code, w.Header())
	}
	if w := fetch("GET", url, "bytes=8-11"); w.Code != http.StatusPartialContent || w.Body.String() != "mp42" || w.Header().Get("Content-Range") != "bytes 8-11/1048" {
		t.Errorf("seek: status %d, range %q", w.Code, w.Header().Get("Content-Range"))
	}
	if w := fetch("GET", url, "bytes=9999-"); w.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("past EOF: status %d", w.Code)
	}
	meta, err := projectfs.Read(root, path, 8)
	if err != nil {
		t.Fatal(err)
	}
	expired := s.videoURL(videoGrant{Project: "demo", Root: root, Path: path, Size: meta.Size, Revision: meta.VideoRevision, Expires: time.Now().Unix() - 1})
	for _, invalid := range []string{"/file-video", "/file-video?path=recording.mp4", url + "AAAA", expired} {
		if w := fetch("GET", invalid, ""); w.Code != http.StatusNotFound {
			t.Errorf("invalid or expired grant: status %d", w.Code)
		}
	}
	// An agent can replace a recording while preserving its size and mtime.
	replacement := filepath.Join(root, "new.mp4")
	if err := os.WriteFile(replacement, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, meta.ModTime, meta.ModTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, filepath.Join(root, path)); err != nil {
		t.Fatal(err)
	}
	if w := fetch("GET", url, "bytes=8-11"); w.Code != http.StatusNotFound {
		t.Errorf("stale grant: status %d", w.Code)
	}
}
