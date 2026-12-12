package store

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/text/unicode/norm"
)

// Paragraph is one commentable block of a chapter.
type Paragraph struct {
	Index   int    `json:"index"`
	Hash    string `json:"hash"`
	Excerpt string `json:"excerpt"`
}

const paragraphExcerptLimit = 140

// Nested blocks are separated by a space, so "<p>One</p><p>Two</p>" inside a
// blockquote reads "One Two" rather than "OneTwo".
var blockAtoms = map[atom.Atom]bool{
	atom.P: true, atom.Div: true, atom.Li: true, atom.Blockquote: true,
	atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true,
}

// ParagraphsOf lists a chapter's commentable paragraphs: top-level <p> and
// <blockquote> elements whose text is not blank, in document order.
//
// KEEP IN SYNC with paragraphIndex in the reader's buildChapterModel
// (taleTribe-frontend packages/reader-ui, useChapterModel.ts). Both sides are
// tested against testdata/paragraphs.json; a disagreement puts a comment
// bubble on the wrong paragraph.
func ParagraphsOf(content string) []Paragraph {
	body := parseBody(content)
	paragraphs := []Paragraph{}
	if body == nil {
		return paragraphs
	}
	for node := body.FirstChild; node != nil; node = node.NextSibling {
		if node.Type != html.ElementNode || (node.DataAtom != atom.P && node.DataAtom != atom.Blockquote) {
			continue
		}
		raw := nodeText(node)
		trimmed := strings.TrimFunc(raw, isJSWhitespace)
		if trimmed == "" {
			continue
		}
		text := normalizeParagraph(raw)
		if text == "" {
			text = trimmed
		}
		paragraphs = append(paragraphs, Paragraph{
			Index:   len(paragraphs),
			Hash:    paragraphHash(text),
			Excerpt: paragraphExcerpt(text),
		})
	}
	return paragraphs
}

func parseBody(content string) *html.Node {
	doc, err := html.Parse(strings.NewReader(content))
	if err != nil {
		return nil
	}
	var find func(*html.Node) *html.Node
	find = func(n *html.Node) *html.Node {
		if n.Type == html.ElementNode && n.DataAtom == atom.Body {
			return n
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if found := find(c); found != nil {
				return found
			}
		}
		return nil
	}
	return find(doc)
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		switch {
		case n.Type == html.TextNode:
			b.WriteString(n.Data)
		case n.Type == html.ElementNode && (n.DataAtom == atom.Br || blockAtoms[n.DataAtom]):
			b.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type == html.ElementNode && blockAtoms[n.DataAtom] {
			b.WriteByte(' ')
		}
	}
	walk(n)
	return b.String()
}

// isJSWhitespace is the set String.prototype.trim removes, so "blank" means
// the same here as in the reader: Unicode Zs, TAB, VT, FF, U+FEFF and line
// terminators. unicode.IsSpace differs on U+0085 and U+FEFF.
func isJSWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x00A0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// normalizeParagraph keeps case and punctuation, so a rewrite detaches its
// comments but re-wrapping or a doubled space does not.
func normalizeParagraph(text string) string {
	return strings.Join(strings.Fields(norm.NFC.String(text)), " ")
}

func paragraphHash(normalized string) string {
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:8])
}

func paragraphExcerpt(normalized string) string {
	if utf8.RuneCountInString(normalized) <= paragraphExcerptLimit {
		return normalized
	}
	runes := []rune(normalized)[:paragraphExcerptLimit]
	cut := string(runes)
	if space := strings.LastIndexByte(cut, ' '); space > paragraphExcerptLimit/2 {
		cut = cut[:space]
	}
	return strings.TrimRight(cut, " ,;:") + "…"
}

// anchorResolver matches a stored anchor to a paragraph of the current text.
type anchorResolver struct {
	byHash map[string][]int
}

func newAnchorResolver(paragraphs []Paragraph) anchorResolver {
	byHash := make(map[string][]int, len(paragraphs))
	for _, p := range paragraphs {
		byHash[p.Hash] = append(byHash[p.Hash], p.Index)
	}
	return anchorResolver{byHash: byHash}
}

// resolve returns the current index of the paragraph with this fingerprint. A
// repeated paragraph resolves to the same copy it was written on (its
// occurrence) while that many copies remain, else to the one nearest the
// stored index, ties to the earlier. ok is false when the text is gone.
func (r anchorResolver) resolve(hash string, storedIndex, occurrence int) (index int, ok bool) {
	candidates := r.byHash[hash]
	if len(candidates) == 0 {
		return 0, false
	}
	if occurrence >= 0 && occurrence < len(candidates) {
		return candidates[occurrence], true
	}
	best := candidates[0]
	for _, c := range candidates[1:] {
		if absInt(c-storedIndex) < absInt(best-storedIndex) {
			best = c
		}
	}
	return best, true
}

// occurrence is how many earlier paragraphs share the fingerprint at index.
func occurrenceOf(paragraphs []Paragraph, index int) int {
	n := 0
	for _, p := range paragraphs[:index] {
		if p.Hash == paragraphs[index].Hash {
			n++
		}
	}
	return n
}

func (r anchorResolver) hashes() []string {
	out := make([]string, 0, len(r.byHash))
	for h := range r.byHash {
		out = append(out, h)
	}
	return out
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
