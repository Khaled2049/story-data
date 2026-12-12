package httpapi

import (
	"net/http"
	"strings"

	"github.com/kh1011/novelsync-story-data/internal/store"
)

// GET /v1/reviews?story=... and/or reviewer=...
// POST /v1/reviews/story/{story} creates the viewer's review. PUT edits it.
func (s *Server) reviews(w http.ResponseWriter, r *http.Request) {
	admin := strings.HasPrefix(r.URL.Path, "/v1/admin/")
	prefix := "/v1/reviews"
	if admin {
		prefix = "/v1/admin/reviews"
	}
	p := strings.Split(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, prefix), "/"), "/")
	q := r.URL.Query()
	w.Header().Set("Cache-Control", "no-store")
	if !admin && r.Method == http.MethodGet && len(p) == 1 && p[0] == "" {
		story := q.Get("story")
		if story != "" && !uuidPath(w, story) {
			return
		}
		page, err := s.store.ListReviews(r.Context(), story, q.Get("reviewer"), "", q.Get("cursor"))
		respond(w, page, err)
		return
	}
	if !admin && len(p) == 2 && p[0] == "story" {
		if !uuidPath(w, p[1]) {
			return
		}
		uid, ok := s.user(w, r)
		if !ok {
			return
		}
		var rev int64
		if r.Method == http.MethodPut {
			rev, ok = revision(w, r)
			if !ok {
				return
			}
		} else if r.Method != http.MethodPost {
			method(w)
			return
		}
		var in store.ReviewInput
		if !decode(w, r, &in) {
			return
		}
		respond(w, nil, s.store.SaveReview(r.Context(), p[1], uid, rev, in))
		return
	}
	if !uuidPath(w, p[0]) {
		return
	}
	if !admin && len(p) == 2 && p[1] == "replies" {
		switch r.Method {
		case http.MethodGet:
			page, err := s.store.ListReviews(r.Context(), "", "", p[0], q.Get("cursor"))
			respond(w, page, err)
		case http.MethodPost:
			uid, ok := s.user(w, r)
			if !ok {
				return
			}
			var in struct {
				Body string `json:"body"`
			}
			if !decode(w, r, &in) {
				return
			}
			respond(w, nil, s.store.ReplyToReview(r.Context(), p[0], uid, in.Body))
		default:
			method(w)
		}
		return
	}
	if r.Method != http.MethodDelete {
		method(w)
		return
	}
	auth := s.user
	if admin {
		auth = s.admin
	}
	uid, ok := auth(w, r)
	if !ok {
		return
	}
	reply := ""
	var rev int64
	if len(p) == 1 {
		rev, ok = revision(w, r)
		if !ok {
			return
		}
	} else if len(p) == 3 && p[1] == "replies" {
		if !uuidPath(w, p[2]) {
			return
		}
		reply = p[2]
	} else {
		notFound(w)
		return
	}
	respond(w, nil, s.store.DeleteReviewContent(r.Context(), p[0], reply, uid, rev, admin))
}
