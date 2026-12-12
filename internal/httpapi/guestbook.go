package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/kh1011/novelsync-story-data/internal/store"
)

func (s *Server) publicGuestbook(w http.ResponseWriter, r *http.Request) {
	p := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/public/guestbooks/"), "/"), "/")
	if len(p) == 2 && p[0] == "events" && r.Method == http.MethodPost {
		respond(w, nil, s.store.RecordGuestbookEvent(r.Context(), p[1]))
		return
	}
	if len(p) == 2 && p[0] != "" && p[1] == "settings" && r.Method == http.MethodGet {
		settings, err := s.store.GuestbookSettings(r.Context(), p[0])
		respond(w, settings, err)
		return
	}
	if len(p) < 2 || p[0] == "" || p[1] != "entries" {
		notFound(w)
		return
	}
	viewer := s.optionalUser(r)
	if len(p) == 2 && r.Method == http.MethodGet {
		limit, err := guestbookLimit(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 50")
			return
		}
		x, err := s.store.ListGuestbookEntries(r.Context(), p[0], viewer, r.URL.Query().Get("cursor"), limit, r.URL.Query().Get("kind"))
		respond(w, x, err)
		return
	}
	if len(p) == 4 && p[2] != "" && p[3] == "replies" && r.Method == http.MethodGet {
		if _, err := uuid.Parse(p[2]); err != nil {
			notFound(w)
			return
		}
		// A bare array of the whole thread is the response clients already
		// deployed expect. Asking for a limit opts in to the paged shape.
		if r.URL.Query().Get("limit") == "" {
			x, err := s.store.ListGuestbookReplies(r.Context(), p[0], p[2], viewer)
			respond(w, x, err)
			return
		}
		limit, err := guestbookLimit(r)
		if err != nil {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 50")
			return
		}
		x, err := s.store.ListGuestbookReplyPage(r.Context(), p[0], p[2], viewer, r.URL.Query().Get("cursor"), limit)
		respond(w, x, err)
		return
	}
	notFound(w)
}

func (s *Server) guestbook(w http.ResponseWriter, r *http.Request) {
	uid, ok := s.user(w, r)
	if !ok {
		return
	}
	p := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/guestbooks/"), "/"), "/")
	if len(p) == 2 && p[1] == "settings" && r.Method == http.MethodPut {
		if p[0] != uid {
			writeError(w, http.StatusForbidden, "only the owner can change guestbook settings")
			return
		}
		var in struct {
			Welcome      string     `json:"welcome"`
			Feedback     []string   `json:"feedback"`
			StoryID      *uuid.UUID `json:"storyId"`
			Introduction string     `json:"introduction"`
		}
		if !decode(w, r, &in) {
			return
		}
		respond(w, nil, s.store.SaveGuestbookSettings(r.Context(), uid, in.Welcome, in.Introduction, in.Feedback, in.StoryID))
		return
	}
	if len(p) == 2 && p[0] != "" && p[1] == "access" && r.Method == http.MethodGet {
		allowed, err := s.store.GuestbookAccess(r.Context(), p[0], uid)
		respond(w, map[string]bool{"canPost": allowed}, err)
		return
	}
	if len(p) >= 2 && p[0] == "me" && p[1] == "blocks" {
		if len(p) == 2 && r.Method == http.MethodGet {
			blocks, err := s.store.GuestbookBlocks(r.Context(), uid)
			respond(w, blocks, err)
		} else if len(p) == 3 && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
			err := s.store.SetGuestbookBlock(r.Context(), uid, p[2], r.Method == http.MethodPut)
			if err != nil {
				respond(w, nil, err)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		} else {
			notFound(w)
		}
		return
	}
	if len(p) < 2 || p[0] == "" || p[1] != "entries" {
		notFound(w)
		return
	}
	owner := p[0]
	if len(p) == 2 && r.Method == http.MethodPost {
		var in struct {
			Content       string               `json:"content"`
			StoryID       string               `json:"storyId"`
			Spoiler       bool                 `json:"spoiler"`
			Kind          string               `json:"kind"`
			Discovery     store.DiscoveryInput `json:"discovery"`
			ReaderRequest *uuid.UUID           `json:"readerRequestId"`
		}
		if !decode(w, r, &in) {
			return
		}
		x, err := s.store.CreateGuestbookEntry(r.Context(), owner, uid, in.Content, in.StoryID, in.Spoiler, in.ReaderRequest, in.Kind, in.Discovery)
		if err == nil {
			write(w, http.StatusCreated, x)
		} else {
			respond(w, nil, err)
		}
		return
	}
	if len(p) < 3 {
		notFound(w)
		return
	}
	entry := p[2]
	if _, err := uuid.Parse(entry); err != nil {
		notFound(w)
		return
	}
	if len(p) == 3 && r.Method == http.MethodDelete {
		respond(w, nil, s.store.DeleteGuestbookEntry(r.Context(), owner, entry, uid))
		return
	}
	if len(p) == 4 && p[3] == "reaction" && r.Method == http.MethodPut {
		var in struct {
			Reaction string `json:"reaction"`
		}
		if !decode(w, r, &in) {
			return
		}
		respond(w, nil, s.store.SetReaction(r.Context(), uid, owner, entry, in.Reaction))
		return
	}
	if len(p) == 4 && p[3] == "community" && r.Method == http.MethodDelete {
		respond(w, nil, s.store.WithdrawCommunity(r.Context(), uid, owner, entry))
		return
	}
	if len(p) == 4 && p[3] == "pin" && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
		if owner != uid {
			writeError(w, http.StatusForbidden, "only the owner can pin entries")
			return
		}
		respond(w, nil, s.store.SetGuestbookPin(r.Context(), uid, entry, r.Method == http.MethodPut))
		return
	}
	if len(p) == 4 && p[3] == "thanks" && (r.Method == http.MethodPut || r.Method == http.MethodDelete) {
		respond(w, nil, s.store.ThankGuestbookEntry(r.Context(), owner, entry, uid, r.Method == http.MethodPut))
		return
	}
	if len(p) == 4 && p[3] == "votes" && r.Method == http.MethodPut {
		var in struct {
			Vote string `json:"vote"`
		}
		if !decode(w, r, &in) {
			return
		}
		respond(w, nil, s.store.SetGuestbookVote(r.Context(), owner, entry, "", uid, in.Vote))
		return
	}
	if len(p) == 4 && p[3] == "replies" && r.Method == http.MethodPost {
		var in struct {
			Content  string `json:"content"`
			ParentID string `json:"parentId"`
		}
		if !decode(w, r, &in) {
			return
		}
		x, err := s.store.CreateGuestbookReply(r.Context(), owner, entry, uid, in.ParentID, in.Content)
		if err == nil {
			write(w, http.StatusCreated, x)
		} else {
			respond(w, nil, err)
		}
		return
	}
	if len(p) == 5 && p[3] == "replies" {
		reply := p[4]
		if _, err := uuid.Parse(reply); err != nil {
			notFound(w)
			return
		}
		switch r.Method {
		case http.MethodPatch:
			var in struct {
				Content string `json:"content"`
			}
			if !decode(w, r, &in) {
				return
			}
			x, err := s.store.UpdateGuestbookReply(r.Context(), owner, entry, reply, uid, in.Content)
			respond(w, x, err)
		case http.MethodDelete:
			respond(w, nil, s.store.DeleteGuestbookReply(r.Context(), owner, entry, reply, uid))
		default:
			method(w)
		}
		return
	}
	if len(p) == 6 && p[3] == "replies" && p[5] == "votes" && r.Method == http.MethodPut {
		if _, err := uuid.Parse(p[4]); err != nil {
			notFound(w)
			return
		}
		var in struct {
			Vote string `json:"vote"`
		}
		if !decode(w, r, &in) {
			return
		}
		respond(w, nil, s.store.SetGuestbookVote(r.Context(), owner, entry, p[4], uid, in.Vote))
		return
	}
	notFound(w)
}

func (s *Server) myWall(w http.ResponseWriter, r *http.Request) {
	uid, ok := s.user(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		method(w)
		return
	}
	limit, err := guestbookLimit(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "limit must be between 1 and 50")
		return
	}
	x, err := s.store.ListPersonalWall(r.Context(), uid, r.URL.Query().Get("filter"), r.URL.Query().Get("cursor"), limit, r.URL.Query().Get("kind"))
	respond(w, x, err)
}

func (s *Server) myFollows(w http.ResponseWriter, r *http.Request) {
	uid, ok := s.user(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		method(w)
		return
	}
	following, e := s.store.ListFollowing(r.Context(), uid)
	if e != nil {
		respond(w, nil, e)
		return
	}
	followers, e := s.store.ListFollowers(r.Context(), uid)
	respond(w, map[string][]string{"following": following, "followers": followers}, e)
}
func (s *Server) profileAction(w http.ResponseWriter, r *http.Request) {
	uid, ok := s.user(w, r)
	if !ok {
		return
	}
	p := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/profiles/"), "/"), "/")
	if len(p) != 2 || p[1] != "follow" || p[0] == "" {
		notFound(w)
		return
	}
	switch r.Method {
	case http.MethodPut:
		respond(w, nil, s.store.Follow(r.Context(), uid, p[0], true))
	case http.MethodDelete:
		respond(w, nil, s.store.Follow(r.Context(), uid, p[0], false))
	default:
		method(w)
	}
}
func (s *Server) optionalUser(r *http.Request) string {
	if r.Header.Get("Authorization") == "" && r.Header.Get("X-User-ID") == "" {
		return ""
	}
	uid, err := s.auth.UserID(r.Context(), r)
	if err != nil {
		return ""
	}
	return uid
}
func guestbookLimit(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 10, nil
	}
	n, e := strconv.Atoi(raw)
	if e != nil || n < 1 || n > 50 {
		return 0, strconv.ErrSyntax
	}
	return n, nil
}

func (s *Server) storyFollows(w http.ResponseWriter, r *http.Request) {
	uid, ok := s.user(w, r)
	if !ok {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/me/story-follows")
	if id == "" && r.Method == http.MethodGet {
		list, err := s.store.FollowedStories(r.Context(), uid)
		respond(w, list, err)
		return
	}
	id = strings.TrimPrefix(id, "/")
	if _, err := uuid.Parse(id); err != nil || (r.Method != http.MethodPut && r.Method != http.MethodDelete) {
		notFound(w)
		return
	}
	respond(w, nil, s.store.SetStoryFollow(r.Context(), uid, id, r.Method == http.MethodPut))
}

func (s *Server) savedStories(w http.ResponseWriter, r *http.Request) {
	uid, ok := s.user(w, r)
	if !ok {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/me/saved-stories")
	w.Header().Set("Cache-Control", "private, no-store")
	if id == "" && r.Method == http.MethodGet {
		books, err := s.store.SavedStories(r.Context(), uid)
		respond(w, books, err)
		return
	}
	id = strings.TrimPrefix(id, "/")
	if !uuidPath(w, id) {
		return
	}
	if r.Method != http.MethodPut && r.Method != http.MethodDelete {
		method(w)
		return
	}
	respond(w, nil, s.store.SaveForLater(r.Context(), uid, id, r.Method == http.MethodPut))
}
