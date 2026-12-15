package e2e

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/kh1011/novelsync-story-data/internal/store"
)

func TestTourProgressIsPrivateAndUpserted(t *testing.T) {
	reset(t)
	get(t, "/v1/me/tours", "").expect(http.StatusUnauthorized)
	call(t, "PUT", "/v1/me/tours/site", "", map[string]any{"status": "completed", "version": 1}).
		expect(http.StatusUnauthorized)

	resp := get(t, "/v1/me/tours", alice).expect(http.StatusOK)
	if body := strings.TrimSpace(string(resp.Body)); body != "[]" {
		t.Fatalf("empty list must be [], got %s", body)
	}

	call(t, "PUT", "/v1/me/tours/site", alice,
		map[string]any{"status": "in_progress", "stepId": "guestbook", "version": 1}).expect(http.StatusOK)
	done := call(t, "PUT", "/v1/me/tours/site", alice,
		map[string]any{"status": "completed", "stepId": "editor-invite", "version": 2}).expect(http.StatusOK).json()
	if done["status"] != "completed" || done["stepId"] != "editor-invite" || done["version"] != float64(2) {
		t.Fatalf("upsert did not replace the record: %v", done)
	}
	call(t, "PUT", "/v1/me/tours/editor", alice,
		map[string]any{"status": "dismissed", "stepId": nil, "version": 1}).expect(http.StatusOK)

	list := get(t, "/v1/me/tours", alice).expect(http.StatusOK).list()
	if len(list) != 2 || list[0]["tourId"] != "editor" || list[0]["stepId"] != nil || list[1]["tourId"] != "site" {
		t.Fatalf("unexpected tours: %v", list)
	}
	if other := get(t, "/v1/me/tours", bob).expect(http.StatusOK).list(); len(other) != 0 {
		t.Fatalf("tours leaked across members: %v", other)
	}

	call(t, "DELETE", "/v1/me/tours/site", alice, nil).expect(http.StatusNoContent)
	call(t, "DELETE", "/v1/me/tours/site", alice, nil).expect(http.StatusNoContent)
	if left := get(t, "/v1/me/tours", alice).expect(http.StatusOK).list(); len(left) != 1 || left[0]["tourId"] != "editor" {
		t.Fatalf("delete removed the wrong tour: %v", left)
	}
}

func TestTourProgressValidation(t *testing.T) {
	reset(t)
	put := func(tour string, body map[string]any) response {
		return call(t, "PUT", "/v1/me/tours/"+tour, alice, body)
	}
	ok := map[string]any{"status": "in_progress", "stepId": "a", "version": 1}
	with := func(key string, value any) map[string]any {
		out := map[string]any{}
		for k, v := range ok {
			out[k] = v
		}
		out[key] = value
		return out
	}

	put("Site", ok).expect(http.StatusNotFound)
	put("9tour", ok).expect(http.StatusNotFound)
	put(strings.Repeat("a", 33), ok).expect(http.StatusNotFound)
	put("site", with("status", "started")).expect(http.StatusUnprocessableEntity)
	put("site", with("version", 0)).expect(http.StatusUnprocessableEntity)
	put("site", with("stepId", "")).expect(http.StatusUnprocessableEntity)
	put("site", with("stepId", strings.Repeat("é", 65))).expect(http.StatusUnprocessableEntity)
	put("site", with("stepId", strings.Repeat("é", 64))).expect(http.StatusOK)
	call(t, "POST", "/v1/me/tours/site", alice, ok).expect(http.StatusMethodNotAllowed)
	call(t, "PUT", "/v1/me/tours", alice, ok).expect(http.StatusMethodNotAllowed)
}

func TestTourProgressIsCappedPerMember(t *testing.T) {
	reset(t)
	body := map[string]any{"status": "completed", "version": 1}
	for i := 0; i < store.MaxToursPerUser; i++ {
		call(t, "PUT", fmt.Sprintf("/v1/me/tours/tip-%d", i), alice, body).expect(http.StatusOK)
	}
	call(t, "PUT", "/v1/me/tours/one-too-many", alice, body).expect(http.StatusUnprocessableEntity)
	// Updating a tour already recorded is never refused by the cap.
	call(t, "PUT", "/v1/me/tours/tip-0", alice, map[string]any{"status": "dismissed", "version": 2}).
		expect(http.StatusOK)
	call(t, "PUT", "/v1/me/tours/site", bob, body).expect(http.StatusOK)
}

func TestTourProgressRefusesServiceCallers(t *testing.T) {
	reset(t)
	get(t, "/v1/me/tours", "", serviceHeaders(testServiceToken, alice)).expect(http.StatusForbidden)
}
