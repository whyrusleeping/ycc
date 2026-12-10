// Package upload receives client files into a project's .ycc/uploads directory
// in chunks, so a file larger than one RPC body can be sent and resumed after a
// dropped connection. Partial uploads live beside their destination under
// .ycc/uploads/.partial as <id>.part plus an <id>.json sidecar, so they survive
// a daemon restart; every filesystem operation goes through an os.Root opened on
// the project, so nothing is written outside it.
package upload

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// Dir is the project-relative directory finished uploads land in.
	Dir = ".ycc/uploads"
	// partialDir holds in-progress uploads. Upload names never start with a
	// dot, so it cannot collide with one.
	partialDir = Dir + "/.partial"
	// MaxChunkBytes bounds one chunk; base64 in Connect JSON keeps it well under
	// the daemon's 32 MiB request cap.
	MaxChunkBytes = 8 << 20
	// DefaultMaxSize bounds one upload.
	DefaultMaxSize = 16 << 30
	// freeReserve is disk space an upload must leave free on the project's
	// filesystem, checked when it begins.
	freeReserve = 1 << 30
	// staleAfter is how long an untouched partial upload is kept.
	staleAfter   = 24 * time.Hour
	maxNameBytes = 200
	maxMetaBytes = 4 << 10
)

// Sentinel errors, mapped to RPC codes by the server.
var (
	ErrInvalid    = errors.New("invalid upload request")
	ErrNotFound   = errors.New("no such upload")
	ErrTooLarge   = errors.New("upload is too large")
	ErrNoSpace    = errors.New("not enough free disk space")
	ErrOffset     = errors.New("chunk offset is past the received bytes")
	ErrIncomplete = errors.New("upload is incomplete")
	ErrChecksum   = errors.New("upload checksum mismatch")
)

var (
	idPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	shaPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Status describes an in-progress upload. Received is the length of the
// contiguous prefix stored so far; a resumed upload continues from it.
type Status struct {
	Name     string
	Size     int64
	Received int64
}

// Result describes a finished upload.
type Result struct {
	Path   string // project-relative, "/"-separated
	Size   int64
	SHA256 string
}

type meta struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	SHA256  string    `json:"sha256,omitempty"`
	Created time.Time `json:"created"`
}

// Store serializes operations on each upload. Its state is on disk; the zero
// value is not usable, use New.
type Store struct {
	MaxSize int64
	now     func() time.Time
	// freeBytes reports free space on the filesystem holding f; replaced in
	// tests.
	freeBytes func(f *os.File) (int64, error)

	mu    sync.Mutex
	locks map[string]*uploadLock
}

type uploadLock struct {
	mu   sync.Mutex
	refs int
}

// New returns a Store with the default size limit.
func New() *Store {
	return &Store{MaxSize: DefaultMaxSize, now: time.Now, freeBytes: fstatfsFree, locks: make(map[string]*uploadLock)}
}

// lock holds one upload's lock; the map entry lives only while it is held or
// waited for.
func (s *Store) lock(id string) func() {
	key := id
	s.mu.Lock()
	l, ok := s.locks[key]
	if !ok {
		l = &uploadLock{}
		s.locks[key] = l
	}
	l.refs++
	s.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(s.locks, key)
		}
		s.mu.Unlock()
	}
}

// CleanName reduces a client-supplied file name to a safe base name: path
// components, control characters, and leading dots and spaces are dropped.
func CleanName(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range name {
		if r == utf8.RuneError || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	name = strings.TrimLeftFunc(b.String(), func(r rune) bool { return r == '.' || unicode.IsSpace(r) })
	name = strings.TrimRightFunc(name, unicode.IsSpace)
	if name == "" || name == "/" {
		return "", fmt.Errorf("%w: empty file name", ErrInvalid)
	}
	if len(name) > maxNameBytes {
		return "", fmt.Errorf("%w: file name longer than %d bytes", ErrInvalid, maxNameBytes)
	}
	return name, nil
}

// Begin starts an upload of size bytes named name into root's upload
// directory and returns its id. A non-empty sha256 (hex) is verified by Finish.
// Partial uploads untouched for a day are removed first.
func (s *Store) Begin(root, name string, size int64, sum string) (string, error) {
	clean, err := CleanName(name)
	if err != nil {
		return "", err
	}
	sum = strings.ToLower(strings.TrimSpace(sum))
	if sum != "" && !shaPattern.MatchString(sum) {
		return "", fmt.Errorf("%w: sha256 must be 64 hex digits", ErrInvalid)
	}
	if size < 0 {
		return "", fmt.Errorf("%w: negative size", ErrInvalid)
	}
	if size > s.MaxSize {
		return "", fmt.Errorf("%w: %d bytes exceeds the %d-byte limit", ErrTooLarge, size, s.MaxSize)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer r.Close()
	if err := r.MkdirAll(filepath.FromSlash(partialDir), 0o700); err != nil {
		return "", spaceErr(err)
	}
	s.reap(r, root)
	if dir, err := r.Open(filepath.FromSlash(partialDir)); err == nil {
		free, err := s.freeBytes(dir)
		dir.Close()
		if err == nil && size+freeReserve > free {
			return "", fmt.Errorf("%w: %d bytes requested, %d available with %d kept free", ErrNoSpace, size, free, int64(freeReserve))
		}
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw[:])
	data, err := json.Marshal(meta{Name: clean, Size: size, SHA256: sum, Created: s.now().UTC()})
	if err != nil {
		return "", err
	}
	if err := writeNew(r, metaPath(id), data); err != nil {
		return "", spaceErr(err)
	}
	if err := writeNew(r, partPath(id), nil); err != nil {
		r.Remove(metaPath(id))
		return "", spaceErr(err)
	}
	return id, nil
}

// Status reports an in-progress upload.
func (s *Store) Status(root, id string) (Status, error) {
	if !idPattern.MatchString(id) {
		return Status{}, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	unlock := s.lock(id)
	defer unlock()
	r, m, received, err := s.open(root, id)
	if err != nil {
		return Status{}, err
	}
	r.Close()
	return Status{Name: m.Name, Size: m.Size, Received: received}, nil
}

// Write stores data at offset and returns the new received length. offset may
// not exceed the received length, so the stored prefix stays contiguous;
// rewriting already received bytes (a retried chunk) is allowed.
func (s *Store) Write(root, id string, offset int64, data []byte) (int64, error) {
	if !idPattern.MatchString(id) {
		return 0, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	if len(data) > MaxChunkBytes {
		return 0, fmt.Errorf("%w: chunk of %d bytes exceeds %d", ErrInvalid, len(data), MaxChunkBytes)
	}
	unlock := s.lock(id)
	defer unlock()
	r, m, received, err := s.open(root, id)
	if err != nil {
		return 0, err
	}
	defer r.Close()
	if offset < 0 || offset > received {
		return received, fmt.Errorf("%w: offset %d, received %d", ErrOffset, offset, received)
	}
	// offset <= received <= m.Size and len(data) <= MaxChunkBytes, so this
	// cannot overflow.
	end := offset + int64(len(data))
	if end > m.Size {
		return received, fmt.Errorf("%w: chunk ends at %d, past the declared size %d", ErrInvalid, end, m.Size)
	}
	f, err := r.OpenFile(partPath(id), os.O_WRONLY, 0)
	if err != nil {
		return received, err
	}
	if _, err := f.WriteAt(data, offset); err != nil {
		f.Close()
		return received, spaceErr(err)
	}
	if err := f.Close(); err != nil {
		return received, spaceErr(err)
	}
	return max(received, end), nil
}

// Finish verifies a complete upload and moves it into the upload directory
// under its cleaned name, adding a numeric suffix rather than replacing an
// existing file. A checksum mismatch discards the upload.
func (s *Store) Finish(ctx context.Context, root, id string) (Result, error) {
	if !idPattern.MatchString(id) {
		return Result{}, fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	unlock := s.lock(id)
	defer unlock()
	r, m, received, err := s.open(root, id)
	if err != nil {
		return Result{}, err
	}
	defer r.Close()
	if received != m.Size {
		return Result{}, fmt.Errorf("%w: received %d of %d bytes", ErrIncomplete, received, m.Size)
	}
	sum, err := hashFile(ctx, r, partPath(id))
	if err != nil {
		return Result{}, err
	}
	if m.SHA256 != "" && sum != m.SHA256 {
		if err := discard(r, id); err != nil {
			return Result{}, err
		}
		return Result{}, fmt.Errorf("%w: got %s, expected %s; the upload was discarded", ErrChecksum, sum, m.SHA256)
	}
	// Rename the sidecar to the finishing marker before publishing, so a crash
	// part-way never leaves a resumable upload sharing the published file's
	// inode (load recovers the marker); a failed publish restores it.
	if err := r.Rename(metaPath(id), finishingPath(id)); err != nil {
		return Result{}, err
	}
	dest, err := place(r, partPath(id), m.Name)
	if err != nil {
		if rerr := r.Rename(finishingPath(id), metaPath(id)); rerr != nil {
			return Result{}, errors.Join(err, rerr)
		}
		return Result{}, err
	}
	r.Remove(partPath(id))
	r.Remove(finishingPath(id))
	return Result{Path: dest, Size: m.Size, SHA256: sum}, nil
}

// Cancel discards an in-progress upload.
func (s *Store) Cancel(root, id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("%w: %q", ErrNotFound, id)
	}
	unlock := s.lock(id)
	defer unlock()
	r, _, _, err := s.open(root, id)
	if err != nil {
		return err
	}
	defer r.Close()
	return discard(r, id)
}

// discard removes an upload, sidecar first so a failure part-way leaves an
// orphan for reap rather than a half-removed resumable upload.
func discard(r *os.Root, id string) error {
	for _, p := range []string{metaPath(id), finishingPath(id), partPath(id)} {
		if err := r.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// recoverFinishing handles a finishing marker left by a crash in Finish. If
// the data was already linked into place (or is gone), the upload is done and
// its leftovers are removed; otherwise the upload becomes resumable again.
func recoverFinishing(r *os.Root, id string) error {
	if _, err := r.Lstat(finishingPath(id)); err != nil {
		return err
	}
	info, err := r.Lstat(partPath(id))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("upload %s: no link count for its data", id)
		}
		if st.Nlink == 1 {
			return r.Rename(finishingPath(id), metaPath(id))
		}
	}
	discard(r, id)
	return fs.ErrNotExist
}

// reap removes partial uploads (and orphaned data or sidecars) not written
// for staleAfter, each under its upload lock so an active one is never removed
// mid-write.
func (s *Store) reap(r *os.Root, root string) {
	dir, err := r.Open(filepath.FromSlash(partialDir))
	if err != nil {
		return
	}
	names, _ := dir.Readdirnames(-1)
	dir.Close()
	ids := map[string]bool{}
	for _, n := range names {
		id, _, _ := strings.Cut(n, ".")
		if idPattern.MatchString(id) {
			ids[id] = true
		}
	}
	for id := range ids {
		// Recently written uploads are skipped without waiting on their lock
		// (Finish may hold it while hashing); stale ones are re-checked under it.
		if !s.stale(r, id) {
			continue
		}
		unlock := s.lock(id)
		if s.stale(r, id) {
			discard(r, id)
		}
		unlock()
	}
}

func (s *Store) stale(r *os.Root, id string) bool {
	cutoff := s.now().Add(-staleAfter)
	for _, p := range []string{partPath(id), metaPath(id), finishingPath(id)} {
		if info, err := r.Lstat(p); err == nil && info.ModTime().After(cutoff) {
			return false
		}
	}
	return true
}

func metaPath(id string) string { return filepath.FromSlash(partialDir + "/" + id + ".json") }
func partPath(id string) string { return filepath.FromSlash(partialDir + "/" + id + ".part") }
func finishingPath(id string) string {
	return filepath.FromSlash(partialDir + "/" + id + ".finishing")
}

// open loads and validates an upload's sidecar and returns the received
// length. Both files must be regular files.
func (s *Store) open(root, id string) (*os.Root, meta, int64, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, meta{}, 0, err
	}
	m, received, err := s.load(r, id)
	if err != nil {
		r.Close()
		return nil, meta{}, 0, err
	}
	return r, m, received, nil
}

func (s *Store) load(r *os.Root, id string) (meta, int64, error) {
	var m meta
	minfo, err := r.Lstat(metaPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		if err = recoverFinishing(r, id); err == nil {
			minfo, err = r.Lstat(metaPath(id))
		}
	}
	if err == nil && !minfo.Mode().IsRegular() {
		err = fmt.Errorf("upload %s metadata is not a regular file", id)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return m, 0, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return m, 0, err
	}
	f, err := r.Open(metaPath(id))
	if err != nil {
		return m, 0, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMetaBytes))
	f.Close()
	if err != nil {
		return m, 0, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, 0, fmt.Errorf("upload %s metadata: %w", id, err)
	}
	if clean, err := CleanName(m.Name); err != nil || clean != m.Name || m.Size < 0 || m.Size > s.MaxSize ||
		(m.SHA256 != "" && !shaPattern.MatchString(m.SHA256)) {
		return m, 0, fmt.Errorf("upload %s metadata is invalid", id)
	}
	info, err := r.Lstat(partPath(id))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return m, 0, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return m, 0, err
	}
	if !info.Mode().IsRegular() {
		return m, 0, fmt.Errorf("upload %s data is not a regular file", id)
	}
	return m, info.Size(), nil
}

func writeNew(r *os.Root, name string, data []byte) error {
	f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func hashFile(ctx context.Context, r *os.Root, name string) (string, error) {
	f, err := r.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

// place hard-links src to the first free name in Dir derived from name (name,
// then name-2.ext, name-3.ext, ...) and returns its project-relative path.
// Linking fails on an existing name, so no file is ever replaced.
func place(r *os.Root, src, name string) (string, error) {
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem, ext = name, ""
	}
	for i := 1; i <= 1000; i++ {
		candidate := name
		if i > 1 {
			candidate = stem + "-" + strconv.Itoa(i) + ext
		}
		rel := Dir + "/" + candidate
		err := r.Link(src, filepath.FromSlash(rel))
		if err == nil {
			return rel, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", spaceErr(err)
		}
	}
	return "", fmt.Errorf("%w: no free name for %s in %s", ErrInvalid, name, Dir)
}

func spaceErr(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("%w: %v", ErrNoSpace, err)
	}
	return err
}

func fstatfsFree(f *os.File) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Fstatfs(int(f.Fd()), &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
