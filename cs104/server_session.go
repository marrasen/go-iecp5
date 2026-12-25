// SPDX-License-Identifier: MIT
// Copyright (c) 2025 go-iecp5 contributors.

package cs104

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/marrasen/go-iecp5/asdu"
	"github.com/marrasen/go-iecp5/clog"
)

const (
	initial uint32 = iota
	disconnected
	connected
)

// SrvSession the cs104 server session
type SrvSession struct {
	config  *Config
	params  *asdu.Params
	conn    net.Conn
	handler asdu.Handler
	// rxError, if set, is told about every received frame that is dropped.
	rxError RxErrorHandler
	// tlsState is captured after the accept-side handshake completes, so
	// reading it never touches the tls.Conn handshake lock and survives
	// wrapping of conn.
	tlsState *tls.ConnectionState

	rcvASDU  chan []byte // for received asdu
	sendASDU chan []byte // for send asdu
	rcvRaw   chan []byte // for recvLoop raw cs104 frame
	sendRaw  chan []byte // for sendLoop raw cs104 frame

	// see subclass 5.1 — Protection against loss and duplication of messages
	seqNoSend uint16 // sequence number of next outbound I-frame
	ackNoSend uint16 // outbound sequence number yet to be confirmed
	seqNoRcv  uint16 // sequence number of next inbound I-frame
	ackNoRcv  uint16 // inbound sequence number yet to be confirmed
	// maps sendTime I-frames to their respective sequence number
	pending []seqPending
	//seqManage

	status uint32
	rwMux  sync.RWMutex

	clog.Clog

	connState func(asdu.Connect, ConnState)

	wg     sync.WaitGroup
	cancel context.CancelFunc
	ctx    context.Context
}

// RecvLoop feeds t.rcvRaw.
func (sf *SrvSession) recvLoop() {
	sf.Debug("recvLoop started!")
	defer func() {
		sf.cancel()
		sf.wg.Done()
		sf.Debug("recvLoop stopped!")
	}()

	for {
		rawData := make([]byte, APDUSizeMax)
		for rdCnt, length := 0, 2; rdCnt < length; {
			byteCount, err := io.ReadFull(sf.conn, rawData[rdCnt:length])
			if err != nil {
				// See: https://github.com/golang/go/issues/4373
				if err != io.EOF && err != io.ErrClosedPipe ||
					strings.Contains(err.Error(), "use of closed network connection") {
					sf.Error("receive failed, %v", err)
					return
				}

				if e, ok := err.(net.Error); ok && !e.Temporary() {
					sf.Error("receive failed, %v", err)
					return
				}

				if byteCount == 0 && err == io.EOF {
					sf.Error("remote connect closed, %v", err)
					return
				}
			}

			rdCnt += byteCount
			if rdCnt == 0 {
				continue
			} else if rdCnt == 1 {
				// A stream that is out of step cannot be trusted to
				// resynchronise, so a bad frame closes the connection.
				if rawData[0] != startFrame {
					sf.Error("receive failed, start byte 0x%02x", rawData[0])
					return
				}
			} else {
				if rawData[0] != startFrame {
					sf.Error("receive failed, start byte 0x%02x", rawData[0])
					return
				}
				length = int(rawData[1]) + 2
				if length < APCICtlFiledSize+2 || length > APDUSizeMax {
					sf.Error("receive failed, APDU length %d", rawData[1])
					return
				}
				if rdCnt == length {
					apdu := rawData[:length]
					sf.Debug("RX Raw[% x]", apdu)
					select {
					case sf.rcvRaw <- apdu:
					case <-sf.ctx.Done():
						return
					}
				}
			}
		}
	}
}

// sendLoop drains t.sendTime.
func (sf *SrvSession) sendLoop() {
	sf.Debug("sendLoop started!")
	defer func() {
		sf.cancel()
		sf.wg.Done()
		sf.Debug("sendLoop stopped!")
	}()

	for {
		select {
		case <-sf.ctx.Done():
			return
		case apdu := <-sf.sendRaw:
			sf.Debug("TX Raw[% x]", apdu)
			for wrCnt := 0; len(apdu) > wrCnt; {
				byteCount, err := sf.conn.Write(apdu[wrCnt:])
				if err != nil {
					// See: https://github.com/golang/go/issues/4373
					if err != io.EOF && err != io.ErrClosedPipe ||
						strings.Contains(err.Error(), "use of closed network connection") {
						sf.Error("sendRaw failed, %v", err)
						return
					}
					if e, ok := err.(net.Error); !ok || !e.Temporary() {
						sf.Error("sendRaw failed, %v", err)
						return
					}
					// temporary error may be recoverable
				}
				wrCnt += byteCount
			}
		}
	}
}

// run is the big fat state machine.
func (sf *SrvSession) run(ctx context.Context) error {
	sf.Debug("run started!")
	// before any thing make sure init
	sf.cleanUp()

	sf.ctx, sf.cancel = context.WithCancel(ctx)
	sf.setConnectStatus(connected)
	sf.wg.Add(3)
	go sf.recvLoop()
	go sf.sendLoop()
	go sf.handlerLoop()

	// default: STOPDT, when connected establish and not enable "data transfer" yet
	var isActive = false
	// STOPDT act received: send no more I-frames, and confirm once all
	// sent ones are acknowledged.
	var stopPending = false
	var checkTicker = time.NewTicker(timeoutResolution)

	// transmission timestamps for timeout calculation
	var willNotTimeout = time.Now().Add(time.Hour * 24 * 365 * 100)

	var unAckRcvSince = willNotTimeout
	var idleTimeout3Sine = time.Now()         // On idle interval, initiate testFrAlive
	var testFrAliveSendSince = willNotTimeout // When initiating testFrAlive, this is the timeout while waiting for the confirmation response
	// For the server side, the corresponding U-Frames are not required and do not need to be handled here
	// var startDtActiveSendSince = willNotTimeout
	// var stopDtActiveSendSince = willNotTimeout

	sendSFrame := func(rcvSN uint16) {
		sf.Debug("TX sFrame %v", sAPCI{rcvSN})
		select {
		case sf.sendRaw <- newSFrame(rcvSN):
		case <-sf.ctx.Done():
		}
	}
	sendUFrame := func(which byte) {
		sf.Debug("TX uFrame %v", uAPCI{which})
		select {
		case sf.sendRaw <- newUFrame(which):
		case <-sf.ctx.Done():
		}
	}

	sendIFrame := func(asdu1 []byte) {
		seqNo := sf.seqNoSend

		iframe, err := newIFrame(seqNo, sf.seqNoRcv, asdu1)
		if err != nil {
			return
		}
		sf.ackNoRcv = sf.seqNoRcv
		sf.seqNoSend = (seqNo + 1) & 32767
		sf.pending = append(sf.pending, seqPending{seqNo & 32767, time.Now()})

		sf.Debug("TX iFrame %v", iAPCI{seqNo, sf.seqNoRcv})
		select {
		case sf.sendRaw <- iframe:
		case <-sf.ctx.Done():
		}
	}
	if sf.connState != nil {
		sf.connState(sf, ConnStateNew)
	}
	defer func() {
		sf.setConnectStatus(disconnected)
		checkTicker.Stop()
		_ = sf.conn.Close() // Closing the connection triggers cancel (cascade effect)
		sf.wg.Wait()
		if sf.connState != nil {
			sf.connState(sf, ConnStateClosed)
		}
		sf.Debug("run stopped!")
	}()

	for {
		if stopPending && sf.ackNoSend == sf.seqNoSend {
			if sf.ackNoRcv != sf.seqNoRcv {
				sendSFrame(sf.seqNoRcv)
				sf.ackNoRcv = sf.seqNoRcv
			}
			sendUFrame(uStopDtConfirm)
			stopPending, isActive = false, false
			if sf.connState != nil {
				sf.connState(sf, ConnStateIdle)
			}
		}
		// Wait on the send queue too, or an ASDU queued while idle
		// waits for the next tick (up to timeoutResolution).
		var sendASDU <-chan []byte
		if isActive && !stopPending && seqNoCount(sf.ackNoSend, sf.seqNoSend) < sf.config.SendUnAckLimitK {
			sendASDU = sf.sendASDU
		}
		select {
		case o := <-sendASDU:
			sendIFrame(o)
			idleTimeout3Sine = time.Now()
			continue
		case <-sf.ctx.Done():
			return ctx.Err()
		case now := <-checkTicker.C:
			// check all timeouts
			if now.Sub(testFrAliveSendSince) >= sf.config.SendUnAckTimeout1 {
				// now.Sub(startDtActiveSendSince) >= t.SendUnAckTimeout1 ||
				// now.Sub(stopDtActiveSendSince) >= t.SendUnAckTimeout1 ||
				sf.Error("test frame alive confirm timeout t₁")
				return errors.New("test frame alive confirm timeout t₁")
			}
			// check oldest unacknowledged outbound
			if sf.ackNoSend != sf.seqNoSend &&
				//now.Sub(sf.peek()) >= sf.SendUnAckTimeout1 {
				now.Sub(sf.pending[0].sendTime) >= sf.config.SendUnAckTimeout1 {
				sf.ackNoSend++
				sf.Error("fatal transmission timeout t₁")
				return errors.New("fatal transmission timeout t₁")
			}

			// Determine whether the earliest sent I-Frame has timed out; if timed out, respond with an S-Frame
			if sf.ackNoRcv != sf.seqNoRcv &&
				(now.Sub(unAckRcvSince) >= sf.config.RecvUnAckTimeout2 ||
					now.Sub(idleTimeout3Sine) >= timeoutResolution) {
				sendSFrame(sf.seqNoRcv)
				sf.ackNoRcv = sf.seqNoRcv
			}

			// On idle timeout, send a TestFrActive frame to keep the connection alive
			// One outstanding TESTFR at a time, or with t3 < t1 every
			// new one restarts t1 and a dead link is never noticed.
			if testFrAliveSendSince == willNotTimeout && now.Sub(idleTimeout3Sine) >= sf.config.IdleTimeout3 {
				sendUFrame(uTestFrActive)
				testFrAliveSendSince = time.Now()
				idleTimeout3Sine = testFrAliveSendSince
			}

		case apdu := <-sf.rcvRaw:
			idleTimeout3Sine = time.Now() // Upon receiving any I, S, or U frame, reset the idle timer (t3)
			apci, asduVal := parse(apdu)
			switch head := apci.(type) {
			case sAPCI:
				sf.Debug("RX sFrame %v", head)
				if !sf.updateAckNoOut(head.rcvSN) {
					sf.Error("fatal incoming acknowledge either earlier than previous or later than sendTime")
					return errors.New("fatal incoming acknowledge either earlier than previous or later than sendTime")
				}

			case iAPCI:
				sf.Debug("RX iFrame %v", head)
				if !isActive {
					sf.Warn("station not active")
					reportRx(sf.rxError, sf, RxInactive, apdu, nil, errors.New("I-frame before STARTDT was confirmed"))
					break // not active, discard apdu
				}
				if !sf.updateAckNoOut(head.rcvSN) || head.sendSN != sf.seqNoRcv {
					sf.Error("fatal incoming acknowledge either earlier than previous or later than sendTime")
					reportRx(sf.rxError, sf, RxSequence, apdu, nil, fmt.Errorf("I-frame send %d, receive %d; expected send %d", head.sendSN, head.rcvSN, sf.seqNoRcv))
					return errors.New("fatal incoming acknowledge either earlier than previous or later than sendTime")
				}

				// The handler loop may already have exited on ctx; a full
				// queue would then block the run loop for good.
				select {
				case sf.rcvASDU <- asduVal:
				case <-sf.ctx.Done():
					return sf.ctx.Err()
				}
				if sf.ackNoRcv == sf.seqNoRcv { // first unacked
					unAckRcvSince = time.Now()
				}

				sf.seqNoRcv = (sf.seqNoRcv + 1) & 32767
				if seqNoCount(sf.ackNoRcv, sf.seqNoRcv) >= sf.config.RecvUnAckLimitW {
					sendSFrame(sf.seqNoRcv)
					sf.ackNoRcv = sf.seqNoRcv
				}

			case uAPCI:
				sf.Debug("RX uFrame %v", head)
				switch head.function {
				case uStartDtActive:
					sendUFrame(uStartDtConfirm)
					isActive, stopPending = true, false
					if sf.connState != nil {
						sf.connState(sf, ConnStateActive)
					}
				// case uStartDtConfirm:
				// 	isActive = true
				// 	startDtActiveSendSince = willNotTimeout
				case uStopDtActive:
					if isActive {
						stopPending = true // confirmed at the top of the loop
						break
					}
					sendUFrame(uStopDtConfirm)
				// case uStopDtConfirm:
				// 	isActive = false
				// 	stopDtActiveSendSince = willNotTimeout
				case uTestFrActive:
					sendUFrame(uTestFrConfirm)
				case uTestFrConfirm:
					testFrAliveSendSince = willNotTimeout
				default:
					sf.Error("illegal U-Frame functions[0x%02x] ignored", head.function)
					reportRx(sf.rxError, sf, RxUFrame, apdu, nil, fmt.Errorf("illegal U-frame function 0x%02x", head.function))
				}
			}
		}
	}
}

// handlerLoop handler iFrame asdu
func (sf *SrvSession) handlerLoop() {
	sf.Debug("handlerLoop started")
	defer func() {
		sf.wg.Done()
		sf.Debug("handlerLoop stopped")
	}()

	for {
		select {
		case <-sf.ctx.Done():
			return
		case rawAsdu := <-sf.rcvASDU:
			asduPack := asdu.NewEmptyASDU(sf.params)
			if err := asduPack.UnmarshalBinary(rawAsdu); err != nil {
				sf.Error("asdu UnmarshalBinary failed,%+v", err)
				reportRx(sf.rxError, sf, RxDecode, rawAsdu, nil, err)
				continue
			}
			if err := sf.serverHandler(asduPack, rawAsdu); err != nil {
				sf.Error("serverHandler falied,%+v", err)
			}
		}
	}
}

func (sf *SrvSession) setConnectStatus(status uint32) {
	sf.rwMux.Lock()
	atomic.StoreUint32(&sf.status, status)
	sf.rwMux.Unlock()
}

func (sf *SrvSession) connectStatus() uint32 {
	sf.rwMux.RLock()
	status := atomic.LoadUint32(&sf.status)
	sf.rwMux.RUnlock()
	return status
}

func (sf *SrvSession) cleanUp() {
	sf.ackNoRcv = 0
	sf.ackNoSend = 0
	sf.seqNoRcv = 0
	sf.seqNoSend = 0
	sf.pending = nil
	// clear sending chan buffer
loop:
	for {
		select {
		case <-sf.sendRaw:
		case <-sf.rcvRaw:
		case <-sf.rcvASDU:
		case <-sf.sendASDU:
		default:
			break loop
		}
	}
}

// Wrap-around mechanism
func seqNoCount(nextAckNo, nextSeqNo uint16) uint16 {
	if nextAckNo > nextSeqNo {
		nextSeqNo += 32768
	}
	return nextSeqNo - nextAckNo
}

func (sf *SrvSession) updateAckNoOut(ackNo uint16) (ok bool) {
	if ackNo == sf.ackNoSend {
		return true
	}
	// Validate new acknowledgements; the ack must not acknowledge beyond what has been sent
	if seqNoCount(sf.ackNoSend, sf.seqNoSend) < seqNoCount(ackNo, sf.seqNoSend) {
		return false
	}

	// confirm reception
	for i, v := range sf.pending {
		if v.seq == (ackNo-1)&32767 {
			sf.pending = sf.pending[i+1:]
			break
		}
	}

	sf.ackNoSend = ackNo
	return true
}

func (sf *SrvSession) serverHandler(asduPack *asdu.ASDU, raw []byte) error {
	defer func() {
		if err := recover(); err != nil {
			sf.Critical("server handler %+v", err)
		}
	}()

	sf.Debug("ASDU %+v", asduPack)

	msg, err := asdu.ParseASDU(asduPack)
	if err != nil {
		reportRx(sf.rxError, sf, RxParse, raw, asduPack, err)
		return err
	}

	switch m := msg.(type) {
	case *asdu.InterrogationCmdMsg:
		h := m.Header()
		if !(h.Identifier.Coa.Cause == asdu.Activation ||
			h.Identifier.Coa.Cause == asdu.Deactivation) {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCOT)
		}
		if h.Identifier.CommonAddr == asdu.InvalidCommonAddr {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCA)
		}
		if m.IOA != asdu.InfoObjAddrIrrelevant {
			return asduPack.SendReplyMirror(sf, asdu.UnknownIOA)
		}
		sf.handler.Handle(sf, m)
		return nil

	case *asdu.CounterInterrogationCmdMsg:
		h := m.Header()
		if h.Identifier.Coa.Cause != asdu.Activation {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCOT)
		}
		if h.Identifier.CommonAddr == asdu.InvalidCommonAddr {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCA)
		}
		if m.IOA != asdu.InfoObjAddrIrrelevant {
			return asduPack.SendReplyMirror(sf, asdu.UnknownIOA)
		}
		sf.handler.Handle(sf, m)
		return nil

	case *asdu.ReadCmdMsg:
		h := m.Header()
		if h.Identifier.Coa.Cause != asdu.Request {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCOT)
		}
		if h.Identifier.CommonAddr == asdu.InvalidCommonAddr {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCA)
		}
		sf.handler.Handle(sf, m)
		return nil

	case *asdu.ClockSyncCmdMsg:
		h := m.Header()
		if h.Identifier.Coa.Cause != asdu.Activation {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCOT)
		}
		if h.Identifier.CommonAddr == asdu.InvalidCommonAddr {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCA)
		}
		if m.IOA != asdu.InfoObjAddrIrrelevant {
			return asduPack.SendReplyMirror(sf, asdu.UnknownIOA)
		}
		sf.handler.Handle(sf, m)
		return nil

	case *asdu.TestCmdMsg:
		h := m.Header()
		if h.Identifier.Coa.Cause != asdu.Activation {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCOT)
		}
		if h.Identifier.CommonAddr == asdu.InvalidCommonAddr {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCA)
		}
		if m.IOA != asdu.InfoObjAddrIrrelevant {
			return asduPack.SendReplyMirror(sf, asdu.UnknownIOA)
		}
		return asduPack.SendReplyMirror(sf, asdu.ActivationCon)

	case *asdu.ResetProcessCmdMsg:
		h := m.Header()
		if h.Identifier.Coa.Cause != asdu.Activation {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCOT)
		}
		if h.Identifier.CommonAddr == asdu.InvalidCommonAddr {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCA)
		}
		if m.IOA != asdu.InfoObjAddrIrrelevant {
			return asduPack.SendReplyMirror(sf, asdu.UnknownIOA)
		}
		sf.handler.Handle(sf, m)
		return nil

	case *asdu.DelayAcquireCmdMsg:
		h := m.Header()
		if !(h.Identifier.Coa.Cause == asdu.Activation ||
			h.Identifier.Coa.Cause == asdu.Spontaneous) {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCOT)
		}
		if h.Identifier.CommonAddr == asdu.InvalidCommonAddr {
			return asduPack.SendReplyMirror(sf, asdu.UnknownCA)
		}
		if m.IOA != asdu.InfoObjAddrIrrelevant {
			return asduPack.SendReplyMirror(sf, asdu.UnknownIOA)
		}
		sf.handler.Handle(sf, m)
		return nil
	}

	sf.handler.Handle(sf, msg)
	return nil
}

// IsConnected get server session connected state
func (sf *SrvSession) IsConnected() bool {
	return sf.connectStatus() == connected
}

// Params get params
func (sf *SrvSession) Params() *asdu.Params {
	return sf.params
}

// Send asdu frame
func (sf *SrvSession) Send(u *asdu.ASDU) error {
	if !sf.IsConnected() {
		return ErrUseClosedConnection
	}
	data, err := u.MarshalBinary()
	if err != nil {
		return err
	}
	select {
	case sf.sendASDU <- data:
	default:
		return ErrBufferFulled
	}
	return nil
}

// UnderlyingConn got under net.conn
func (sf *SrvSession) UnderlyingConn() net.Conn {
	return sf.conn
}

// PeerCertificates returns the certificate chain the peer presented during
// the TLS handshake. It returns nil for plain TCP connections and for TLS
// connections on which the peer presented no certificate.
func (sf *SrvSession) PeerCertificates() []*x509.Certificate {
	if sf.tlsState != nil {
		return sf.tlsState.PeerCertificates
	}
	// Dial-side sessions (NewServerSpecial) carry a tls.Conn whose handshake
	// openConnection has already completed, so this cannot block.
	if tc, ok := sf.conn.(*tls.Conn); ok {
		return tc.ConnectionState().PeerCertificates
	}
	return nil
}

// Close cancels the session and closes the underlying connection.
func (sf *SrvSession) Close() error {
	sf.rwMux.Lock()
	if sf.cancel != nil {
		sf.cancel()
	}
	sf.rwMux.Unlock()
	if sf.conn != nil {
		return sf.conn.Close()
	}
	return nil
}
