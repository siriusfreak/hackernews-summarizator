// Package voices holds the reference recordings a host's voice is cloned
// from, embedded in the binary, and resolves the PODCAST_VOICES entries that
// name them.
//
// An entry is either a voice the TTS server offers ("albus865", "vivian") or
// "ref:<name>", one of the recordings here: <name>.wav (16-bit PCM, 1–30 s)
// and <name>.txt (its exact transcript). The Russian TTS clones a reference
// per request; see README.md for where each recording comes from and its
// licence.
package voices

import (
	"embed"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"

	"hackernews-summarizator/internal/tts"
)

// Prefix marks a PODCAST_VOICES entry that names an embedded reference.
const Prefix = "ref:"

//go:embed *.wav *.txt
var files embed.FS

var (
	loadOnce sync.Once
	refs     map[string]*tts.Reference
	loadErr  error
)

// load reads every embedded reference once: each tts.Reference carries a
// ~0.5 MB data URL, built a single time and shared by every request (the
// server caches the decoded audio by that exact string).
func load() (map[string]*tts.Reference, error) {
	loadOnce.Do(func() { refs, loadErr = loadFS(files) })
	return refs, loadErr
}

func loadFS(fsys fs.FS) (map[string]*tts.Reference, error) {
	wavs, err := fs.Glob(fsys, "*.wav")
	if err != nil {
		return nil, err
	}
	out := make(map[string]*tts.Reference, len(wavs))
	for _, w := range wavs {
		name := strings.TrimSuffix(w, path.Ext(w))
		wav, err := fs.ReadFile(fsys, w)
		if err != nil {
			return nil, fmt.Errorf("voice %s: %w", name, err)
		}
		text, err := fs.ReadFile(fsys, name+".txt")
		if err != nil {
			return nil, fmt.Errorf("voice %s: no transcript: %w", name, err)
		}
		ref, err := tts.NewReference(wav, string(text))
		if err != nil {
			return nil, fmt.Errorf("voice %s: %w", name, err)
		}
		out[name] = ref
	}
	txts, err := fs.Glob(fsys, "*.txt")
	if err != nil {
		return nil, err
	}
	for _, t := range txts {
		if _, ok := out[strings.TrimSuffix(t, path.Ext(t))]; !ok {
			return nil, fmt.Errorf("voice transcript %s has no recording", t)
		}
	}
	return out, nil
}

// Names lists the embedded references, sorted.
func Names() []string {
	m, _ := load()
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Parse resolves one PODCAST_VOICES entry: "ref:<name>" is the embedded
// reference <name>, cloned per request; anything else is a voice the TTS
// server offers under that name (whether it does is the renderer's
// preflight check, which asks the server).
func Parse(entry string) (tts.Voice, error) {
	entry = strings.TrimSpace(entry)
	name, isRef := strings.CutPrefix(entry, Prefix)
	if !isRef {
		if entry == "" {
			return tts.Voice{}, fmt.Errorf("empty voice")
		}
		return tts.ServerVoice(entry), nil
	}
	m, err := load()
	if err != nil {
		return tts.Voice{}, fmt.Errorf("embedded voices: %w", err)
	}
	ref, ok := m[name]
	if !ok {
		return tts.Voice{}, fmt.Errorf("no embedded reference voice %q (have: %s)", name, strings.Join(Names(), ", "))
	}
	return tts.Voice{Name: entry, Ref: ref}, nil
}
