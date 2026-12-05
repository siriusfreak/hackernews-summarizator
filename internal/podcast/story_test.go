package podcast

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hackernews-summarizator/internal/domain"
)

// The daily opening's step 2 as it was measured in r4; moving it into the
// framing must not change a byte of the daily prompt.
const dailyOpeningStep = "2. Then A sets up what today is about, using the INTRO above: what ties the topics together, and one sentence per topic, in order, so the listener knows what is coming. B reacts to the topics with short remarks, not questions: every question asked here would have to be answered here. NO figures and no details in the opening: every topic gets its own part later, and anything said here would be repeated there.\n3. The last turn is B's"

func TestFramingFor(t *testing.T) {
	for _, kind := range []string{"", domain.DigestDaily, "unknown"} {
		if got := FramingFor(kind); got.SignoffNote != DailyFraming.SignoffNote || got.Label != "" {
			t.Errorf("FramingFor(%q) is not the daily framing", kind)
		}
	}
	if got := FramingFor(domain.DigestStory); got.Label != StoryFraming.Label || got.SignoffNote != StoryFraming.SignoffNote {
		t.Error("FramingFor(story) is not the story framing")
	}
}

func TestStoryFramingHasNoSchedule(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	for _, at := range []time.Time{
		time.Date(2026, 9, 29, 4, 5, 0, 0, time.UTC),
		time.Date(2026, 9, 29, 18, 8, 40, 0, time.UTC),
	} {
		if got := StoryFraming.EpisodeLabel(at, berlin); got != "разбор одной истории" {
			t.Errorf("label at %s: %q", at, got)
		}
		if got := StoryFraming.Farewell(at, berlin); got != neutralFarewell {
			t.Errorf("farewell at %s: %q", at, got)
		}
	}
	// Every piece of wording the hosts say must pass the speech gates.
	for _, spoken := range []string{StoryFraming.Label, StoryFraming.SignoffNote, StoryFraming.MissingOutro} {
		if v := hardViolations("Это " + spoken + "."); len(v) > 0 {
			t.Errorf("%q fails %v", spoken, v)
		}
	}
}

func TestOpeningSetups(t *testing.T) {
	for name, s := range map[string]string{"daily": DailyFraming.OpeningSetup, "story": StoryFraming.OpeningSetup} {
		if s == "" || strings.Contains(s, "{{") || strings.HasSuffix(s, "\n") || !strings.HasPrefix(s, "Then A ") {
			t.Errorf("%s opening setup = %q", name, s)
		}
	}
	if !strings.Contains(StoryFraming.OpeningSetup, "ONE story") {
		t.Error("the story opening does not introduce one story")
	}
	out, err := fillPrompt(scriptPrompts.opening, map[string]string{
		"HEADER": "h", "RULES": "r", "EPISODE_LABEL": "l", "OUTLINE": "o", "SHOW_NAME": "s", "ARTICLE_TITLE": "t",
		"INTRO_TEXT": "i", "TARGET_TURNS": "6 to 8", "NAMES": "", "OPENING_SETUP": DailyFraming.OpeningSetup,
	})
	if err != nil || !strings.Contains(out, dailyOpeningStep) {
		t.Errorf("the daily opening changed (%v):\n%s", err, out)
	}
}

func TestFramingCaption(t *testing.T) {
	d := 812 * time.Second
	want := "<b>Подкаст: T &amp; U</b>\nМарина и Олег обсуждают выпуск, 14 мин.\n\n<a href=\"https://x/y?a=1&amp;b=2\">Текст выпуска →</a>"
	if got := EpisodeCaption("T & U", "https://x/y?a=1&b=2", workerShow, d); got != want {
		t.Errorf("daily caption\n%q\nwant\n%q", got, want)
	}
	if got := (Framing{}).Caption("T & U", "https://x/y?a=1&b=2", workerShow, d); got != want {
		t.Errorf("a framing without caption words must fall back to the daily ones: %q", got)
	}
	want = "<b>Подкаст: T</b>\nМарина и Олег разбирают историю, 14 мин.\n\n<a href=\"https://x\">Текст разбора →</a>"
	if got := StoryFraming.Caption("T", "https://x", workerShow, d); got != want {
		t.Errorf("story caption\n%q\nwant\n%q", got, want)
	}
}

// A deep dive gets the story wording in every prompt, and the sign-off
// fixes steer to the neutral farewell, whatever framing the writer was
// built with for the daily episodes.
func TestWriteStoryEpisode(t *testing.T) {
	sc := &scriptScenario{judgeCalls: map[string]int{}}
	writer := &scriptFakeLLM{name: "writer", reply: sc.writer}
	judge := &scriptFakeLLM{name: "judge", reply: sc.judge}
	w := NewWriter(writer, judge, scriptTestShow, "Russian", scriptTestLogger(), WithFraming(DailyFraming))
	d := scriptTestDigest()
	d.Kind = domain.DigestStory
	d.Slug = "story-hackernews-49883471"

	if got := w.EpisodeLabel(d); got != "разбор одной истории" {
		t.Errorf("label %q", got)
	}
	script, err := w.Write(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	text := script.String()
	for _, want := range []string{
		"Олег: Спасибо, что слушали, и до следующего выпуска.", // invented cadence replaced
		"Олег: Пока, Марина, до следующего выпуска.",           // bare goodbye extended
	} {
		if !strings.Contains(text, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if strings.Contains(text, "до завтрашнего утра") || strings.Contains(text, "через неделю") {
		t.Error("the story episode names a schedule")
	}

	opening := writer.promptsContaining("YOUR PART: the opening")
	if len(opening) != 1 {
		t.Fatalf("opening prompts = %d", len(opening))
	}
	for _, want := range []string{"Episode: разбор одной истории.", "2. " + StoryFraming.OpeningSetup + "\n3. The last turn",
		StoryFraming.OutlineNote} {
		if !strings.Contains(opening[0], want) {
			t.Errorf("opening prompt lacks %.80q", want)
		}
	}
	if strings.Contains(opening[0], "what today is about") || strings.Contains(opening[0], "вечерний выпуск") {
		t.Error("the story opening carries the daily wording")
	}
	closing := writer.promptsContaining("YOUR PART: the closing")[0]
	if !strings.Contains(closing, "one host says that "+StoryFraming.SignoffNote+", and in that same turn thanks the listeners") ||
		!strings.Contains(closing, "by name with «до следующего выпуска»") {
		t.Error("the closing prompt lacks the story sign-off or the neutral farewell")
	}
	// The example goodbye carries no thanks (both hosts used to copy it)
	// and names the other host from the show's settings.
	if !strings.Contains(closing, "for example «Было интересно, Олег, до следующего выпуска.»") ||
		strings.Contains(closing, "«Спасибо, что слушали, и") {
		t.Error("the closing prompt's example goodbye is wrong")
	}
	for _, p := range writer.promptsContaining("YOUR PART: the conversation about topic") {
		if !strings.Contains(p, "Episode: разбор одной истории.") {
			t.Error("a section prompt lacks the story label")
		}
	}
}

func storyWorkerDigest() domain.Digest {
	d := workerDigest()
	d.Kind = domain.DigestStory
	d.StorySource, d.StoryExternalID = "hackernews", "49883471"
	d.Slug = "story-hackernews-49883471"
	d.URL = "https://digest.example/digests/story-hackernews-49883471"
	d.Title = "Лаборатории под присягой"
	return d
}

func TestWorkerPostsAStoryUnderItsAnnouncement(t *testing.T) {
	d := storyWorkerDigest()
	rig := newWorkerRig(t, d)
	rig.w.drain(context.Background())

	if rig.pub.calls() != 1 {
		t.Fatalf("SendAudio called %d times", rig.pub.calls())
	}
	a := rig.pub.sent[0]
	want := "<b>Подкаст: Лаборатории под присягой</b>\nМарина и Олег разбирают историю, 14 мин.\n\n" +
		"<a href=\"https://digest.example/digests/story-hackernews-49883471\">Текст разбора →</a>"
	if a.Caption != want || a.ReplyTo != 777 || a.FileName != "hn-digest-story-hackernews-49883471.mp3" {
		t.Errorf("audio caption %q reply %d file %s", a.Caption, a.ReplyTo, a.FileName)
	}
	if row := rig.store.row(d.ID).p; row.Status != domain.PodcastPublished || row.TelegramMsgID != 9001 {
		t.Errorf("row %+v", row)
	}
}

// A deep dive with no announcement (no channel post to reply to) is never
// posted standalone: its episode is recorded as published with no message,
// and the MP3 stays for the site's player.
func TestWorkerKeepsAStoryWithoutAnnouncementOnTheSite(t *testing.T) {
	d := storyWorkerDigest()
	d.AnnounceMessageID = 0
	rig := newWorkerRig(t, d)

	rig.w.drain(context.Background()) // inside the announcement grace
	if rig.produce.count() != 0 {
		t.Fatal("rendered before the announcement grace ran out")
	}
	rig.clock.Advance(defaultAnnounceGrace)
	rig.w.drain(context.Background())

	if rig.produce.count() != 1 || rig.pub.calls() != 0 {
		t.Fatalf("produce %d, SendAudio %d: want one render and no post", rig.produce.count(), rig.pub.calls())
	}
	if got, want := rig.store.statuses(), []string{"rendered", "published"}; !slices.Equal(got, want) {
		t.Errorf("saved statuses %v, want %v", got, want)
	}
	row := rig.store.row(d.ID).p
	if row.Status != domain.PodcastPublished || row.TelegramMsgID != 0 || row.FileName != "hn-digest-story-hackernews-49883471.mp3" ||
		row.DurationSec != 812 || row.LastError != "" {
		t.Errorf("row %+v", row)
	}
	if _, err := os.Stat(filepath.Join(rig.dir, row.FileName)); err != nil {
		t.Errorf("the site's MP3 is gone: %v", err)
	}
	rig.w.drain(context.Background())
	if rig.produce.count() != 1 || rig.pub.calls() != 0 {
		t.Error("a published site-only episode was worked on again")
	}
}
