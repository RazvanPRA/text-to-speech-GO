package protocol

import (
	"encoding/binary"
	"errors"
	"math"
)

// FrameMagic opens every binary audio frame.
const FrameMagic = "ABK2"

// Frame format codes (audio.Format.Code).
const (
	FormatPCM16 uint8 = 1
	FormatAAC   uint8 = 2
)

// frameFixed is the size of every field except jobId and data.
// magic 4 + jobLen 1 + chapter 4 + idx 4 + sha1 20 + durationMs 4 + rate 4 + format 1 + len 4
const frameFixed = 4 + 1 + 4 + 4 + 20 + 4 + 4 + 1 + 4

// Frame is the audio of one sentence (little-endian on the wire):
//
//	"ABK2" | jobLen u8 | jobId | chapter u32 | idx u32 | textSha1 [20] |
//	durationMs u32 | rate u32 | format u8 | len u32 | data
//
// TextSHA1 and DurationMs give the phone's cache file name
// <sha1hex>_<durationMs>.m4a directly.
type Frame struct {
	JobID      string
	Chapter    uint32
	Idx        uint32
	TextSHA1   [20]byte
	DurationMs uint32
	Rate       uint32
	Format     uint8
	Data       []byte
}

// Frame errors.
var (
	ErrFrameJobID  = errors.New("protocol: frame jobId must be 1..255 bytes")
	ErrFrameShort  = errors.New("protocol: frame truncated")
	ErrFrameMagic  = errors.New("protocol: not an ABK2 frame")
	ErrFrameLength = errors.New("protocol: frame length mismatch")
	ErrFrameFormat = errors.New("protocol: unknown frame format")
	ErrFrameData   = errors.New("protocol: frame data too large")
)

// EncodeFrame serializes f.
func EncodeFrame(f Frame) ([]byte, error) {
	if len(f.JobID) == 0 || len(f.JobID) > math.MaxUint8 {
		return nil, ErrFrameJobID
	}
	if f.Format != FormatPCM16 && f.Format != FormatAAC {
		return nil, ErrFrameFormat
	}
	if uint64(len(f.Data)) > math.MaxUint32 {
		return nil, ErrFrameData
	}
	b := make([]byte, 0, frameFixed+len(f.JobID)+len(f.Data))
	b = append(b, FrameMagic...)
	b = append(b, uint8(len(f.JobID))) //nolint:gosec // checked above
	b = append(b, f.JobID...)
	b = binary.LittleEndian.AppendUint32(b, f.Chapter)
	b = binary.LittleEndian.AppendUint32(b, f.Idx)
	b = append(b, f.TextSHA1[:]...)
	b = binary.LittleEndian.AppendUint32(b, f.DurationMs)
	b = binary.LittleEndian.AppendUint32(b, f.Rate)
	b = append(b, f.Format)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(f.Data))) //nolint:gosec // checked above
	b = append(b, f.Data...)
	return b, nil
}

// DecodeFrame parses a frame. The length field must match the payload
// exactly. Data aliases b.
func DecodeFrame(b []byte) (Frame, error) {
	var f Frame
	if len(b) < 5 {
		return f, ErrFrameShort
	}
	if string(b[:4]) != FrameMagic {
		return f, ErrFrameMagic
	}
	jl := int(b[4])
	if jl == 0 {
		return f, ErrFrameJobID
	}
	if len(b) < frameFixed+jl {
		return f, ErrFrameShort
	}
	p := b[5:]
	f.JobID = string(p[:jl])
	p = p[jl:]
	f.Chapter = binary.LittleEndian.Uint32(p)
	f.Idx = binary.LittleEndian.Uint32(p[4:])
	copy(f.TextSHA1[:], p[8:28])
	f.DurationMs = binary.LittleEndian.Uint32(p[28:])
	f.Rate = binary.LittleEndian.Uint32(p[32:])
	f.Format = p[36]
	n := binary.LittleEndian.Uint32(p[37:])
	p = p[41:]
	if uint64(len(p)) != uint64(n) {
		return Frame{}, ErrFrameLength
	}
	if f.Format != FormatPCM16 && f.Format != FormatAAC {
		return Frame{}, ErrFrameFormat
	}
	f.Data = p
	return f, nil
}
