package projectfs

import "golang.org/x/sys/unix"

const dirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
