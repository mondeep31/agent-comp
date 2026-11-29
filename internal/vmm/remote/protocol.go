// Package remote runs VMs in a separate privileged process, acvmm, and lets
// an unprivileged acd use them through the vmm interfaces.
//
// The two talk over a unix socket with one JSON request and one JSON reply
// per connection. acvmm checks the peer's uid on every connection, accepts
// only the operations below, and derives every path itself from the ids and
// directory names in a request, confined to a few configured roots: a
// compromised acd can start, stop and save VMs, but cannot make the helper
// touch other files or run anything else. A vsock dial returns the connected
// socket itself as a file descriptor, so guest traffic never passes through
// the helper.
package remote

import (
	"encoding/json"

	"github.com/mondeep31/agent-comp/internal/vmm"
)

// Operations.
const (
	opBoot      = "boot"
	opRestore   = "restore"
	opAdoptable = "adoptable"
	opAdopt     = "adopt"
	opRelease   = "release_unadopted"
	opPause     = "pause"
	opResume    = "resume"
	opSave      = "save"
	opStop      = "stop"
	opConsole   = "console"
	opDial      = "dial_vsock"
	opWait      = "wait"
	opAttach    = "net_attach"
	opDetach    = "net_detach"
	opNetArgs   = "net_kernel_args"
	opPing      = "ping"
	opRestrict  = "net_restrict"
)

// request is one call. Paths are never sent: Root names one of the
// configured roots and Dir a relative path inside it.
type request struct {
	Op string `json:"op"`
	// ID is a VM id.
	ID string `json:"id,omitempty"`

	// Boot.
	Image      string      `json:"image,omitempty"`
	BootArgs   string      `json:"boot_args,omitempty"`
	Machine    vmm.Machine `json:"machine,omitzero"`
	OverlayMiB int         `json:"overlay_mib,omitempty"`
	// Restore and Save: a saved VM directory.
	Root        string `json:"root,omitempty"`
	Dir         string `json:"dir,omitempty"`
	TakeOverlay bool   `json:"take_overlay,omitempty"`
	Resume      bool   `json:"resume,omitempty"`
	// Boot and Restore.
	Network        bool `json:"network,omitempty"`
	BandwidthMiBps int  `json:"bandwidth_mibps,omitempty"`
	// DialVsock.
	Port uint32 `json:"port,omitempty"`
	// ReleaseUnadopted: the VMs acd keeps.
	Keep []string `json:"keep,omitempty"`
	// Restrict: the names the VM may reach.
	Allow []string `json:"allow,omitempty"`
}

// reply is the answer to a request. A DialVsock reply carries the socket as
// SCM_RIGHTS alongside the JSON.
type reply struct {
	Error string `json:"error,omitempty"`
	// ErrNotRunning marks vmm.ErrNotRunning, so callers can test for it.
	NotRunning bool `json:"not_running,omitempty"`

	Paused    bool            `json:"paused,omitempty"`
	Console   []byte          `json:"console,omitempty"`
	Adoptable []vmm.Adoptable `json:"adoptable,omitempty"`
	Released  []string        `json:"released,omitempty"`
	Args      string          `json:"args,omitempty"`
	Network   *vmm.Network    `json:"network,omitempty"`
}

func encode(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// maxMessage bounds a request or reply (a console tail is the largest).
const maxMessage = 1 << 20
