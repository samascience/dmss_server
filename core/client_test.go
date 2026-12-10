package core

import (
	"bytes"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type blockedClientConn struct {
	net.Conn
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
	mu      sync.Mutex
	output  []byte
	closed  bool
}

func (c *blockedClientConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *blockedClientConn) SetWriteDeadline(time.Time) error { return nil }
func (c *blockedClientConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}
func (c *blockedClientConn) Write(data []byte) (int, error) {
	if c.calls.Add(1) == 1 && c.started != nil {
		close(c.started)
		<-c.release
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	c.output = append(c.output, data...)
	return len(data), nil
}

func TestClientFlushKeepsByteOrder(t *testing.T) {
	t.Run("blocked writer", func(t *testing.T) {
		conn := &blockedClientConn{started: make(chan struct{}), release: make(chan struct{})}
		client := &Client{conn: conn, pending: []byte("response header\r\n\r\n")}
		body := bytes.Repeat([]byte("x"), coalesceMax)
		first, second := make(chan struct{}), make(chan struct{})
		go func() { client.flushNow(); close(first) }()
		<-conn.started
		go func() { client.writeData(body); close(second) }()
		select {
		case <-second:
		case <-time.After(50 * time.Millisecond):
		}
		close(conn.release)
		<-first
		<-second
		want := append([]byte("response header\r\n\r\n"), body...)
		if !bytes.Equal(conn.output, want) {
			t.Fatal("a later batch overtook the blocked header write")
		}
	})
}

func TestClientCloseDrainsInflightWrite(t *testing.T) {
	t.Run("blocked writer", func(t *testing.T) {
		conn := &blockedClientConn{started: make(chan struct{}), release: make(chan struct{})}
		client := &Client{conn: conn, pending: []byte("last response bytes")}
		flushed, closed := make(chan struct{}), make(chan struct{})
		go func() { client.flushNow(); close(flushed) }()
		<-conn.started
		go func() { client.close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(50 * time.Millisecond):
		}
		close(conn.release)
		<-flushed
		<-closed
		if string(conn.output) != "last response bytes" || !conn.closed {
			t.Fatal("close discarded an in-flight response batch")
		}
	})
}

func TestClientReaderClosesSocketOnEOF(t *testing.T) {
	conn := &blockedClientConn{}
	tunnel := &Tunnel{
		clients: map[uint32]*Client{1: {conn: conn, remotePort: 80}},
		httpSem: make(chan struct{}, 3),
	}
	tunnel.httpSem <- struct{}{}
	tunnel.clientReader(conn, 1)
	if !conn.closed {
		t.Fatal("EOF left the local socket open (CLOSE_WAIT)")
	}
	if len(tunnel.clients) != 0 || len(tunnel.httpSem) != 0 {
		t.Fatal("client or HTTP slot was not released")
	}
}
