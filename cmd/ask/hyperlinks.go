package main

import (
	"cmp"
	"fmt"
	"hash/fnv"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	xansi "github.com/charmbracelet/x/ansi"
)

var urlSchemeRe = regexp.MustCompile(`https?://`)

// linkURLs wraps every drawn run of each http(s) URL in source in an OSC 8
// hyperlink to the whole URL. rendered is source as drawn: styled, wrapped,
// indented. A terminal detects URLs one row at a time, so a URL that
// wrapping split across rows otherwise opens as its separate pieces. Runs
// that already sit inside a hyperlink (glamour links prose URLs itself) are
// left as they are.
func linkURLs(rendered, source string) string {
	if !strings.Contains(source, "://") {
		return rendered
	}
	urls := urlsIn(xansi.Strip(source))
	if len(urls) == 0 {
		return rendered
	}
	cells := decodeLinkCells(rendered)
	type insert struct {
		at    int
		seq   string
		close bool
	}
	var inserts []insert
	for _, u := range urls {
		open := xansi.SetHyperlink(u, hyperlinkID(u))
		for _, run := range matchURLRuns(cells, u) {
			inserts = append(inserts,
				insert{at: cells[run[0]].start, seq: open},
				insert{at: cells[run[1]-1].end, seq: xansi.ResetHyperlink(), close: true})
		}
	}
	if len(inserts) == 0 {
		return rendered
	}
	slices.SortStableFunc(inserts, func(a, b insert) int {
		if c := cmp.Compare(a.at, b.at); c != 0 {
			return c
		}
		switch {
		case a.close && !b.close:
			return -1
		case b.close && !a.close:
			return 1
		}
		return 0
	})
	var b strings.Builder
	b.Grow(len(rendered) + len(inserts)*64)
	prev := 0
	for _, in := range inserts {
		b.WriteString(rendered[prev:in.at])
		b.WriteString(in.seq)
		prev = in.at
	}
	b.WriteString(rendered[prev:])
	return b.String()
}

// hyperlinkID matches glamour's id for the same URL, so the runs ask links
// and the runs glamour links form one hyperlink to the terminal.
func hyperlinkID(u string) string {
	h := fnv.New32a()
	_, _ = io.WriteString(h, u)
	return fmt.Sprintf("id=%d", h.Sum32())
}

// urlsIn returns the distinct http(s) URLs in plain text, longest first so a
// URL is matched before any shorter URL that prefixes it.
func urlsIn(text string) []string {
	var urls []string
	end := 0
	for _, loc := range urlSchemeRe.FindAllStringIndex(text, -1) {
		if loc[0] < end {
			continue
		}
		stop := loc[1]
		for stop < len(text) {
			r, size := utf8.DecodeRuneInString(text[stop:])
			if !isURLRune(r) {
				break
			}
			stop += size
		}
		end = stop
		u := trimURL(text[loc[0]:stop])
		if len(u) > loc[1]-loc[0] && !slices.Contains(urls, u) {
			urls = append(urls, u)
		}
	}
	slices.SortStableFunc(urls, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return urls
}

// trimURL drops the punctuation prose puts after a URL: sentence marks,
// markdown emphasis, and a closing bracket the URL itself never opened.
func trimURL(u string) string {
	for {
		r, size := utf8.DecodeLastRuneInString(u)
		switch {
		case strings.ContainsRune(".,:;!?*_~", r),
			r == ')' && strings.Count(u, "(") < strings.Count(u, ")"),
			r == ']' && strings.Count(u, "[") < strings.Count(u, "]"),
			r == '}' && strings.Count(u, "{") < strings.Count(u, "}"):
			u = u[:len(u)-size]
		default:
			return u
		}
	}
}

func isURLRune(r rune) bool {
	if r < utf8.RuneSelf {
		return r > ' ' && r < 0x7f && !strings.ContainsRune("<>\"'`", r)
	}
	return unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r)
}

type linkCell struct {
	r          rune
	start, end int
	linked     bool
}

// decodeLinkCells lists the runes rendered draws, with their byte ranges and
// whether an OSC 8 hyperlink is open over them. Escape sequences draw
// nothing and are left out; newlines and other controls are kept.
func decodeLinkCells(rendered string) []linkCell {
	var cells []linkCell
	var state byte
	linked := false
	for off := 0; off < len(rendered); {
		seq, _, n, newState := xansi.DecodeSequence(rendered[off:], state, nil)
		state = newState
		if n <= 0 {
			seq, n = rendered[off:off+1], 1
		}
		if c := seq[0]; c == xansi.ESC || (c >= 0x80 && c <= 0x9f) {
			if uri, ok := hyperlinkURI(seq); ok {
				linked = uri != ""
			}
			off += n
			continue
		}
		for i := 0; i < len(seq); {
			r, size := utf8.DecodeRuneInString(seq[i:])
			cells = append(cells, linkCell{r: r, start: off + i, end: off + i + size, linked: linked})
			i += size
		}
		off += n
	}
	return cells
}

func hyperlinkURI(seq string) (string, bool) {
	if !xansi.HasOscPrefix(seq) {
		return "", false
	}
	body := seq[1:]
	if seq[0] == xansi.ESC {
		body = seq[2:]
	}
	body, ok := strings.CutPrefix(body, "8;")
	if !ok {
		return "", false
	}
	body = strings.TrimSuffix(body, "\a")
	body = strings.TrimSuffix(body, "\x1b\\")
	body = strings.TrimSuffix(body, "\x9c")
	_, uri, ok := strings.Cut(body, ";")
	return uri, ok
}

// matchURLRuns finds each drawn occurrence of u not already inside a
// hyperlink and returns its runs as [start, end) cell index pairs, one per
// row it spans, marking those cells linked. Between two characters of u a
// match may cross line breaks, provided everything it skips is characters
// no URL contains: trailing padding, indentation, a border, or a row of
// only those (glamour re-wraps a code span inside a blockquote that way).
func matchURLRuns(cells []linkCell, u string) [][2]int {
	want := []rune(u)
	var runs [][2]int
	for p := 0; p < len(cells); p++ {
		if cells[p].r != want[0] || cells[p].linked {
			continue
		}
		var found [][2]int
		start, j, i := p, p, 0
		for i < len(want) {
			if j < len(cells) && cells[j].r == want[i] {
				i++
				j++
				continue
			}
			next, ok := skipWrapGap(cells, j)
			if !ok {
				break
			}
			found = append(found, [2]int{start, j})
			start, j = next, next
		}
		if i < len(want) {
			continue
		}
		found = append(found, [2]int{start, j})
		if slices.ContainsFunc(found, func(run [2]int) bool {
			return slices.ContainsFunc(cells[run[0]:run[1]], func(c linkCell) bool { return c.linked })
		}) {
			continue
		}
		for _, run := range found {
			for c := run[0]; c < run[1]; c++ {
				cells[c].linked = true
			}
		}
		runs = append(runs, found...)
		p = j - 1
	}
	return runs
}

func skipWrapGap(cells []linkCell, j int) (int, bool) {
	crossed := false
	k := j
	for ; k < len(cells) && !isURLRune(cells[k].r); k++ {
		crossed = crossed || cells[k].r == '\n'
	}
	return k, crossed && k < len(cells)
}
