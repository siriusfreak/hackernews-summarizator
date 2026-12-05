// Package tglink builds Telegram deep links.
package tglink

import "net/url"

// InstantView wraps a page URL into a t.me/iv link so Telegram opens it with
// Instant View.
//
// A template made in the Instant View editor works for every reader as soon as
// it is addressed by its rhash — Telegram's approval queue only matters for
// bare links to the domain. Returns pageURL unchanged when no rhash is set, so
// posts stay valid before a template exists.
func InstantView(pageURL, rhash string) string {
	if rhash == "" || pageURL == "" {
		return pageURL
	}
	return "https://t.me/iv?url=" + url.QueryEscape(pageURL) + "&rhash=" + url.QueryEscape(rhash)
}

// PreviewAnchor returns an invisible link that makes Telegram build the message
// preview with Instant View, while the visible links stay ordinary URLs.
//
// Telegram previews the FIRST link in a message regardless of whether its text
// is visible, so anchoring a zero-width space to the t.me/iv address gives the
// Instant View card without showing a t.me link to the reader. Returns "" when
// no template hash is configured.
func PreviewAnchor(pageURL, rhash string) string {
	if rhash == "" || pageURL == "" {
		return ""
	}
	return `<a href="` + InstantView(pageURL, rhash) + `">​</a>`
}
