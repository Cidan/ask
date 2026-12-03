package main

import (
	"image"
	"slices"
	"strings"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"
)

type drawnCell struct {
	content, link string
}

// drawCells draws rendered the way the program does and returns every
// non-empty cell in row-major order with the hyperlink the terminal
// receives for it.
func drawCells(rendered string) []drawnCell {
	s := uv.NewStyledString(rendered)
	width, height := max(1, s.Bounds().Dx()), max(1, s.Bounds().Dy())
	buf := uv.NewScreenBuffer(width, height)
	s.Draw(buf, image.Rect(0, 0, width, height))
	var cells []drawnCell
	for y := range height {
		for x := range width {
			if c := buf.CellAt(x, y); c != nil && c.Content != "" {
				cells = append(cells, drawnCell{content: c.Content, link: c.Link.URL})
			}
		}
	}
	return cells
}

// linkedText joins, in drawing order, the cells hyperlinked to u, and
// reports any other hyperlink target it met.
func linkedText(cells []drawnCell, u string) (string, []string) {
	var b strings.Builder
	var others []string
	for _, c := range cells {
		switch c.link {
		case "":
		case u:
			b.WriteString(c.content)
		default:
			if !slices.Contains(others, c.link) {
				others = append(others, c.link)
			}
		}
	}
	return b.String(), others
}

func TestLinkURLs_WrappedTranscriptURLsLinkTheWholeURL(t *testing.T) {
	const u = "https://github.com/charmbracelet/bubbletea/blob/main/examples/very/long/path/file.go?tab=readme#install"
	cases := []struct {
		name  string
		entry historyEntry
	}{
		{"code span", historyEntry{kind: histResponse, text: "See `" + u + "` for details."}},
		{"fenced code block", historyEntry{kind: histResponse, text: "```bash\ncurl -L " + u + "\n```"}},
		{"prose", historyEntry{kind: histResponse, text: "See " + u + " for details."}},
		{"blockquote code span", historyEntry{kind: histResponse, text: "> open `" + u + "`"}},
		{"user message", historyEntry{kind: histUser, text: "please read " + u + " and summarize"}},
		{"tool output", historyEntry{kind: histPrerendered, text: "     ⎿ fetched " + u + " (200)"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newChatViewTestModel(t, 40, 10)
			m.history = []historyEntry{tc.entry}
			(&m).ensureEntryWrapped(0, 40)
			wrapped := m.history[0].wrapped
			if len(wrapped) < 3 {
				t.Fatalf("the URL must wrap across rows for this test, got %d rows", len(wrapped))
			}
			got, others := linkedText(drawCells(strings.Join(wrapped, "\n")), u)
			if got != u {
				t.Errorf("cells hyperlinked to the URL draw %q, want the whole URL %q", got, u)
			}
			if len(others) > 0 {
				t.Errorf("cells hyperlinked to partial targets %q", others)
			}
		})
	}
}

func TestLinkURLs_MCPAuthModalLinksTheWholeURL(t *testing.T) {
	const u = "https://auth.example.com/oauth/authorize?client_id=abc123&redirect_uri=http%3A%2F%2Flocalhost%3A33418%2Fcallback&state=xyz&code_challenge=0123456789abcdef"
	m := newTestModel(t, newFakeProvider())
	m.width, m.height = 60, 30
	m.mcpAuthServer = "linear"
	m.mcpAuthURL = u
	got, others := linkedText(drawCells(m.viewMCPAuth()), u)
	if got != u {
		t.Errorf("cells hyperlinked to the URL draw %q, want %q", got, u)
	}
	if len(others) > 0 {
		t.Errorf("cells hyperlinked to partial targets %q", others)
	}
}

func TestLinkURLs_LeavesTextOutsideTheURLUnlinked(t *testing.T) {
	src := "go to https://ex.com/a\nmore text, then https://ex.com/a/b."
	rendered := "go to https://ex.com/a\nmore text, then https://ex.com/a/\nb."
	cells := drawCells(linkURLs(rendered, src))

	short, _ := linkedText(cells, "https://ex.com/a")
	if short != "https://ex.com/a" {
		t.Errorf("the short URL's cells draw %q", short)
	}
	long, _ := linkedText(cells, "https://ex.com/a/b")
	if long != "https://ex.com/a/b" {
		t.Errorf("the long URL's cells draw %q; a wrapped URL that a shorter URL prefixes must link to itself", long)
	}
	var linked strings.Builder
	for _, c := range cells {
		if c.link != "" {
			linked.WriteString(c.content)
		}
	}
	if got, want := linked.String(), "https://ex.com/ahttps://ex.com/a/b"; got != want {
		t.Errorf("hyperlinked cells draw %q, want only the two URLs %q", got, want)
	}
}

func TestLinkURLs_IsIdempotentOverExistingLinks(t *testing.T) {
	m := newChatViewTestModel(t, 40, 10)
	const src = "Prose https://example.com/a/very/long/path/that/wraps/over/rows and `https://example.com/code/span/that/also/wraps/rows`."
	rendered := m.renderResponse(src)
	once := linkURLs(rendered, src)
	if twice := linkURLs(once, src); twice != once {
		t.Errorf("a second pass changed the output:\n%q\n%q", once, twice)
	}
	if linkURLs(rendered, "no links here") != rendered {
		t.Error("a source without URLs must leave the rendering unchanged")
	}
}

func TestURLsIn_TrimsProseAndMarkdownPunctuation(t *testing.T) {
	src := "Read https://en.wikipedia.org/wiki/Go_(programming_language). " +
		"Also [docs](https://go.dev/doc/), **https://x.io/a_b**, <https://x.io/c>, " +
		"`https://x.io/d?q=1&r=2`; again https://go.dev/doc/ and a bare http:// scheme."
	got := urlsIn(src)
	want := []string{
		"https://en.wikipedia.org/wiki/Go_(programming_language)",
		"https://x.io/d?q=1&r=2",
		"https://go.dev/doc/",
		"https://x.io/a_b",
		"https://x.io/c",
	}
	if !slices.Equal(got, want) {
		t.Errorf("urlsIn = %q\nwant %q", got, want)
	}
}
