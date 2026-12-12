// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package osc

import "testing"

func FuzzParseOSC(f *testing.F) {
	m := NewMessage("/inst/piano/note", Int32(60), Int32(100), Float32(0.25))
	b, _ := NewBundle(ImmediateTimetag, m, NewMessage("/ntaudio/describe")).Encode()
	f.Add(b)
	f.Add([]byte("/transport/play\x00,\x00\x00\x00"))
	f.Add([]byte("/[\x00\x00,s\x00\x00hi\x00\x00"))
	f.Add([]byte("#bundle\x00\x00\x00\x00\x00\x00\x00\x00\x01"))

	lim := Limits{
		MaxPacketBytes:    8192,
		MaxBundleDepth:    6,
		MaxBundleElements: 128,
		MaxArgs:           64,
		MaxAddressBytes:   128,
		MaxBlobBytes:      4096,
	}
	router := NewRouter(RouterConfig{Limits: lim})
	router.RegisterInstrument("piano", 1)
	router.RegisterEmitter("piano", 2, nil, nil)

	f.Fuzz(func(t *testing.T, data []byte) {
		pkt, err := ParsePacketWithLimits(data, lim)
		if err != nil {
			return
		}
		enc, err := pkt.Encode()
		if err != nil {
			return
		}
		if len(enc)%4 != 0 {
			t.Fatalf("re-encoded packet length %d not 4-byte aligned", len(enc))
		}
		_ = router.DispatchPacket(pkt, nil)
		router.Events().Drain()
	})
}

func FuzzMatchOSC(f *testing.F) {
	f.Add("/inst/*/note", "/inst/piano/note")
	f.Add("/emitter/{a,b}/[gG]ai?", "/emitter/a/gain")
	f.Add("/[", "/a")
	f.Add("//pos", "/emitter/1/pos")

	f.Fuzz(func(t *testing.T, pat, addr string) {
		_ = MatchPattern(pat, addr)
	})
}
