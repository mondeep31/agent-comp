//go:build !linux

package storage

import "os"

func linkFollow(src, dst string) error { return os.Link(src, dst) }
