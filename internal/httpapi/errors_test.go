package httpapi

// The one test that lives beside the handlers rather than in ./e2e: it covers
// an unexported function, which the black-box suite deliberately cannot reach.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// translatePgError is the backstop for a constraint violation no Go validator
// caught. Without it any such error became a 500 — an attacker-triggerable one,
// which poisons the error rate that is the natural alert for a real outage.
func TestTranslatePgError(t *testing.T) {
	for code, want := range map[string]int{
		"23514": http.StatusUnprocessableEntity, // check_violation
		"23502": http.StatusUnprocessableEntity, // not_null_violation
		"22P02": http.StatusUnprocessableEntity, // invalid_text_representation
		"22001": http.StatusUnprocessableEntity, // string_data_right_truncation
		"22003": http.StatusUnprocessableEntity, // numeric_value_out_of_range
		"23503": http.StatusNotFound,            // foreign_key_violation
		"23505": http.StatusConflict,            // unique_violation
	} {
		status, msg, ok := translatePgError(&pgconn.PgError{Code: code, Message: "duplicate key value violates unique constraint \"x\""})
		if !ok || status != want {
			t.Errorf("SQLSTATE %s = (%d, %v), want %d", code, status, ok, want)
		}
		// The message handed to the client must not carry the detail the
		// driver puts on the error.
		if msg == "" || len(msg) > 40 {
			t.Errorf("SQLSTATE %s produced client message %q", code, msg)
		}
	}

	// Wrapped errors still resolve — store methods return them through
	// fmt.Errorf in places.
	if _, _, ok := translatePgError(fmt.Errorf("saving: %w", &pgconn.PgError{Code: "23514"})); !ok {
		t.Error("a wrapped PgError was not recognised")
	}

	// Anything else falls through to the 500 branch, which is what a genuine
	// server fault should still produce.
	for _, e := range []error{errors.New("boom"), &pgconn.PgError{Code: "08006"}, nil} {
		if _, _, ok := translatePgError(e); ok {
			t.Errorf("%v was translated to a 4xx; only known input violations should be", e)
		}
	}
}

func TestRunningOutOfTimeIsRetryable(t *testing.T) {
	for name, e := range map[string]error{
		"request deadline":  fmt.Errorf("query: %w", context.DeadlineExceeded),
		"statement timeout": &pgconn.PgError{Code: "57014"},
		"lock timeout":      fmt.Errorf("saving: %w", &pgconn.PgError{Code: "55P03"}),
	} {
		w := httptest.NewRecorder()
		respond(w, nil, e)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s = %d, Retry-After %q; want a retryable 503", name, w.Code, w.Header().Get("Retry-After"))
		}
	}
}

func TestRequestsCarryADeadline(t *testing.T) {
	var left time.Duration
	h := withDeadline(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if d, ok := r.Context().Deadline(); ok {
			left = time.Until(d)
		}
	}), requestTimeout)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if left <= 0 || left > requestTimeout {
		t.Fatalf("time left in the handler = %v, want up to %v", left, requestTimeout)
	}
}

// write encodes lists piecewise, so what it sends must still be the JSON the
// standard encoder would produce.
func TestWriteEncodesListsAsOrdinaryJSON(t *testing.T) {
	type row struct {
		HTML string `json:"html"`
	}
	for name, v := range map[string]any{
		"empty list": []row{},
		"list":       []row{{"<p>a & b</p>"}, {"two"}, {""}},
		"nil list":   []row(nil),
		"raw":        json.RawMessage(`{"a":1}`),
		"object":     row{"<p>"},
	} {
		w := httptest.NewRecorder()
		write(w, http.StatusOK, v)
		var got, want any
		plain, _ := json.Marshal(v)
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Errorf("%s: %q: %v", name, w.Body, err)
		}
		_ = json.Unmarshal(plain, &want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	w := httptest.NewRecorder()
	write(w, http.StatusOK, []row{{"<p>"}})
	if !strings.Contains(w.Body.String(), "<p>") {
		t.Errorf("markup was escaped: %q", w.Body)
	}
}
