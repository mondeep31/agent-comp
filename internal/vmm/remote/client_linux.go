package remote

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mondeep31/agent-comp/internal/vmm"
)

// Client talks to acvmm. It implements vmm.Driver, vmm.Adopter and, through
// Network, vmm.NetworkProvider, so acd uses it in place of the in-process
// Firecracker driver and network provider.
type Client struct {
	socket string
	// roots maps each root's local path to its name, to turn a saved-VM
	// directory into (root, relative dir).
	roots map[string]string
	// network is whether acvmm runs sandbox networking.
	network bool
	args    string
	// mine holds the VMs this acd took over or started, which
	// ReleaseUnadopted keeps.
	mine sync.Map
}

var (
	_ vmm.Driver           = (*Client)(nil)
	_ vmm.Adopter          = (*Client)(nil)
	_ vmm.NetworkProvider  = (*Network)(nil)
	_ vmm.EgressRestricter = (*Network)(nil)
)

// Dial connects to acvmm at socket and checks it answers. roots maps root
// names to the same directories acvmm was given.
func Dial(ctx context.Context, socket string, roots map[string]string) (*Client, error) {
	c := &Client{socket: socket, roots: map[string]string{}}
	for name, dir := range roots {
		c.roots[filepath.Clean(dir)] = name
	}
	var err error
	deadline := time.Now().Add(30 * time.Second)
	for {
		var rep reply
		if rep, err = c.call(ctx, request{Op: opNetArgs}); err == nil {
			c.args = rep.Args
			c.network = rep.Args != ""
			return c, nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, fmt.Errorf("acvmm at %s: %w", socket, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// call sends one request and reads its reply.
func (c *Client) call(ctx context.Context, req request) (reply, error) {
	rep, conn, err := c.roundTrip(ctx, req)
	if conn != nil {
		conn.Close()
	}
	return rep, err
}

func (c *Client) roundTrip(ctx context.Context, req request) (reply, net.Conn, error) {
	var d net.Dialer
	nc, err := d.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return reply{}, nil, err
	}
	conn := nc.(*net.UnixConn) //nolint:forcetypeassert // unix dial
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	data, err := encode(req)
	if err != nil {
		return reply{}, nil, err
	}
	if _, err := conn.Write(data); err != nil {
		return reply{}, nil, err
	}
	buf := make([]byte, 64<<10)
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return reply{}, nil, err
	}
	// The reply may be longer than one read when there is no descriptor.
	msg := buf[:n]
	if !strings.HasSuffix(string(msg), "\n") {
		rest, err := io.ReadAll(bufio.NewReader(io.LimitReader(conn, maxMessage)))
		if err != nil {
			return reply{}, nil, err
		}
		msg = append(msg, rest...)
	}
	var rep reply
	if err := json.Unmarshal(msg, &rep); err != nil {
		return reply{}, nil, fmt.Errorf("acvmm reply: %w", err)
	}
	var got net.Conn
	if oobn > 0 {
		got, err = connFromRights(oob[:oobn])
		if err != nil {
			return reply{}, nil, err
		}
	}
	if rep.Error != "" {
		if got != nil {
			got.Close()
		}
		if rep.NotRunning {
			return rep, nil, fmt.Errorf("%w: %s", vmm.ErrNotRunning, rep.Error)
		}
		return rep, nil, fmt.Errorf("acvmm: %s", rep.Error)
	}
	return rep, got, nil
}

func connFromRights(oob []byte) (net.Conn, error) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil || len(msgs) == 0 {
		return nil, fmt.Errorf("acvmm: bad control message: %w", err)
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 {
		return nil, fmt.Errorf("acvmm: bad descriptors: %w", err)
	}
	f := os.NewFile(uintptr(fds[0]), "vsock") //nolint:gosec // a descriptor we just received
	defer f.Close()
	return net.FileConn(f)
}

// locate turns a saved-VM directory into a root name and a path inside it.
func (c *Client) locate(dir string) (root, rel string, err error) {
	dir = filepath.Clean(dir)
	for base, name := range c.roots {
		if r, ok := strings.CutPrefix(dir, base+string(filepath.Separator)); ok {
			return name, r, nil
		}
	}
	return "", "", fmt.Errorf("remote: %s is not under a vm root", dir)
}

// Boot asks acvmm to cold boot a VM from a configured image.
func (c *Client) Boot(ctx context.Context, spec vmm.BootSpec) (vmm.VM, error) {
	_, err := c.call(ctx, request{
		Op: opBoot, ID: spec.ID, Image: spec.Image, BootArgs: spec.BootArgs, Machine: spec.Machine,
		OverlayMiB: spec.Disks.OverlayMiB, BandwidthMiBps: spec.Disks.BandwidthMiBps,
		Network: spec.Network != nil,
	})
	if err != nil {
		return nil, err
	}
	return c.newVM(ctx, spec.ID), nil
}

// Restore asks acvmm to restore a VM from a saved directory.
func (c *Client) Restore(ctx context.Context, spec vmm.RestoreSpec) (vmm.VM, error) {
	root, rel, err := c.locate(filepath.Dir(spec.Snapshot.State))
	if err != nil {
		return nil, err
	}
	_, err = c.call(ctx, request{
		Op: opRestore, ID: spec.ID, Image: spec.Image, Machine: spec.Machine,
		Root: root, Dir: rel, TakeOverlay: spec.Disks.TakeOverlay, Resume: spec.Resume,
		BandwidthMiBps: spec.Disks.BandwidthMiBps, Network: spec.Network != nil,
	})
	if err != nil {
		return nil, err
	}
	return c.newVM(ctx, spec.ID), nil
}

// Adoptable lists the VMs acvmm runs, which a restarted acd may take over.
func (c *Client) Adoptable() []vmm.Adoptable {
	rep, err := c.call(context.Background(), request{Op: opAdoptable})
	if err != nil {
		return nil
	}
	return rep.Adoptable
}

// Adopt takes over a VM acvmm runs.
func (c *Client) Adopt(ctx context.Context, id string) (vmm.VM, bool, error) {
	rep, err := c.call(ctx, request{Op: opAdopt, ID: id})
	if err != nil {
		return nil, false, err
	}
	return c.newVM(ctx, id), rep.Paused, nil
}

// ReleaseUnadopted stops every VM acd did not adopt.
func (c *Client) ReleaseUnadopted(ctx context.Context) []string {
	rep, err := c.call(ctx, request{Op: opRelease, Keep: c.kept()})
	if err != nil {
		return nil
	}
	return rep.Released
}

// Network is acvmm's network provider.
func (c *Client) Network() *Network {
	if !c.network {
		return nil
	}
	return &Network{c: c}
}

// Network implements vmm.NetworkProvider through acvmm. Attachments are
// made and kept in acvmm; acd only learns that a VM has one.
type Network struct{ c *Client }

func (n *Network) Attach(ctx context.Context, id string) (*vmm.Network, error) {
	rep, err := n.c.call(ctx, request{Op: opAttach, ID: id})
	if err != nil {
		return nil, err
	}
	return rep.Network, nil
}

func (n *Network) Detach(ctx context.Context, id string) error {
	_, err := n.c.call(ctx, request{Op: opDetach, ID: id})
	return err
}

func (n *Network) KernelArgs() string { return n.c.args }

// Restrict asks acvmm to limit a VM's egress to the given names.
func (n *Network) Restrict(ctx context.Context, id string, allow []string) error {
	_, err := n.c.call(ctx, request{Op: opRestrict, ID: id, Allow: allow})
	return err
}

func (c *Client) kept() []string {
	var ids []string
	c.mine.Range(func(k, _ any) bool {
		ids = append(ids, k.(string)) //nolint:forcetypeassert // only strings are stored
		return true
	})
	return ids
}

// newVM tracks a VM acvmm runs. ctx is the request that created it; the
// VM, and the watch on it, outlive it.
func (c *Client) newVM(ctx context.Context, id string) *vm {
	c.mine.Store(id, true)
	v := &vm{c: c, id: id, done: make(chan struct{})}
	go v.wait(context.WithoutCancel(ctx))
	return v
}

// vm is a VM running in acvmm.
type vm struct {
	c    *Client
	id   string
	done chan struct{}
	once sync.Once
}

var _ vmm.VM = (*vm)(nil)

func (v *vm) ID() string { return v.id }

// wait closes done when acvmm reports the VM gone, or when acvmm itself is
// gone (acd then exits: see Client.Watch).
func (v *vm) wait(ctx context.Context) {
	for {
		_, err := v.c.call(ctx, request{Op: opWait, ID: v.id})
		if err == nil || errors.Is(err, vmm.ErrNotRunning) {
			v.markDone()
			return
		}
		// acvmm restarting: it adopts its VMs, so wait again.
		time.Sleep(time.Second)
		select {
		case <-v.done:
			return
		default:
		}
	}
}

func (v *vm) markDone() {
	v.once.Do(func() {
		v.c.mine.Delete(v.id)
		close(v.done)
	})
}

func (v *vm) Done() <-chan struct{} { return v.done }

func (v *vm) Pause(ctx context.Context) error {
	_, err := v.c.call(ctx, request{Op: opPause, ID: v.id})
	return err
}

func (v *vm) Resume(ctx context.Context) error {
	_, err := v.c.call(ctx, request{Op: opResume, ID: v.id})
	return err
}

func (v *vm) Save(ctx context.Context, dst vmm.SavedVM, takeOverlay bool) error {
	root, rel, err := v.c.locate(dst.Dir)
	if err != nil {
		return err
	}
	_, err = v.c.call(ctx, request{Op: opSave, ID: v.id, Root: root, Dir: rel, TakeOverlay: takeOverlay})
	return err
}

func (v *vm) Console() []byte {
	rep, err := v.c.call(context.Background(), request{Op: opConsole, ID: v.id})
	if err != nil {
		return nil
	}
	return rep.Console
}

func (v *vm) DialVsock(ctx context.Context, port uint32) (net.Conn, error) {
	_, conn, err := v.c.roundTrip(ctx, request{Op: opDial, ID: v.id, Port: port})
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errors.New("acvmm: no connection in reply")
	}
	return conn, nil
}

func (v *vm) Stop(ctx context.Context) error {
	_, err := v.c.call(ctx, request{Op: opStop, ID: v.id})
	if errors.Is(err, vmm.ErrNotRunning) {
		err = nil
	}
	if err == nil {
		v.markDone()
	}
	return err
}
