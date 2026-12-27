package asdu

import "testing"

// FuzzDecode feeds arbitrary bytes to the ASDU decoder with the common
// parameter sets. Decoding may fail but must not panic, and a decoded ASDU
// must survive the operations a receiver applies to it.
func FuzzDecode(f *testing.F) {
	f.Add([]byte{byte(M_SP_NA_1), 0x01, byte(Spontaneous), 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x01})
	f.Add([]byte{byte(M_ME_NC_1), 0x82, byte(Spontaneous), 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0, 0, 0x80, 0x3f, 0, 0, 0, 0x40, 0})
	f.Add([]byte{byte(C_IC_NA_1), 0x01, byte(Activation), 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 20})
	f.Add([]byte{byte(C_CS_NA_1), 0x01, byte(Activation), 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0, 0, 0, 0, 1, 1, 24})
	f.Add([]byte{byte(F_SG_NA_1), 0x01, byte(FileTransfer), 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 1, 0, 1, 3, 'a', 'b', 'c'})
	params := []*Params{ParamsWide, ParamsNarrow, {CauseSize: 2, CommonAddrSize: 2, InfoObjAddrSize: 2, InfoObjTimeZone: ParamsWide.InfoObjTimeZone}}
	f.Fuzz(func(t *testing.T, raw []byte) {
		for _, p := range params {
			a := NewEmptyASDU(p)
			if err := a.UnmarshalBinary(raw); err != nil {
				continue
			}
			_ = a.String()
			_, _ = a.MarshalJSON()
			if _, err := a.MarshalBinary(); err != nil {
				continue
			}
			msg, err := ParseASDU(a)
			if err != nil {
				continue
			}
			_ = msg.String()
		}
	})
}
