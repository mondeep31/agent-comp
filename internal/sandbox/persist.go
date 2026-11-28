package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mondeep31/agent-comp/internal/golden"
	"github.com/mondeep31/agent-comp/internal/storage"
	"github.com/mondeep31/agent-comp/internal/vmm"
)

// Files inside a saved VM directory (a user snapshot or a checkpoint).
const (
	stateFile   = "vm.snap"
	memoryFile  = "vm.mem"
	overlayFile = "overlay.ext4"
	rootfsFile  = "rootfs.ext4"
	metaFile    = "meta.json"
	// metaVersion changes whenever the meta.json layout does.
	metaVersion = 1
)

// savedVM is what is needed to restore a VM saved to a directory: the shape it
// was built with and the VMM that wrote it. Its rootfs is a hard link to the
// exact base disk the VM ran on, so replacing the image file later cannot
// change what a restore sees.
type savedVM struct {
	Version int        `json:"version"`
	Key     golden.Key `json:"key"`
	// VMM fingerprints the Firecracker binary: a snapshot only restores in
	// the VMM version that wrote it.
	VMM     string    `json:"vmm"`
	SavedAt time.Time `json:"saved_at"`
}

// snapshotMeta is a user snapshot's meta.json.
type snapshotMeta struct {
	savedVM
	Info SnapshotInfo `json:"info"`
}

func savedFiles(dir string) *golden.Snapshot {
	return &golden.Snapshot{
		Files: vmm.SnapshotFiles{
			State:  filepath.Join(dir, stateFile),
			Memory: filepath.Join(dir, memoryFile),
		},
		Overlay: filepath.Join(dir, overlayFile),
		Rootfs:  filepath.Join(dir, rootfsFile),
	}
}

// vmmFingerprint identifies the configured Firecracker binary. An empty
// FirecrackerBin (tests) fingerprints as empty and matches itself.
func (m *Manager) vmmFingerprint() (string, error) {
	return golden.FileFingerprint(m.opts.FirecrackerBin)
}

// checkSaved reports why a saved VM cannot be restored here, or nil.
func (m *Manager) checkSaved(s savedVM, dir string) error {
	if s.Version != metaVersion {
		return fmt.Errorf("unsupported version %d", s.Version)
	}
	if _, ok := m.opts.Images[s.Key.Image]; !ok {
		return fmt.Errorf("image %q is no longer configured", s.Key.Image)
	}
	fp, err := m.vmmFingerprint()
	if err != nil {
		return err
	}
	if s.VMM != fp {
		return errors.New("written by a different firecracker binary")
	}
	snap := savedFiles(dir)
	for _, p := range []string{snap.Files.State, snap.Files.Memory, snap.Overlay, snap.Rootfs} {
		if _, err := os.Stat(p); err != nil {
			return err
		}
	}
	return nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return storage.WriteFileAtomic(path, data, 0o600)
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// loadSnapshots reads every user snapshot under SnapshotDir. Snapshots that
// cannot be restored here are deleted, with the reason logged.
func (m *Manager) loadSnapshots() error {
	if err := os.MkdirAll(m.opts.SnapshotDir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(m.opts.SnapshotDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		dir := filepath.Join(m.opts.SnapshotDir, e.Name())
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "snap-") {
			// Leftovers of an interrupted capture.
			_ = os.RemoveAll(dir)
			continue
		}
		var md snapshotMeta
		err := readJSON(filepath.Join(dir, metaFile), &md)
		if err == nil {
			err = m.checkSaved(md.savedVM, dir)
		}
		if err == nil && md.Info.ID != e.Name() {
			err = fmt.Errorf("meta.json names %q", md.Info.ID)
		}
		if err != nil {
			m.log.Warn("dropping user snapshot", "snapshot", e.Name(), "err", err)
			_ = os.RemoveAll(dir)
			continue
		}
		snap := savedFiles(dir)
		snap.Key = md.Key
		snap.BuiltAt = md.SavedAt
		m.snapshots[md.Info.ID] = &userSnapshot{info: md.Info, snap: snap, dir: dir}
	}
	if n := len(m.snapshots); n > 0 {
		m.log.Info("loaded user snapshots", "count", n)
	}
	return nil
}
