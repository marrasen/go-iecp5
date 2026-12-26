package asdu

import "testing"

func TestSendReplyMirrorNegative(t *testing.T) {
	for _, tt := range []struct {
		cause          Cause
		negative, want bool
	}{
		{ActivationCon, false, false},
		{ActivationCon, true, true}, // the caller rejects the command
		{UnknownTypeID, false, true},
		{UnknownCOT, false, true},
		{UnknownCA, false, true},
		{UnknownIOA, false, true},
	} {
		a := NewASDU(ParamsWide, Identifier{Type: C_SC_NA_1, Coa: CauseOfTransmission{Cause: Activation, IsNegative: tt.negative}})
		c := &captureConn{params: ParamsWide}
		if err := a.SendReplyMirror(c, tt.cause); err != nil {
			t.Fatal(err)
		}
		if got := c.last.Coa; got.Cause != tt.cause || got.IsNegative != tt.want {
			t.Errorf("cause %v, negative %v: sent %v", tt.cause, tt.negative, got)
		}
	}
}
