package audio

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"
)

// wavBuilder assembles RIFF files chunk by chunk to exercise the parser on
// layouts real encoders produce.
type wavBuilder struct{ chunks []byte }

func (w *wavBuilder) chunk(id string, size uint32, body []byte) *wavBuilder {
	h := make([]byte, 8)
	copy(h, id)
	binary.LittleEndian.PutUint32(h[4:], size)
	w.chunks = append(w.chunks, h...)
	w.chunks = append(w.chunks, body...)
	return w
}

func (w *wavBuilder) fmtChunk(format, channels uint16, rate uint32, bits uint16) *wavBuilder {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint16(b[0:], format)
	binary.LittleEndian.PutUint16(b[2:], channels)
	binary.LittleEndian.PutUint32(b[4:], rate)
	binary.LittleEndian.PutUint32(b[8:], rate*uint32(channels)*uint32(bits)/8)
	binary.LittleEndian.PutUint16(b[12:], channels*bits/8)
	binary.LittleEndian.PutUint16(b[14:], bits)
	return w.chunk("fmt ", 16, b)
}

func (w *wavBuilder) bytes() []byte {
	h := make([]byte, 12)
	copy(h, "RIFF")
	binary.LittleEndian.PutUint32(h[4:], uint32(4+len(w.chunks)))
	copy(h[8:], "WAVE")
	return append(h, w.chunks...)
}

func le16(s ...int16) []byte {
	b := make([]byte, 2*len(s))
	for i, v := range s {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
	}
	return b
}

func TestEncodeDecodeWAVRoundTrip(t *testing.T) {
	pcm := []int16{0, 1, -1, 32767, -32768, 1234, -4321}
	b := EncodeWAV(pcm, 24000)
	if len(b) != 44+2*len(pcm) {
		t.Fatalf("header+data = %d bytes, want %d", len(b), 44+2*len(pcm))
	}
	got, rate, err := DecodeWAV(b)
	if err != nil {
		t.Fatal(err)
	}
	if rate != 24000 || !slices.Equal(got, pcm) {
		t.Errorf("got %v @ %d, want %v @ 24000", got, rate, pcm)
	}
	// An empty clip (what the server returns for max_new_tokens=1) is valid.
	got, _, err = DecodeWAV(EncodeWAV(nil, 24000))
	if err != nil || len(got) != 0 {
		t.Errorf("empty wav: %v samples, err %v", len(got), err)
	}
}

func TestDecodeWAV(t *testing.T) {
	samples := []int16{100, -200, 300, -400}
	data := le16(samples...)

	cases := []struct {
		name    string
		file    []byte
		want    []int16
		wantErr string
	}{
		{
			name: "unknown chunks before data, odd size padded",
			file: (&wavBuilder{}).
				chunk("LIST", 5, []byte{'I', 'N', 'F', 'O', 'x', 0}). // 5 bytes + pad
				fmtChunk(1, 1, 24000, 16).
				chunk("fact", 4, []byte{4, 0, 0, 0}).
				chunk("data", uint32(len(data)), data).
				chunk("JUNK", 2, []byte{0, 0}).
				bytes(),
			want: samples,
		},
		{
			name: "data size 0 means rest of file",
			file: (&wavBuilder{}).fmtChunk(1, 1, 24000, 16).chunk("data", 0, data).bytes(),
			want: samples,
		},
		{
			name: "data size 0xFFFFFFFF means rest of file",
			file: (&wavBuilder{}).fmtChunk(1, 1, 24000, 16).chunk("data", 0xFFFFFFFF, data).bytes(),
			want: samples,
		},
		{
			name: "declared size overruns the file",
			file: (&wavBuilder{}).fmtChunk(1, 1, 24000, 16).chunk("data", 1000, data).bytes(),
			want: samples,
		},
		{
			name: "trailing odd byte dropped",
			file: (&wavBuilder{}).fmtChunk(1, 1, 24000, 16).chunk("data", uint32(len(data)+1), append(slices.Clone(data), 7)).bytes(),
			want: samples,
		},
		{
			name: "stereo downmixed",
			file: (&wavBuilder{}).fmtChunk(1, 2, 24000, 16).chunk("data", 8, le16(100, 300, -1000, 0)).bytes(),
			want: []int16{200, -500},
		},
		{
			name: "extensible PCM",
			file: func() []byte {
				f := make([]byte, 40)
				binary.LittleEndian.PutUint16(f[0:], wavFormatExtensible)
				binary.LittleEndian.PutUint16(f[2:], 1)
				binary.LittleEndian.PutUint32(f[4:], 24000)
				binary.LittleEndian.PutUint16(f[14:], 16)
				binary.LittleEndian.PutUint16(f[24:], wavFormatPCM)
				return (&wavBuilder{}).chunk("fmt ", 40, f).chunk("data", uint32(len(data)), data).bytes()
			}(),
			want: samples,
		},
		{
			name:    "float samples rejected",
			file:    (&wavBuilder{}).fmtChunk(3, 1, 24000, 32).chunk("data", 8, make([]byte, 8)).bytes(),
			wantErr: "format",
		},
		{
			name:    "8-bit rejected",
			file:    (&wavBuilder{}).fmtChunk(1, 1, 24000, 8).chunk("data", 4, make([]byte, 4)).bytes(),
			wantErr: "8-bit",
		},
		{
			name:    "no fmt chunk",
			file:    (&wavBuilder{}).chunk("data", uint32(len(data)), data).bytes(),
			wantErr: "no fmt",
		},
		{
			name:    "no data chunk",
			file:    (&wavBuilder{}).fmtChunk(1, 1, 24000, 16).bytes(),
			wantErr: "no data",
		},
		{
			name:    "not a wav",
			file:    []byte("ID3\x03\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
			wantErr: "RIFF",
		},
		{
			name:    "too short",
			file:    []byte("RIFF"),
			wantErr: "too short",
		},
		{
			name:    "truncated chunk header",
			file:    append((&wavBuilder{}).fmtChunk(1, 1, 24000, 16).bytes(), 'd', 'a'),
			wantErr: "no data",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, rate, err := DecodeWAV(tc.file)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if rate != 24000 {
				t.Errorf("rate %d, want 24000", rate)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("samples %v, want %v", got, tc.want)
			}
		})
	}
}
