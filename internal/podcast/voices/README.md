# Reference voices

Recordings the Russian TTS (Qwen3-TTS 12Hz 1.7B Base + ru-stress LoRA, stack
`qwen3-tts-ru`) clones a host's voice from, per request: `ref_audio` (the WAV
as a data URL) plus `ref_text` (its exact transcript). They are embedded in the
binary; `PODCAST_VOICES` names one as `ref:<name>`, e.g.
`PODCAST_VOICES=albus865,ref:ruls-2826` (host A on the server's preset voice).

Each voice is `<name>.wav` (16-bit PCM, mono, 1–30 s of clean speech; 8–10 s
measured best, the 12.7–15.6 s references were slower and produced the only
broken renders) and `<name>.txt` (the exact transcript, UTF-8). The tests check
both.

## ruls-2826 (Олег, host B)

| | |
|---|---|
| Speaker | LibriVox reader **Chamberlain** (reader id 2826), male |
| Text | А. С. Пушкин, «Кавказский пленник», часть 2 — LibriVox book 2145 «Поэмы» (https://librivox.org/poemi-alexander-pushkin/) |
| Clip | Russian LibriSpeech (OpenSLR SLR96), test split, `2826/2145/poemi_09_pushkin_0043.wav` |
| File | 8.32 s, resampled 16 → 24 kHz mono s16 with soxr; 399,438 bytes, sha256 `ce0576a46ee5fdb74b431adea45862e083840c73cfde183e4726d3a3d94728c6` |
| Transcript | «Но кто ж она, Твоя прекрасная подруга? Ты любишь, русский? ты любим? Понятны мне твои страданья.» |
| Licence | Public domain in the USA: LibriVox recordings are dedicated to the public domain, and the dataset's README states "The Russian LibriSpeech (RuLS) dataset is Public Domain in the USA" (NVIDIA, 2020). |

Why this reader and clip (measured 2026-09-30/10-01, 1,350 renders of 25 real
Олег lines plus 1,771 calibration requests; `scratchpad/ru/voice`,
`scratchpad/ru/measure`):

- whisper CER as low as the preset albus865's (2.2% vs 1.3% over all lines,
  within whisper noise), 0 takes failing the renderer's QA in 75;
- the most consistent voice tested (ECAPA consistency 0.775, F0 spread 1.17
  semitones per line), speaking rate 15.1–15.6 runes/s next to Марина's 16.0;
- clearly male and far from Марина (median F0 150 vs 271 Hz, 10 semitones;
  embedding centroids at cosine 0.28) — though now and then a whole take
  drifts up toward her register (1 of 40 lines in the 2026-09-29 episode, at
  211 Hz, its embedding almost as close to Марина as to Олег); the renderer's
  pitch check (`reasonVoice`, a 200 Hz ceiling in `qaRussian`) retries such a
  take;
- output noise floor about −55 dBFS, so the −45 dBFS silence trim still works
  (reader 4372's −44 dB hiss defeated it);
- the clip is questions, which suits a host who mostly asks them, and is the
  shortest good one: about +6% latency over the preset voice.

Runner-ups, if this one ever has to go: clip `poemi_09_pushkin_0047` of the
same reader (10.0 s, statistically tied), reader 4471 «Create»
`poemi_10_pushkin_0019` (equal CER, less consistent, duller).
