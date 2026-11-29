// Package storage prepares VM disk files on the host.
//
// CloneFile is the per-sandbox hot path: it reflinks where the filesystem
// supports it (XFS, btrfs) and falls back to a sparse copy on ext4.
package storage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// CreateExt4 creates a sparse file of sizeMiB and formats it as ext4. Inode
// tables are initialised up front so guests never run lazy init after a restore.
func CreateExt4(ctx context.Context, path string, sizeMiB int) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("creating %s: %w", path, err)
	}
	if err := f.Truncate(int64(sizeMiB) << 20); err != nil {
		f.Close()
		return fmt.Errorf("sizing %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	//nolint:gosec // fixed binary; path is created by us
	cmd := exec.CommandContext(ctx, "mkfs.ext4",
		"-q", "-F", "-m", "0",
		"-E", "lazy_itable_init=0,lazy_journal_init=0,nodiscard",
		path,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mkfs.ext4 %s: %w: %s", path, err, out)
	}
	return nil
}

// WriteFileAtomic replaces path with data so readers see either the old file
// or the whole new one, even after a crash: it writes a temporary file in the
// same directory, syncs it, renames it over path and syncs the directory.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	return WriteFileAtomicOwned(path, data, perm, -1, -1)
}

// WriteFileAtomicOwned is WriteFileAtomic with an owner for the new file
// (-1 keeps the writer's), set before it replaces the old one.
func WriteFileAtomicOwned(path string, data []byte, perm os.FileMode, uid, gid int) (err error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if uid >= 0 || gid >= 0 {
		if err := f.Chown(uid, gid); err != nil {
			f.Close()
			return err
		}
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// LinkOrCopy hard links src to dst, copying when they are on different
// filesystems. src may be /proc/self/fd/N, which links the open file itself.
func LinkOrCopy(src, dst string) error {
	if err := linkFollow(src, dst); err == nil {
		return nil
	}
	return CloneFile(src, dst)
}
