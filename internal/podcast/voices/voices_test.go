package voices

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"hackernews-summarizator/internal/audio"
)

func TestEmbeddedReferences(t *testing.T) {
	names := Names()
	if !slices.Contains(names, "ruls-2826") {
		t.Fatalf("embedded voices %v lack ruls-2826", names)
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		t.Run(n, func(t *testing.T) {
			// Every recording says where it comes from and under what licence.
			if !strings.Contains(string(readme), "## "+n) {
				t.Errorf("README.md has no section on %s (source and licence)", n)
			}
			wav, err := files.ReadFile(n + ".wav")
			if err != nil {
				t.Fatal(err)
			}
			pcm, rate, err := audio.DecodeWAV(wav)
			if err != nil {
				t.Fatal(err)
			}
			// 8–10 s measured best; 12.7–15.6 s references were slower and
			// gave the only broken renders.
			if d := audio.Duration(len(pcm), rate); d < 5*time.Second || d > 12*time.Second {
				t.Errorf("%v of audio, keep references at 5–12 s", d)
			}
			v, err := Parse(Prefix + n)
			if err != nil {
				t.Fatal(err)
			}
			if v.Ref == nil || v.Name != Prefix+n {
				t.Fatalf("voice %+v", v)
			}
			if got, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(v.Ref.DataURL(), "data:audio/wav;base64,")); string(got) != string(wav) {
				t.Error("the data URL does not carry the recording")
			}
			if txt, _ := files.ReadFile(n + ".txt"); strings.TrimSpace(string(txt)) != v.Ref.Text() || v.Ref.Text() == "" {
				t.Errorf("transcript %q vs file %q", v.Ref.Text(), txt)
			}
		})
	}
}

// The clone Олег was measured with: any change to the recording or its
// transcript needs the voice measured again.
func TestRuls2826IsTheMeasuredClip(t *testing.T) {
	wav, err := files.ReadFile("ruls-2826.wav")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(wav)
	if got := hex.EncodeToString(sum[:]); got != "ce0576a46ee5fdb74b431adea45862e083840c73cfde183e4726d3a3d94728c6" {
		t.Errorf("ruls-2826.wav sha256 %s", got)
	}
	pcm, rate, err := audio.DecodeWAV(wav)
	if err != nil {
		t.Fatal(err)
	}
	if rate != 24000 || len(pcm) != 199680 {
		t.Errorf("%d samples at %d Hz, want 199680 (8.32 s) at 24000", len(pcm), rate)
	}
	v, err := Parse("ref:ruls-2826")
	if err != nil {
		t.Fatal(err)
	}
	want := "Но кто ж она, Твоя прекрасная подруга? Ты любишь, русский? ты любим? Понятны мне твои страданья."
	if v.Ref.Text() != want {
		t.Errorf("transcript %q, want %q", v.Ref.Text(), want)
	}
}

func TestParse(t *testing.T) {
	cases := []struct {
		entry   string
		name    string
		ref     bool
		wantErr string
	}{
		{entry: "albus865", name: "albus865"},
		{entry: " vivian ", name: "vivian"},
		{entry: "ref:ruls-2826", name: "ref:ruls-2826", ref: true},
		{entry: "ref:ruls-4372", wantErr: "have: ruls-2826"},
		{entry: "ref:", wantErr: "no embedded reference"},
		{entry: "", wantErr: "empty"},
	}
	for _, tc := range cases {
		t.Run(tc.entry, func(t *testing.T) {
			v, err := Parse(tc.entry)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("err = %v, want one mentioning %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if v.Name != tc.name || (v.Ref != nil) != tc.ref {
				t.Errorf("voice %q ref=%v, want %q ref=%v", v.Name, v.Ref != nil, tc.name, tc.ref)
			}
		})
	}
}

// The same reference resolves to the same data URL every time: the server
// caches the decoded audio by that string.
func TestParseSharesTheReference(t *testing.T) {
	a, err := Parse("ref:ruls-2826")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse("ref:ruls-2826")
	if err != nil {
		t.Fatal(err)
	}
	if a.Ref != b.Ref {
		t.Error("each Parse built its own reference")
	}
}

func TestLoadFSRejectsIncompleteVoices(t *testing.T) {
	wav := audio.EncodeWAV(make([]int16, 3*24000), 24000)
	cases := []struct {
		name    string
		fs      fstest.MapFS
		wantErr string
	}{
		{"recording without transcript", fstest.MapFS{"a.wav": {Data: wav}}, "no transcript"},
		{"transcript without recording", fstest.MapFS{"a.wav": {Data: wav}, "a.txt": {Data: []byte("текст")}, "b.txt": {Data: []byte("текст")}}, "b.txt has no recording"},
		{"empty transcript", fstest.MapFS{"a.wav": {Data: wav}, "a.txt": {Data: []byte("\n")}}, "empty transcript"},
		{"not a wav", fstest.MapFS{"a.wav": {Data: []byte("nope")}, "a.txt": {Data: []byte("текст")}}, "voice a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadFS(tc.fs)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want one mentioning %q", err, tc.wantErr)
			}
		})
	}
	m, err := loadFS(fstest.MapFS{"a.wav": {Data: wav}, "a.txt": {Data: []byte("текст\n")}})
	if err != nil || m["a"] == nil || m["a"].Text() != "текст" {
		t.Errorf("a complete voice: %v, %v", m, err)
	}
}
