package core

import (
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// An RTSP player's connection can be quiet while interleaved video flows.
// The transport must stay alive without opening an RTSP transaction of its own.
func TestRTSPHeartbeatsStayOutOfClientStream(t *testing.T) {
	run := func(t *testing.T, tr *Tunnel, heartbeat func(chan struct{})) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			done := make(chan struct{})
			tr.clients = map[uint32]*Client{1: {remotePort: 554, created: time.Now()}}
			tr.readerWG.Add(1)
			go heartbeat(done)
			time.Sleep(time.Minute)
			close(done)
			tr.readerWG.Wait()
		})
	}

	t.Run("PTCP", func(t *testing.T) {
		u := &UDP{}
		tr := &Tunnel{primary: u}
		run(t, tr, tr.heartbeatLoop)
		if u.ptcpID == 0 {
			t.Fatal("no transport heartbeat")
		}
		if len(u.ptcpSegments) != 0 {
			frame, err := ParsePTCP(u.ptcpSegments[0].raw)
			if err != nil {
				t.Fatal(err)
			}
			t.Fatalf("transport heartbeat queued client data: %q", frame.Body)
		}
	})

	t.Run("TOU", func(t *testing.T) {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		conn, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		peer, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()

		tr := &Tunnel{useTCPPath: true, tou: &touChannel{conn: conn}}
		run(t, tr, tr.touHeartbeatLoop)
		if err := conn.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		wire, err := io.ReadAll(peer)
		if err != nil || len(wire) == 0 {
			t.Fatalf("reading transport heartbeats: %d bytes, %v", len(wire), err)
		}
		for len(wire) != 0 {
			typ, session, payload, size, err := parseTouPacket(wire)
			if err != nil || typ != touTypeKA || session != 0 {
				t.Fatalf("expected channel keepalive, got type=%d session=%d payload=%q err=%v", typ, session, payload, err)
			}
			wire = wire[size:]
		}
	})
}
