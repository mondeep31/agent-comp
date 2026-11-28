package daemon

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// hostStopping reports whether the host is shutting down or rebooting, when
// VMs cannot outlive acd and must be saved to disk instead. It asks systemd;
// without systemd it assumes the host stays up.
func hostStopping(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// is-system-running exits non-zero for every state but "running", so
	// only its output counts.
	out, _ := exec.CommandContext(ctx, "systemctl", "is-system-running").Output()
	state := strings.TrimSpace(string(out))
	return state == "stopping"
}
