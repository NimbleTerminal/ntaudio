// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package ntaudio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// EventWireBytes is the exact byte length of a serialized Event on the wire.
//
// Little-endian wire layout (24 bytes):
//
//	offset  size  type       field
//	 0       8    uint64     Frame
//	 8       4    uint32     Target
//	12       1    uint8      Kind
//	13       1    uint8      Chan
//	14       1    uint8      A
//	15       1    uint8      B
//	16       4    float32    Value (IEEE-754 little-endian bits)
//	20       4    uint32     Aux
const EventWireBytes = 24

var (
	// ErrShortEventBuffer indicates a buffer smaller than EventWireBytes.
	ErrShortEventBuffer = errors.New("ntaudio: event buffer shorter than 24 bytes")
	// ErrInvalidEventStreamLength indicates a byte stream whose length is not a multiple of EventWireBytes.
	ErrInvalidEventStreamLength = errors.New("ntaudio: event stream byte length is not a multiple of 24")
)

// PutWire encodes e into dst[0:24] with zero allocations.
// It panics if len(dst) < EventWireBytes, matching encoding/binary.Put* conventions.
func (e Event) PutWire(dst []byte) {
	_ = dst[EventWireBytes-1]
	binary.LittleEndian.PutUint64(dst[0:8], e.Frame)
	binary.LittleEndian.PutUint32(dst[8:12], uint32(e.Target))
	dst[12] = uint8(e.Kind)
	dst[13] = e.Chan
	dst[14] = e.A
	dst[15] = e.B
	binary.LittleEndian.PutUint32(dst[16:20], math.Float32bits(e.Value))
	binary.LittleEndian.PutUint32(dst[20:24], e.Aux)
}

// AppendWire appends the 24-byte little-endian encoding of e to dst.
func (e Event) AppendWire(dst []byte) []byte {
	var buf [EventWireBytes]byte
	e.PutWire(buf[:])
	return append(dst, buf[:]...)
}

// DecodeEvent decodes a single Event from src[0:24] with zero allocations.
func DecodeEvent(src []byte) (Event, error) {
	if len(src) < EventWireBytes {
		return Event{}, ErrShortEventBuffer
	}
	valBits := binary.LittleEndian.Uint32(src[16:20])
	val := math.Float32frombits(valBits)
	// Scrub NaN/Inf on untrusted wire boundaries so render math stays finite.
	if math.IsNaN(float64(val)) || math.IsInf(float64(val), 0) {
		val = 0
	}
	return Event{
		Frame:  binary.LittleEndian.Uint64(src[0:8]),
		Target: TargetID(binary.LittleEndian.Uint32(src[8:12])),
		Kind:   EventKind(src[12]),
		Chan:   src[13],
		A:      src[14],
		B:      src[15],
		Value:  val,
		Aux:    binary.LittleEndian.Uint32(src[20:24]),
	}, nil
}

// EncodeEvents appends the 24-byte encodings of events to dst.
func EncodeEvents(dst []byte, events []Event) []byte {
	needed := len(events) * EventWireBytes
	if cap(dst)-len(dst) < needed {
		next := make([]byte, len(dst), len(dst)+needed)
		copy(next, dst)
		dst = next
	}
	start := len(dst)
	dst = dst[:start+needed]
	for i, ev := range events {
		off := start + i*EventWireBytes
		ev.PutWire(dst[off : off+EventWireBytes])
	}
	return dst
}

// DecodeEventsInto decodes a packed stream of 24-byte Events into dst without
// allocating if cap(dst) >= len(src)/24. maxEvents bounds untrusted network payloads
// (pass <= 0 for no additional cap beyond len(src)/24).
func DecodeEventsInto(dst []Event, src []byte, maxEvents int) ([]Event, error) {
	if len(src)%EventWireBytes != 0 {
		return dst[:0], ErrInvalidEventStreamLength
	}
	count := len(src) / EventWireBytes
	if maxEvents > 0 && count > maxEvents {
		return dst[:0], fmt.Errorf("ntaudio: event count %d exceeds limit %d", count, maxEvents)
	}
	if cap(dst) < count {
		dst = make([]Event, count)
	} else {
		dst = dst[:count]
	}
	for i := 0; i < count; i++ {
		off := i * EventWireBytes
		ev, err := DecodeEvent(src[off : off+EventWireBytes])
		if err != nil {
			return dst[:0], err
		}
		dst[i] = ev
	}
	return dst, nil
}
