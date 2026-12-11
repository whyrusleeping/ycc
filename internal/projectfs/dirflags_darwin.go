package projectfs

import "golang.org/x/sys/unix"

// Darwin's <sys/fcntl.h> defines O_SEARCH as O_EXEC | O_DIRECTORY.
// This version of x/sys/unix doesn't yet export O_EXEC on Darwin.
const dirFlags = 0x40000000 | unix.O_DIRECTORY | unix.O_CLOEXEC
