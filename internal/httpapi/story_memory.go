package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/kh1011/novelsync-story-data/internal/store"
)

func (s *Server) storyMemory(w http.ResponseWriter, r *http.Request, uid, storyID string, p []string) {
	w.Header().Set("Cache-Control", "no-store")
	if len(p) != 2 {
		notFound(w)
		return
	}
	switch r.Method {
	case http.MethodGet:
		x, err := s.store.GetStoryMemory(r.Context(), storyID, uid)
		respond(w, x, err)
	case http.MethodPut:
		rev, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get("If-Match")), 10, 64)
		if err != nil || rev < 0 {
			writeError(w, http.StatusPreconditionRequired, "If-Match must be a nonnegative memory revision")
			return
		}
		var in store.StoryMemoryInput
		if !decode(w, r, &in) {
			return
		}
		x, err := s.store.PutStoryMemory(r.Context(), storyID, uid, rev, in)
		respond(w, x, err)
	default:
		method(w)
	}
}
