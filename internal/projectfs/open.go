package projectfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// openRegular resolves in-root links, then opens the canonical components
// relative to pinned directory descriptors. Unlike os.Root's default link
// handling, this rejects even a swap to an in-root link (e.g. into .git).
func openRegular(root, path string) (string, *os.File, os.FileInfo, error) {
	// Pin the trusted root before resolving a candidate name. Even if the
	// root path itself is replaced, the no-follow walk below cannot open
	// anything in the replacement tree.
	rootFD, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return "", nil, nil, statErr(err, root)
	}
	defer unix.Close(rootFD)
	rel, _, inside, err := resolve(root, path)
	if err != nil {
		return "", nil, nil, err
	}
	if inside == "." {
		return "", nil, nil, ErrNotFile
	}
	f, info, err := openResolved(rootFD, inside)
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return "", nil, nil, fmt.Errorf("%w: %s", ErrDenied, rel)
		}
		return "", nil, nil, statErr(err, rel)
	}
	return filepath.ToSlash(rel), f, info, nil
}

// inside is a canonical, validated, root-relative file name from resolve.
func openResolved(rootFD int, inside string) (*os.File, os.FileInfo, error) {
	dir := rootFD
	closeDir := func() {
		if dir != rootFD {
			unix.Close(dir)
		}
	}
	defer closeDir()
	name := inside
	for {
		part, rest, ok := strings.Cut(name, string(filepath.Separator))
		if !ok {
			break
		}
		next, err := unix.Openat(dir, part, dirFlags|unix.O_NOFOLLOW, 0)
		if err != nil {
			return nil, nil, err
		}
		closeDir()
		dir, name = next, rest
	}
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, nil, ErrNotFile
	}
	// A raced FIFO must not wait for a writer. Check the opened inode, not
	// just the earlier stat, before handing the descriptor to any reader.
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), inside)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, ErrNotFile
	}
	return f, info, nil
}
