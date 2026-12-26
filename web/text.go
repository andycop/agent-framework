package web

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Caps on what is made of a page.
const (
	// MaxText is the most text kept of one page, in bytes.
	MaxText = 512 << 10
	// MaxLinks is how many links are listed.
	MaxLinks = 300
	// lineWidth is where a line of text is broken, so that a page can be read
	// on by line whatever it is made of (JSON on one line, say).
	lineWidth    = 400
	maxLinkText  = 100
	maxPageTitle = 300
	maxPageDesc  = 600
)

type kind int

const (
	kindBinary kind = iota
	kindHTML
	kindJSON
	kindText
)

// kindOf says what is made of a media type.
func kindOf(media string) kind {
	switch {
	case media == "text/html" || media == "application/xhtml+xml":
		return kindHTML
	case media == "application/json" || strings.HasSuffix(media, "+json"):
		return kindJSON
	case strings.HasPrefix(media, "text/"), media == "application/xml", strings.HasSuffix(media, "+xml") && media != "image/svg+xml",
		media == "application/javascript", media == "application/x-ndjson", media == "application/yaml", media == "application/x-yaml", media == "application/toml":
		return kindText
	}
	return kindBinary
}

// render puts the readable form of body in p.
func render(p *Page, base *url.URL, k kind, body string) {
	switch k {
	case kindHTML:
		p.Title, p.Description, p.Text, p.Links = readHTML(body, base)
	case kindJSON:
		var b bytes.Buffer
		if json.Indent(&b, []byte(body), "", "  ") == nil && b.Len() <= MaxText {
			body = b.String()
		}
		p.Text = wrap(body)
	default:
		p.Text = wrap(body)
	}
	if len(p.Text) > MaxText {
		p.Text, p.Cut = strings.ToValidUTF8(p.Text[:MaxText], ""), true
	}
}

// skipped elements hold nothing to read: neither they nor what is inside
// them is kept. (The tokenizer gives script, style and the like as raw text,
// so a tag inside one does not end it.)
var skipped = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Template: true, atom.Svg: true, atom.Math: true, atom.Iframe: true,
	atom.Object: true, atom.Canvas: true, atom.Select: true, atom.Textarea: true, atom.Noembed: true, atom.Noframes: true,
}

// blocks start and end a line.
var blocks = map[atom.Atom]bool{
	atom.P: true, atom.Div: true, atom.Section: true, atom.Article: true, atom.Header: true, atom.Footer: true, atom.Main: true, atom.Nav: true,
	atom.Aside: true, atom.Ul: true, atom.Ol: true, atom.Dl: true, atom.Dt: true, atom.Dd: true, atom.Table: true, atom.Tr: true, atom.Caption: true,
	atom.Blockquote: true, atom.Pre: true, atom.Form: true, atom.Fieldset: true, atom.Figure: true, atom.Figcaption: true, atom.Address: true,
	atom.Details: true, atom.Summary: true, atom.Hr: true, atom.Br: true, atom.Body: true, atom.Li: true, atom.Title: true,
	atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true,
}

var headings = map[atom.Atom]string{atom.H1: "# ", atom.H2: "## ", atom.H3: "### ", atom.H4: "#### ", atom.H5: "##### ", atom.H6: "###### "}

// writer collects the text of a page line by line.
type writer struct {
	out   strings.Builder
	line  strings.Builder
	pre   int    // open pre elements
	start string // what the next line starts with ("## ", "- ")
}

func (w *writer) text(s string) {
	if w.pre > 0 {
		parts := strings.Split(strings.ReplaceAll(s, "\r", ""), "\n")
		for i, l := range parts {
			if i > 0 {
				w.flush()
			}
			w.line.WriteString(l)
		}
		return
	}
	for i, f := range strings.FieldsFunc(s, unicode.IsSpace) {
		if i > 0 || startsWithSpace(s) {
			w.space()
		}
		w.line.WriteString(f)
	}
	if endsWithSpace(s) {
		w.space()
	}
}

func startsWithSpace(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsSpace(r)
}

func endsWithSpace(s string) bool {
	r, _ := utf8.DecodeLastRuneInString(s)
	return unicode.IsSpace(r)
}

func (w *writer) space() {
	if n := w.line.Len(); n > 0 && w.line.String()[n-1] != ' ' {
		w.line.WriteByte(' ')
	}
}

// flush ends the line in hand.
func (w *writer) flush() {
	l := w.line.String()
	w.line.Reset()
	if w.pre == 0 {
		l = strings.TrimSpace(l)
	}
	l = strings.TrimRight(l, " \t")
	if l == "" {
		return
	}
	heading := strings.HasPrefix(w.start, "#")
	if heading && w.out.Len() > 0 {
		w.out.WriteByte('\n')
	}
	w.out.WriteString(w.start + l + "\n")
	w.start = ""
}

// readHTML makes text of a page: its title, its description, the text with
// its headings and lists, and its links with absolute addresses, each once.
// It reads tokens and builds no tree, so what it costs grows only with the
// page's length.
func readHTML(body string, base *url.URL) (title, desc, text string, links []Link) {
	z := html.NewTokenizer(strings.NewReader(body))
	z.SetMaxBuf(MaxBody)
	var w writer
	var skip atom.Atom // the skipped element inside, and how deep
	depth := 0
	inTitle, seenTitle := false, false
	var t strings.Builder
	var link *Link
	var linkText strings.Builder
	seen := map[string]bool{}
	endLink := func() {
		if link == nil {
			return
		}
		link.Text = clip(strings.Join(strings.Fields(linkText.String()), " "), maxLinkText)
		if !seen[link.URL] && len(links) < MaxLinks && link.Text != "" {
			seen[link.URL] = true
			links = append(links, *link)
		}
		link = nil
		linkText.Reset()
	}
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break // the end, or what cannot be read on from
		}
		if tt == html.TextToken {
			s := string(z.Text())
			switch {
			case depth > 0:
			case inTitle:
				t.WriteString(s)
			default:
				w.text(s)
				if link != nil && linkText.Len() < 4*maxLinkText {
					linkText.WriteString(s)
				}
			}
			continue
		}
		if tt != html.StartTagToken && tt != html.EndTagToken && tt != html.SelfClosingTagToken {
			continue // comments, doctype
		}
		tok := z.Token()
		a, open := tok.DataAtom, tt == html.StartTagToken
		if depth > 0 {
			if a == skip && tt != html.SelfClosingTagToken {
				if open {
					depth++
				} else {
					depth--
				}
			}
			continue
		}
		if skipped[a] {
			// In HTML a slash does not close such an element: only the two that
			// are not HTML can be empty.
			if open || tt == html.SelfClosingTagToken && a != atom.Svg && a != atom.Math {
				skip, depth = a, 1
			}
			continue
		}
		switch a {
		case atom.Title:
			inTitle = open && !seenTitle
			seenTitle = true
			continue
		case atom.Meta:
			name, content := strings.ToLower(attr(tok, "name")), attr(tok, "content")
			if p := strings.ToLower(attr(tok, "property")); name == "description" || p == "og:description" && desc == "" {
				desc = oneLine(content, maxPageDesc)
			}
			continue
		case atom.Base:
			if b, err := base.Parse(attr(tok, "href")); err == nil && attr(tok, "href") != "" && isWeb(b) {
				base = b
			}
			continue
		case atom.A:
			endLink()
			if open {
				if u, err := base.Parse(strings.TrimSpace(attr(tok, "href"))); err == nil && attr(tok, "href") != "" && isWeb(u) {
					u.Fragment, u.RawFragment = "", ""
					if s := u.String(); len(s) <= MaxURL && s != base.String() {
						link = &Link{URL: s}
					}
				}
			}
			continue
		case atom.Img:
			if alt := oneLine(attr(tok, "alt"), 200); alt != "" {
				w.text(" [image: " + alt + "] ")
				if link != nil {
					linkText.WriteString(" " + alt)
				}
			}
			continue
		case atom.Td, atom.Th:
			if open && w.line.Len() > 0 {
				w.text(" | ")
			}
			continue
		}
		if !blocks[a] {
			continue
		}
		w.flush()
		if tt == html.EndTagToken {
			w.start = ""
		}
		switch {
		case a == atom.Pre && open:
			w.pre++
		case a == atom.Pre && tt == html.EndTagToken && w.pre > 0:
			w.pre--
		case open && a == atom.Li:
			w.start = "- "
		case open && headings[a] != "":
			w.start = headings[a]
		}
	}
	endLink()
	w.flush()
	return oneLine(t.String(), maxPageTitle), desc, wrap(w.out.String()), links
}

func attr(t html.Token, name string) string {
	for _, a := range t.Attr {
		if a.Key == name {
			return a.Val
		}
	}
	return ""
}

func isWeb(u *url.URL) bool { return (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" }

func oneLine(s string, n int) string { return clip(strings.Join(strings.Fields(printable(s)), " "), n) }

// printable drops the control characters a terminal or a log would act on,
// and those that reorder text on a screen.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r), r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0xfeff:
			return -1
		}
		return r
	}, s)
}

// wrap breaks long lines, at a space where there is one, and ends every line
// alike.
func wrap(s string) string {
	s = printable(strings.ReplaceAll(s, "\r\n", "\n"))
	var b strings.Builder
	b.Grow(len(s))
	for i, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if i > 0 {
			b.WriteByte('\n')
		}
		for len(l) > lineWidth {
			cut := lineWidth
			for cut > 0 && !utf8.RuneStart(l[cut]) {
				cut--
			}
			if sp := strings.LastIndexByte(l[:cut], ' '); sp > lineWidth/2 {
				cut = sp + 1
			}
			b.WriteString(l[:cut] + "\n")
			l = l[cut:]
		}
		b.WriteString(l)
	}
	return b.String()
}

// decode makes UTF-8 of a page's bytes. Beside UTF-8 it knows the one other
// encoding still common, Windows-1252 (which browsers use for Latin-1 too);
// anything else keeps what is valid.
func decode(b []byte, charset string, isHTML bool) string {
	charset = strings.ToLower(strings.TrimSpace(charset))
	if charset == "" && isHTML {
		charset = metaCharset(b[:min(len(b), 1024)])
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	switch charset {
	case "iso-8859-1", "latin1", "windows-1252", "us-ascii", "iso-8859-15":
		if !utf8.Valid(b) {
			return fromWindows1252(b)
		}
	case "":
		if !utf8.Valid(b) && !utf8.Valid(b[:max(0, len(b)-3)]) { // the end may be cut inside a character
			return fromWindows1252(b)
		}
	}
	return strings.ToValidUTF8(string(b), "\uFFFD")
}

// metaCharset finds the encoding a page names in its head.
func metaCharset(head []byte) string {
	s := strings.ToLower(string(head))
	_, rest, ok := strings.Cut(s, "charset=")
	if !ok {
		return ""
	}
	rest = strings.TrimLeft(rest, `"' `)
	if i := strings.IndexAny(rest, "\"' />;"); i >= 0 {
		return rest[:i]
	}
	return ""
}

// high is Windows-1252 from 0x80 to 0x9f; the rest is as in Unicode.
var high = [32]rune{0x20AC, 0x81, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021, 0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0x8D, 0x017D, 0x8F,
	0x90, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014, 0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0x9D, 0x017E, 0x0178}

func fromWindows1252(b []byte) string {
	var s strings.Builder
	s.Grow(len(b) + len(b)/8)
	for _, c := range b {
		switch {
		case c < 0x80:
			s.WriteByte(c)
		case c < 0xa0:
			s.WriteRune(high[c-0x80])
		default:
			s.WriteRune(rune(c))
		}
	}
	return s.String()
}
