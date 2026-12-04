package common

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
	"golang.org/x/sys/unix"
)

// VsockConn wraps a raw AF_VSOCK fd to implement net.Conn. Read/Write operate
// directly on the fd via unix.Read/unix.Write; Close is guarded so it is safe
// to call multiple times.
//
// A net.Conn deadline is an absolute time, while SO_RCVTIMEO/SO_SNDTIMEO are
// relative intervals, so Read and Write recompute the remaining time and re-arm
// the corresponding socket option on every call. A stalled peer therefore
// surfaces as os.ErrDeadlineExceeded instead of blocking a serving goroutine
// (and its fd) until process shutdown. This protects both the receiver reading
// untrusted guests and the new host-to-guest update responses.
type VsockConn struct {
	fd           int
	closeErr     error
	closeOnce    sync.Once
	mu           sync.Mutex
	readDeadline time.Time
	// rcvTimeoutSet records whether SO_RCVTIMEO is currently armed on the fd,
	// so clearing the deadline can disarm it. Without this, a socket that once
	// had a deadline keeps timing out after the deadline is cleared, and the
	// resulting EAGAIN surfaces as a raw errno instead of a clean blocking read.
	rcvTimeoutSet bool
	writeDeadline time.Time
	sndTimeoutSet bool
	readFn        func(int, []byte) (int, error)
	writeFn       func(int, []byte) (int, error)
}

// NewVsockConn wraps an already-connected AF_VSOCK file descriptor.
func NewVsockConn(fd int) *VsockConn {
	return &VsockConn{fd: fd}
}

func (c *VsockConn) readFD(b []byte) (int, error) {
	if c.readFn != nil {
		return c.readFn(c.fd, b)
	}
	return unix.Read(c.fd, b)
}

func (c *VsockConn) writeFD(b []byte) (int, error) {
	if c.writeFn != nil {
		return c.writeFn(c.fd, b)
	}
	return unix.Write(c.fd, b)
}

// Read implements io.Reader over the raw fd. A raw read(2) reports end-of-stream
// as (0, nil); to honour the io.Reader contract (which forbids (0, nil) for a
// non-empty buffer and would otherwise make io.ReadFull/binary.Read spin
// forever) it is translated to io.EOF. When a read deadline is set, a timed-out
// recv (EAGAIN/EWOULDBLOCK) is translated to os.ErrDeadlineExceeded. EINTR is
// retried with the remaining deadline recomputed for each attempt.
func (c *VsockConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	deadline := c.readDeadline
	armed := c.rcvTimeoutSet
	c.mu.Unlock()

	for {
		switch {
		case !deadline.IsZero():
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			tv := unix.NsecToTimeval(remaining.Nanoseconds())
			// SO_RCVTIMEO makes a blocking recv return EAGAIN after the interval;
			// it is reapplied per attempt so the absolute deadline is honoured across
			// the multiple reads binary.Read/io.ReadFull issue for one frame and EINTR retries.
			if err := unix.SetsockoptTimeval(c.fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
				return 0, err
			}
			c.mu.Lock()
			c.rcvTimeoutSet = true
			c.mu.Unlock()

		case armed:
			// The deadline was cleared but SO_RCVTIMEO is still armed from an
			// earlier Read. Disarm it (zero means "block indefinitely"), otherwise
			// reads keep timing out and, with no deadline set, the EAGAIN escapes
			// to the caller as a raw errno.
			tv := unix.NsecToTimeval(0)
			if err := unix.SetsockoptTimeval(c.fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
				return 0, err
			}
			c.mu.Lock()
			c.rcvTimeoutSet = false
			c.mu.Unlock()
		}

		n, err := c.readFD(b)
		if err == unix.EINTR && n <= 0 {
			continue
		}
		// A raw read(2) returns (0, nil) at end-of-stream, but the io.Reader
		// contract forbids returning (0, nil) for a non-empty buffer: io.ReadFull
		// and binary.Read (used for both the frame header and the payload) would
		// spin forever on it when a peer closes mid-frame. Translate EOF explicitly.
		if n == 0 && err == nil && len(b) > 0 {
			return 0, io.EOF
		}
		// A recv that hit SO_RCVTIMEO reports EAGAIN/EWOULDBLOCK; surface it as a
		// deadline so the caller (RecvData/handleConnection) can drop the conn.
		if err != nil && (err == unix.EAGAIN || err == unix.EWOULDBLOCK) && !deadline.IsZero() && n <= 0 {
			return 0, os.ErrDeadlineExceeded
		}
		return n, err
	}
}

// Write implements io.Writer over the raw fd. When a write deadline is set,
// SO_SNDTIMEO is recomputed for every attempt and EAGAIN/EWOULDBLOCK is
// translated to os.ErrDeadlineExceeded. EINTR is retried as well.
func (c *VsockConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	deadline := c.writeDeadline
	armed := c.sndTimeoutSet
	c.mu.Unlock()

	for {
		switch {
		case !deadline.IsZero():
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			tv := unix.NsecToTimeval(remaining.Nanoseconds())
			if err := unix.SetsockoptTimeval(c.fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv); err != nil {
				return 0, err
			}
			c.mu.Lock()
			c.sndTimeoutSet = true
			c.mu.Unlock()
		case armed:
			tv := unix.NsecToTimeval(0)
			if err := unix.SetsockoptTimeval(c.fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv); err != nil {
				return 0, err
			}
			c.mu.Lock()
			c.sndTimeoutSet = false
			c.mu.Unlock()
		}

		n, err := c.writeFD(b)
		if err == unix.EINTR && n <= 0 {
			continue
		}
		if err != nil && (err == unix.EAGAIN || err == unix.EWOULDBLOCK) && !deadline.IsZero() && n <= 0 {
			return 0, os.ErrDeadlineExceeded
		}
		return n, err
	}
}

// Close shuts down and closes the underlying fd. It is safe to call multiple
// times; only the first call performs the actual close.
func (c *VsockConn) Close() error {
	c.closeOnce.Do(func() {
		_ = unix.Shutdown(c.fd, unix.SHUT_RDWR)
		c.closeErr = unix.Close(c.fd)
	})
	return c.closeErr
}

// SetDeadline sets both read and write absolute deadlines. The next Read or
// Write arms the corresponding socket timeout; a zero t disarms both as each
// operation observes the cleared deadline.
func (c *VsockConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

// SetReadDeadline sets the absolute time after which a blocked Read returns
// os.ErrDeadlineExceeded. It is enforced via SO_RCVTIMEO recomputed per Read, so
// a peer that sends a header and then goes silent cannot pin a goroutine and fd
// until the process exits. A zero t clears the deadline; the next Read disarms
// SO_RCVTIMEO and blocks indefinitely again.
func (c *VsockConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.mu.Unlock()
	return nil
}

// SetWriteDeadline sets the absolute time after which a blocked Write returns
// os.ErrDeadlineExceeded. It is enforced via SO_SNDTIMEO recomputed per Write,
// including every iteration of SendData's short-write loop. A zero t clears the
// deadline; the next Write disarms SO_SNDTIMEO and blocks normally.
func (c *VsockConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeDeadline = t
	c.mu.Unlock()
	return nil
}

// VsockAddr implements net.Addr for an AF_VSOCK endpoint, identified by a
// (CID, Port) pair.
type VsockAddr struct {
	CID  uint32
	Port uint32
}

// Network returns the address network name, "vsock".
func (a *VsockAddr) Network() string { return "vsock" }

// String returns the address formatted as "CID:Port".
func (a *VsockAddr) String() string { return fmt.Sprintf("%d:%d", a.CID, a.Port) }

// LocalAddr returns the local vsock address of the connection, or a zero
// VsockAddr if it cannot be determined.
func (c *VsockConn) LocalAddr() *VsockAddr {
	// Get the local address from the socket
	sa, err := unix.Getsockname(c.fd)
	if err != nil {
		return &VsockAddr{}
	}
	vmAddr, ok := sa.(*unix.SockaddrVM)
	if !ok {
		return &VsockAddr{}
	}
	return &VsockAddr{CID: vmAddr.CID, Port: vmAddr.Port}
}

// RemoteAddr returns the peer's vsock address, or a zero VsockAddr if it
// cannot be determined. The CID is used by the receiver to identify the
// originating VM.
func (c *VsockConn) RemoteAddr() *VsockAddr {
	// Get the remote address from the socket
	sa, err := unix.Getpeername(c.fd)
	if err != nil {
		return &VsockAddr{}
	}
	vmAddr, ok := sa.(*unix.SockaddrVM)
	if !ok {
		return &VsockAddr{}
	}
	return &VsockAddr{CID: vmAddr.CID, Port: vmAddr.Port}
}

// VsockFrameHeader is the per-message framing prefix on the vsock stream: a
// magic number to detect misalignment, the payload length, and an xxhash64 of
// the payload for integrity checking.
type VsockFrameHeader struct {
	Magic uint32
	Len   uint32
	Hash  uint64
}

const vsockFrameHeaderMagic = uint32(0xBEADBEAF)
const vsockFrameMaxDataLength = 64 * 1024

// SendData writes data as one framed vsock message: a VsockFrameHeader followed
// by the payload. A zero-length payload is a valid control frame used as the
// exporter's "I'm done, close" signal. It returns an error if data exceeds
// vsockFrameMaxDataLength or the write fails.
func (c *VsockConn) SendData(data []byte) error {

	if len(data) > vsockFrameMaxDataLength {
		return fmt.Errorf("too much data %d to send in vsock frame", len(data))
	}

	hdr := VsockFrameHeader{Magic: vsockFrameHeaderMagic, Len: uint32(len(data)), Hash: xxhash.Sum64(data)}

	// Serialize the header into a buffer first, then writeAll: a single
	// unix.Write on a SOCK_STREAM socket may legitimately return fewer bytes
	// than requested, so both the header and the payload must be written in a
	// loop until fully flushed.
	var hdrBuf bytes.Buffer
	if err := binary.Write(&hdrBuf, binary.BigEndian, &hdr); err != nil {
		return err
	}
	if err := c.writeAll(hdrBuf.Bytes()); err != nil {
		return err
	}

	return c.writeAll(data)
}

// writeAll writes the whole buffer, looping past short writes. A SOCK_STREAM
// write() may return a short count without an error when the send buffer can't
// accept the full payload; giving up there (as io.ErrShortWrite does) would
// drop large frames.
func (c *VsockConn) writeAll(data []byte) error {
	for len(data) > 0 {
		n, err := c.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return fmt.Errorf("vsock write returned %d bytes", n)
		}
		data = data[n:]
	}
	return nil
}

var (
	// ErrNoData is returned by RecvData for a zero-length frame, which the
	// exporter sends to signal a clean end-of-stream. The receiver treats it as
	// a normal connection close.
	ErrNoData = fmt.Errorf("no data in vsock frame")
)

// RecvData reads one framed vsock message and returns its payload. It verifies
// the header magic and the payload hash, and rejects oversized lengths. A
// zero-length frame returns ErrNoData. Any read error (including a peer that
// closes mid-frame) is returned to the caller.
func (c *VsockConn) RecvData() ([]byte, error) {
	hdr := VsockFrameHeader{}

	err := binary.Read(c, binary.BigEndian, &hdr)
	if err != nil {
		return nil, err
	}

	if hdr.Magic != vsockFrameHeaderMagic {
		return nil, fmt.Errorf("invalid vsock frame header magic")
	}

	if hdr.Len == 0 {
		return nil, ErrNoData
	}

	if hdr.Len > vsockFrameMaxDataLength {
		return nil, fmt.Errorf("too much data in vsock frame: %d", hdr.Len)
	}

	data := make([]byte, hdr.Len)
	// io.ReadFull keeps reading until the buffer is full: a single unix.Read
	// on a SOCK_STREAM socket may return fewer bytes than requested without it
	// being EOF, so a plain Read would reject multi-KB frames as
	// io.ErrUnexpectedEOF before they're fully received.
	if _, err := io.ReadFull(c, data); err != nil {
		return nil, err
	}

	if hdr.Hash != xxhash.Sum64(data) {
		return nil, fmt.Errorf("unexpected vsock frame data hash")
	}

	return data, nil
}
