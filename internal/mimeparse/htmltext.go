package mimeparse

import (
	"strings"
	"unicode/utf8"

	xhtml "golang.org/x/net/html"
)

// MaxIndexedHTMLTextBytes bounds plain text extracted from HTML-only emails for FTS5 indexing.
const MaxIndexedHTMLTextBytes = 64 * 1024

// HTMLToPlainText converts an HTML email body into clean plain text without length truncation,
// stripping <script>/<style>/<head>/<noscript>/<title>/<template> blocks and comments,
// preserving block/line-break structure, decoding HTML entities, and normalizing whitespace.
func HTMLToPlainText(rawHTML string) string {
	if strings.TrimSpace(rawHTML) == "" {
		return ""
	}
	z := xhtml.NewTokenizer(strings.NewReader(rawHTML))
	var b strings.Builder
	skipDepth := 0
	inPre := 0

	ensureNewline := func() {
		if b.Len() == 0 {
			return
		}
		s := b.String()
		if !strings.HasSuffix(s, "\n") {
			b.WriteByte('\n')
		}
	}

	for {
		tt := z.Next()
		switch tt {
		case xhtml.ErrorToken:
			return normalizePlainTextLines(b.String())

		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			nameBytes, _ := z.TagName()
			tag := strings.ToLower(string(nameBytes))
			isSelfClosing := tt == xhtml.SelfClosingTagToken || isVoidHTMLTag(tag)
			switch tag {
			case "script", "style", "head", "noscript", "title", "template":
				if !isSelfClosing {
					skipDepth++
				}
				continue
			}
			if skipDepth > 0 {
				continue
			}
			switch tag {
			case "br":
				b.WriteByte('\n')
			case "hr":
				ensureNewline()
				b.WriteString("---\n")
			case "pre":
				ensureNewline()
				if !isSelfClosing {
					inPre++
				}
			case "li":
				ensureNewline()
				b.WriteString("- ")
			case "p", "div", "tr", "blockquote", "section", "article", "header", "footer", "table", "ul", "ol", "dl", "dt", "dd", "h1", "h2", "h3", "h4", "h5", "h6":
				ensureNewline()
			case "td", "th":
				s := b.String()
				if len(s) > 0 && !strings.HasSuffix(s, "\n") && !strings.HasSuffix(s, "\t") && !strings.HasSuffix(s, " ") {
					b.WriteByte('\t')
				}
			}

		case xhtml.EndTagToken:
			nameBytes, _ := z.TagName()
			tag := strings.ToLower(string(nameBytes))
			switch tag {
			case "script", "style", "head", "noscript", "title", "template":
				if skipDepth > 0 {
					skipDepth--
				}
				continue
			}
			if skipDepth > 0 {
				continue
			}
			switch tag {
			case "pre":
				if inPre > 0 {
					inPre--
				}
				ensureNewline()
			case "p", "div", "tr", "li", "blockquote", "section", "article", "header", "footer", "table", "ul", "ol", "dl", "dt", "dd", "h1", "h2", "h3", "h4", "h5", "h6":
				ensureNewline()
			}

		case xhtml.TextToken:
			if skipDepth > 0 {
				continue
			}
			txt := strings.ReplaceAll(z.Token().Data, "\u00a0", " ")
			txt = strings.ReplaceAll(txt, "\r\n", "\n")
			txt = strings.ReplaceAll(txt, "\r", "\n")
			if inPre > 0 {
				b.WriteString(txt)
				continue
			}
			collapsed := collapseHTMLWhitespace(txt)
			if collapsed == "" {
				continue
			}
			if strings.HasPrefix(collapsed, " ") {
				s := b.String()
				if len(s) == 0 || strings.HasSuffix(s, "\n") || strings.HasSuffix(s, " ") || strings.HasSuffix(s, "\t") {
					collapsed = collapsed[1:]
				}
			}
			if collapsed != "" {
				b.WriteString(collapsed)
			}
		}
	}
}

// HTMLToIndexedPlainText converts rawHTML to plain text and truncates at a valid UTF-8
// rune boundary to at most maxBytes (defaulting to MaxIndexedHTMLTextBytes when <= 0).
func HTMLToIndexedPlainText(rawHTML string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = MaxIndexedHTMLTextBytes
	}
	plain := HTMLToPlainText(rawHTML)
	if len(plain) <= maxBytes {
		return plain
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(plain[cut]) {
		cut--
	}
	return strings.TrimSpace(plain[:cut])
}

func isVoidHTMLTag(tag string) bool {
	switch tag {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
		return true
	default:
		return false
	}
}

func collapseHTMLWhitespace(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' {
			if !prevSpace {
				out.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		out.WriteRune(r)
		prevSpace = false
	}
	return out.String()
}

func normalizePlainTextLines(s string) string {
	rawLines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(rawLines))
	blankRun := 0
	for _, line := range rawLines {
		cleaned := strings.TrimRight(line, " \t")
		if strings.TrimSpace(cleaned) == "" {
			blankRun++
			if blankRun <= 1 && len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		blankRun = 0
		out = append(out, cleaned)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
