package media

import (
	"bytes"
	"encoding/binary"
	"math"
)

// SRGBProfile returns a small ICC v2 display profile for sRGB (D50-adapted primaries, the sRGB tone curve as a 1024
// entry table). ImageMagick needs a target profile file to convert covers with an embedded ICC profile to sRGB
// (-colorspace alone ignores embedded profiles); Debian has none installed by
// default, so the server writes this one into its data directory.
func SRGBProfile() []byte {
	s15 := func(v float64) uint32 { return uint32(int32(math.Round(v * 65536))) }
	xyz := func(x, y, z float64) []byte {
		var b bytes.Buffer
		b.WriteString("XYZ \x00\x00\x00\x00")
		for _, v := range []float64{x, y, z} {
			binary.Write(&b, binary.BigEndian, s15(v))
		}
		return b.Bytes()
	}
	curve := func() []byte {
		var b bytes.Buffer
		b.WriteString("curv\x00\x00\x00\x00")
		const n = 1024
		binary.Write(&b, binary.BigEndian, uint32(n))
		for i := 0; i < n; i++ {
			v := float64(i) / (n - 1)
			if v <= 0.04045 {
				v /= 12.92
			} else {
				v = math.Pow((v+0.055)/1.055, 2.4)
			}
			binary.Write(&b, binary.BigEndian, uint16(math.Round(v*65535)))
		}
		return b.Bytes()
	}
	desc := func(s string) []byte {
		var b bytes.Buffer
		b.WriteString("desc\x00\x00\x00\x00")
		binary.Write(&b, binary.BigEndian, uint32(len(s)+1))
		b.WriteString(s + "\x00")
		b.Write(make([]byte, 4+4+2+1+67)) // no Unicode or ScriptCode description
		return b.Bytes()
	}
	text := func(s string) []byte { return append([]byte("text\x00\x00\x00\x00"+s), 0) }

	trc := curve()
	tags := []struct {
		sig  string
		data []byte
	}{
		{"desc", desc("sRGB (segno)")},
		{"cprt", text("No copyright, use freely")},
		{"wtpt", xyz(0.9642, 1.0, 0.8249)},
		{"rXYZ", xyz(0.4360747, 0.2225045, 0.0139322)},
		{"gXYZ", xyz(0.3850649, 0.7168786, 0.0971045)},
		{"bXYZ", xyz(0.1430804, 0.0606169, 0.7141733)},
		{"rTRC", trc},
		{"gTRC", trc},
		{"bTRC", trc},
	}
	tableLen := 4 + 12*len(tags)
	offset := 128 + tableLen
	var table, body bytes.Buffer
	binary.Write(&table, binary.BigEndian, uint32(len(tags)))
	for _, t := range tags {
		for offset%4 != 0 {
			body.WriteByte(0)
			offset++
		}
		table.WriteString(t.sig)
		binary.Write(&table, binary.BigEndian, uint32(offset))
		binary.Write(&table, binary.BigEndian, uint32(len(t.data)))
		body.Write(t.data)
		offset += len(t.data)
	}
	for offset%4 != 0 {
		body.WriteByte(0)
		offset++
	}
	hdr := make([]byte, 128)
	binary.BigEndian.PutUint32(hdr[0:], uint32(offset))
	binary.BigEndian.PutUint32(hdr[8:], 0x02100000)
	copy(hdr[12:], "mntrRGB XYZ ")
	binary.BigEndian.PutUint16(hdr[24:], 2026) // creation date: 2026-01-01
	binary.BigEndian.PutUint16(hdr[26:], 1)
	binary.BigEndian.PutUint16(hdr[28:], 1)
	copy(hdr[36:], "acsp")
	binary.BigEndian.PutUint32(hdr[68:], s15(0.9642))
	binary.BigEndian.PutUint32(hdr[72:], s15(1.0))
	binary.BigEndian.PutUint32(hdr[76:], s15(0.8249))
	return append(append(hdr, table.Bytes()...), body.Bytes()...)
}
