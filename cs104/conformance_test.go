package cs104

// Protocol conformance tests against IEC 60870-5-104 clause 5 (APCI, flow
// control and timeouts). A raw socket plays the peer, so each check sees
// exactly what is on the wire. Timeouts are shortened to the 1 s minimum.

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/marrasen/go-iecp5/asdu"
)

// peer is the raw end of a connection under test.
type peer struct {
	t    *testing.T
	conn net.Conn
}

func (p *peer) write(b []byte) {
	p.t.Helper()
	if _, err := p.conn.Write(b); err != nil {
		p.t.Fatalf("write: %v", err)
	}
}

// read returns the next APDU, or nil when none arrives within d.
// A closed connection fails the test.
func (p *peer) read(d time.Duration) []byte {
	p.t.Helper()
	b, err := p.readErr(d)
	if err != nil {
		p.t.Fatalf("read: %v", err)
	}
	return b
}

func (p *peer) readErr(d time.Duration) ([]byte, error) {
	p.conn.SetReadDeadline(time.Now().Add(d))
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(p.conn, hdr); err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, nil
		}
		return nil, err
	}
	if hdr[0] != startFrame {
		return nil, errors.New("bad start byte")
	}
	body := make([]byte, hdr[1])
	if _, err := io.ReadFull(p.conn, body); err != nil {
		return nil, err
	}
	return append(hdr, body...), nil
}

// expect reads until an APDU of kind ('I', 'S' or 'U') arrives, failing
// after d. Test frames are answered on the way.
func (p *peer) expect(kind byte, d time.Duration) []byte {
	p.t.Helper()
	end := time.Now().Add(d)
	for {
		left := time.Until(end)
		if left <= 0 {
			p.t.Fatalf("no %c-frame within %v", kind, d)
		}
		b := p.read(left)
		if b == nil {
			continue
		}
		if frameKind(b) == kind {
			return b
		}
		if frameKind(b) == 'U' && b[2] == uTestFrActive|0x03 {
			p.write(newUFrame(uTestFrConfirm))
		}
	}
}

// silent fails the test if an APDU of kind arrives within d.
func (p *peer) silent(kind byte, d time.Duration) {
	p.t.Helper()
	end := time.Now().Add(d)
	for left := d; left > 0; left = time.Until(end) {
		if b := p.read(left); b != nil && frameKind(b) == kind {
			p.t.Fatalf("unexpected %c-frame % x", kind, b)
		}
	}
}

// closed reports whether the other end closes within d, ignoring data.
func (p *peer) closed(d time.Duration) bool {
	end := time.Now().Add(d)
	for left := d; left > 0; left = time.Until(end) {
		if _, err := p.readErr(left); err != nil {
			return true
		}
	}
	return false
}

func frameKind(b []byte) byte {
	switch {
	case b[2]&1 == 0:
		return 'I'
	case b[2]&3 == 1:
		return 'S'
	}
	return 'U'
}

func sendSN(b []byte) uint16 { return uint16(b[2])>>1 | uint16(b[3])<<7 }
func recvSN(b []byte) uint16 { return uint16(b[4])>>1 | uint16(b[5])<<7 }

// iFrameSN is a single-point I-frame with the given sequence numbers.
func iFrameSN(sn, rn uint16) []byte {
	a := []byte{byte(asdu.M_SP_NA_1), 0x01, byte(asdu.Spontaneous), 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x01}
	return append([]byte{startFrame, byte(4 + len(a)), byte(sn << 1), byte(sn >> 7), byte(rn << 1), byte(rn >> 7)}, a...)
}

func fastConfig() Config {
	return Config{
		ConnectTimeout0:   time.Second,
		SendUnAckLimitK:   12,
		SendUnAckTimeout1: 2 * time.Second,
		RecvUnAckLimitW:   8,
		RecvUnAckTimeout2: time.Second,
		IdleTimeout3:      10 * time.Second,
	}
}

func sendPoint(c asdu.Connect) error {
	return asdu.Single(c, false, asdu.CauseOfTransmission{Cause: asdu.Spontaneous}, 1,
		asdu.SinglePointInfo{Ioa: 1, Value: true})
}

// serverPeer starts a server with cfg and connects a raw peer to it. The
// returned channel yields the session once STARTDT is confirmed (activate
// true) or once connected.
func serverPeer(t *testing.T, cfg Config, activate bool) (*peer, <-chan asdu.Connect) {
	t.Helper()
	srv := NewServer(&captureHandler{})
	srv.SetConfig(cfg)
	sess := make(chan asdu.Connect, 1)
	srv.ConnState = func(c asdu.Connect, s ConnState) {
		if s == ConnStateActive || (!activate && s == ConnStateNew) {
			select {
			case sess <- c:
			default:
			}
		}
	}
	addr := startServer(t, srv)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	p := &peer{t: t, conn: conn}
	if activate {
		p.write(newUFrame(uStartDtActive))
		if b := p.expect('U', time.Second); b[2] != uStartDtConfirm|0x03 {
			t.Fatalf("expected STARTDT con, got % x", b)
		}
	}
	return p, sess
}

func session(t *testing.T, ch <-chan asdu.Connect) asdu.Connect {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(2 * time.Second):
		t.Fatal("no session")
		return nil
	}
}

// clientPeer starts a client with cfg against a raw listener and returns the
// peer once STARTDT act is received and confirmed.
func clientPeer(t *testing.T, cfg Config) (*peer, *Client) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	opt := NewOption()
	opt.SetConfig(cfg)
	if err := opt.SetRemoteServer(l.Addr().String()); err != nil {
		t.Fatal(err)
	}
	c := NewClient(&captureHandler{}, opt)
	c.SetConnStateHandler(func(_ asdu.Connect, s ConnState) {
		if s == ConnStateNew {
			c.SendStartDt()
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go c.Start(ctx)
	t.Cleanup(func() { c.Close() })

	l.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	p := &peer{t: t, conn: conn}
	if b := p.expect('U', 2*time.Second); b[2] != uStartDtActive|0x03 {
		t.Fatalf("expected STARTDT act, got % x", b)
	}
	p.write(newUFrame(uStartDtConfirm))
	return p, c
}

// 5.5: no more than k I-frames may be outstanding. Checked on both sides.
func TestConfKLimit(t *testing.T) {
	const k = 3
	cfg := fastConfig()
	cfg.SendUnAckLimitK = k

	check := func(t *testing.T, p *peer, send func() error) {
		for range 2 * k {
			if err := send(); err != nil {
				t.Fatal(err)
			}
		}
		for i := range k {
			if sn := sendSN(p.expect('I', time.Second)); sn != uint16(i) {
				t.Fatalf("I-frame %d has N(S) %d", i, sn)
			}
		}
		p.silent('I', 500*time.Millisecond)
		p.write(newSFrame(k))
		for i := range k {
			if sn := sendSN(p.expect('I', time.Second)); sn != uint16(k+i) {
				t.Fatalf("I-frame %d has N(S) %d", k+i, sn)
			}
		}
	}
	t.Run("server", func(t *testing.T) {
		p, sess := serverPeer(t, cfg, true)
		c := session(t, sess)
		check(t, p, func() error { return sendPoint(c) })
	})
	t.Run("client", func(t *testing.T) {
		p, c := clientPeer(t, cfg)
		time.Sleep(200 * time.Millisecond) // let the client see STARTDT con
		check(t, p, func() error { return sendPoint(c) })
	})
}

// 5.5: received I-frames are acknowledged at the latest after w frames.
func TestConfWAck(t *testing.T) {
	cfg := fastConfig()
	cfg.RecvUnAckLimitW = 4
	p, _ := serverPeer(t, cfg, true)
	var burst []byte
	for sn := range uint16(4) {
		burst = append(burst, iFrameSN(sn, 0)...)
	}
	p.write(burst)
	if rn := recvSN(p.expect('S', 500*time.Millisecond)); rn != 4 {
		t.Fatalf("S-frame N(R) %d, want 4", rn)
	}
}

// 5.5: a single received I-frame is acknowledged within t2.
func TestConfT2Ack(t *testing.T) {
	p, _ := serverPeer(t, fastConfig(), true)
	p.write(iFrameSN(0, 0))
	if rn := recvSN(p.expect('S', fastConfig().RecvUnAckTimeout2)); rn != 1 {
		t.Fatalf("S-frame N(R) %d, want 1", rn)
	}
}

// 5.4: an I-frame not acknowledged within t1 closes the connection, and not
// before.
func TestConfT1Unacked(t *testing.T) {
	cfg := fastConfig()
	p, sess := serverPeer(t, cfg, true)
	if err := sendPoint(session(t, sess)); err != nil {
		t.Fatal(err)
	}
	p.expect('I', time.Second)
	start := time.Now()
	if !p.closed(cfg.SendUnAckTimeout1 + time.Second) {
		t.Fatal("connection not closed after t1")
	}
	if d := time.Since(start); d < cfg.SendUnAckTimeout1-200*time.Millisecond {
		t.Fatalf("closed after %v, before t1", d)
	}
}

// 5.2: after t3 idle a TESTFR act is sent; an unanswered one closes the
// connection after t1.
func TestConfT3TestFrame(t *testing.T) {
	cfg := fastConfig()
	cfg.IdleTimeout3 = time.Second
	p, _ := serverPeer(t, cfg, true)

	b := p.read(2 * cfg.IdleTimeout3)
	if b == nil || b[2] != uTestFrActive|0x03 {
		t.Fatalf("expected TESTFR act, got % x", b)
	}
	p.write(newUFrame(uTestFrConfirm))
	b = p.read(2 * cfg.IdleTimeout3)
	if b == nil || b[2] != uTestFrActive|0x03 {
		t.Fatalf("expected second TESTFR act, got % x", b)
	}
	if !p.closed(cfg.SendUnAckTimeout1 + time.Second) {
		t.Fatal("connection not closed after unanswered TESTFR")
	}
}

// 5.2: TESTFR act is answered with TESTFR con, also before STARTDT.
func TestConfTestFrameAnswered(t *testing.T) {
	p, _ := serverPeer(t, fastConfig(), false)
	p.write(newUFrame(uTestFrActive))
	if b := p.expect('U', time.Second); b[2] != uTestFrConfirm|0x03 {
		t.Fatalf("expected TESTFR con, got % x", b)
	}
}

// 5.1: a received N(S) out of sequence closes the connection.
func TestConfSequenceError(t *testing.T) {
	p, _ := serverPeer(t, fastConfig(), true)
	p.write(iFrameSN(0, 0))
	p.write(iFrameSN(2, 0))
	if !p.closed(time.Second) {
		t.Fatal("connection not closed on N(S) gap")
	}
}

// 5.1: an N(R) acknowledging frames never sent closes the connection.
func TestConfBadAck(t *testing.T) {
	t.Run("S-frame", func(t *testing.T) {
		p, _ := serverPeer(t, fastConfig(), true)
		p.write(newSFrame(3))
		if !p.closed(time.Second) {
			t.Fatal("connection not closed on bad N(R)")
		}
	})
	t.Run("I-frame", func(t *testing.T) {
		p, _ := serverPeer(t, fastConfig(), true)
		p.write(iFrameSN(0, 3))
		if !p.closed(time.Second) {
			t.Fatal("connection not closed on bad N(R)")
		}
	})
}

// 5.3: before STARTDT no I-frames are sent, and received ones are not
// processed or acknowledged.
func TestConfNoDataBeforeStartDt(t *testing.T) {
	p, sess := serverPeer(t, fastConfig(), false)
	c := session(t, sess)
	_ = sendPoint(c)
	p.write(iFrameSN(0, 0))
	p.silent('I', 500*time.Millisecond)

	p.write(newUFrame(uStartDtActive))
	if b := p.expect('U', time.Second); b[2] != uStartDtConfirm|0x03 {
		t.Fatalf("expected STARTDT con, got % x", b)
	}
	// The queued point goes out now, numbered from 0: the discarded
	// I-frame did not advance the receive count.
	b := p.expect('I', time.Second)
	if sendSN(b) != 0 || recvSN(b) != 0 {
		t.Fatalf("first I-frame N(S) %d N(R) %d, want 0 0", sendSN(b), recvSN(b))
	}
}

// 5.3: STOPDT con is sent only once all sent I-frames are acknowledged, and
// received ones are acknowledged first. No I-frames follow.
func TestConfStopDtPending(t *testing.T) {
	p, sess := serverPeer(t, fastConfig(), true)
	c := session(t, sess)
	for range 2 {
		if err := sendPoint(c); err != nil {
			t.Fatal(err)
		}
	}
	p.expect('I', time.Second)
	p.expect('I', time.Second)

	p.write(append(iFrameSN(0, 0), newUFrame(uStopDtActive)...))
	var sawAck bool // the received I-frame must be acknowledged before STOPDT con
	isAck := func(b []byte) bool { return frameKind(b) == 'S' && recvSN(b) == 1 }
	time.Sleep(200 * time.Millisecond) // let the server read STOPDT act
	_ = sendPoint(c)
	end := time.Now().Add(300 * time.Millisecond)
	for left := time.Until(end); left > 0; left = time.Until(end) {
		b := p.read(left)
		if b == nil {
			continue
		}
		sawAck = sawAck || isAck(b)
		switch {
		case frameKind(b) == 'I':
			t.Fatalf("I-frame sent after STOPDT act: % x", b)
		case b[2] == uStopDtConfirm|0x03:
			t.Fatal("STOPDT con before outstanding I-frames were acknowledged")
		}
	}

	p.write(newSFrame(2))
	for {
		b := p.read(time.Second)
		if b == nil {
			t.Fatal("no STOPDT con after acknowledgement")
		}
		sawAck = sawAck || isAck(b)
		if b[2] == uStopDtConfirm|0x03 {
			break
		}
		if frameKind(b) == 'I' {
			t.Fatalf("I-frame sent while stopping: % x", b)
		}
	}
	if !sawAck {
		t.Fatal("received I-frame not acknowledged before STOPDT con")
	}
	p.silent('I', 500*time.Millisecond)
}

// 5.3: STOPDT act while stopped is confirmed at once.
func TestConfStopDtWhenStopped(t *testing.T) {
	p, _ := serverPeer(t, fastConfig(), false)
	p.write(newUFrame(uStopDtActive))
	if b := p.expect('U', time.Second); b[2] != uStopDtConfirm|0x03 {
		t.Fatalf("expected STOPDT con, got % x", b)
	}
}

// 5.1: sequence numbers count modulo 32768. An acknowledgement of N(R) = 0
// after the wrap must release the outstanding frames, or the next I-frame
// trips a false t1 timeout.
func TestConfSequenceWrap(t *testing.T) {
	const total = 32768
	cfg := fastConfig()
	cfg.SendUnAckLimitK = 32767
	cfg.SendUnAckTimeout1 = time.Second

	check := func(t *testing.T, p *peer, send func() error) {
		go func() {
			for range total {
				for send() != nil {
					time.Sleep(time.Millisecond)
				}
			}
		}()
		for i := range total {
			b := p.expect('I', 2*time.Second)
			if sn := sendSN(b); sn != uint16(i)&32767 {
				t.Fatalf("I-frame %d has N(S) %d", i, sn)
			}
			if i%1000 == 999 {
				p.write(newSFrame(uint16(i+1) & 32767))
			}
		}
		p.write(newSFrame(0)) // all 32768 acknowledged
		time.Sleep(cfg.SendUnAckTimeout1 + 300*time.Millisecond)
		if err := send(); err != nil {
			t.Fatal(err)
		}
		b := p.expect('I', time.Second)
		if sendSN(b) != 0 {
			t.Fatalf("N(S) after wrap %d, want 0", sendSN(b))
		}
		// Acknowledge well within t1, but after a few timeout checks.
		time.Sleep(300 * time.Millisecond)
		p.write(newSFrame(1))
		if p.closed(500 * time.Millisecond) {
			t.Fatal("connection closed after wrap")
		}
	}
	t.Run("server", func(t *testing.T) {
		p, sess := serverPeer(t, cfg, true)
		c := session(t, sess)
		check(t, p, func() error { return sendPoint(c) })
	})
	t.Run("client", func(t *testing.T) {
		p, c := clientPeer(t, cfg)
		time.Sleep(200 * time.Millisecond)
		check(t, p, func() error { return sendPoint(c) })
	})
}

// 5.1: receive numbers wrap too; I-frames 32767 and 0 are in sequence.
func TestConfReceiveWrap(t *testing.T) {
	const total = 32770
	cfg := fastConfig()
	cfg.RecvUnAckLimitW = 1000
	p, _ := serverPeer(t, cfg, true)
	go func() {
		var buf []byte
		for i := range total {
			buf = append(buf, iFrameSN(uint16(i)&32767, 0)...)
			if len(buf) > 16<<10 {
				p.conn.Write(buf)
				buf = buf[:0]
			}
		}
		p.conn.Write(buf)
	}()
	var last uint16
	for last != total&32767 {
		last = recvSN(p.expect('S', 5*time.Second))
	}
	if p.closed(300 * time.Millisecond) {
		t.Fatal("connection closed after receive wrap")
	}
}

// 5.2: an undefined U-frame function is ignored; the link stays up.
func TestConfUnknownUFrame(t *testing.T) {
	p, _ := serverPeer(t, fastConfig(), true)
	p.write([]byte{startFrame, 4, 0xff, 0, 0, 0})
	p.write(newUFrame(uTestFrActive))
	if b := p.expect('U', time.Second); b[2] != uTestFrConfirm|0x03 {
		t.Fatalf("expected TESTFR con, got % x", b)
	}
}

// 5.1 / 4: the APDU is at most 253 octets after the length byte, at least
// 4 (the control field), and starts with 0x68. A violation closes the
// connection, as the stream can no longer be trusted.
func TestConfFraming(t *testing.T) {
	maxASDU := make([]byte, 249)
	copy(maxASDU, []byte{byte(asdu.M_SP_NA_1), 0x01, byte(asdu.Spontaneous), 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x01})
	t.Run("max length accepted", func(t *testing.T) {
		p, _ := serverPeer(t, fastConfig(), true)
		p.write(append([]byte{startFrame, 253, 0, 0, 0, 0}, maxASDU...))
		if rn := recvSN(p.expect('S', 2*time.Second)); rn != 1 {
			t.Fatalf("S-frame N(R) %d, want 1", rn)
		}
	})
	for name, raw := range map[string][]byte{
		"length 254":     append([]byte{startFrame, 254, 0, 0, 0, 0}, append(maxASDU, 0)...),
		"length 3":       {startFrame, 3, 0x07, 0, 0},
		"bad start byte": {0x67, 4, 0x43, 0, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := serverPeer(t, fastConfig(), true)
			p.write(raw)
			if !p.closed(time.Second) {
				t.Fatal("connection not closed")
			}
		})
	}
}

// 5.3: the client closes the connection if STARTDT is not confirmed in t1.
func TestConfClientStartDtTimeout(t *testing.T) {
	cfg := fastConfig()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	opt := NewOption()
	opt.SetConfig(cfg)
	opt.SetRemoteServer(l.Addr().String())
	c := NewClient(&captureHandler{}, opt)
	c.SetConnStateHandler(func(_ asdu.Connect, s ConnState) {
		if s == ConnStateNew {
			c.SendStartDt()
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Start(ctx)
	defer c.Close()
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	p := &peer{t: t, conn: conn}
	if b := p.expect('U', time.Second); b[2] != uStartDtActive|0x03 {
		t.Fatalf("expected STARTDT act, got % x", b)
	}
	if !p.closed(cfg.SendUnAckTimeout1 + time.Second) {
		t.Fatal("connection not closed without STARTDT con")
	}
}

// An ASDU queued while the link is idle must go out at once, not on the next
// 100 ms housekeeping tick.
func TestSendLatency(t *testing.T) {
	check := func(t *testing.T, p *peer, c asdu.Connect) {
		for range 5 {
			time.Sleep(150 * time.Millisecond)
			start := time.Now()
			if err := sendPoint(c); err != nil {
				t.Fatal(err)
			}
			p.expect('I', time.Second)
			if d := time.Since(start); d > 30*time.Millisecond {
				t.Fatalf("I-frame took %v after Send", d)
			}
		}
	}
	t.Run("server", func(t *testing.T) {
		p, sess := serverPeer(t, fastConfig(), true)
		check(t, p, session(t, sess))
	})
	t.Run("client", func(t *testing.T) {
		p, c := clientPeer(t, fastConfig())
		time.Sleep(200 * time.Millisecond)
		check(t, p, c)
	})
}
