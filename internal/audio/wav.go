// Package audio converts synthesized audio: PCM16, WAV, resampling, peak
// normalization, AAC (.m4a) encoding and parity comparison.
package audio

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// PCM16 converts float32 samples in [-1, 1] to signed 16-bit, clamping.
func PCM16(samples []float32) []int16 {
	out := make([]int16, len(samples))
	for i, s := range samples {
		v := math.Round(float64(s) * 32767)
		out[i] = int16(max(-32768, min(32767, v)))
	}
	return out
}

// Limits for WAV files (ReadWAV parses untrusted files from the phone).
const (
	minRate     = 8000
	maxRate     = 384000
	maxWAVBytes = 256 << 20
)

// WriteWAV writes mono PCM16 WAV.
func WriteWAV(w io.Writer, samples []float32, rate int) error {
	if rate < minRate || rate > maxRate {
		return errors.New("wav: sample rate out of range")
	}
	data := uint64(len(samples)) * 2
	if data > math.MaxUint32-36 {
		return errors.New("wav: too long")
	}
	bw := bufio.NewWriter(w)
	hdr := []any{
		[4]byte{'R', 'I', 'F', 'F'}, uint32(36 + data), [4]byte{'W', 'A', 'V', 'E'},
		[4]byte{'f', 'm', 't', ' '}, uint32(16), uint16(1), uint16(1), // PCM, mono
		uint32(rate), uint32(rate * 2), uint16(2), uint16(16), //nolint:gosec // rate checked above
		[4]byte{'d', 'a', 't', 'a'}, uint32(data),
	}
	for _, v := range hdr {
		if err := binary.Write(bw, binary.LittleEndian, v); err != nil {
			return err
		}
	}
	if err := binary.Write(bw, binary.LittleEndian, PCM16(samples)); err != nil {
		return err
	}
	return bw.Flush()
}

// ReadWAV reads a PCM16 WAV (mono, or several channels mixed to mono) and
// returns float32 samples in [-1, 1].
func ReadWAV(r io.Reader) ([]float32, int, error) {
	var riff struct {
		ID   [4]byte
		Size uint32
		Wave [4]byte
	}
	if err := binary.Read(r, binary.LittleEndian, &riff); err != nil {
		return nil, 0, fmt.Errorf("wav: %w", err)
	}
	if string(riff.ID[:]) != "RIFF" || string(riff.Wave[:]) != "WAVE" {
		return nil, 0, errors.New("wav: not a RIFF/WAVE file")
	}
	var (
		channels, bits, format uint16
		rate                   uint32
		haveFmt                bool
	)
	for {
		var ch struct {
			ID   [4]byte
			Size uint32
		}
		if err := binary.Read(r, binary.LittleEndian, &ch); err != nil {
			return nil, 0, fmt.Errorf("wav: no data chunk: %w", err)
		}
		switch string(ch.ID[:]) {
		case "fmt ":
			var f struct {
				Format, Channels uint16
				Rate, ByteRate   uint32
				Align, Bits      uint16
			}
			if ch.Size < 16 {
				return nil, 0, errors.New("wav: short fmt chunk")
			}
			if err := binary.Read(r, binary.LittleEndian, &f); err != nil {
				return nil, 0, err
			}
			if _, err := io.CopyN(io.Discard, r, int64(ch.Size-16+ch.Size%2)); err != nil {
				return nil, 0, err
			}
			format, channels, rate, bits, haveFmt = f.Format, f.Channels, f.Rate, f.Bits, true
		case "data":
			if !haveFmt {
				return nil, 0, errors.New("wav: data before fmt")
			}
			if (format != 1 && format != 0xFFFE) || bits != 16 || channels == 0 || channels > 8 {
				return nil, 0, fmt.Errorf("wav: want PCM16, got format %d, %d bits, %d channels", format, bits, channels)
			}
			if rate < minRate || rate > maxRate {
				return nil, 0, fmt.Errorf("wav: sample rate %d out of range", rate)
			}
			// The header size is untrusted: read what is really there, up to
			// a cap (0xFFFFFFFF = streamed WAV, read to EOF).
			want := int64(ch.Size)
			if ch.Size == math.MaxUint32 || want > maxWAVBytes {
				want = maxWAVBytes + 1
			}
			raw, err := io.ReadAll(io.LimitReader(r, want))
			if err != nil {
				return nil, 0, fmt.Errorf("wav: %w", err)
			}
			if int64(len(raw)) > maxWAVBytes {
				return nil, 0, fmt.Errorf("wav: data larger than %d bytes", maxWAVBytes)
			}
			pcm := make([]int16, len(raw)/2)
			for i := range pcm {
				pcm[i] = int16(binary.LittleEndian.Uint16(raw[2*i:])) //nolint:gosec // reinterpreting PCM16 bits
			}
			n := len(pcm) / int(channels)
			out := make([]float32, n)
			for i := range n {
				var sum float32
				for c := range int(channels) {
					sum += float32(pcm[i*int(channels)+c]) / 32768
				}
				out[i] = sum / float32(channels)
			}
			return out, int(rate), nil
		default:
			if _, err := io.CopyN(io.Discard, r, int64(ch.Size+ch.Size%2)); err != nil {
				return nil, 0, fmt.Errorf("wav: %w", err)
			}
		}
	}
}
