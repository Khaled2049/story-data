package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/kh1011/novelsync-story-data/internal/store"
)

// viewerKey identifies who is counting a view, without storing who they are.
// A signed-in reader is their uid. Everyone else is a keyed hash of the client
// address: the same reader collides with themselves for the day, and the table
// never holds an address that could be read back out. The key is per-process
// and per-day, so the hashes are not stable enough to track anyone across
// deploys either.
func (s *Server) viewerKey(r *http.Request) string {
	if uid := s.optionalUser(r); uid != "" {
		return "u:" + uid
	}
	mac := hmac.New(sha256.New, s.viewSalt)
	mac.Write([]byte(clientIP(r)))
	return "a:" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// A discovery search term is a handful of words; anything longer is a pattern
// nobody typed, so it is rejected rather than sent to the database.
const maxPublicStorySearchLen = 100

func (s *Server) public(w http.ResponseWriter, r *http.Request) {
	p := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/public/"), "/"), "/")
	if len(p) == 1 && p[0] == "stories" {
		if r.Method != http.MethodGet {
			method(w)
			return
		}
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if r.URL.Query().Get("limit") != "" && (err != nil || limit < 1) {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		search := r.URL.Query().Get("q")
		if len(search) > maxPublicStorySearchLen {
			writeError(w, http.StatusBadRequest, "q must be at most 100 characters")
			return
		}
		tag := r.URL.Query().Get("tag")
		if len(tag) > maxPublicStorySearchLen {
			writeError(w, http.StatusBadRequest, "tag must be at most 100 characters")
			return
		}
		status := r.URL.Query().Get("status")
		if status != "" && !store.ValidCompletionStatus(status) {
			writeError(w, http.StatusBadRequest, "status must be ongoing or completed")
			return
		}
		x, err := s.store.ListPublicStories(r.Context(), store.PublicStoryFilter{
			Category: r.URL.Query().Get("category"),
			Search:   search,
			Tag:      tag,
			AuthorID: r.URL.Query().Get("author"),
			Status:   status,
		}, r.URL.Query().Get("cursor"), limit)
		respondCacheable(w, r, x, err, publicStoryListCacheControl)
		return
	}
	if len(p) == 1 && p[0] == "sitemap" {
		if r.Method != http.MethodGet {
			method(w)
			return
		}
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if r.URL.Query().Get("limit") != "" && (err != nil || limit < 1) {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		x, err := s.store.ListPublicSitemap(r.Context(), r.URL.Query().Get("cursor"), limit)
		respondCacheable(w, r, x, err, publicSitemapCacheControl)
		return
	}
	if len(p) < 2 || p[0] != "stories" || p[1] == "" {
		notFound(w)
		return
	}
	storyID := p[1]
	if _, err := uuid.Parse(storyID); err != nil {
		notFound(w)
		return
	}
	if len(p) == 2 && r.Method == http.MethodGet {
		x, err := s.store.GetPublicStory(r.Context(), storyID)
		respondCacheable(w, r, x, err, publicStoryDetailCacheControl)
		return
	}
	if len(p) == 3 && p[2] == "views" && r.Method == http.MethodPost {
		respond(w, nil, s.store.IncrementPublicStoryViews(r.Context(), storyID, s.viewerKey(r)))
		return
	}
	if len(p) == 3 && p[2] == "comments" && r.Method == http.MethodGet {
		x, err := s.store.ListPublicComments(r.Context(), storyID, s.optionalUser(r))
		respond(w, x, err)
		return
	}
	if len(p) >= 5 && p[2] == "chapters" && p[4] == "paragraph-comments" && r.Method == http.MethodGet {
		s.publicParagraphComments(w, r, storyID, p)
		return
	}
	if len(p) == 4 && p[2] == "chapters" && r.Method == http.MethodGet {
		if _, err := uuid.Parse(p[3]); err != nil {
			notFound(w)
			return
		}
		x, err := s.store.GetPublicChapter(r.Context(), storyID, p[3])
		respondCacheable(w, r, x, err, publicChapterCacheControl)
		return
	}
	notFound(w)
}

// Paragraph comment reads vary by viewer (likedByMe) and move with every new
// comment, so neither is cached.
func (s *Server) publicParagraphComments(w http.ResponseWriter, r *http.Request, storyID string, p []string) {
	if _, err := uuid.Parse(p[3]); err != nil {
		notFound(w)
		return
	}
	chapterID := p[3]
	if len(p) == 6 && p[5] == "summary" {
		x, err := s.store.GetParagraphCommentSummary(r.Context(), storyID, chapterID)
		respond(w, x, err)
		return
	}
	if len(p) != 5 {
		notFound(w)
		return
	}
	q := r.URL.Query()
	if q.Get("detached") == "true" {
		x, err := s.store.ListParagraphComments(r.Context(), storyID, chapterID, s.optionalUser(r), "", 0, true)
		respond(w, x, err)
		return
	}
	index, err := strconv.Atoi(q.Get("index"))
	if err != nil || index < 0 || q.Get("anchor") == "" {
		writeError(w, http.StatusBadRequest, "anchor and a non-negative index are required")
		return
	}
	x, err := s.store.ListParagraphComments(r.Context(), storyID, chapterID, s.optionalUser(r), q.Get("anchor"), index, false)
	respond(w, x, err)
}
