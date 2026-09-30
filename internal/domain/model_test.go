package domain

import "testing"

func TestResearchOutcomeString(t *testing.T) {
	for o, want := range map[ResearchOutcome]string{
		ResearchCreated: "created", ResearchExisting: "existing", ResearchLimited: "limited",
		ResearchUserLimited: "user_limited", ResearchUnknownStory: "unknown_story",
		ResearchDisabled: "disabled", ResearchOutcome(99): "ResearchOutcome(99)",
	} {
		if got := o.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", int(o), got, want)
		}
	}
}

func TestDigestIsStory(t *testing.T) {
	for kind, want := range map[string]bool{"": false, DigestDaily: false, DigestStory: true} {
		if got := (Digest{Kind: kind}).IsStory(); got != want {
			t.Errorf("Kind %q: IsStory = %v, want %v", kind, got, want)
		}
	}
}
