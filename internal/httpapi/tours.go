package httpapi

import (
	"net/http"
	"strings"

	"github.com/kh1011/novelsync-story-data/internal/store"
)

func (s *Server) tours(w http.ResponseWriter, r *http.Request) {
	uid, ok := s.user(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/me/tours"), "/")
	if id == "" {
		if r.Method != http.MethodGet {
			method(w)
			return
		}
		x, e := s.store.ListTours(r.Context(), uid)
		respond(w, x, e)
		return
	}
	if !store.ValidTourID(id) {
		notFound(w)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var in store.TourProgressInput
		if !decode(w, r, &in) {
			return
		}
		x, e := s.store.PutTour(r.Context(), uid, id, in)
		respond(w, x, e)
	case http.MethodDelete:
		respond(w, nil, s.store.DeleteTour(r.Context(), uid, id))
	default:
		method(w)
	}
}
