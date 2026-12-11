package projectfs

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenSearchOnlyDirectories(t *testing.T) {
	root := t.TempDir()
	write(t, root, "sub/file", []byte("ok"))
	for _, dir := range []string{root, filepath.Join(root, "sub")} {
		if err := os.Chmod(dir, 0o111); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o700) })
	}
	f, err := Read(root, "sub/file", 0)
	if err != nil || string(f.Data) != "ok" || f.VideoRevision != (VideoRevision{}) {
		t.Fatalf("Read through search-only directories: %+v, %v", f, err)
	}
}

func TestOpenResolvedUsesPinnedRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "checkout")
	write(t, root, "media/clip", []byte("original"))
	fd, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	_, _, inside, err := resolve(root, "media/clip")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, filepath.Join(base, "moved")); err != nil {
		t.Fatal(err)
	}
	write(t, root, "media/clip", []byte("replacement"))
	f, _, err := openResolved(fd, inside)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil || string(data) != "original" {
		t.Fatalf("read %q, %v; want original root", data, err)
	}
}
