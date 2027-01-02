package sounds

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

type wavOpts struct {
	format    uint16
	channels  uint16
	rate      uint32
	bits      uint16
	dataSize  int // override declared data size when >= 0
	extraLIST bool
	data      []byte
}

func chunk(id string, body []byte) []byte {
	var b bytes.Buffer
	b.WriteString(id)
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(body)))
	b.Write(body)
	if len(body)%2 == 1 {
		b.WriteByte(0)
	}
	return b.Bytes()
}

func buildWAV(o wavOpts) []byte {
	fmtBody := make([]byte, 16)
	binary.LittleEndian.PutUint16(fmtBody[0:], o.format)
	binary.LittleEndian.PutUint16(fmtBody[2:], o.channels)
	binary.LittleEndian.PutUint32(fmtBody[4:], o.rate)
	binary.LittleEndian.PutUint32(fmtBody[8:], o.rate*uint32(o.channels)*uint32(o.bits)/8)
	binary.LittleEndian.PutUint16(fmtBody[12:], o.channels*o.bits/8)
	binary.LittleEndian.PutUint16(fmtBody[14:], o.bits)

	var body bytes.Buffer
	body.WriteString("WAVE")
	body.Write(chunk("fmt ", fmtBody))
	if o.extraLIST {
		body.Write(chunk("LIST", []byte("INFOISFT\x05\x00\x00\x00abcd\x00")))
	}
	dataChunk := chunk("data", o.data)
	if o.dataSize >= 0 {
		binary.LittleEndian.PutUint32(dataChunk[4:], uint32(o.dataSize))
	}
	body.Write(dataChunk)

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

func validOpts(samples int) wavOpts {
	return wavOpts{format: 1, channels: 1, rate: 16000, bits: 16, dataSize: -1, data: make([]byte, samples*2)}
}

func TestNormalizeRefuses(t *testing.T) {
	mut := func(f func(*wavOpts)) []byte {
		o := validOpts(100)
		f(&o)
		return buildWAV(o)
	}
	overLimit := validOpts(600*16000 + 1)
	cases := map[string][]byte{
		"empty":                 nil,
		"plain text":            []byte("hello, this is not a wav file at all"),
		"8000 Hz":               mut(func(o *wavOpts) { o.rate = 8000 }),
		"stereo":                mut(func(o *wavOpts) { o.channels = 2 }),
		"8-bit":                 mut(func(o *wavOpts) { o.bits = 8 }),
		"float format":          mut(func(o *wavOpts) { o.format = 3 }),
		"zero samples":          mut(func(o *wavOpts) { o.data = nil }),
		"data larger than file": mut(func(o *wavOpts) { o.dataSize = 1 << 20 }),
		"odd data size":         mut(func(o *wavOpts) { o.data = make([]byte, 201) }),
		"over 600 s":            buildWAV(overLimit),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := Normalize(raw)
			if !errors.Is(err, ErrAudio) {
				t.Fatalf("Normalize err = %v, want ErrAudio", err)
			}
		})
	}
}

func TestNormalizeStripsExtraChunks(t *testing.T) {
	o := validOpts(16000) // one second of audio
	for i := range o.data {
		o.data[i] = byte(i)
	}
	o.extraLIST = true
	raw := buildWAV(o)

	wav, length, err := Normalize(raw)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if len(wav) != 44+len(o.data) {
		t.Fatalf("len(wav) = %d, want %d", len(wav), 44+len(o.data))
	}
	if !bytes.Equal(wav[44:], o.data) {
		t.Error("PCM payload changed")
	}
	if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || string(wav[36:40]) != "data" {
		t.Error("canonical header layout wrong")
	}
	if want := time.Duration(len(o.data)/32000) * time.Second; length != want {
		t.Errorf("length = %v, want %v", length, want)
	}
}

func TestNormalizeAcceptsLimit(t *testing.T) {
	_, length, err := Normalize(buildWAV(validOpts(600 * 16000)))
	if err != nil {
		t.Fatalf("600 s should be accepted: %v", err)
	}
	if length != 600*time.Second {
		t.Errorf("length = %v, want 600s", length)
	}
}

func TestNormalizeRefusesHostileSizes(t *testing.T) {
	cases := map[string]func(raw []byte){
		"chunk size 0xFFFFFFFF": func(raw []byte) { binary.LittleEndian.PutUint32(raw[40:44], 0xFFFFFFFF) },
		"fmt size 0xFFFFFFFF":   func(raw []byte) { binary.LittleEndian.PutUint32(raw[16:20], 0xFFFFFFFF) },
		"RIFF size 0xFFFFFFFF":  func(raw []byte) { binary.LittleEndian.PutUint32(raw[4:8], 0xFFFFFFFF) },
	}
	for name, patch := range cases {
		t.Run(name, func(t *testing.T) {
			raw := buildWAV(validOpts(100))
			patch(raw)
			_, _, err := Normalize(raw)
			if !errors.Is(err, ErrAudio) {
				t.Fatalf("Normalize err = %v, want ErrAudio", err)
			}
		})
	}
}

func TestNormalizeRefusesOversizedInput(t *testing.T) {
	raw := append(buildWAV(validOpts(100)), make([]byte, MaxUpload)...) // valid audio plus trailing bytes over the cap
	if _, _, err := Normalize(raw); !errors.Is(err, ErrAudio) {
		t.Fatalf("Normalize err = %v, want ErrAudio", err)
	}
}
