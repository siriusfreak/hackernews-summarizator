package canon

import "testing"

func TestURL(t *testing.T) {
	same := [][]string{
		{"https://www.example.com/post/", "http://example.com/post", "https://example.com/post?utm_source=hn&utm_medium=x#c", "https://EXAMPLE.com/post/index.html"},
		{"https://arxiv.org/abs/2511.01234", "https://arxiv.org/pdf/2511.01234v2", "https://arxiv.org/pdf/2511.01234v1.pdf", "https://huggingface.co/papers/2511.01234"},
		{"https://youtu.be/abc", "https://www.youtube.com/watch?v=abc"},
		{"https://example.com/a?b=2&a=1", "https://example.com/a?a=1&b=2&ref=lobsters"},
	}
	for _, group := range same {
		want := URL(group[0])
		if want == "" {
			t.Fatalf("URL(%q) is empty", group[0])
		}
		for _, u := range group[1:] {
			if got := URL(u); got != want {
				t.Errorf("URL(%q) = %q, want %q (as %q)", u, got, want, group[0])
			}
		}
	}
	if URL("https://example.com/a") == URL("https://example.com/b") {
		t.Error("different pages share a key")
	}
	if URL("https://example.com/?id=1") == URL("https://example.com/?id=2") {
		t.Error("a meaningful query parameter was dropped")
	}
	for _, bad := range []string{"", "item?id=1", "mailto:x@y", "ftp://x/y"} {
		if got := URL(bad); got != "" {
			t.Errorf("URL(%q) = %q, want empty", bad, got)
		}
	}
}
