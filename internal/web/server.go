// Package web serves the site: a JSON API over the stored summaries and
// digests, plus the compiled React bundle embedded into the binary.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"hackernews-summarizator/internal/domain"
)

// Store is the read side the site needs.
type Store interface {
	ListDigests(ctx context.Context, limit, offset int) ([]domain.Digest, int, error)
	DigestBySlug(ctx context.Context, slug string) (domain.Digest, *domain.DigestRef, *domain.DigestRef, error)
	ListStories(ctx context.Context, f domain.StoryFilter) ([]domain.Summary, int, error)
	StoryByID(ctx context.Context, source, externalID string) (domain.Summary, error)
	TopTags(ctx context.Context, limit int) ([]domain.TagCount, error)
	// DigestPodcast reports the digest's episode; ok is true only once an MP3
	// was rendered.
	DigestPodcast(ctx context.Context, digestID int64) (domain.Podcast, bool, error)
}

// Research is the deep-dive service as the site sees it: Request records a
// request (a DB write; the research runs in its own worker), Status reads the
// current one for a story.
type Research interface {
	Request(ctx context.Context, source, id, via string, requesterID int64) (domain.ResearchRequest, domain.ResearchOutcome, error)
	Status(ctx context.Context, source, id string) (domain.ResearchRequest, bool, error)
}

type Server struct {
	store Store
	// research is nil when the feature is off: POST .../research answers 503
	// and a story's "research" is null.
	research Research
	assets   fs.FS
	baseURL  string
	// podcastDir holds the rendered MP3s; "" turns the /podcasts route and the
	// digest's "podcast" field off.
	podcastDir string
	logger     *slog.Logger
}

// NewServer builds the site. research may be nil to turn the deep dives off
// (see researchEnabled for a service that is present but switched off).
func NewServer(st Store, research Research, assets fs.FS, baseURL, podcastDir string, logger *slog.Logger) *Server {
	return &Server{store: st, research: research, assets: assets, baseURL: baseURL, podcastDir: podcastDir, logger: logger}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/digests", s.listDigests)
	mux.HandleFunc("GET /api/digests/{slug}", s.getDigest)
	mux.HandleFunc("GET /api/stories", s.listStories)
	mux.HandleFunc("GET /api/stories/{source}/{id}", s.getStory)
	mux.HandleFunc("POST /api/stories/{source}/{id}/research", s.requestResearch)
	// Any other method gets a JSON 405 here instead of falling through to
	// the SPA's "/" and answering an API call with index.html.
	mux.HandleFunc("/api/stories/{source}/{id}/research", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "разбор заказывается POST-запросом"})
	})
	mux.HandleFunc("GET /api/tags", s.listTags)
	if s.podcastDir != "" {
		// Both patterns are more specific than "/", so an episode (or a 404 for
		// a bad name) never falls through to the SPA's index.html — an <audio>
		// element fed HTML just shows a broken player.
		mux.HandleFunc("GET /podcasts/{file}", s.getPodcast)
		mux.HandleFunc("GET /podcasts/", http.NotFound)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	if s.assets != nil {
		mux.Handle("/", s.spa())
	}
	return logRequests(s.logger, mux)
}

// spa serves the built bundle and falls back to index.html so client-side
// routes survive a page reload or a link shared from Telegram.
func (s *Server) spa() http.Handler {
	files := http.FileServer(http.FS(s.assets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			p = "index.html"
		}
		if _, err := fs.Stat(s.assets, p); err != nil {
			// Unknown path: hand it to the SPA router rather than 404-ing.
			index, err := fs.ReadFile(s.assets, "index.html")
			if err != nil {
				http.Error(w, "ui not built", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = w.Write(s.withMeta(r, index))
			return
		}
		if p == "index.html" {
			index, err := fs.ReadFile(s.assets, "index.html")
			if err == nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				_, _ = w.Write(s.withMeta(r, index))
				return
			}
		}
		if strings.HasPrefix(p, "assets/") {
			// Vite fingerprints these filenames, so they can be cached hard.
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})
}

// --- handlers ---

func (s *Server) listDigests(w http.ResponseWriter, r *http.Request) {
	limit := intParam(r, "limit", 20, 1, 100)
	offset := intParam(r, "offset", 0, 0, 1<<30)

	items, total, err := s.store.ListDigests(r.Context(), limit, offset)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "не удалось загрузить дайджесты", err)
		return
	}

	out := make([]digestListItem, 0, len(items))
	for _, d := range items {
		out = append(out, digestListItem{
			ID:          d.ID,
			Slug:        d.Slug,
			Title:       d.Title,
			PublishedAt: d.PublishedAt,
			PeriodStart: d.PeriodStart,
			PeriodEnd:   d.PeriodEnd,
			Preview:     preview(d.Article, 240),
		})
	}
	writeJSON(w, http.StatusOK, listResponse[digestListItem]{Items: out, Total: total})
}

func (s *Server) getDigest(w http.ResponseWriter, r *http.Request) {
	d, prev, next, err := s.store.DigestBySlug(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "дайджест не найден", err)
		return
	}
	kind := d.Kind
	if kind == "" {
		kind = domain.DigestDaily
	}
	writeJSON(w, http.StatusOK, digestDetail{
		ID:          d.ID,
		Slug:        d.Slug,
		Kind:        kind,
		Title:       d.Title,
		PublishedAt: d.PublishedAt,
		PeriodStart: d.PeriodStart,
		PeriodEnd:   d.PeriodEnd,
		Article:     d.Article,
		Sources:     toLinks(d.Sources),
		Prev:        toRef(prev),
		Next:        toRef(next),
		Podcast:     s.podcastFor(r.Context(), d.ID),
		Story:       s.storyRefFor(r.Context(), d),
	})
}

// storyRefFor names the story a deep dive is about, so its page can link
// back. The title is decoration: when the lookup fails the link still works,
// so the ref is returned without it instead of failing the article.
func (s *Server) storyRefFor(ctx context.Context, d domain.Digest) *storyRef {
	if !d.IsStory() || d.StorySource == "" || d.StoryExternalID == "" {
		return nil
	}
	ref := &storyRef{Source: d.StorySource, ExternalID: d.StoryExternalID}
	m, err := s.store.StoryByID(ctx, d.StorySource, d.StoryExternalID)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.Warn("web: story of a deep dive not found", "digest_id", d.ID,
				"source", d.StorySource, "id", d.StoryExternalID, "err", err)
		}
		return ref
	}
	ref.Title = m.Title
	return ref
}

// podcastFor describes the digest's episode for the page, or nil when there is
// none to play. The article is the page's point, so a podcast lookup failure
// only hides the player instead of failing the response.
func (s *Server) podcastFor(ctx context.Context, digestID int64) *podcast {
	if s.podcastDir == "" {
		return nil
	}
	p, ok, err := s.store.DigestPodcast(ctx, digestID)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.Warn("web: podcast lookup failed", "digest_id", digestID, "err", err)
		}
		return nil
	}
	if !ok || p.FileName == "" {
		return nil
	}
	// Advertise only what /podcasts will actually serve: a row can outlive its
	// file (a lost volume, a local run against the production database).
	f, info, err := s.openPodcast(p.FileName)
	if err != nil {
		s.logger.Warn("web: podcast file unavailable", "digest_id", digestID, "file", p.FileName, "err", err)
		return nil
	}
	_ = f.Close()

	size := p.SizeBytes
	if size <= 0 {
		size = info.Size()
	}
	return &podcast{
		URL:         "/podcasts/" + p.FileName,
		DurationSec: p.DurationSec,
		SizeBytes:   size,
	}
}

// podcastFileRe is the only shape of name the worker writes
// ("hn-digest-<slug>.mp3"). Matching it before touching the disk rules out
// traversal ("..", "/", "%2F" after unescaping) and hidden or temp files.
var podcastFileRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.mp3$`)

// getPodcast streams one episode. http.ServeContent answers Range requests,
// which the browser's player needs to seek and Safari needs to play at all.
func (s *Server) getPodcast(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	f, info, err := s.openPodcast(name)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.logger.Warn("web: podcast open failed", "file", name, "err", err)
		}
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "audio/mpeg")
	// Episodes never change once written; a day of caching spares the pod
	// re-sending megabytes on every replay without pinning a file forever.
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, name, info.ModTime(), f)
}

// openPodcast opens a validated episode name inside podcastDir. os.OpenInRoot
// also refuses symlinks that lead out of the directory. Any rejection wraps
// fs.ErrNotExist so callers answer 404 without logging noise.
func (s *Server) openPodcast(name string) (*os.File, fs.FileInfo, error) {
	if !podcastFileRe.MatchString(name) {
		return nil, nil, fmt.Errorf("podcast name %q: %w", name, fs.ErrNotExist)
	}
	f, err := os.OpenInRoot(s.podcastDir, name)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("podcast %q is not a regular file: %w", name, fs.ErrNotExist)
	}
	return f, info, nil
}

func (s *Server) listStories(w http.ResponseWriter, r *http.Request) {
	f := domain.StoryFilter{
		Tag:    strings.TrimSpace(r.URL.Query().Get("tag")),
		Query:  strings.TrimSpace(r.URL.Query().Get("q")),
		Limit:  intParam(r, "limit", 20, 1, 100),
		Offset: intParam(r, "offset", 0, 0, 1<<30),
	}

	items, total, err := s.store.ListStories(r.Context(), f)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "не удалось загрузить материалы", err)
		return
	}

	out := make([]storyItem, 0, len(items))
	for _, m := range items {
		out = append(out, toStory(m))
	}
	writeJSON(w, http.StatusOK, listResponse[storyItem]{Items: out, Total: total})
}

func (s *Server) getStory(w http.ResponseWriter, r *http.Request) {
	m, err := s.store.StoryByID(r.Context(), r.PathValue("source"), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "материал не найден", err)
		return
	}
	writeJSON(w, http.StatusOK, storyDetail{
		storyItem:       toStory(m),
		Research:        s.researchFor(r.Context(), m.SourceName, m.StoryID),
		ResearchEnabled: s.researchEnabled(),
	})
}

// researchEnabled says whether the page should offer the order button. A
// service that reports Enabled() (research.Service does) is asked: switched
// off, it still answers Status, so the deep dives written before stay linked,
// while a button would only earn a 503.
func (s *Server) researchEnabled() bool {
	if s.research == nil {
		return false
	}
	if e, ok := s.research.(interface{ Enabled() bool }); ok {
		return e.Enabled()
	}
	return true
}

// researchFor is the story's research request for the page, or nil when
// there is none. Like the podcast, it is an extra: a failed lookup shows the
// "order" button (a press then reports the real state) instead of failing
// the story.
func (s *Server) researchFor(ctx context.Context, source, id string) *researchState {
	if s.research == nil {
		return nil
	}
	req, ok, err := s.research.Status(ctx, source, id)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.logger.Warn("web: research lookup failed", "source", source, "id", id, "err", err)
		}
		return nil
	}
	if !ok {
		return nil
	}
	return toResearchState(req)
}

// Messages for the research endpoint's refusals. The site shows them as is,
// so they are sentences, not log lines.
const (
	msgResearchLimited  = "На сегодня лимит разборов исчерпан — попробуйте завтра."
	msgResearchDisabled = "Разборы сейчас выключены."
	msgResearchFailed   = "Не получилось принять заявку — попробуйте чуть позже."
	msgResearchForeign  = "Разбор заказывается со страницы материала."
)

// requestResearch orders a deep dive of a story from the site. The call is a
// DB write; the page then polls GET /api/stories/{source}/{id} for progress.
// A request from the site carries no user: the site's own daily cap and the
// global one apply to it (see research.Service.Request). A POST another
// site's page made the visitor's browser send is refused (crossSite).
func (s *Server) requestResearch(w http.ResponseWriter, r *http.Request) {
	source, id := r.PathValue("source"), r.PathValue("id")
	if s.research == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": msgResearchDisabled})
		return
	}
	if s.crossSite(r) {
		s.logger.Warn("web: cross-site research request refused", "source", source, "id", id,
			"origin", r.Header.Get("Origin"), "sec_fetch_site", r.Header.Get("Sec-Fetch-Site"))
		writeJSON(w, http.StatusForbidden, map[string]string{"error": msgResearchForeign})
		return
	}
	req, outcome, err := s.research.Request(r.Context(), source, id, domain.ResearchViaSite, 0)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, msgResearchFailed, err)
		return
	}
	s.logger.Info("web: research requested", "source", source, "id", id, "outcome", outcome.String(), "status", req.Status)

	switch outcome {
	case domain.ResearchCreated:
		writeJSON(w, http.StatusAccepted, researchResponse{Research: toResearchState(req)})
	case domain.ResearchExisting:
		if req.Status == domain.ResearchDone && req.DigestSlug == "" {
			// The page needs the slug to link the article; Status joins it
			// in, the request's own answer may not.
			if st, ok, err := s.research.Status(r.Context(), source, id); err == nil && ok {
				req = st
			}
		}
		writeJSON(w, http.StatusOK, researchResponse{Research: toResearchState(req)})
	case domain.ResearchLimited, domain.ResearchUserLimited:
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": msgResearchLimited})
	case domain.ResearchUnknownStory:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "материал не найден"})
	case domain.ResearchDisabled:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": msgResearchDisabled})
	default:
		s.fail(w, r, http.StatusInternalServerError, msgResearchFailed, fmt.Errorf("unexpected research outcome %s", outcome))
	}
}

// crossSite reports a request sent by a browser on behalf of another site's
// page. The research POST needs no body, so it is a CORS "simple request"
// that any page can make its visitors' browsers send without a preflight,
// spending the site's research budget in their name. Browsers mark such
// requests: Sec-Fetch-Site is "same-origin" only for the site's own pages
// (the Vite dev proxy included), and Origin names the page that sent it.
// A request with neither (curl, a script) is not a browser's and passes:
// the caps, not this check, bound what it can do.
func (s *Server) crossSite(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site != "same-origin"
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		return !strings.EqualFold(strings.TrimRight(origin, "/"), s.siteBaseURL(r))
	}
	return false
}

func (s *Server) listTags(w http.ResponseWriter, r *http.Request) {
	tags, err := s.store.TopTags(r.Context(), intParam(r, "limit", 40, 1, 200))
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "не удалось загрузить теги", err)
		return
	}
	out := make([]tagItem, 0, len(tags))
	for _, t := range tags {
		out = append(out, tagItem{Tag: t.Tag, Count: t.Count})
	}
	writeJSON(w, http.StatusOK, listResponse[tagItem]{Items: out, Total: len(out)})
}

// --- wire types (the contract in web/API.md) ---

type listResponse[T any] struct {
	Items []T `json:"items"`
	Total int `json:"total"`
}

type digestListItem struct {
	ID          int64     `json:"id"`
	Slug        string    `json:"slug"`
	Title       string    `json:"title"`
	PublishedAt time.Time `json:"publishedAt"`
	PeriodStart time.Time `json:"periodStart"`
	PeriodEnd   time.Time `json:"periodEnd"`
	Preview     string    `json:"preview"`
}

type digestDetail struct {
	ID          int64     `json:"id"`
	Slug        string    `json:"slug"`
	Kind        string    `json:"kind"` // "daily" | "story"
	Title       string    `json:"title"`
	PublishedAt time.Time `json:"publishedAt"`
	PeriodStart time.Time `json:"periodStart"`
	PeriodEnd   time.Time `json:"periodEnd"`
	Article     string    `json:"article"`
	Sources     []link    `json:"sources"`
	Prev        *ref      `json:"prev"`
	Next        *ref      `json:"next"`
	Podcast     *podcast  `json:"podcast"`
	// Story is the story a "story" digest (a deep dive) is about; null for
	// a daily digest.
	Story *storyRef `json:"story"`
}

type storyRef struct {
	Source     string `json:"source"`
	ExternalID string `json:"externalId"`
	Title      string `json:"title"`
}

// storyDetail is GET /api/stories/{source}/{id}: the list item plus the
// research state, which the list leaves out (one lookup per row).
type storyDetail struct {
	storyItem
	Research *researchState `json:"research"`
	// ResearchEnabled lets the page hide the "order" button when the
	// feature is off instead of offering a press that can only fail.
	ResearchEnabled bool `json:"researchEnabled"`
}

type researchState struct {
	Status      string    `json:"status"`     // queued | running | done | failed
	DigestSlug  string    `json:"digestSlug"` // "" until done
	RequestedAt time.Time `json:"requestedAt"`
}

type researchResponse struct {
	Research *researchState `json:"research"`
}

func toResearchState(r domain.ResearchRequest) *researchState {
	return &researchState{Status: r.Status, DigestSlug: r.DigestSlug, RequestedAt: r.RequestedAt}
}

type podcast struct {
	URL         string `json:"url"`
	DurationSec int    `json:"durationSec"`
	SizeBytes   int64  `json:"sizeBytes"`
}

type link struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

type ref struct {
	Slug  string `json:"slug"`
	Title string `json:"title"`
}

type storyItem struct {
	ID          string    `json:"id"`
	Source      string    `json:"source"`
	ExternalID  string    `json:"externalId"`
	Title       string    `json:"title"`
	ArticleURL  string    `json:"articleUrl"`
	DiscussURL  string    `json:"discussUrl"`
	TLDR        string    `json:"tldr"`
	Summary     string    `json:"summary"`
	Tags        []string  `json:"tags"`
	Score       int       `json:"score"`
	NumComments int       `json:"numComments"`
	PublishedAt time.Time `json:"publishedAt"`
}

type tagItem struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

func toStory(m domain.Summary) storyItem {
	tags := m.Tags
	if tags == nil {
		tags = []string{}
	}
	return storyItem{
		ID:          m.SourceName + ":" + m.StoryID,
		Source:      m.SourceName,
		ExternalID:  m.StoryID,
		Title:       m.Title,
		ArticleURL:  m.ArticleURL,
		DiscussURL:  m.DiscussURL,
		TLDR:        tldr(m.Text),
		Summary:     m.Text,
		Tags:        tags,
		Score:       m.Score,
		NumComments: m.NumComments,
		PublishedAt: m.GeneratedAt,
	}
}

func toLinks(in []domain.RelatedLink) []link {
	out := make([]link, 0, len(in))
	for _, l := range in {
		out = append(out, link{Title: l.Title, URL: l.URL})
	}
	return out
}

func toRef(r *domain.DigestRef) *ref {
	if r == nil {
		return nil
	}
	return &ref{Slug: r.Slug, Title: r.Title}
}

// --- helpers ---

// tldr pulls the summary's opening line, dropping the "TL;DR:" label the
// writing prompt asks for.
func tldr(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if i := strings.Index(strings.ToUpper(line), "TL;DR"); i == 0 {
			line = strings.TrimSpace(strings.TrimLeft(line[len("TL;DR"):], " :—-"))
		}
		return line
	}
	return ""
}

// preview returns the opening prose of an article, skipping headings.
func preview(article string, max int) string {
	var b strings.Builder
	for _, line := range strings.Split(article, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "##") {
			continue
		}
		b.WriteString(line)
		if b.Len() >= max {
			break
		}
		b.WriteString(" ")
	}
	return truncateRunes(strings.TrimSpace(b.String()), max)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max])) + "…"
}

func intParam(r *http.Request, name string, def, min, max int) int {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, code int, msg string, err error) {
	if code >= 500 || !errors.Is(err, context.Canceled) {
		s.logger.Warn("web: request failed", "path", r.URL.Path, "code", code, "err", err)
	}
	writeJSON(w, code, map[string]string{"error": msg})
}

func logRequests(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			logger.Debug("web: request", "method", r.Method, "path", r.URL.Path, "took", time.Since(start))
		}
	})
}
