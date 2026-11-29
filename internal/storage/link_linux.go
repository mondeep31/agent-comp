package storage

import "golang.org/x/sys/unix"

// linkFollow hard links src to dst, following src if it is a symlink: with
// /proc/self/fd/N it links the exact file a caller opened and checked.
func linkFollow(src, dst string) error {
	return unix.Linkat(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.AT_SYMLINK_FOLLOW)
}
