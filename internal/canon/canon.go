// Package canon reduces an article's URL to the key that finds the same
// article posted to other sources: Hacker News, Lobsters and a blog's own
// feed each link it a little differently.
package canon

import (
	"net/url"
	"regexp"
	"strings"
)

// trackingParams are query parameters that never change the page.
var trackingParams = map[string]bool{
	"ref": true, "ref_src": true, "ref_url": true, "source": true, "src": true,
	"fbclid": true, "gclid": true, "mc_cid": true, "mc_eid": true, "igshid": true,
	"si": true, "s": false, "share": true, "trk": true, "cmpid": true, "campaign": true,
	"_hsenc": true, "_hsmi": true, "mkt_tok": true, "yclid": true, "spm": true,
}

var arxivRE = regexp.MustCompile(`^/(?:abs|pdf|html)/([0-9]{4}\.[0-9]{4,5})(?:v[0-9]+)?(?:\.pdf)?/?$`)

// URL returns the key of raw: no scheme, host lowercased without "www."
// or "m.", no fragment, no tracking parameters, the rest of the query
// sorted, no trailing slash or index page. arXiv abs/pdf/html links of one
// paper, any version, become "arxiv.org/abs/<id>"; a Hugging Face paper page
// becomes that too. "" for anything that is not an http(s) link.
func URL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	host = strings.TrimPrefix(host, "m.")
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		host += ":" + p
	}
	path := u.EscapedPath()

	switch host {
	case "arxiv.org", "export.arxiv.org":
		if m := arxivRE.FindStringSubmatch(path); m != nil {
			return "arxiv.org/abs/" + m[1]
		}
	case "huggingface.co":
		if id, ok := strings.CutPrefix(path, "/papers/"); ok && arxivRE.MatchString("/abs/"+strings.Trim(id, "/")) {
			return "arxiv.org/abs/" + strings.Trim(id, "/")
		}
	case "youtu.be":
		if id := strings.Trim(path, "/"); id != "" {
			return "youtube.com/watch?v=" + id
		}
	case "twitter.com", "mobile.twitter.com":
		host = "x.com"
	}

	for _, idx := range []string{"/index.html", "/index.htm", "/index.php"} {
		path = strings.TrimSuffix(path, idx)
	}
	path = strings.TrimRight(path, "/")

	q := u.Query()
	for k := range q {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "utm_") || trackingParams[lk] {
			q.Del(k)
		}
	}
	out := host + path
	if enc := q.Encode(); enc != "" { // Encode sorts by key
		out += "?" + enc
	}
	return out
}
