package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/whyrusleeping/ycc/internal/projectfs"
)

// Native players issue their own byte-range requests without the RPC bearer.
// ReadFile grants access to one recording, not to a general file endpoint.
const videoLifetime = 2 * time.Hour

type videoGrant struct {
	Project, Session, Root, Path string
	Size, Expires                int64
	Revision                     projectfs.VideoRevision
}

func newVideoCipher() cipher.AEAD {
	var key [32]byte
	rand.Read(key[:]) // ephemeral: restarting the daemon invalidates existing URLs
	block, err := aes.NewCipher(key[:])
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		panic(err)
	}
	return aead
}

func (s *Server) videoURL(g videoGrant) string {
	plain, err := json.Marshal(g)
	if err != nil {
		panic(err) // videoGrant contains only strings and integers
	}
	return "/file-video?t=" + base64.RawURLEncoding.EncodeToString(s.videoCipher.Seal(nil, nil, plain, nil))
}

// ServeVideo serves GET/HEAD for a valid ReadFile grant. Resolve the root again
// so an old player never silently switches from a reclaimed worktree to main.
func (s *Server) ServeVideo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	ticket, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("t"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	plain, err := s.videoCipher.Open(nil, nil, ticket, nil)
	var g videoGrant
	if err != nil || json.Unmarshal(plain, &g) != nil || time.Now().Unix() >= g.Expires {
		http.NotFound(w, r)
		return
	}
	root, _, err := s.mgr.FileRoot(g.Project, g.Session)
	if err != nil || root != g.Root {
		http.NotFound(w, r)
		return
	}
	f, info, mime, rev, err := projectfs.OpenVideo(root, g.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	if info.Size() != g.Size || rev != g.Revision {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mime)
	http.ServeContent(w, r, g.Path, info.ModTime(), io.NewSectionReader(f, 0, g.Size))
}
