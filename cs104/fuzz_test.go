package cs104

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/marrasen/go-iecp5/asdu"
)

// discardHandler ignores every message, so sessions can share it.
type discardHandler struct{}

func (discardHandler) Handle(asdu.Connect, asdu.Message) {}

// FuzzServerReceive sends STARTDT followed by arbitrary bytes to a server
// session. The session may close the connection but must not panic or
// hang.
func FuzzServerReceive(f *testing.F) {
	f.Add(iFrameSN(0, 0))
	f.Add(append(iFrameSN(0, 0), iFrameSN(1, 0)...))
	f.Add(newSFrame(0))
	f.Add(newUFrame(uTestFrActive))
	f.Add(newUFrame(uStopDtActive))
	f.Add(iFrame(badASDU))
	f.Add([]byte{startFrame, 253, 0, 0, 0, 0})
	f.Add([]byte{startFrame, 4, 0xff, 0, 0, 0})

	srv := NewServer(discardHandler{}) // shared by concurrent sessions
	srv.SetConfig(fastConfig())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.Fatal(err)
	}
	go srv.Serve(ln)
	f.Cleanup(func() { srv.Close() })
	addr := ln.Addr().String()

	f.Fuzz(func(t *testing.T, data []byte) {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.Write(append(newUFrame(uStartDtActive), data...))
		// The session must keep answering, or close.
		conn.Write(newUFrame(uTestFrActive))
		conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		io.Copy(io.Discard, conn)
	})
}

// FuzzParseAPCI checks the control field decoder on arbitrary APDUs.
func FuzzParseAPCI(f *testing.F) {
	f.Add(iFrameSN(32767, 32767))
	f.Add(newSFrame(1))
	f.Add(newUFrame(uStartDtActive))
	f.Fuzz(func(t *testing.T, apdu []byte) {
		if len(apdu) < APCICtlFiledSize+2 || len(apdu) > APDUSizeMax {
			return // recvLoop never passes these on
		}
		apci, asduVal := parse(apdu)
		switch h := apci.(type) {
		case iAPCI:
			if h.sendSN > 32767 || h.rcvSN > 32767 || len(asduVal) != len(apdu)-6 {
				t.Fatalf("bad I-frame decode %+v", h)
			}
		case sAPCI:
			if h.rcvSN > 32767 {
				t.Fatalf("bad S-frame decode %+v", h)
			}
		}
	})
}
