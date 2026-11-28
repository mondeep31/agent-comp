// Package guesttest provides an in-memory agentd and VM for tests of the
// layers above the guest protocol (sandbox manager, API, MCP).
package guesttest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"maps"
	"net"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	agentdv1 "github.com/mondeep31/agent-comp/gen/go/agentcomp/agentd/v1"
	"github.com/mondeep31/agent-comp/internal/guest"
	"github.com/mondeep31/agent-comp/internal/vmm"
)

// Agent is a fake agentd with an in-memory filesystem. Exec understands a few
// shell-like commands:
//
//	echo ARGS...       prints ARGS
//	cat                copies stdin to stdout
//	sleep SECONDS      sleeps (honours timeouts and kills)
//	exit N             exits with status N
//	hostname           prints the configured hostname
//	env NAME           prints an environment variable
//
// Commands run through "sh -c CMD" or directly as argv.
type Agent struct {
	mu       sync.Mutex
	files    map[string][]byte
	hostname string
	env      map[string]string
	clockMs  int64
	// Display makes the agent report a screen and serve Screenshot and Input.
	Display *agentdv1.Display
	cursorX int32
	cursorY int32
	inputs  []*agentdv1.InputEvent
	// vncIn is every byte viewers sent through the VNC tunnel.
	vncIn []byte
}

// VNCGreeting is what the fake VNC server sends first, straight after Ack.
const VNCGreeting = "RFB 003.008\n"

func NewAgent() *Agent {
	return &Agent{files: map[string][]byte{}, env: map[string]string{}}
}

// Clone copies the agent's state, like restoring a snapshot.
func (a *Agent) Clone() *Agent {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := &Agent{files: maps.Clone(a.files), hostname: a.hostname, env: maps.Clone(a.env), clockMs: a.clockMs}
	if a.Display != nil {
		c.Display = proto.Clone(a.Display).(*agentdv1.Display) //nolint:errcheck,forcetypeassert // same type
	}
	return c
}

// SetDisplay changes the reported screen; nil makes the guest headless.
func (a *Agent) SetDisplay(d *agentdv1.Display) {
	a.mu.Lock()
	a.Display = d
	a.mu.Unlock()
}

// Inputs returns every input event received so far.
func (a *Agent) Inputs() []*agentdv1.InputEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]*agentdv1.InputEvent(nil), a.inputs...)
}

// VNCInput returns every byte received through VNC tunnels so far.
func (a *Agent) VNCInput() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]byte(nil), a.vncIn...)
}

// ClockMs is the wall clock most recently set through Configure.
func (a *Agent) ClockMs() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.clockMs
}

func (a *Agent) Hostname() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hostname
}

func send(c net.Conn, kind any) {
	f := &agentdv1.Frame{}
	switch k := kind.(type) {
	case *agentdv1.Pong:
		f.Kind = &agentdv1.Frame_Pong{Pong: k}
	case *agentdv1.Ack:
		f.Kind = &agentdv1.Frame_Ack{Ack: k}
	case *agentdv1.FileInfo:
		f.Kind = &agentdv1.Frame_FileInfo{FileInfo: k}
	case *agentdv1.FileData:
		f.Kind = &agentdv1.Frame_FileData{FileData: k}
	case *agentdv1.DirListing:
		f.Kind = &agentdv1.Frame_DirListing{DirListing: k}
	case *agentdv1.ExecOutput:
		f.Kind = &agentdv1.Frame_ExecOutput{ExecOutput: k}
	case *agentdv1.ExecExit:
		f.Kind = &agentdv1.Frame_ExecExit{ExecExit: k}
	case *agentdv1.Error:
		f.Kind = &agentdv1.Frame_Error{Error: k}
	case *agentdv1.ScreenshotInfo:
		f.Kind = &agentdv1.Frame_ScreenshotInfo{ScreenshotInfo: k}
	case *agentdv1.InputResult:
		f.Kind = &agentdv1.Frame_InputResult{InputResult: k}
	default:
		panic(fmt.Sprintf("guesttest: unsupported frame %T", kind))
	}
	_ = guest.WriteFrame(c, f)
}

func fail(c net.Conn, code agentdv1.ErrorCode, format string, args ...any) {
	send(c, &agentdv1.Error{Code: code, Message: fmt.Sprintf(format, args...)})
}

// Serve handles one connection, like agentd does.
func (a *Agent) Serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	f, err := guest.ReadFrame(r)
	if err != nil {
		return
	}
	switch k := f.GetKind().(type) {
	case *agentdv1.Frame_Ping:
		a.mu.Lock()
		d := a.Display
		a.mu.Unlock()
		send(c, &agentdv1.Pong{AgentVersion: "fake", Display: d})
	case *agentdv1.Frame_Screenshot:
		a.screenshot(c, k.Screenshot)
	case *agentdv1.Frame_Input:
		a.input(c, k.Input)
	case *agentdv1.Frame_Configure:
		a.mu.Lock()
		if k.Configure.GetHostname() != "" {
			a.hostname = k.Configure.GetHostname()
		}
		maps.Copy(a.env, k.Configure.GetEnv())
		if ms := k.Configure.GetWallClockUnixMs(); ms != 0 {
			a.clockMs = ms
		}
		a.mu.Unlock()
		send(c, &agentdv1.Ack{})
	case *agentdv1.Frame_Stat:
		a.stat(c, k.Stat.GetPath())
	case *agentdv1.Frame_ListDir:
		a.list(c, k.ListDir.GetPath())
	case *agentdv1.Frame_ReadFile:
		a.read(c, k.ReadFile)
	case *agentdv1.Frame_WriteFile:
		a.write(c, r, k.WriteFile)
	case *agentdv1.Frame_ExecStart:
		a.exec(c, r, k.ExecStart)
	case *agentdv1.Frame_Tunnel:
		a.tunnel(c, r, k.Tunnel)
	default:
		fail(c, agentdv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, "unexpected %T", k)
	}
}

// tunnel is a fake VNC server: it greets, then records what viewers send.
func (a *Agent) tunnel(c net.Conn, r *bufio.Reader, req *agentdv1.Tunnel) {
	if req.GetTarget() != "vnc" {
		fail(c, agentdv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, "unknown tunnel target %q", req.GetTarget())
		return
	}
	a.mu.Lock()
	d := a.Display
	a.mu.Unlock()
	if d == nil || !d.GetReady() {
		fail(c, agentdv1.ErrorCode_ERROR_CODE_UNAVAILABLE, "no display")
		return
	}
	// Ack and greeting in one write, so the host must not lose bytes it
	// buffered while reading the Ack.
	var buf bytes.Buffer
	_ = guest.WriteFrame(&buf, &agentdv1.Frame{Kind: &agentdv1.Frame_Ack{Ack: &agentdv1.Ack{}}})
	buf.WriteString(VNCGreeting)
	if _, err := c.Write(buf.Bytes()); err != nil {
		return
	}
	chunk := make([]byte, 4096)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			a.mu.Lock()
			a.vncIn = append(a.vncIn, chunk[:n]...)
			a.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (a *Agent) screenshot(c net.Conn, req *agentdv1.Screenshot) {
	a.mu.Lock()
	d := a.Display
	a.mu.Unlock()
	if d == nil {
		fail(c, agentdv1.ErrorCode_ERROR_CODE_UNAVAILABLE, "this sandbox has no display")
		return
	}
	w, h := int(d.GetWidth()), int(d.GetHeight())
	if r := req.GetRegion(); r != nil {
		w, h = int(r.GetWidth()), int(r.GetHeight())
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	format := agentdv1.ImageFormat_IMAGE_FORMAT_PNG
	if req.GetFormat() == agentdv1.ImageFormat_IMAGE_FORMAT_JPEG {
		format = req.GetFormat()
		_ = jpeg.Encode(&buf, img, nil)
	} else {
		_ = png.Encode(&buf, img)
	}
	send(c, &agentdv1.ScreenshotInfo{Width: uint32(w), Height: uint32(h), Format: format, Size: uint64(buf.Len())}) //nolint:gosec // test sizes
	send(c, &agentdv1.FileData{Data: buf.Bytes()})
	send(c, &agentdv1.FileData{Eof: true})
}

func (a *Agent) input(c net.Conn, req *agentdv1.Input) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Display == nil {
		fail(c, agentdv1.ErrorCode_ERROR_CODE_UNAVAILABLE, "this sandbox has no display")
		return
	}
	for _, ev := range req.GetEvents() {
		if m := ev.GetMove(); m != nil {
			a.cursorX, a.cursorY = m.GetX(), m.GetY()
		}
		a.inputs = append(a.inputs, ev)
	}
	send(c, &agentdv1.InputResult{CursorX: a.cursorX, CursorY: a.cursorY})
}

func (a *Agent) info(p string) (*agentdv1.FileInfo, bool) {
	if data, ok := a.files[p]; ok {
		return &agentdv1.FileInfo{Path: p, Name: path.Base(p), Type: agentdv1.FileType_FILE_TYPE_FILE, Size: uint64(len(data)), Mode: 0o644}, true
	}
	prefix := strings.TrimSuffix(p, "/") + "/"
	for f := range a.files {
		if strings.HasPrefix(f, prefix) || p == "/" {
			return &agentdv1.FileInfo{Path: p, Name: path.Base(p), Type: agentdv1.FileType_FILE_TYPE_DIR, Mode: 0o755}, true
		}
	}
	return nil, false
}

func (a *Agent) stat(c net.Conn, p string) {
	a.mu.Lock()
	fi, ok := a.info(p)
	a.mu.Unlock()
	if !ok {
		fail(c, agentdv1.ErrorCode_ERROR_CODE_NOT_FOUND, "stat %s: not found", p)
		return
	}
	send(c, fi)
}

func (a *Agent) list(c net.Conn, dir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if fi, ok := a.info(dir); !ok || fi.GetType() != agentdv1.FileType_FILE_TYPE_DIR {
		fail(c, agentdv1.ErrorCode_ERROR_CODE_NOT_FOUND, "listing %s: not a directory", dir)
		return
	}
	prefix := strings.TrimSuffix(dir, "/") + "/"
	seen := map[string]bool{}
	var out []*agentdv1.FileInfo
	for _, f := range slices.Sorted(maps.Keys(a.files)) {
		rest, ok := strings.CutPrefix(f, prefix)
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(rest, "/")
		if seen[name] {
			continue
		}
		seen[name] = true
		fi, _ := a.info(prefix + name)
		out = append(out, fi)
	}
	send(c, &agentdv1.DirListing{Entries: out})
}

func (a *Agent) read(c net.Conn, req *agentdv1.ReadFile) {
	a.mu.Lock()
	data, ok := a.files[req.GetPath()]
	a.mu.Unlock()
	if !ok {
		fail(c, agentdv1.ErrorCode_ERROR_CODE_NOT_FOUND, "opening %s: not found", req.GetPath())
		return
	}
	if req.GetMaxBytes() > 0 && uint64(len(data)) > req.GetMaxBytes() {
		fail(c, agentdv1.ErrorCode_ERROR_CODE_TOO_LARGE, "%s is too large", req.GetPath())
		return
	}
	send(c, &agentdv1.FileInfo{Path: req.GetPath(), Name: path.Base(req.GetPath()), Size: uint64(len(data)), Type: agentdv1.FileType_FILE_TYPE_FILE})
	send(c, &agentdv1.FileData{Data: data})
	send(c, &agentdv1.FileData{Eof: true})
}

func (a *Agent) write(c net.Conn, r *bufio.Reader, req *agentdv1.WriteFile) {
	var buf []byte
	for {
		f, err := guest.ReadFrame(r)
		if err != nil {
			return
		}
		d := f.GetFileData()
		buf = append(buf, d.GetData()...)
		if d.GetEof() {
			break
		}
	}
	a.mu.Lock()
	if req.GetAppend() {
		buf = append(a.files[req.GetPath()], buf...)
	}
	a.files[req.GetPath()] = buf
	a.mu.Unlock()
	send(c, &agentdv1.FileInfo{Path: req.GetPath(), Name: path.Base(req.GetPath()), Size: uint64(len(buf)), Type: agentdv1.FileType_FILE_TYPE_FILE, Mode: req.GetMode()})
}

func (a *Agent) exec(c net.Conn, r *bufio.Reader, start *agentdv1.ExecStart) {
	argv := start.GetArgv()
	if len(argv) == 3 && (argv[0] == "sh" || argv[0] == "/bin/sh" || argv[0] == "bash") && argv[1] == "-c" {
		argv = strings.Fields(argv[2])
	}
	if len(argv) == 0 {
		fail(c, agentdv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, "empty argv")
		return
	}
	began := time.Now()
	out := func(s string) {
		send(c, &agentdv1.ExecOutput{Stream: agentdv1.Stream_STREAM_STDOUT, Data: []byte(s)})
	}
	exit := &agentdv1.ExecExit{}
	// Host closing the connection or sending a signal ends the command.
	gone := make(chan struct{})
	stdin := make(chan []byte, 16)
	go func() {
		defer close(gone)
		open := true
		closeStdin := func() {
			if open {
				close(stdin)
				open = false
			}
		}
		defer closeStdin()
		for {
			f, err := guest.ReadFrame(r)
			if err != nil {
				return
			}
			if in := f.GetExecStdin(); in != nil {
				if len(in.GetData()) > 0 && open {
					stdin <- in.GetData()
				}
				if in.GetEof() {
					closeStdin()
				}
			}
			if s := f.GetExecSignal(); s != nil {
				exit.Signal = s.GetSignal()
				return
			}
		}
	}()

	a.mu.Lock()
	host, env := a.hostname, maps.Clone(a.env)
	a.mu.Unlock()
	maps.Copy(env, start.GetEnv())
	switch argv[0] {
	case "echo":
		out(strings.Join(argv[1:], " ") + "\n")
	case "hostname":
		out(host + "\n")
	case "env":
		if len(argv) > 1 {
			out(env[argv[1]] + "\n")
		}
	case "exit":
		n, _ := strconv.Atoi(argv[len(argv)-1])
		exit.ExitCode = int32(n) //nolint:gosec // test input
	case "cat":
		if start.GetStdin() {
			for data := range stdin {
				out(string(data))
			}
		}
	case "sleep":
		secs, _ := strconv.ParseFloat(argv[len(argv)-1], 64)
		timeout := time.Duration(start.GetTimeoutMs()) * time.Millisecond
		if timeout == 0 {
			timeout = time.Hour
		}
		select {
		case <-time.After(time.Duration(secs * float64(time.Second))):
		case <-time.After(timeout):
			exit.TimedOut, exit.ExitCode, exit.Signal = true, -1, 9
		case <-gone:
			exit.ExitCode = -1
		}
	default:
		fail(c, agentdv1.ErrorCode_ERROR_CODE_NOT_FOUND, "starting %s: not found", argv[0])
		return
	}
	exit.DurationMs = uint64(time.Since(began).Milliseconds()) //nolint:gosec // non-negative
	send(c, exit)
}

// VM is a fake vmm.VM backed by an Agent.
type VM struct {
	IDValue string
	Agent   *Agent
	// Overlay and Rootfs are the VM's disks; Save copies (or moves) the
	// first and links the second.
	Overlay string
	Rootfs  string

	mu        sync.Mutex
	paused    bool
	stopped   bool
	snapshots int
	done      chan struct{}
	// OnSnapshot receives a clone of the agent on Snapshot and returns a
	// token, written as the state file, that a restore exchanges for it.
	OnSnapshot func(agent *Agent) (token string, err error)
}

func NewVM(id string, agent *Agent) *VM {
	return &VM{IDValue: id, Agent: agent, done: make(chan struct{})}
}

var _ vmm.VM = (*VM)(nil)

func (v *VM) ID() string { return v.IDValue }

func (v *VM) Pause(context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped {
		return vmm.ErrNotRunning
	}
	v.paused = true
	return nil
}

func (v *VM) Resume(context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped {
		return vmm.ErrNotRunning
	}
	v.paused = false
	return nil
}

func (v *VM) Paused() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.paused
}

// Save writes real files like the Firecracker driver: the state file holds
// a token that a restore exchanges for a clone of the agent.
func (v *VM) Save(_ context.Context, dst vmm.SavedVM, takeOverlay bool) error {
	v.mu.Lock()
	paused := v.paused
	v.mu.Unlock()
	if !paused {
		return errors.New("guesttest: snapshot of a running vm")
	}
	if err := os.Mkdir(dst.Dir, 0o700); err != nil {
		return err
	}
	v.mu.Lock()
	v.snapshots++
	v.mu.Unlock()
	token := "no-restore"
	if v.OnSnapshot != nil {
		var err error
		if token, err = v.OnSnapshot(v.Agent.Clone()); err != nil {
			return err
		}
	}
	files := dst.Files()
	if err := os.WriteFile(files.State, []byte(token), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(files.Memory, []byte("memory"), 0o600); err != nil {
		return err
	}
	if err := os.Link(v.Rootfs, dst.Rootfs()); err != nil {
		return err
	}
	if takeOverlay {
		return os.Rename(v.Overlay, dst.Overlay())
	}
	data, err := os.ReadFile(v.Overlay)
	if err != nil {
		return err
	}
	return os.WriteFile(dst.Overlay(), data, 0o600) //nolint:gosec // test fake; paths come from the test's temp dirs
}

func (v *VM) DialVsock(context.Context, uint32) (net.Conn, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped {
		return nil, vmm.ErrNotRunning
	}
	if v.paused {
		return nil, errors.New("guesttest: vm is paused")
	}
	client, server := net.Pipe()
	go v.Agent.Serve(server)
	return client, nil
}

func (v *VM) Console() []byte       { return nil }
func (v *VM) Done() <-chan struct{} { return v.done }

// Crash simulates the VMM exiting on its own.
func (v *VM) Crash() { _ = v.Stop(context.Background()) }

func (v *VM) Stop(context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped {
		return vmm.ErrNotRunning
	}
	v.stopped = true
	close(v.done)
	return nil
}

// Snapshots counts Snapshot calls.
func (v *VM) Snapshots() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.snapshots
}

func (v *VM) Stopped() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.stopped
}
