package discord

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

type fakeConn struct {
	readChunks [][]byte
	readIdx    int
	readOff    int
	readErr    error

	writes   [][]byte
	writeErr []error
	writeIdx int

	closed     bool
	closeCount int
}

func (f *fakeConn) Read(p []byte) (int, error) {
	if f.closed {
		return 0, net.ErrClosed
	}
	if f.readIdx >= len(f.readChunks) {
		if f.readErr != nil {
			return 0, f.readErr
		}
		return 0, io.EOF
	}
	chunk := f.readChunks[f.readIdx]
	n := copy(p, chunk[f.readOff:])
	f.readOff += n
	if f.readOff >= len(chunk) {
		f.readIdx++
		f.readOff = 0
	}
	return n, nil
}

func (f *fakeConn) Write(p []byte) (int, error) {
	if f.closed {
		return 0, net.ErrClosed
	}
	if f.writeIdx < len(f.writeErr) {
		err := f.writeErr[f.writeIdx]
		f.writeIdx++
		if err != nil {
			return 0, err
		}
	} else {
		f.writeIdx++
	}
	buf := make([]byte, len(p))
	copy(buf, p)
	f.writes = append(f.writes, buf)
	return len(p), nil
}

func (f *fakeConn) Close() error {
	f.closed = true
	f.closeCount++
	return nil
}

func (f *fakeConn) LocalAddr() net.Addr                { return nil }
func (f *fakeConn) RemoteAddr() net.Addr               { return nil }
func (f *fakeConn) SetDeadline(t time.Time) error      { return nil }
func (f *fakeConn) SetReadDeadline(t time.Time) error  { return nil }
func (f *fakeConn) SetWriteDeadline(t time.Time) error { return nil }

func encodeFrame(opcode uint32, payload []byte) []byte {
	buf := make([]byte, 8+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], opcode)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(payload)))
	copy(buf[8:], payload)
	return buf
}

func chunkBytes(data []byte, size int) [][]byte {
	var chunks [][]byte
	for i := 0; i < len(data); i += size {
		end := i + size
		if end > len(data) {
			end = len(data)
		}
		chunks = append(chunks, data[i:end])
	}
	return chunks
}

func TestLoginAndReceiveFragmentedFrame(t *testing.T) {
	resp := encodeFrame(1, []byte(`{"cmd":"DISPATCH","evt":"READY"}`))
	conn := &fakeConn{readChunks: chunkBytes(resp, 2)}

	c := NewClient("test-app")
	c.dial = func() (net.Conn, error) { return conn, nil }

	if err := c.Login(); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if !c.logged || c.conn != conn {
		t.Fatalf("expected client to be logged in with active conn")
	}

	if len(conn.writes) != 2 {
		t.Fatalf("expected 2 writes (header + payload), got %d", len(conn.writes))
	}
	if got := binary.LittleEndian.Uint32(conn.writes[0][0:4]); got != 0 {
		t.Fatalf("expected handshake opcode 0, got %d", got)
	}
	var hs handshake
	if err := json.Unmarshal(conn.writes[1], &hs); err != nil {
		t.Fatalf("invalid handshake JSON: %v", err)
	}
	if hs.V != "1" || hs.ClientId != "test-app" {
		t.Fatalf("unexpected handshake payload: %+v", hs)
	}
}

func TestReceivePartialPayloadEOFInvalidatesConnection(t *testing.T) {
	header := make([]byte, 8)
	binary.LittleEndian.PutUint32(header[0:4], 1)
	binary.LittleEndian.PutUint32(header[4:8], 20)
	conn := &fakeConn{readChunks: [][]byte{header[:3], header[3:], []byte("12345")}}

	c := NewClient("test-app")
	c.dial = func() (net.Conn, error) { return conn, nil }

	err := c.Login()
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected io.ErrUnexpectedEOF, got %v", err)
	}
	if !conn.closed || c.conn != nil || c.logged {
		t.Fatalf("expected failed handshake conn to be closed and client invalidated")
	}
}

func TestReceiveRejectsOversizedFrameAndClosesConn(t *testing.T) {
	header := make([]byte, 8)
	binary.LittleEndian.PutUint32(header[0:4], 1)
	binary.LittleEndian.PutUint32(header[4:8], maxFrameSize+1)
	conn := &fakeConn{readChunks: [][]byte{header}}

	c := NewClient("test-app")
	c.conn = conn
	c.logged = true

	if _, err := c.receive(); err == nil {
		t.Fatalf("expected error for oversized frame")
	}
	if !conn.closed || c.conn != nil || c.logged {
		t.Fatalf("expected oversized frame conn to be closed and client invalidated")
	}
}

func TestSetActivityWriteErrorInvalidatesAndReconnects(t *testing.T) {
	ready := encodeFrame(1, []byte(`{"evt":"READY"}`))
	brokenPipe := errors.New("write: broken pipe")

	conn1 := &fakeConn{
		readChunks: [][]byte{ready},
		// First two writes are handshake header + payload; third write fails.
		writeErr: []error{nil, nil, brokenPipe},
	}
	conn2 := &fakeConn{
		readChunks: [][]byte{ready},
	}

	conns := []*fakeConn{conn1, conn2}
	dialCount := 0
	c := NewClient("test-app")
	c.dial = func() (net.Conn, error) {
		conn := conns[dialCount]
		dialCount++
		return conn, nil
	}

	if err := c.Login(); err != nil {
		t.Fatalf("initial Login failed: %v", err)
	}

	err := c.SetActivity(Activity{Type: ActivityTypeListening, Details: "Song A"})
	if !errors.Is(err, brokenPipe) {
		t.Fatalf("expected broken pipe error, got %v", err)
	}
	if !conn1.closed || c.conn != nil || c.logged {
		t.Fatalf("expected conn1 closed and client invalidated after write error")
	}

	if err := c.SetActivity(Activity{Type: ActivityTypeListening, Details: "Song A"}); err == nil {
		t.Fatalf("expected SetActivity to fail while logged out")
	}

	if err := c.Login(); err != nil {
		t.Fatalf("reconnect Login failed: %v", err)
	}
	if err := c.SetActivity(Activity{Type: ActivityTypeListening, Details: "Song A"}); err != nil {
		t.Fatalf("SetActivity after reconnect failed: %v", err)
	}
	if dialCount != 2 {
		t.Fatalf("expected 2 dial calls, got %d", dialCount)
	}
	if len(conn2.writes) != 4 {
		t.Fatalf("expected handshake + activity writes on conn2, got %d writes", len(conn2.writes))
	}
	if !bytes.Contains(conn2.writes[3], []byte(`"type":2`)) {
		t.Fatalf("expected activity type 2 in payload, got %s", conn2.writes[3])
	}
}

func TestSetActivityPayloadWriteErrorInvalidatesConnection(t *testing.T) {
	ready := encodeFrame(1, []byte(`{"evt":"READY"}`))
	brokenPipe := errors.New("write: broken pipe")

	conn := &fakeConn{
		readChunks: [][]byte{ready},
		// Handshake header+payload succeed, activity header succeeds, activity payload fails.
		writeErr: []error{nil, nil, nil, brokenPipe},
	}

	c := NewClient("test-app")
	c.dial = func() (net.Conn, error) { return conn, nil }

	if err := c.Login(); err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	err := c.SetActivity(Activity{Type: ActivityTypeListening, Details: "Song B"})
	if !errors.Is(err, brokenPipe) {
		t.Fatalf("expected broken pipe error, got %v", err)
	}
	if !conn.closed || c.conn != nil || c.logged {
		t.Fatalf("expected conn closed and client invalidated after payload write error")
	}
}

func TestClearActivityWriteErrorInvalidatesConnection(t *testing.T) {
	ready := encodeFrame(1, []byte(`{"evt":"READY"}`))
	brokenPipe := errors.New("write: broken pipe")

	conn := &fakeConn{
		readChunks: [][]byte{ready},
		writeErr:   []error{nil, nil, brokenPipe},
	}

	c := NewClient("test-app")
	c.dial = func() (net.Conn, error) { return conn, nil }

	if err := c.Login(); err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	err := c.ClearActivity()
	if !errors.Is(err, brokenPipe) {
		t.Fatalf("expected broken pipe error, got %v", err)
	}
	if !conn.closed || c.conn != nil || c.logged {
		t.Fatalf("expected conn closed and client invalidated after clear error")
	}
}

func TestLoginReconnectsIfConnNilWhileLogged(t *testing.T) {
	ready := encodeFrame(1, []byte(`{"evt":"READY"}`))
	conn := &fakeConn{readChunks: [][]byte{ready}}

	dialCount := 0
	c := NewClient("test-app")
	c.logged = true
	c.conn = nil
	c.dial = func() (net.Conn, error) {
		dialCount++
		return conn, nil
	}

	if err := c.Login(); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if dialCount != 1 || c.conn != conn || !c.logged {
		t.Fatalf("expected Login to dial fresh connection when conn is nil")
	}
}
