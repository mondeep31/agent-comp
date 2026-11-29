//go:build unix

package auth

import (
	"os"
	"syscall"
)

// fileOwner returns a file's uid and gid, or -1 when unknown.
func fileOwner(st os.FileInfo) (int, int) {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return int(s.Uid), int(s.Gid)
	}
	return -1, -1
}
