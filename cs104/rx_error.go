package cs104

import "github.com/marrasen/go-iecp5/asdu"

// RxErrorKind says how handling a received frame failed.
type RxErrorKind string

const (
	// RxDecode is an ASDU whose header or length could not be decoded, for example an unknown type.
	RxDecode RxErrorKind = "decode"
	// RxParse is an ASDU that decoded but whose information objects could not be parsed.
	RxParse RxErrorKind = "parse"
	// RxUFrame is a U-frame with a function the library does not know.
	RxUFrame RxErrorKind = "uframe"
	// RxInactive is an I-frame that arrived before STARTDT was confirmed.
	RxInactive RxErrorKind = "inactive"
	// RxSequence is an I-frame with a wrong sequence number; the connection is closed after it.
	RxSequence RxErrorKind = "sequence"
	// RxFrame is a bad start byte or APDU length. The rest of the stream cannot be trusted, so the connection is
	// closed after it. Frames received just before it may still be queued, and are then lost without a report.
	RxFrame RxErrorKind = "frame"
)

// RxError is a received frame that was dropped instead of reaching the handler.
type RxError struct {
	Kind RxErrorKind
	// Raw is the ASDU as received for RxDecode and RxParse, only the first two bytes for RxFrame, and the
	// whole APDU otherwise. It is a copy the handler may keep.
	Raw []byte
	// ASDU is the decoded ASDU for RxParse, and nil otherwise.
	ASDU *asdu.ASDU
	Err  error
}

// RxErrorHandler is called for every dropped frame. It must not block. The kinds are reported from different
// goroutines, so calls may overlap even for one connection, and a server uses the same handler for all its
// sessions: the handler must be safe for concurrent use.
type RxErrorHandler func(c asdu.Connect, e RxError)

// reportRx calls h, if set, with a copy of raw.
func reportRx(h RxErrorHandler, c asdu.Connect, kind RxErrorKind, raw []byte, a *asdu.ASDU, err error) {
	if h == nil {
		return
	}
	h(c, RxError{Kind: kind, Raw: append([]byte(nil), raw...), ASDU: a, Err: err})
}
