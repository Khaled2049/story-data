package store

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestParagraphsOfMatchesSharedFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/paragraphs.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name       string   `json:"name"`
			HTML       string   `json:"html"`
			Paragraphs []string `json:"paragraphs"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			got := []string{}
			for i, p := range ParagraphsOf(tc.HTML) {
				if p.Index != i {
					t.Fatalf("paragraph %d has index %d", i, p.Index)
				}
				got = append(got, p.Excerpt)
			}
			if !reflect.DeepEqual(got, tc.Paragraphs) {
				t.Fatalf("ParagraphsOf(%q) = %q, want %q", tc.HTML, got, tc.Paragraphs)
			}
		})
	}
}

func TestParagraphHashIgnoresWhitespaceAndNormalization(t *testing.T) {
	a := ParagraphsOf("<p>Café  at\nnoon.</p>")
	b := ParagraphsOf("<p>Café at noon.</p>")
	if a[0].Hash != b[0].Hash {
		t.Fatal("re-wrapping or decomposed accents changed the fingerprint")
	}
	if c := ParagraphsOf("<p>Café at noon!</p>"); c[0].Hash == a[0].Hash {
		t.Fatal("an edited paragraph kept its fingerprint")
	}
	if len(a[0].Hash) != 16 {
		t.Fatalf("hash %q should be 16 hex characters", a[0].Hash)
	}
}

func TestParagraphExcerptIsBounded(t *testing.T) {
	long := strings.Repeat("word ", 80)
	got := ParagraphsOf("<p>" + long + "</p>")[0].Excerpt
	if n := len([]rune(got)); n > paragraphExcerptLimit+1 || !strings.HasSuffix(got, "…") {
		t.Fatalf("excerpt %q (%d runes) is not cut with an ellipsis", got, n)
	}
	if strings.Contains(strings.TrimSuffix(got, "…"), "wor…") {
		t.Fatalf("excerpt cut mid-word: %q", got)
	}
}

func TestAnchorResolver(t *testing.T) {
	before := ParagraphsOf("<p>A.</p><p>Repeat.</p><p>B.</p><p>Repeat.</p>")
	after := ParagraphsOf("<p>New.</p><p>A.</p><p>Repeat.</p><p>B edited.</p><p>Repeat.</p>")
	r := newAnchorResolver(after)

	if got, ok := r.resolve(before[0].Hash, 0, 0); !ok || got != 1 {
		t.Fatalf("moved paragraph resolved to %d, %v; want 1", got, ok)
	}
	if _, ok := r.resolve(before[2].Hash, 2, 0); ok {
		t.Fatal("an edited paragraph should be detached")
	}
	// Both copies shifted down by one; each keeps its own thread.
	if got, _ := r.resolve(before[1].Hash, 1, occurrenceOf(before, 1)); got != 2 {
		t.Fatalf("first repeat resolved to %d, want 2", got)
	}
	if got, _ := r.resolve(before[3].Hash, 3, occurrenceOf(before, 3)); got != 4 {
		t.Fatalf("second repeat resolved to %d, want 4", got)
	}
	// With a copy deleted, the missing occurrence falls back to the nearest.
	one := newAnchorResolver(ParagraphsOf("<p>Repeat.</p><p>A.</p><p>B.</p>"))
	if got, ok := one.resolve(before[3].Hash, 3, 1); !ok || got != 0 {
		t.Fatalf("missing occurrence resolved to %d, %v; want 0", got, ok)
	}
}

func TestLocateParagraphFollowsTheFingerprint(t *testing.T) {
	seen := ParagraphsOf("<p>One.</p><p>Two.</p>")
	now := ParagraphsOf("<p>Zero.</p><p>One.</p><p>Two.</p>")
	r := newAnchorResolver(now)
	if got, ok := locateParagraph(now, r, 1, seen[1].Hash); !ok || got != 2 {
		t.Fatalf("inserted paragraph above: got %d, %v; want 2", got, ok)
	}
	if _, ok := locateParagraph(now, r, 0, ParagraphsOf("<p>Gone.</p>")[0].Hash); ok {
		t.Fatal("a fingerprint no longer in the text must not resolve")
	}
}
