package mtp

import (
	"encoding/binary"
	"errors"
	"time"
	"unicode/utf16"
)

// The encoding of 3.1 and 3.2: little endian, strings are a count and UTF-16 with a 0 at the end.

type encoder struct{ b []byte }

func (e *encoder) u8(v uint8)   { e.b = append(e.b, v) }
func (e *encoder) u16(v uint16) { e.b = binary.LittleEndian.AppendUint16(e.b, v) }
func (e *encoder) u32(v uint32) { e.b = binary.LittleEndian.AppendUint32(e.b, v) }
func (e *encoder) u64(v uint64) { e.b = binary.LittleEndian.AppendUint64(e.b, v) }

func (e *encoder) str(s string) {
	u := utf16.Encode([]rune(s))
	if len(u) == 0 {
		e.u8(0)
		return
	}
	if len(u) > 254 {
		u = u[:254]
	}
	e.u8(uint8(len(u) + 1))
	for _, c := range u {
		e.u16(c)
	}
	e.u16(0)
}

func (e *encoder) codes(v []uint16) {
	e.u32(uint32(len(v)))
	for _, c := range v {
		e.u16(c)
	}
}

func (e *encoder) handles(v []uint32) {
	e.u32(uint32(len(v)))
	for _, h := range v {
		e.u32(h)
	}
}

var errShort = errors.New("dataset is too short")

// decoder remembers that something was missing, look at err at the end.
type decoder struct {
	b   []byte
	err error
}

func (d *decoder) take(n int) []byte {
	if d.err != nil || len(d.b) < n {
		d.err = errShort
		return make([]byte, n)
	}
	v := d.b[:n]
	d.b = d.b[n:]
	return v
}

func (d *decoder) u8() uint8   { return d.take(1)[0] }
func (d *decoder) u16() uint16 { return binary.LittleEndian.Uint16(d.take(2)) }
func (d *decoder) u32() uint32 { return binary.LittleEndian.Uint32(d.take(4)) }

func (d *decoder) str() string {
	n := int(d.u8())
	raw := d.take(2 * n)
	u := make([]uint16, 0, n)
	for i := 0; i < n; i++ {
		c := binary.LittleEndian.Uint16(raw[2*i:])
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u))
}

// skip steps over a value of a type of 3.2.1.
func (d *decoder) skip(typ uint16) {
	sizes := map[uint16]int{1: 1, 2: 1, 3: 2, 4: 2, 5: 4, 6: 4, 7: 8, 8: 8, 9: 16, 10: 16}
	switch {
	case typ == typeStr:
		d.str()
	case typ&0x4000 != 0 && sizes[typ&0xF] != 0:
		if n := uint64(d.u32()) * uint64(sizes[typ&0xF]); n > uint64(len(d.b)) {
			d.err = errShort
		} else {
			d.take(int(n))
		}
	case sizes[typ] != 0:
		d.take(sizes[typ])
	default:
		d.err = errors.New("unknown data type")
	}
}

// Dates, 3.2.5. Sent with the time zone, so a board that is set to another zone than the PC is no problem.
func formatDate(t time.Time) string { return t.Format("20060102T150405-0700") }

func parseDate(s string) (time.Time, bool) {
	for _, f := range []string{"20060102T150405Z0700", "20060102T150405.9Z0700"} {
		if t, err := time.Parse(f, s); err == nil {
			return t, true
		}
	}
	for _, f := range []string{"20060102T150405", "20060102T150405.9"} {
		if t, err := time.ParseInLocation(f, s, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
