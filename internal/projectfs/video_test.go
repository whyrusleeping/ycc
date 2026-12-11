package projectfs

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestVideoMetadataAndStream(t *testing.T) {
	root := t.TempDir()
	for _, tt := range []struct{ name, header, mime string }{
		{"clip.mp4", "\x00\x00\x00\x10ftypmp42\x00\x00\x00\x00", "video/mp4"},
		{"base.MP4", "\x00\x00\x00\x10ftypisom\x00\x00\x00\x00", "video/mp4"},
		{"clip.m4v", "\x00\x00\x00\x10ftypM4V \x00\x00\x00\x00", "video/mp4"},
		{"clip.webm", "\x1a\x45\xdf\xa3\x87\x42\x82\x84webm", "video/webm"},
		{"clip.mov", "\x00\x00\x00\x10ftypqt  \x00\x00\x00\x00", "video/quicktime"},
		{"legacy.MOV", "\x00\x00\x00\x08wide", "video/quicktime"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := append([]byte(tt.header), bytes.Repeat([]byte("v"), sniffLen)...)
			write(t, root, tt.name, data)
			var revision VideoRevision
			for _, cap := range []int64{4, DefaultMaxBytes} {
				meta, err := Read(root, tt.name, cap)
				if err != nil || meta.MediaType != tt.mime || !IsVideoType(meta.MediaType) || !meta.IsBinary || meta.Truncated || meta.Data != nil || meta.Size != int64(len(data)) || meta.ModTime.IsZero() || meta.Path != tt.name {
					t.Fatalf("Read metadata: %+v, %v", meta, err)
				}
				revision = meta.VideoRevision
			}
			f, info, ct, gotRevision, err := OpenVideo(root, tt.name)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			var st unix.Stat_t
			if err := unix.Fstat(int(f.Fd()), &st); err != nil {
				t.Fatal(err)
			}
			want := VideoRevision{Device: uint64(st.Dev), Inode: uint64(st.Ino), CTimeNanos: st.Ctim.Nano()}
			if revision != want || gotRevision != want {
				t.Fatalf("metadata revision %+v, stream revision %+v; want %+v", revision, gotRevision, want)
			}
			got, err := io.ReadAll(f)
			if err != nil || !bytes.Equal(got, data) || ct != tt.mime || !info.Mode().IsRegular() || info.Size() != int64(len(data)) {
				t.Fatalf("stream: read %d bytes, type %q, info %v, err %v", len(got), ct, info, err)
			}
		})
	}
}

func TestOpenVideoRefusals(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	const header = "\x00\x00\x00\x10ftypmp42\x00\x00\x00\x00"
	write(t, outside, "clip.mp4", []byte(header))
	write(t, root, ".git/clip.mp4", []byte(header))
	write(t, root, "dir.mp4/clip.mp4", []byte(header))
	write(t, root, "fake.mp4", []byte("<!doctype html>"))
	write(t, root, "fake.mov", pngHeader)
	write(t, root, "fake.m4v", []byte("\x00\x00\x00\x18ftypheic"))
	write(t, root, "clip.mkv", []byte("\x1a\x45\xdf\xa3\x8b\x42\x82\x88matroska"))
	if err := syscall.Mkfifo(filepath.Join(root, "pipe.webm"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"outside": outside, "git-alias": ".git", "alias": "dir.mp4/clip.mp4"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	for p, want := range map[string]error{
		"": ErrNotFile, "dir.mp4": ErrNotFile, "pipe.webm": ErrNotFile,
		"missing.mp4": ErrNotFound, "../clip.mp4": ErrInvalidPath, filepath.Join(outside, "clip.mp4"): ErrInvalidPath,
		".git/clip.mp4": ErrDenied, "git-alias/clip.mp4": ErrDenied, "outside/clip.mp4": ErrDenied,
		"fake.mp4": ErrNotVideo, "fake.mov": ErrNotVideo, "fake.m4v": ErrNotVideo, "clip.mkv": ErrNotVideo,
	} {
		f, info, ct, rev, err := OpenVideo(root, p)
		if f != nil || info != nil || ct != "" || rev != (VideoRevision{}) || !errors.Is(err, want) {
			t.Errorf("OpenVideo(%q) = %v, %v, %q, %v; want %v", p, f, info, ct, err, want)
		}
	}
	f, _, ct, _, err := OpenVideo(root, "alias")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if ct != "video/mp4" || IsVideoType("video/unsupported") {
		t.Fatalf("unexpected video classification: %q", ct)
	}
}

// Deterministically exercise the window between validation and open rather
// than relying on scheduling a link swap in a tight loop.
func TestOpenResolvedRefusesSwappedComponents(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"media/clip.mp4", ".git/clip.mp4"} {
		write(t, root, p, []byte(p))
	}
	fd, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	_, _, inside, err := resolve(root, "media/clip.mp4")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, target string }{{"media/clip.mp4", "../.git/clip.mp4"}, {"media", ".git"}} {
		name := filepath.Join(root, tt.name)
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tt.target, name); err != nil {
			t.Fatal(err)
		}
		if f, _, err := openResolved(fd, inside); err == nil {
			f.Close()
			t.Fatalf("followed swapped %s", tt.name)
		}
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
}
