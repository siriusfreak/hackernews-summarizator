package research

import (
	"testing"

	"hackernews-summarizator/internal/digest"
	"hackernews-summarizator/internal/publisher/telegram"
	"hackernews-summarizator/internal/store/postgres"
)

// The parts cmd/summarizator wires the service from provide everything the
// package asks for.
var (
	_ RequestStore = (*postgres.Store)(nil)
	_ QueueStore   = (*postgres.Store)(nil)
	_ StoryReader  = (*postgres.Store)(nil)
	_ Generator    = (*digest.Generator)(nil)
	_ ButtonEditor = (*telegram.Client)(nil)
)

// The worker turns the post's button into a link when the deep dive is out,
// and the bot re-applies the link on a later press with telegram's label.
// Two different labels would flip the button back and forth.
func TestButtonTextMatchesTelegram(t *testing.T) {
	if ButtonText != telegram.ResearchLinkText {
		t.Fatalf("research.ButtonText %q != telegram.ResearchLinkText %q", ButtonText, telegram.ResearchLinkText)
	}
}
