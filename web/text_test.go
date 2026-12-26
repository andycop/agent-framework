package web

import (
	"net/url"
	"os"
	"strings"
	"testing"
)

func page(t *testing.T, body string) Page {
	t.Helper()
	base, _ := url.Parse("https://example.org/docs/index.html")
	var p Page
	render(&p, base, kindHTML, body)
	return p
}

func TestReadHTMLFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/article.html")
	if err != nil {
		t.Fatal(err)
	}
	p := page(t, string(raw))
	want, err := os.ReadFile("testdata/article.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Text + "\n"; got != string(want) {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if p.Title != "Growing beans & peas" || p.Description != "How to grow beans." {
		t.Errorf("title %q, description %q", p.Title, p.Description)
	}
	links := []Link{{"Home", "https://example.org/"}, {"soil guide", "https://example.org/docs/soil.html"}, {"seed bank", "https://seeds.example.com/bank?x=1&y=2"},
		{"The shop", "https://example.org/shop"}}
	if len(p.Links) != len(links) {
		t.Fatalf("links %+v", p.Links)
	}
	for i := range links {
		if p.Links[i] != links[i] {
			t.Errorf("link %d: %+v, want %+v", i, p.Links[i], links[i])
		}
	}
}

func TestReadHTMLOddities(t *testing.T) {
	for in, want := range map[string]string{
		"a<script>if (a < b) { x('</p>secret') }</script>b":     "ab",
		"a<script src=x />hidden</script>b":                     "ab",
		"a<svg/>b":                                              "ab",
		"a<style>p { color: red }</style> b":                    "a b",
		"<p>one<p>two":                                          "one\ntwo",
		"&amp;lt;b&amp;gt; &lt;i&gt;":                           "&lt;b&gt; <i>",
		"<pre>a\n  b</pre>c":                                    "a\n  b\nc",
		"<!-- hidden --><p>seen</p>":                            "seen",
		"<table><tr><th>A<th>B<tr><td>1<td>2</table>":           "A | B\n1 | 2",
		"x\u202egnp.exe\x1b[31m":                                "xgnp.exe[31m",
		"<svg><title>no</title><text>no</text></svg><p>yes":     "yes",
		"<b>bold</b> and <i>it</i>, done":                       "bold and it, done",
		"<h2>Head</h2><ul><li>one</li><li><p>two</p></li></ul>": "## Head\n- one\n- two",
	} {
		if got := page(t, in).Text; got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestOtherText(t *testing.T) {
	base, _ := url.Parse("https://example.org/")
	var p Page
	render(&p, base, kindJSON, `{"a":[1,2]}`)
	if p.Text != "{\n  \"a\": [\n    1,\n    2\n  ]\n}" {
		t.Errorf("%q", p.Text)
	}
	render(&p, base, kindJSON, `{"a":`)
	if p.Text != `{"a":` {
		t.Errorf("%q", p.Text)
	}
	render(&p, base, kindText, strings.Repeat("word ", 1000))
	for _, l := range strings.Split(p.Text, "\n") {
		if len(l) > lineWidth {
			t.Fatalf("a line of %d", len(l))
		}
	}
	p = Page{}
	render(&p, base, kindText, strings.Repeat("\u00e9", MaxText))
	if !p.Cut || len(p.Text) > MaxText || strings.Contains(p.Text, "\uFFFD") {
		t.Errorf("cut %v, %d bytes", p.Cut, len(p.Text))
	}
	for media, want := range map[string]kind{"text/html": kindHTML, "application/ld+json": kindJSON, "text/csv": kindText, "application/atom+xml": kindText,
		"image/svg+xml": kindBinary, "application/pdf": kindBinary, "application/octet-stream": kindBinary, "": kindBinary} {
		if kindOf(media) != want {
			t.Errorf("%s: %v", media, kindOf(media))
		}
	}
}

func TestDecode(t *testing.T) {
	for _, c := range []struct {
		in, charset string
		html        bool
		want        string
	}{
		{"caf\xe9 \x93x\x94", "", false, "caf\u00e9 \u201cx\u201d"},
		{"caf\xe9", "ISO-8859-1", false, "caf\u00e9"},
		{"caf\u00e9", "iso-8859-1", false, "caf\u00e9"}, // mislabelled, as many pages are
		{`<meta charset="windows-1252">` + "\xe9", "", true, `<meta charset="windows-1252">` + "\u00e9"},
		{"\xef\xbb\xbfx", "utf-8", false, "x"},
		{"a\xffb", "utf-8", false, "a\uFFFDb"},
	} {
		if got := decode([]byte(c.in), c.charset, c.html); got != c.want {
			t.Errorf("%q (%s): %q", c.in, c.charset, got)
		}
	}
}

// A page made to be costly is not: the reader keeps no tree and no stack.
func TestADeepPageIsCheap(t *testing.T) {
	p := page(t, strings.Repeat("<div><a href=/x>", MaxBody/16))
	if len(p.Links) > MaxLinks {
		t.Errorf("%d links", len(p.Links))
	}
}
