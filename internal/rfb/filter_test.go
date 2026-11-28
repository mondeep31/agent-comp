package rfb_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"github.com/mondeep31/agent-comp/internal/rfb"
)

var hello38 = []byte("RFB 003.008\n\x01\x01") // version, security None, shared

func key(down byte, sym uint32) []byte {
	b := []byte{4, down, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(b[4:], sym)
	return b
}

func pointer(mask byte, x, y uint16) []byte {
	b := []byte{5, mask, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(b[2:], x)
	binary.BigEndian.PutUint16(b[4:], y)
	return b
}

func cut(text string) []byte {
	b := make([]byte, 8, 8+len(text))
	b[0] = 6
	binary.BigEndian.PutUint32(b[4:], uint32(len(text))) //nolint:gosec // test
	return append(b, text...)
}

func encodings(n int) []byte {
	b := []byte{2, 0, 0, 0}
	binary.BigEndian.PutUint16(b[2:], uint16(n)) //nolint:gosec // test
	return append(b, make([]byte, 4*n)...)
}

var (
	pixelFormat = append([]byte{0}, make([]byte, 19)...)
	update      = []byte{3, 1, 0, 0, 0, 0, 5, 0, 3, 32}
	resize      = append([]byte{251, 0, 5, 0, 3, 32, 1, 0}, make([]byte, 16)...)
)

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func TestFilter(t *testing.T) {
	tests := []struct {
		name    string
		in      []byte
		allow   bool
		want    []byte
		dropped int
		wantErr error
	}{
		{
			name:  "view only drops input",
			in:    cat(hello38, pixelFormat, encodings(3), update, key(1, 'a'), pointer(1, 10, 10), cut("secret"), resize, update),
			want:  cat(hello38, pixelFormat, encodings(3), update, update),
			allow: false, dropped: 4,
		},
		{
			name:  "control forwards everything",
			in:    cat(hello38, update, key(1, 'a'), key(0, 'a'), pointer(0, 1, 2), cut("hi")),
			want:  cat(hello38, update, key(1, 'a'), key(0, 'a'), pointer(0, 1, 2), cut("hi")),
			allow: true,
		},
		{
			name: "protocol 3.3 has no security choice",
			in:   cat([]byte("RFB 003.003\n\x01"), update),
			want: cat([]byte("RFB 003.003\n\x01"), update),
		},
		{name: "unknown message ends the session", in: cat(hello38, []byte{99, 0, 0, 0}), want: hello38, wantErr: rfb.ErrProtocol},
		{name: "vnc auth is refused", in: []byte("RFB 003.008\n\x02"), want: []byte("RFB 003.008\n"), wantErr: rfb.ErrProtocol},
		{name: "not rfb", in: []byte("GET / HTTP/1.1\r\n"), wantErr: rfb.ErrProtocol},
		{name: "huge clipboard", in: cat(hello38, []byte{6, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}), want: hello38, wantErr: rfb.ErrProtocol},
		{name: "too many encodings", in: cat(hello38, []byte{2, 0, 0xff, 0xff}), want: hello38, wantErr: rfb.ErrProtocol},
		{name: "truncated message", in: cat(hello38, []byte{4, 1, 0}), want: hello38, wantErr: io.ErrUnexpectedEOF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			var st rfb.Stats
			// One byte at a time: messages split across reads must still parse.
			err := rfb.Filter(&out, iotest.OneByteReader(bytes.NewReader(tt.in)), func() bool { return tt.allow }, &st)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Bytes(), tt.want) {
				t.Fatalf("forwarded\n %q\nwant\n %q", out.Bytes(), tt.want)
			}
			if st.Dropped != tt.dropped {
				t.Fatalf("dropped %d, want %d", st.Dropped, tt.dropped)
			}
		})
	}
}

func TestLosingControlTakesEffectAtOnce(t *testing.T) {
	allowed := true
	n := 0
	allow := func() bool {
		n++
		if n > 1 {
			allowed = false
		}
		return allowed
	}
	var out bytes.Buffer
	if err := rfb.Filter(&out, bytes.NewReader(cat(hello38, key(1, 'a'), key(1, 'b'))), allow, nil); err != nil {
		t.Fatal(err)
	}
	if want := cat(hello38, key(1, 'a')); !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("forwarded %q, want %q", out.Bytes(), want)
	}
}

// TestHandshakeIsLockstep plays a server that answers each handshake step
// only after receiving it, as real RFB servers do. A filter that buffered
// steps would deadlock here.
func TestHandshakeIsLockstep(t *testing.T) {
	viewerR, viewerW := io.Pipe()
	serverR, serverW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- rfb.Filter(serverW, viewerR, func() bool { return false }, nil) }()

	steps := [][]byte{[]byte("RFB 003.008\n"), {1}, {1}}
	for i, step := range steps {
		go func() { _, _ = viewerW.Write(step) }()
		got := make([]byte, len(step))
		if _, err := io.ReadFull(serverR, got); err != nil || !bytes.Equal(got, step) {
			t.Fatalf("step %d: server got %q, %v", i, got, err)
		}
	}
	_ = viewerW.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
