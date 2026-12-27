package cs104

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/marrasen/go-iecp5/asdu"
)

// gateHandler blocks every Handle call until gate is closed.
type gateHandler struct {
	got  chan struct{}
	gate chan struct{}
}

func newGateHandler() *gateHandler {
	return &gateHandler{got: make(chan struct{}, 1), gate: make(chan struct{})}
}

func (h *gateHandler) Handle(asdu.Connect, asdu.Message) {
	select {
	case h.got <- struct{}{}:
	default:
	}
	<-h.gate
}

// numberedIFrame is a single-point ASDU in an I-frame with send number sn.
func numberedIFrame(sn uint16) []byte {
	a := []byte{byte(asdu.M_SP_NA_1), 0x01, byte(asdu.Spontaneous), 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x01}
	return append([]byte{startFrame, byte(4 + len(a)), byte(sn << 1), byte(sn >> 7), 0, 0}, a...)
}

// flood sends more I-frames than the receive queue holds, so the run loop
// blocks on it while the handler is stuck.
func flood(conn net.Conn) {
	for sn := range uint16(DefaultConfig().RecvUnAckLimitW<<4 + 32) {
		if _, err := conn.Write(numberedIFrame(sn)); err != nil {
			return
		}
	}
}

// waitEOF reports whether the peer closes conn within d.
func waitEOF(conn net.Conn, d time.Duration) bool {
	conn.SetReadDeadline(time.Now().Add(d))
	_, err := io.Copy(io.Discard, conn)
	return err == nil
}

// Closing a session while its receive queue is full must still end it. The handler loop may see ctx.Done first and exit; the run
// loop then must not stay blocked on the full queue. Each round has about
// even odds of hitting that order, so several rounds are run.
func TestClientCloseWithFullReceiveQueue(t *testing.T) {
	for round := range 8 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan net.Conn, 1)
		go func() {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 6)
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			conn.Write([]byte{startFrame, 4, uStartDtConfirm | 0x03, 0, 0, 0})
			go flood(conn)
			accepted <- conn
		}()

		h := newGateHandler()
		opt := NewOption()
		if err := opt.SetRemoteServer(l.Addr().String()); err != nil {
			t.Fatal(err)
		}
		c := NewClient(h, opt)
		c.SetConnStateHandler(func(_ asdu.Connect, s ConnState) {
			if s == ConnStateNew {
				c.SendStartDt()
			}
		})
		go c.Start(context.Background())

		conn := <-accepted
		<-h.got
		time.Sleep(100 * time.Millisecond) // let the queue fill
		c.Close()
		close(h.gate)
		closed := waitEOF(conn, 2*time.Second)
		conn.Close()
		l.Close()
		if !closed {
			t.Fatalf("round %d: connection not closed after Close", round)
		}
	}
}

func TestServerCloseWithFullReceiveQueue(t *testing.T) {
	for round := range 8 {
		h := newGateHandler()
		srv := NewServer(h)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go srv.Serve(l)

		conn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.Write([]byte{startFrame, 4, uStartDtActive | 0x03, 0, 0, 0})
		go flood(conn)

		<-h.got
		time.Sleep(100 * time.Millisecond) // let the queue fill
		srv.Close()
		close(h.gate)
		// Close closes the connection itself, but the session's run loop
		// must also end, or Shutdown waits for it forever.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = srv.Shutdown(ctx)
		cancel()
		conn.Close()
		if err != nil {
			t.Fatalf("round %d: Shutdown: %v", round, err)
		}
	}
}

// A peer that sends TESTFR act but never reads fills the client's send queue
// with confirmations. Close must still end the client.
func TestClientCloseWithFullSendQueue(t *testing.T) {
	local, remote := net.Pipe() // unbuffered, so the first write blocks
	defer remote.Close()
	opt := NewOption()
	if err := opt.SetRemoteServer("127.0.0.1:2404"); err != nil {
		t.Fatal(err)
	}
	opt.SetDialContext(func(context.Context, string, string) (net.Conn, error) {
		return local, nil
	})
	c := NewClient(newGateHandler(), opt)
	done := make(chan error, 1)
	go func() { done <- c.Start(context.Background()) }()
	go func() {
		for {
			if _, err := remote.Write(newUFrame(uTestFrActive)); err != nil {
				return
			}
		}
	}()
	time.Sleep(200 * time.Millisecond) // let the queue fill
	c.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("client did not end after Close")
	}
}

// SendStartDt and SendStopDt must not block once the client has ended, even
// when nothing drains the send queue any more.
func TestClientSendUFrameAfterClose(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	opt := NewOption()
	if err := opt.SetRemoteServer(l.Addr().String()); err != nil {
		t.Fatal(err)
	}
	c := NewClient(newGateHandler(), opt)
	up := make(chan struct{})
	c.SetConnStateHandler(func(_ asdu.Connect, s ConnState) {
		if s == ConnStateNew {
			close(up)
		}
	})
	ended := make(chan struct{})
	go func() { c.Start(context.Background()); close(ended) }()
	<-up
	c.Close()
	<-ended

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range cap(c.sendRaw) + 1 { // one more than the queue holds
			c.SendStartDt()
			c.SendStopDt()
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SendStartDt/SendStopDt blocked after Close")
	}
}

// A peer that closes in the middle of a frame must end the client at once.
func TestClientPeerClosesMidFrame(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		conn.Write([]byte{startFrame, 4}) // header only
		conn.Close()
	}()
	opt := NewOption()
	if err := opt.SetRemoteServer(l.Addr().String()); err != nil {
		t.Fatal(err)
	}
	c := NewClient(newGateHandler(), opt)
	done := make(chan struct{})
	go func() { c.Start(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		c.Close()
		t.Fatal("client did not end after the peer closed")
	}
}

// pipeListener hands out one in-memory connection, then blocks until closed.
type pipeListener struct {
	conn chan net.Conn
	done chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conn:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error   { close(l.done); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// A net.Pipe closed locally fails reads with io.ErrClosedPipe, not
// net.ErrClosed. The receive loop must end on it too.
func TestCloseWithPipeConn(t *testing.T) {
	t.Run("client", func(t *testing.T) {
		local, remote := net.Pipe()
		defer remote.Close()
		opt := NewOption()
		if err := opt.SetRemoteServer("127.0.0.1:2404"); err != nil {
			t.Fatal(err)
		}
		opt.SetDialContext(func(context.Context, string, string) (net.Conn, error) {
			return local, nil
		})
		c := NewClient(newGateHandler(), opt)
		up := make(chan struct{})
		c.SetConnStateHandler(func(_ asdu.Connect, s ConnState) {
			if s == ConnStateNew {
				close(up)
			}
		})
		done := make(chan struct{})
		go func() { c.Start(context.Background()); close(done) }()
		<-up
		c.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("client did not end after Close")
		}
	})
	t.Run("server", func(t *testing.T) {
		local, remote := net.Pipe()
		defer remote.Close()
		l := &pipeListener{conn: make(chan net.Conn, 1), done: make(chan struct{})}
		l.conn <- local
		srv := NewServer(newGateHandler())
		up := make(chan struct{})
		srv.ConnState = func(_ asdu.Connect, s ConnState) {
			if s == ConnStateNew {
				close(up)
			}
		}
		go srv.Serve(l)
		<-up
		srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("session did not end after Close: %v", err)
		}
	})
}
