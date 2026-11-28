// Package rfb filters the client-to-server half of an RFB (VNC) session.
//
// A live view is view-only unless its viewer controls the screen. That must
// hold even against a modified viewer, so acd parses what the viewer sends
// and drops input messages (keys, pointer, clipboard, screen resize) while
// input is not allowed. Anything it does not understand ends the session:
// an unknown message could not be skipped safely.
package rfb

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Client-to-server message types (RFC 6143 and common extensions).
const (
	msgSetPixelFormat           = 0
	msgSetEncodings             = 2
	msgFramebufferUpdateRequest = 3
	msgKeyEvent                 = 4
	msgPointerEvent             = 5
	msgClientCutText            = 6
	msgEnableContinuousUpdates  = 150
	msgSetDesktopSize           = 251
)

const (
	// MaxCutText bounds one clipboard message.
	MaxCutText = 1 << 20
	// maxEncodings bounds SetEncodings.
	maxEncodings = 1024
	// maxScreens bounds SetDesktopSize.
	maxScreens = 64
)

// ErrProtocol is returned for messages the filter cannot parse safely.
var ErrProtocol = errors.New("rfb: unsupported or malformed client message")

// Stats counts what the filter did.
type Stats struct {
	Forwarded int
	Dropped   int
}

// Filter copies the viewer's half of an RFB session from src to dst. Input
// messages pass only while allowInput returns true; it is asked for each
// one, so losing control takes effect at once. Filter returns when src ends
// (nil on a clean EOF between messages) or on the first error.
func Filter(dst io.Writer, src io.Reader, allowInput func() bool, stats *Stats) error {
	if stats == nil {
		stats = &Stats{}
	}
	r := bufio.NewReaderSize(src, 32<<10)
	if err := handshake(dst, r); err != nil {
		return err
	}
	for {
		typ, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		msg, input, err := message(typ, r)
		if err != nil {
			return err
		}
		if input && !allowInput() {
			stats.Dropped++
			continue
		}
		if _, err := dst.Write(msg); err != nil {
			return err
		}
		stats.Forwarded++
	}
}

// handshake forwards the viewer's ProtocolVersion, security choice and
// ClientInit, each as soon as it arrives: the server answers every step
// before the viewer sends the next. Only the None security type is
// supported: acd authenticates the viewer, and the guest's server listens on
// loopback only.
func handshake(dst io.Writer, r *bufio.Reader) error {
	version := make([]byte, 12)
	if _, err := io.ReadFull(r, version); err != nil {
		return fmt.Errorf("rfb: reading version: %w", err)
	}
	var major, minor int
	if n, _ := fmt.Sscanf(string(version), "RFB %03d.%03d\n", &major, &minor); n != 2 || major != 3 {
		return fmt.Errorf("%w: version %q", ErrProtocol, version)
	}
	if _, err := dst.Write(version); err != nil {
		return err
	}
	if minor >= 7 {
		// 3.7 and 3.8: the viewer picks a security type from the server's list.
		sec, err := r.ReadByte()
		if err != nil {
			return fmt.Errorf("rfb: reading security type: %w", err)
		}
		if sec != 1 {
			return fmt.Errorf("%w: security type %d (only None is supported)", ErrProtocol, sec)
		}
		if _, err := dst.Write([]byte{sec}); err != nil {
			return err
		}
	}
	shared, err := r.ReadByte() // ClientInit
	if err != nil {
		return fmt.Errorf("rfb: reading client init: %w", err)
	}
	_, err = dst.Write([]byte{shared})
	return err
}

// message reads the rest of one message whose type byte was already read.
func message(typ byte, r *bufio.Reader) (msg []byte, input bool, err error) {
	fixed := func(total int) ([]byte, error) {
		b := make([]byte, total)
		b[0] = typ
		_, err := io.ReadFull(r, b[1:])
		return b, err
	}
	switch typ {
	case msgSetPixelFormat:
		msg, err = fixed(20)
	case msgFramebufferUpdateRequest, msgEnableContinuousUpdates:
		msg, err = fixed(10)
	case msgKeyEvent:
		msg, err = fixed(8)
		input = true
	case msgPointerEvent:
		msg, err = fixed(6)
		input = true
	case msgSetEncodings:
		if msg, err = fixed(4); err == nil {
			n := int(binary.BigEndian.Uint16(msg[2:4]))
			if n > maxEncodings {
				return nil, false, fmt.Errorf("%w: %d encodings", ErrProtocol, n)
			}
			msg, err = more(r, msg, 4*n)
		}
	case msgClientCutText:
		input = true
		if msg, err = fixed(8); err == nil {
			n := binary.BigEndian.Uint32(msg[4:8])
			if n > MaxCutText {
				// Also covers the extended-clipboard form, whose length is negative.
				return nil, false, fmt.Errorf("%w: clipboard message of %d bytes", ErrProtocol, n)
			}
			msg, err = more(r, msg, int(n))
		}
	case msgSetDesktopSize:
		// Resizing the screen changes what the agent sees: treat it as input.
		input = true
		if msg, err = fixed(8); err == nil {
			n := int(msg[6])
			if n > maxScreens {
				return nil, false, fmt.Errorf("%w: %d screens", ErrProtocol, n)
			}
			msg, err = more(r, msg, 16*n)
		}
	default:
		return nil, false, fmt.Errorf("%w: type %d", ErrProtocol, typ)
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, false, fmt.Errorf("rfb: reading message %d: %w", typ, err)
	}
	return msg, input, nil
}

func more(r io.Reader, head []byte, n int) ([]byte, error) {
	out := make([]byte, len(head)+n)
	copy(out, head)
	_, err := io.ReadFull(r, out[len(head):])
	return out, err
}
