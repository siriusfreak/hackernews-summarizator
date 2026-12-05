package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	wavFormatPCM        = 1
	wavFormatExtensible = 0xFFFE
	// wavSizeUnknown is what streaming writers put in a size field they could
	// not seek back to fill in.
	wavSizeUnknown = 0xFFFFFFFF
)

// DecodeWAV parses a 16-bit PCM WAV file and returns its samples (mono) and
// sample rate.
//
// It walks the RIFF chunks instead of assuming the canonical 44-byte header:
// encoders add LIST/fact/JUNK chunks, and streaming writers leave the data size
// at 0 or 0xFFFFFFFF because they cannot seek back — in those cases (and when
// the declared size overruns the file) the rest of the file is taken as data.
// Multi-channel audio is downmixed by averaging, since everything downstream is
// mono speech.
func DecodeWAV(b []byte) (samples []int16, sampleRate int, err error) {
	if len(b) < 12 {
		return nil, 0, errors.New("wav: file too short")
	}
	if id := string(b[0:4]); (id != "RIFF" && id != "RF64") || string(b[8:12]) != "WAVE" {
		return nil, 0, errors.New("wav: not a RIFF/WAVE file")
	}

	var (
		haveFmt  bool
		format   uint16
		channels int
		bits     int
		data     []byte
		haveData bool
	)

	for off := 12; off+8 <= len(b) && !(haveFmt && haveData); {
		id := string(b[off : off+4])
		size := binary.LittleEndian.Uint32(b[off+4 : off+8])
		body := off + 8
		end := body + int(size)
		if size == wavSizeUnknown || end > len(b) || end < body {
			end = len(b)
		}

		switch id {
		case "fmt ":
			if end-body < 16 {
				return nil, 0, fmt.Errorf("wav: fmt chunk too short (%d bytes)", end-body)
			}
			f := b[body:end]
			format = binary.LittleEndian.Uint16(f[0:2])
			channels = int(binary.LittleEndian.Uint16(f[2:4]))
			sampleRate = int(binary.LittleEndian.Uint32(f[4:8]))
			bits = int(binary.LittleEndian.Uint16(f[14:16]))
			if format == wavFormatExtensible && len(f) >= 26 {
				// WAVE_FORMAT_EXTENSIBLE carries the real format in the first
				// two bytes of the SubFormat GUID.
				format = binary.LittleEndian.Uint16(f[24:26])
			}
			haveFmt = true
		case "data":
			if size == 0 {
				// A streaming writer that never patched the header.
				end = len(b)
			}
			data = b[body:end]
			haveData = true
		}

		// Chunks are word-aligned: an odd-sized chunk is followed by a pad byte.
		off = end + int(size&1)
	}

	switch {
	case !haveFmt:
		return nil, 0, errors.New("wav: no fmt chunk")
	case !haveData:
		return nil, 0, errors.New("wav: no data chunk")
	case format != wavFormatPCM:
		return nil, 0, fmt.Errorf("wav: unsupported format tag %#x, want PCM", format)
	case bits != 16:
		return nil, 0, fmt.Errorf("wav: unsupported %d-bit samples, want 16-bit", bits)
	case channels < 1:
		return nil, 0, fmt.Errorf("wav: invalid channel count %d", channels)
	case sampleRate <= 0:
		return nil, 0, fmt.Errorf("wav: invalid sample rate %d", sampleRate)
	}

	frame := 2 * channels
	frames := len(data) / frame // a trailing partial frame is dropped
	samples = make([]int16, frames)
	for i := range frames {
		fr := data[i*frame : (i+1)*frame]
		if channels == 1 {
			samples[i] = int16(binary.LittleEndian.Uint16(fr))
			continue
		}
		sum := 0
		for c := range channels {
			sum += int(int16(binary.LittleEndian.Uint16(fr[2*c:])))
		}
		samples[i] = int16(sum / channels)
	}
	return samples, sampleRate, nil
}

// EncodeWAV wraps mono 16-bit PCM in a canonical 44-byte WAV header. Used to
// upload audio to services that want a file rather than raw samples.
func EncodeWAV(pcm []int16, sampleRate int) []byte {
	dataLen := 2 * len(pcm)
	b := make([]byte, 44+dataLen)
	copy(b[0:4], "RIFF")
	binary.LittleEndian.PutUint32(b[4:8], uint32(36+dataLen))
	copy(b[8:12], "WAVE")
	copy(b[12:16], "fmt ")
	binary.LittleEndian.PutUint32(b[16:20], 16)
	binary.LittleEndian.PutUint16(b[20:22], wavFormatPCM)
	binary.LittleEndian.PutUint16(b[22:24], 1) // mono
	binary.LittleEndian.PutUint32(b[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(b[28:32], uint32(2*sampleRate)) // byte rate
	binary.LittleEndian.PutUint16(b[32:34], 2)                    // block align
	binary.LittleEndian.PutUint16(b[34:36], 16)                   // bits per sample
	copy(b[36:40], "data")
	binary.LittleEndian.PutUint32(b[40:44], uint32(dataLen))
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[44+2*i:], uint16(s))
	}
	return b
}
