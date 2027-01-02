package sounds

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

const (
	MaxSeconds  = 600
	MaxUpload   = 20 << 20
	TenantQuota = 500 << 20

	sampleRate    = 16000
	bytesPerFrame = 2 // 16-bit mono
	wavHeaderSize = 44
)

// ErrAudio is returned (wrapped) when input is not acceptable audio.
var ErrAudio = errors.New("invalid audio")

func audioErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrAudio, fmt.Sprintf(format, args...))
}

// Normalize checks raw and returns it with a canonical 44-byte header, and its length.
// Only WAV, PCM, mono, 16-bit, 16000 Hz, 1..600 s is accepted. Extra chunks
// (LIST etc.) are dropped.
func Normalize(raw []byte) (wav []byte, length time.Duration, err error) {
	if len(raw) > MaxUpload {
		return nil, 0, audioErr("larger than %d bytes", MaxUpload)
	}
	if len(raw) < 12 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return nil, 0, audioErr("not a RIFF/WAVE file")
	}
	// All size arithmetic is done in uint64 so a 0xFFFFFFFF field cannot
	// wrap or go negative on 32-bit platforms.
	total := uint64(len(raw))
	end := uint64(binary.LittleEndian.Uint32(raw[4:8])) + 8
	if end > total {
		return nil, 0, audioErr("RIFF size exceeds file")
	}

	var (
		haveFmt bool
		data    []byte
		haveDat bool
	)
	pos := uint64(12)
	for pos+8 <= end {
		id := string(raw[pos : pos+4])
		size := uint64(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
		body := pos + 8
		if size > end-body {
			return nil, 0, audioErr("chunk %q larger than file", id)
		}
		chunkBody := raw[body : body+size]

		switch id {
		case "fmt ":
			if size < 16 {
				return nil, 0, audioErr("fmt chunk too short")
			}
			format := binary.LittleEndian.Uint16(chunkBody[0:2])
			channels := binary.LittleEndian.Uint16(chunkBody[2:4])
			rate := binary.LittleEndian.Uint32(chunkBody[4:8])
			bits := binary.LittleEndian.Uint16(chunkBody[14:16])
			if format != 1 {
				return nil, 0, audioErr("format %d is not PCM", format)
			}
			if channels != 1 {
				return nil, 0, audioErr("%d channels, want mono", channels)
			}
			if rate != sampleRate {
				return nil, 0, audioErr("%d Hz, want %d Hz", rate, sampleRate)
			}
			if bits != 16 {
				return nil, 0, audioErr("%d-bit, want 16-bit", bits)
			}
			haveFmt = true
		case "data":
			if !haveFmt {
				return nil, 0, audioErr("data chunk before fmt chunk")
			}
			if size%bytesPerFrame != 0 {
				return nil, 0, audioErr("odd data size %d", size)
			}
			data = chunkBody
			haveDat = true
		}
		if haveDat {
			break
		}

		next := body + size
		if size%2 == 1 {
			next++ // chunks are padded to an even size
		}
		pos = next
	}

	if !haveFmt {
		return nil, 0, audioErr("no fmt chunk")
	}
	if !haveDat {
		return nil, 0, audioErr("no data chunk")
	}
	if len(data) == 0 {
		return nil, 0, audioErr("no samples")
	}
	samples := len(data) / bytesPerFrame
	if samples > MaxSeconds*sampleRate {
		return nil, 0, audioErr("longer than %d s", MaxSeconds)
	}

	out := make([]byte, wavHeaderSize+len(data))
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], uint32(36+len(data)))
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1)          // PCM
	binary.LittleEndian.PutUint16(out[22:24], 1)          // mono
	binary.LittleEndian.PutUint32(out[24:28], sampleRate) // sample rate
	binary.LittleEndian.PutUint32(out[28:32], sampleRate*bytesPerFrame)
	binary.LittleEndian.PutUint16(out[32:34], bytesPerFrame) // block align
	binary.LittleEndian.PutUint16(out[34:36], 16)            // bits per sample
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], uint32(len(data)))
	copy(out[wavHeaderSize:], data)

	length = time.Duration(samples) * time.Second / sampleRate
	return out, length, nil
}
