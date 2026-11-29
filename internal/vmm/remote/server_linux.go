package remote

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mondeep31/agent-comp/internal/vmm"
)

// Image is a bootable image acvmm knows by name.
type Image struct {
	Kernel string
	Rootfs string
}

// ServerOptions configures acvmm.
type ServerOptions struct {
	// Driver runs the VMs; it must also implement vmm.Adopter.
	Driver vmm.Driver
	// Network is nil when sandboxes have no network.
	Network vmm.NetworkProvider
	// Images by name: Boot names one, and a restore's base disk is a link
	// in the saved directory that must point at one of their rootfs files.
	Images map[string]Image
	// Roots are the directories saved VMs live under, by the name requests
	// use ("golden", "snapshots", "checkpoints"). acd may write in them.
	Roots map[string]string
	// ClientUID is the uid allowed to connect besides root.
	ClientUID int
	// ClientGID owns the directories acvmm saves VMs into, so acd can add
	// metadata and remove them.
	ClientGID int
	// Staging is acvmm's own directory, on the same filesystem as Roots,
	// where saves are written and restores take overlays from before they
	// move: acd cannot reach it.
	Staging string
	Logger  *slog.Logger
}

// Server is acvmm: it owns the VMs and serves acd.
type Server struct {
	opts ServerOptions
	log  *slog.Logger

	mu     sync.Mutex
	vms    map[string]vmm.VM
	paused map[string]bool
	nets   map[string]*vmm.Network
}

var (
	idPattern  = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)
	dirPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,128}(/[a-zA-Z0-9._-]{1,128}){0,3}$`)
)

// NewServer wraps a driver and network provider.
func NewServer(opts ServerOptions) (*Server, error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if _, ok := opts.Driver.(vmm.Adopter); !ok {
		return nil, errors.New("remote: driver cannot adopt vms")
	}
	if opts.Staging == "" || !filepath.IsAbs(opts.Staging) {
		return nil, errors.New("remote: an absolute staging directory is required")
	}
	if err := os.RemoveAll(opts.Staging); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.Staging, 0o700); err != nil {
		return nil, err
	}
	for name, root := range opts.Roots {
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("remote: root %s (%s) is not absolute", name, root)
		}
		if err := os.MkdirAll(root, 0o770); err != nil { //nolint:gosec // shared with acd through the group
			return nil, err
		}
		if err := os.Chown(root, os.Getuid(), opts.ClientGID); err != nil {
			return nil, err
		}
		if err := os.Chmod(root, 0o770); err != nil { //nolint:gosec // shared with acd through the group
			return nil, err
		}
	}
	s := &Server{
		opts: opts, log: opts.Logger.With("component", "acvmm"),
		vms: map[string]vmm.VM{}, paused: map[string]bool{}, nets: map[string]*vmm.Network{},
	}
	return s, nil
}

// AdoptAll takes over every VM a previous acvmm left running, keeping those
// whose network (if any) was taken over too, and stops the rest. Call it
// once at startup, after creating the network provider with the driver's
// Adoptable list. attached reports whether a VM's network was kept.
func (s *Server) AdoptAll(ctx context.Context, attached func(id string) (*vmm.Network, bool)) int {
	adopter := s.opts.Driver.(vmm.Adopter) //nolint:forcetypeassert // checked in NewServer
	n := 0
	for _, a := range adopter.Adoptable() {
		var netw *vmm.Network
		if s.opts.Network != nil {
			var ok bool
			if netw, ok = attached(a.ID); !ok {
				continue
			}
		}
		vm, paused, err := adopter.Adopt(ctx, a.ID)
		if err != nil {
			s.log.Warn("not adopting vm", "id", a.ID, "err", err)
			continue
		}
		s.track(vm, paused)
		if netw != nil {
			s.mu.Lock()
			s.nets[a.ID] = netw
			s.mu.Unlock()
		}
		n++
	}
	for _, id := range adopter.ReleaseUnadopted(ctx) {
		if s.opts.Network != nil {
			_ = s.opts.Network.Detach(ctx, id)
		}
	}
	s.log.Info("adopted running vms", "count", n)
	return n
}

// Serve accepts connections on ln until ctx ends.
func (s *Server) Serve(ctx context.Context, ln *net.UnixListener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.handle(ctx, c)
	}
}

func (s *Server) handle(ctx context.Context, c *net.UnixConn) {
	defer c.Close()
	if err := s.checkPeer(c); err != nil {
		s.log.Warn("rejected connection", "err", err)
		return
	}
	var req request
	r := bufio.NewReader(io.LimitReader(c, maxMessage))
	if err := json.NewDecoder(r).Decode(&req); err != nil {
		return
	}
	// A wait blocks until the VM exits, which may be long after the
	// request, and ends early if acd hangs up; every other call is short.
	var cancel context.CancelFunc
	if req.Op == opWait {
		ctx, cancel = context.WithCancel(ctx)
		go func() {
			var b [1]byte
			_, _ = c.Read(b[:])
			cancel()
		}()
	} else {
		ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
	}
	defer cancel()
	rep, conn := s.dispatch(ctx, req)
	data, err := encode(rep)
	if err != nil {
		return
	}
	if conn == nil {
		_, _ = c.Write(data)
		return
	}
	defer conn.Close()
	f, err := conn.(interface{ File() (*os.File, error) }).File()
	if err != nil {
		data, _ = encode(reply{Error: err.Error()})
		_, _ = c.Write(data)
		return
	}
	defer f.Close()
	_, _, _ = c.WriteMsgUnix(data, unix.UnixRights(int(f.Fd())), nil)
}

// checkPeer admits root and the configured client uid.
func (s *Server) checkPeer(c *net.UnixConn) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	if cred.Uid != 0 && int(cred.Uid) != s.opts.ClientUID {
		return fmt.Errorf("peer uid %d pid %d is not allowed", cred.Uid, cred.Pid)
	}
	return nil
}

func (s *Server) vm(id string) (vmm.VM, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vm := s.vms[id]
	if vm == nil {
		return nil, vmm.ErrNotRunning
	}
	return vm, nil
}

func (s *Server) track(vm vmm.VM, paused bool) {
	s.mu.Lock()
	s.vms[vm.ID()] = vm
	s.paused[vm.ID()] = paused
	s.mu.Unlock()
	go func() {
		<-vm.Done()
		s.mu.Lock()
		if s.vms[vm.ID()] == vm {
			delete(s.vms, vm.ID())
			delete(s.paused, vm.ID())
		}
		s.mu.Unlock()
	}()
}

func (s *Server) setPaused(id string, paused bool) {
	s.mu.Lock()
	if _, ok := s.vms[id]; ok {
		s.paused[id] = paused
	}
	s.mu.Unlock()
}

// openDir opens a directory inside a root without following any symlink, so
// acd, which can write in the roots, cannot point acvmm elsewhere, even by
// swapping a path component later: everything after this uses the
// descriptor.
func (s *Server) openDir(root, rel string) (int, error) {
	base, ok := s.opts.Roots[root]
	if !ok {
		return -1, fmt.Errorf("unknown root %q", root)
	}
	if !dirPattern.MatchString(rel) || strings.Contains(rel, "..") {
		return -1, fmt.Errorf("invalid directory %q", rel)
	}
	rfd, err := unix.Open(base, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, err
	}
	defer unix.Close(rfd)
	return unix.Openat2(rfd, rel, &unix.OpenHow{
		Flags:   unix.O_DIRECTORY | unix.O_RDONLY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
}

// CheckOpenat2 checks that openat2 with the resolve flags acvmm relies on
// works in this process.
func CheckOpenat2(dir string) error {
	fd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags:   unix.O_DIRECTORY | unix.O_RDONLY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// openSaved opens a saved VM's files from a directory descriptor: regular
// files only, never through a link, and the state, memory and base disk
// owned by root (acvmm wrote them; acd cannot create root's files, and
// protected_hardlinks stops it from linking root's). The overlay is moved
// into staging, where acd cannot touch it. It returns the paths the driver
// should use and a func that closes the files.
func (s *Server) openSaved(dfd int, takeOverlay bool) (spec vmm.RestoreSpec, overlay string, closeAll func(), err error) {
	var fds []int
	closeAll = func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	}
	defer func() {
		if err != nil {
			closeAll()
		}
	}()
	open := func(name string, rootOwned bool) (string, error) {
		fd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		fds = append(fds, fd)
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return "", err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return "", fmt.Errorf("%s is not a regular file", name)
		}
		if rootOwned && (st.Uid != 0 || st.Mode&0o222 != 0) {
			return "", fmt.Errorf("%s must be a read-only file owned by root", name)
		}
		// The driver hard links this exact file into the VM's jail.
		return fmt.Sprintf("/proc/self/fd/%d", fd), nil
	}
	saved := vmm.SavedVM{Dir: "."}
	if spec.Snapshot.State, err = open(filepath.Base(saved.Files().State), true); err != nil {
		return
	}
	if spec.Snapshot.Memory, err = open(filepath.Base(saved.Files().Memory), true); err != nil {
		return
	}
	if spec.Disks.RootfsBase, err = open(filepath.Base(saved.Rootfs()), true); err != nil {
		return
	}
	name := filepath.Base(saved.Overlay())
	if !takeOverlay {
		overlay, err = open(name, false)
		return
	}
	// Move the overlay out of acd's reach before looking at it.
	sfd, err := unix.Open(s.opts.Staging, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer unix.Close(sfd)
	tmp := "overlay-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if err = unix.Renameat(dfd, name, sfd, tmp); err != nil {
		return
	}
	overlay = filepath.Join(s.opts.Staging, tmp)
	var st unix.Stat_t
	if err = unix.Lstat(overlay, &st); err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = os.Remove(overlay)
		err = errors.New("overlay is not a regular file")
	}
	return
}

// save writes a VM into staging, then moves the finished directory into
// place by descriptor and hands it to acd's group.
func (s *Server) save(ctx context.Context, vm vmm.VM, root, rel string, takeOverlay bool) error {
	parent, name := filepath.Split(rel)
	if name == "" || strings.HasPrefix(name, "..") {
		return fmt.Errorf("invalid directory %q", rel)
	}
	var pfd int
	var err error
	if parent == "" {
		pfd, err = s.openDir(root, ".")
	} else {
		pfd, err = s.openDir(root, strings.TrimSuffix(parent, "/"))
	}
	if err != nil {
		return err
	}
	defer unix.Close(pfd)
	tmp := filepath.Join(s.opts.Staging, "save-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	defer os.RemoveAll(tmp)
	if err := vm.Save(ctx, vmm.SavedVM{Dir: tmp}, takeOverlay); err != nil {
		return err
	}
	dfd, err := unix.Open(tmp, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dfd)
	// The descriptor keeps pointing at the directory whatever acd does to
	// the name after the move.
	if err := unix.Fchown(dfd, os.Getuid(), s.opts.ClientGID); err != nil {
		return err
	}
	if err := unix.Fchmod(dfd, 0o770); err != nil {
		return err
	}
	return unix.Renameat(unix.AT_FDCWD, tmp, pfd, name)
}

func (s *Server) dispatch(ctx context.Context, req request) (reply, net.Conn) {
	conn, err := s.call(ctx, req)
	if err != nil {
		return reply{Error: err.Error(), NotRunning: errors.Is(err, vmm.ErrNotRunning)}, nil
	}
	return conn.rep, conn.conn
}

type result struct {
	rep  reply
	conn net.Conn
}

func (s *Server) call(ctx context.Context, req request) (result, error) {
	if req.ID != "" && !idPattern.MatchString(req.ID) {
		return result{}, fmt.Errorf("invalid vm id %q", req.ID)
	}
	switch req.Op {
	case opPing:
		return result{}, nil

	case opNetArgs:
		if s.opts.Network == nil {
			return result{}, nil
		}
		return result{rep: reply{Args: s.opts.Network.KernelArgs()}}, nil

	case opAttach:
		if s.opts.Network == nil {
			return result{}, errors.New("networking is disabled")
		}
		n, err := s.opts.Network.Attach(ctx, req.ID)
		if err == nil {
			s.mu.Lock()
			s.nets[req.ID] = n
			s.mu.Unlock()
		}
		return result{rep: reply{Network: n}}, err

	case opRestrict:
		r, ok := s.opts.Network.(vmm.EgressRestricter)
		if !ok {
			return result{}, errors.New("egress restrictions need networking")
		}
		return result{}, r.Restrict(ctx, req.ID, req.Allow)

	case opDetach:
		if s.opts.Network == nil {
			return result{}, nil
		}
		s.mu.Lock()
		delete(s.nets, req.ID)
		s.mu.Unlock()
		return result{}, s.opts.Network.Detach(ctx, req.ID)

	case opBoot:
		img, ok := s.opts.Images[req.Image]
		if !ok {
			return result{}, fmt.Errorf("unknown image %q", req.Image)
		}
		n, err := s.network(req)
		if err != nil {
			return result{}, err
		}
		vm, err := s.opts.Driver.Boot(ctx, vmm.BootSpec{
			ID: req.ID, Image: req.Image, Kernel: img.Kernel, BootArgs: req.BootArgs, Machine: req.Machine,
			Disks:   vmm.Disks{RootfsBase: img.Rootfs, OverlayMiB: req.OverlayMiB, BandwidthMiBps: req.BandwidthMiBps},
			Network: n,
		})
		if err != nil {
			return result{}, err
		}
		s.track(vm, false)
		return result{}, nil

	case opRestore:
		if _, ok := s.opts.Images[req.Image]; !ok {
			return result{}, fmt.Errorf("unknown image %q", req.Image)
		}
		dfd, err := s.openDir(req.Root, req.Dir)
		if err != nil {
			return result{}, err
		}
		spec, overlay, closeAll, err := s.openSaved(dfd, req.TakeOverlay)
		_ = unix.Close(dfd)
		if err != nil {
			return result{}, err
		}
		defer closeAll()
		n, err := s.network(req)
		if err != nil {
			return result{}, err
		}
		spec.ID, spec.Image, spec.Machine, spec.Network, spec.Resume = req.ID, req.Image, req.Machine, n, req.Resume
		spec.Disks.Overlay, spec.Disks.TakeOverlay, spec.Disks.BandwidthMiBps = overlay, req.TakeOverlay, req.BandwidthMiBps
		vm, err := s.opts.Driver.Restore(ctx, spec)
		if req.TakeOverlay {
			_ = os.Remove(overlay)
		}
		if err != nil {
			return result{}, err
		}
		s.track(vm, !req.Resume)
		return result{}, nil

	case opAdoptable:
		// Every VM acvmm runs is acd's to take over after acd restarts.
		s.mu.Lock()
		out := make([]vmm.Adoptable, 0, len(s.vms))
		for id := range s.vms {
			out = append(out, vmm.Adoptable{ID: id})
		}
		s.mu.Unlock()
		return result{rep: reply{Adoptable: out}}, nil

	case opAdopt:
		s.mu.Lock()
		_, ok := s.vms[req.ID]
		paused := s.paused[req.ID]
		s.mu.Unlock()
		if !ok {
			return result{}, vmm.ErrNotRunning
		}
		return result{rep: reply{Paused: paused}}, nil

	case opRelease:
		// Stop every VM acd did not keep: a restarted acd keeps the
		// sandboxes it adopted; warm pool and half-made VMs go.
		keep := map[string]bool{}
		for _, id := range req.Keep {
			keep[id] = true
		}
		s.mu.Lock()
		var drop []vmm.VM
		for id, vm := range s.vms {
			if !keep[id] {
				drop = append(drop, vm)
			}
		}
		s.mu.Unlock()
		var ids []string
		for _, vm := range drop {
			ids = append(ids, vm.ID())
			if err := vm.Stop(ctx); err != nil && !errors.Is(err, vmm.ErrNotRunning) {
				s.log.Error("stopping unkept vm", "id", vm.ID(), "err", err)
			}
			if s.opts.Network != nil {
				_ = s.opts.Network.Detach(ctx, vm.ID())
			}
		}
		return result{rep: reply{Released: ids}}, nil

	}

	// Operations on a running VM.
	vm, err := s.vm(req.ID)
	if err != nil {
		return result{}, err
	}
	switch req.Op {
	case opPause:
		err := vm.Pause(ctx)
		if err == nil {
			s.setPaused(req.ID, true)
		}
		return result{}, err
	case opResume:
		err := vm.Resume(ctx)
		if err == nil {
			s.setPaused(req.ID, false)
		}
		return result{}, err
	case opConsole:
		return result{rep: reply{Console: vm.Console()}}, nil
	case opWait:
		select {
		case <-vm.Done():
			return result{}, nil
		case <-ctx.Done():
			return result{}, ctx.Err()
		}
	case opStop:
		return result{}, vm.Stop(ctx)
	case opDial:
		c, err := vm.DialVsock(ctx, req.Port)
		return result{conn: c}, err
	case opSave:
		return result{}, s.save(ctx, vm, req.Root, req.Dir, req.TakeOverlay)
	}
	return result{}, fmt.Errorf("unknown operation %q", req.Op)
}

// network returns the network attached (with net_attach) for a new VM,
// when the request asks for one.
func (s *Server) network(req request) (*vmm.Network, error) {
	if !req.Network {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nets[req.ID]
	if n == nil {
		return nil, fmt.Errorf("no network attached for %s", req.ID)
	}
	return n, nil
}
