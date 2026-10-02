package tavily

import (
	"strings"
	"testing"
)

func TestFirstHeading(t *testing.T) {
	cases := []struct{ name, md, want string }{
		{"after navigation", "[Skip](#content)\n\n## Menu\n\n# It's [Time](https://x.example) to **Investigate**\n\nText.", "It's Time to Investigate"},
		{"none", "Just text.\n\n## Only a subheading", ""},
		{"too deep in the page", strings.Repeat("line\n", 100) + "# Late heading", ""},
		{"empty heading skipped", "# \n#   **  **\n# Real", "Real"},
	}
	for _, c := range cases {
		if got := firstHeading(c.md); got != c.want {
			t.Errorf("%s: firstHeading = %q, want %q", c.name, got, c.want)
		}
	}
}
