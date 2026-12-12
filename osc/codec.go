// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package osc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
)

var bundleHeader = []byte{'#', 'b', 'u', 'n', 'd', 'l', 'e', 0}

// TypeTag identifies the wire type of an OSC 1.0 / common 1.1 argument.
type TypeTag byte

const (
	TagInt32   TypeTag = 'i'
	TagFloat32 TypeTag = 'f'
	TagString  TypeTag = 's'
	TagBlob    TypeTag = 'b'
	TagInt64   TypeTag = 'h'
	TagTimetag TypeTag = 't'
	TagFloat64 TypeTag = 'd'
	TagChar    TypeTag = 'c'
	TagTrue    TypeTag = 'T'
	TagFalse   TypeTag = 'F'
	TagNil     TypeTag = 'N'
	TagImpulse TypeTag = 'I'
)

// Arg is a typed OSC message argument.
type Arg struct {
	Tag   TypeTag
	i64   int64
	f64   float64
	str   string
	bytes []byte
}

func Int32(v int32) Arg     { return Arg{Tag: TagInt32, i64: int64(v)} }
func Int64(v int64) Arg     { return Arg{Tag: TagInt64, i64: v} }
func Float32(v float32) Arg { return Arg{Tag: TagFloat32, f64: float64(v)} }
func Float64(v float64) Arg { return Arg{Tag: TagFloat64, f64: v} }
func String(v string) Arg   { return Arg{Tag: TagString, str: v} }
func Blob(v []byte) Arg     { return Arg{Tag: TagBlob, bytes: bytes.Clone(v)} }
func TimetagArg(t Timetag) Arg {
	return Arg{Tag: TagTimetag, i64: int64(uint64(t))}
}
func Char(c byte) Arg { return Arg{Tag: TagChar, i64: int64(c)} }
func Bool(v bool) Arg {
	if v {
		return Arg{Tag: TagTrue}
	}
	return Arg{Tag: TagFalse}
}
func Nil() Arg     { return Arg{Tag: TagNil} }
func Impulse() Arg { return Arg{Tag: TagImpulse} }

// NumericFloat64 extracts a numeric argument as float64 (int32, int64, float32, float64, bool).
func (a Arg) NumericFloat64() (float64, bool) {
	switch a.Tag {
	case TagFloat32, TagFloat64:
		if math.IsNaN(a.f64) || math.IsInf(a.f64, 0) {
			return 0, false
		}
		return a.f64, true
	case TagInt32, TagInt64:
		return float64(a.i64), true
	case TagTrue:
		return 1, true
	case TagFalse:
		return 0, true
	default:
		return 0, false
	}
}

// NumericInt64 extracts an integer or rounded numeric argument as int64.
func (a Arg) NumericInt64() (int64, bool) {
	switch a.Tag {
	case TagInt32, TagInt64, TagChar:
		return a.i64, true
	case TagFloat32, TagFloat64:
		if math.IsNaN(a.f64) || math.IsInf(a.f64, 0) || a.f64 < float64(math.MinInt64) || a.f64 >= float64(math.MaxInt64) {
			return 0, false
		}
		return int64(math.Round(a.f64)), true
	case TagTrue:
		return 1, true
	case TagFalse:
		return 0, true
	default:
		return 0, false
	}
}

func (a Arg) Int32Val() (int32, bool) {
	if a.Tag != TagInt32 {
		return 0, false
	}
	return int32(a.i64), true
}

func (a Arg) Int64Val() (int64, bool) {
	if a.Tag != TagInt64 {
		return 0, false
	}
	return a.i64, true
}

func (a Arg) Float32Val() (float32, bool) {
	if a.Tag != TagFloat32 {
		return 0, false
	}
	return float32(a.f64), true
}

func (a Arg) Float64Val() (float64, bool) {
	if a.Tag != TagFloat64 {
		return 0, false
	}
	return a.f64, true
}

func (a Arg) StringVal() (string, bool) {
	if a.Tag != TagString {
		return "", false
	}
	return a.str, true
}

func (a Arg) BlobVal() ([]byte, bool) {
	if a.Tag != TagBlob {
		return nil, false
	}
	return bytes.Clone(a.bytes), true
}

func (a Arg) TimetagVal() (Timetag, bool) {
	if a.Tag != TagTimetag {
		return 0, false
	}
	return Timetag(uint64(a.i64)), true
}

func (a Arg) BoolVal() (bool, bool) {
	switch a.Tag {
	case TagTrue:
		return true, true
	case TagFalse:
		return false, true
	default:
		return false, false
	}
}

// Value returns a standard Go representation suitable for control-side logging/JSON.
func (a Arg) Value() any {
	switch a.Tag {
	case TagInt32:
		return int32(a.i64)
	case TagInt64:
		return a.i64
	case TagFloat32:
		return float32(a.f64)
	case TagFloat64:
		return a.f64
	case TagString:
		return a.str
	case TagBlob:
		return bytes.Clone(a.bytes)
	case TagTimetag:
		return Timetag(uint64(a.i64))
	case TagChar:
		return byte(a.i64)
	case TagTrue:
		return true
	case TagFalse:
		return false
	case TagNil:
		return nil
	case TagImpulse:
		return "impulse"
	default:
		return nil
	}
}

// Packet is an OSC Message or Bundle.
type Packet interface {
	Encode() ([]byte, error)
	AppendEncode(dst []byte) ([]byte, error)
	isOSCPacket()
}

// Message is a single OSC message (address pattern + typed arguments).
type Message struct {
	Address string
	Args    []Arg
}

func (*Message) isOSCPacket() {}

// NewMessage constructs a Message with address and args.
func NewMessage(address string, args ...Arg) *Message {
	return &Message{
		Address: address,
		Args:    args,
	}
}

// Encode serializes m into a 4-byte-aligned OSC binary packet.
func (m *Message) Encode() ([]byte, error) {
	return m.AppendEncode(nil)
}

// AppendEncode appends the binary encoding of m to dst.
func (m *Message) AppendEncode(dst []byte) ([]byte, error) {
	if m == nil {
		return nil, ErrInvalidAddress
	}
	if err := validateOSCAddressPattern(m.Address); err != nil {
		return nil, err
	}
	dst = appendOSCString(dst, m.Address)

	// Type tag string: ',' followed by one byte per arg, null-padded to 4 bytes.
	tagStart := len(dst)
	dst = append(dst, ',')
	for _, a := range m.Args {
		switch a.Tag {
		case TagInt32, TagFloat32, TagString, TagBlob, TagInt64, TagTimetag, TagFloat64, TagChar, TagTrue, TagFalse, TagNil, TagImpulse:
			dst = append(dst, byte(a.Tag))
		default:
			return nil, fmt.Errorf("%w: %q", ErrUnsupportedTypeTag, byte(a.Tag))
		}
	}
	dst = appendNullPad(dst, len(dst)-tagStart)

	for _, a := range m.Args {
		switch a.Tag {
		case TagInt32:
			dst = binary.BigEndian.AppendUint32(dst, uint32(int32(a.i64)))
		case TagFloat32:
			dst = binary.BigEndian.AppendUint32(dst, math.Float32bits(float32(a.f64)))
		case TagString:
			if stringsContainsNull(a.str) {
				return nil, fmt.Errorf("%w: string arg contains NUL", ErrCorruptPacket)
			}
			dst = appendOSCString(dst, a.str)
		case TagBlob:
			if len(a.bytes) > math.MaxInt32 {
				return nil, ErrBlobTooLarge
			}
			dst = binary.BigEndian.AppendUint32(dst, uint32(len(a.bytes)))
			dst = append(dst, a.bytes...)
			if rem := len(a.bytes) & 3; rem != 0 {
				var zeros [4]byte
				dst = append(dst, zeros[:4-rem]...)
			}
		case TagInt64:
			dst = binary.BigEndian.AppendUint64(dst, uint64(a.i64))
		case TagTimetag:
			dst = binary.BigEndian.AppendUint64(dst, uint64(a.i64))
		case TagFloat64:
			dst = binary.BigEndian.AppendUint64(dst, math.Float64bits(a.f64))
		case TagChar:
			dst = binary.BigEndian.AppendUint32(dst, uint32(byte(a.i64)))
		case TagTrue, TagFalse, TagNil, TagImpulse:
			// Zero payload bytes in OSC 1.0/1.1.
		}
	}
	return dst, nil
}

// Bundle is an OSC bundle with a 64-bit NTP Timetag and ordered Packet elements.
type Bundle struct {
	Timetag  Timetag
	Elements []Packet
}

func (*Bundle) isOSCPacket() {}

// NewBundle constructs an OSC Bundle.
func NewBundle(tag Timetag, elems ...Packet) *Bundle {
	if tag == 0 {
		tag = ImmediateTimetag
	}
	return &Bundle{
		Timetag:  tag,
		Elements: elems,
	}
}

// Encode serializes b into a 4-byte-aligned OSC binary packet.
func (b *Bundle) Encode() ([]byte, error) {
	return b.AppendEncode(nil)
}

// AppendEncode appends the binary encoding of b to dst.
func (b *Bundle) AppendEncode(dst []byte) ([]byte, error) {
	if b == nil {
		return nil, ErrInvalidBundleElement
	}
	dst = append(dst, bundleHeader...)
	dst = binary.BigEndian.AppendUint64(dst, uint64(b.Timetag))
	for _, elem := range b.Elements {
		if elem == nil {
			return nil, ErrInvalidBundleElement
		}
		sizePos := len(dst)
		dst = append(dst, 0, 0, 0, 0)
		elemStart := len(dst)
		var err error
		dst, err = elem.AppendEncode(dst)
		if err != nil {
			return nil, err
		}
		elemLen := len(dst) - elemStart
		if elemLen <= 0 || elemLen%4 != 0 || elemLen > math.MaxInt32 {
			return nil, ErrInvalidBundleElement
		}
		binary.BigEndian.PutUint32(dst[sizePos:sizePos+4], uint32(elemLen))
	}
	return dst, nil
}

// ParsePacket decodes an OSC packet under DefaultLimits().
func ParsePacket(data []byte) (Packet, error) {
	return ParsePacketWithLimits(data, DefaultLimits())
}

// ParsePacketWithLimits decodes an OSC Message or Bundle enforcing lim before
// allocating slices, recovering any unexpected panic into ErrCorruptPacket.
func ParsePacketWithLimits(data []byte, lim Limits) (pkt Packet, err error) {
	lim = lim.withDefaults()
	defer func() {
		if r := recover(); r != nil {
			pkt = nil
			err = fmt.Errorf("%w: parser panic recovered", ErrCorruptPacket)
		}
	}()

	if len(data) == 0 {
		return nil, ErrEmptyPacket
	}
	if len(data) > lim.MaxPacketBytes {
		return nil, ErrPacketTooLarge
	}
	if len(data)&3 != 0 {
		return nil, ErrInvalidPadding
	}
	var totalElems int
	return parsePacketDepth(data, lim, 0, &totalElems)
}

func parsePacketDepth(data []byte, lim Limits, depth int, totalElems *int) (Packet, error) {
	if len(data) == 0 {
		return nil, ErrEmptyPacket
	}
	if len(data)&3 != 0 {
		return nil, ErrInvalidPadding
	}
	if bytes.HasPrefix(data, bundleHeader) {
		return parseBundle(data, lim, depth, totalElems)
	}
	if data[0] == '/' {
		return parseMessage(data, lim)
	}
	return nil, ErrInvalidAddress
}

func parseBundle(data []byte, lim Limits, depth int, totalElems *int) (*Bundle, error) {
	if depth > lim.MaxBundleDepth {
		return nil, ErrBundleTooDeep
	}
	if len(data) < 16 {
		return nil, ErrInvalidBundleElement
	}
	tag := Timetag(binary.BigEndian.Uint64(data[8:16]))
	offset := 16

	// First pass verifies framing bounds without allocating an arbitrary slice size.
	elemCount := 0
	for scan := offset; scan < len(data); {
		if len(data)-scan < 4 {
			return nil, ErrInvalidBundleElement
		}
		rawSize := int32(binary.BigEndian.Uint32(data[scan : scan+4]))
		scan += 4
		if rawSize <= 0 || rawSize&3 != 0 || int(rawSize) > len(data)-scan {
			return nil, ErrInvalidBundleElement
		}
		elemCount++
		if *totalElems+elemCount > lim.MaxBundleElements {
			return nil, ErrTooManyBundleElements
		}
		scan += int(rawSize)
	}
	*totalElems += elemCount

	elems := make([]Packet, 0, elemCount)
	for offset < len(data) {
		elemSize := int(int32(binary.BigEndian.Uint32(data[offset : offset+4])))
		offset += 4
		sub, err := parsePacketDepth(data[offset:offset+elemSize], lim, depth+1, totalElems)
		if err != nil {
			return nil, err
		}
		elems = append(elems, sub)
		offset += elemSize
	}
	return &Bundle{
		Timetag:  tag,
		Elements: elems,
	}, nil
}

func parseMessage(data []byte, lim Limits) (*Message, error) {
	addr, offset, err := readOSCString(data, 0, lim.MaxAddressBytes, ErrInvalidAddress)
	if err != nil {
		return nil, err
	}
	if err := validateOSCAddressPattern(addr); err != nil {
		return nil, err
	}

	if offset == len(data) {
		return &Message{Address: addr}, nil
	}
	tagsStr, nextOff, err := readOSCString(data, offset, lim.MaxArgs+4, ErrInvalidTypeTag)
	if err != nil {
		return nil, err
	}
	offset = nextOff
	if len(tagsStr) == 0 || tagsStr[0] != ',' {
		return nil, ErrInvalidTypeTag
	}
	tags := tagsStr[1:]
	if len(tags) > lim.MaxArgs {
		return nil, ErrTooManyArgs
	}

	args := make([]Arg, 0, len(tags))
	for i := 0; i < len(tags); i++ {
		t := TypeTag(tags[i])
		switch t {
		case TagInt32:
			if len(data)-offset < 4 {
				return nil, ErrCorruptPacket
			}
			v := int32(binary.BigEndian.Uint32(data[offset : offset+4]))
			offset += 4
			args = append(args, Int32(v))
		case TagFloat32:
			if len(data)-offset < 4 {
				return nil, ErrCorruptPacket
			}
			v := math.Float32frombits(binary.BigEndian.Uint32(data[offset : offset+4]))
			offset += 4
			args = append(args, Float32(v))
		case TagString:
			s, nOff, err := readOSCString(data, offset, lim.MaxBlobBytes, ErrCorruptPacket)
			if err != nil {
				return nil, err
			}
			offset = nOff
			args = append(args, String(s))
		case TagBlob:
			if len(data)-offset < 4 {
				return nil, ErrCorruptPacket
			}
			rawLen := int32(binary.BigEndian.Uint32(data[offset : offset+4]))
			offset += 4
			if rawLen < 0 {
				return nil, ErrCorruptPacket
			}
			bLen := int(rawLen)
			if bLen > lim.MaxBlobBytes {
				return nil, ErrBlobTooLarge
			}
			padded := (bLen + 3) & ^3
			if padded > len(data)-offset {
				return nil, ErrCorruptPacket
			}
			for pad := bLen; pad < padded; pad++ {
				if data[offset+pad] != 0 {
					return nil, ErrInvalidPadding
				}
			}
			args = append(args, Blob(data[offset:offset+bLen]))
			offset += padded
		case TagInt64:
			if len(data)-offset < 8 {
				return nil, ErrCorruptPacket
			}
			v := int64(binary.BigEndian.Uint64(data[offset : offset+8]))
			offset += 8
			args = append(args, Int64(v))
		case TagTimetag:
			if len(data)-offset < 8 {
				return nil, ErrCorruptPacket
			}
			v := Timetag(binary.BigEndian.Uint64(data[offset : offset+8]))
			offset += 8
			args = append(args, TimetagArg(v))
		case TagFloat64:
			if len(data)-offset < 8 {
				return nil, ErrCorruptPacket
			}
			v := math.Float64frombits(binary.BigEndian.Uint64(data[offset : offset+8]))
			offset += 8
			args = append(args, Float64(v))
		case TagChar:
			if len(data)-offset < 4 {
				return nil, ErrCorruptPacket
			}
			c := data[offset+3]
			offset += 4
			args = append(args, Char(c))
		case TagTrue:
			args = append(args, Bool(true))
		case TagFalse:
			args = append(args, Bool(false))
		case TagNil:
			args = append(args, Nil())
		case TagImpulse:
			args = append(args, Impulse())
		default:
			return nil, fmt.Errorf("%w: %q", ErrUnsupportedTypeTag, byte(t))
		}
	}
	if offset != len(data) {
		return nil, ErrInvalidPadding
	}
	return &Message{
		Address: addr,
		Args:    args,
	}, nil
}

func readOSCString(data []byte, start int, maxChars int, kindErr error) (string, int, error) {
	if start >= len(data) {
		return "", 0, kindErr
	}
	limit := len(data) - start
	if maxChars >= 0 && limit > maxChars+1 {
		limit = maxChars + 1
	}
	nulIdx := bytes.IndexByte(data[start:start+limit], 0)
	if nulIdx < 0 {
		return "", 0, kindErr
	}
	endStr := start + nulIdx
	nextAligned := (endStr + 4) & ^3
	if nextAligned > len(data) {
		return "", 0, ErrInvalidPadding
	}
	for i := endStr + 1; i < nextAligned; i++ {
		if data[i] != 0 {
			return "", 0, ErrInvalidPadding
		}
	}
	return string(data[start:endStr]), nextAligned, nil
}

func appendOSCString(dst []byte, s string) []byte {
	dst = append(dst, s...)
	return appendNullPad(dst, len(s))
}

func appendNullPad(dst []byte, unpaddedLen int) []byte {
	pad := 4 - (unpaddedLen & 3)
	var zeros [4]byte
	return append(dst, zeros[:pad]...)
}

func stringsContainsNull(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return true
		}
	}
	return false
}

// validateOSCAddressPattern enforces OSC 1.0/1.1 wire address pattern rules:
// leading '/', no NUL/control bytes, no spaces or '#', and ',' permitted only
// inside balanced single-segment non-nested '{foo,bar}' alternation groups.
func validateOSCAddressPattern(addr string) error {
	if len(addr) == 0 || addr[0] != '/' {
		return ErrInvalidAddress
	}
	braceEnd := -1
	for i := 0; i < len(addr); i++ {
		if i > braceEnd {
			braceEnd = -1
		}
		c := addr[i]
		if c <= 0x1F || c == ' ' || c == '#' {
			return ErrInvalidAddress
		}
		if c == '[' {
			end := findCharClassEndInSegment(addr, i+1)
			if end >= 0 {
				for k := i + 1; k <= end; k++ {
					ck := addr[k]
					if ck <= 0x1F || ck == ' ' || ck == '#' || (ck == ',' && braceEnd < 0) {
						return ErrInvalidAddress
					}
				}
				i = end
				continue
			}
		}
		if c == '{' {
			if braceEnd >= 0 {
				return ErrInvalidAddress
			}
			end := findBraceEndInSegment(addr, i+1)
			if end >= 0 {
				braceEnd = end
			}
			continue
		}
		if c == ',' && braceEnd < 0 {
			return ErrInvalidAddress
		}
	}
	return nil
}

func findCharClassEndInSegment(s string, start int) int {
	i := start
	if i < len(s) && s[i] == '!' {
		i++
	}
	if i < len(s) && s[i] == ']' {
		i++
	}
	for ; i < len(s) && s[i] != '/'; i++ {
		if s[i] == ']' {
			return i
		}
	}
	return -1
}

func findBraceEndInSegment(s string, start int) int {
	for i := start; i < len(s) && s[i] != '/'; i++ {
		switch s[i] {
		case '[':
			end := findCharClassEndInSegment(s, i+1)
			if end < 0 {
				return -1
			}
			i = end
		case '{':
			return -1
		case '}':
			return i
		}
	}
	return -1
}
