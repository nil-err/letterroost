package mimeparse

import (
	"strings"
	"unicode/utf8"

	xhtml "golang.org/x/net/html"
)

// MaxIndexedHTMLTextBytes bounds plain text extracted from HTML-only emails for FTS5 indexing.
const MaxIndexedHTMLTextBytes = 64 * 1024

type htmlWalkFrame struct {
	node  *xhtml.Node
	inPre bool
	exit  bool
}

// HTMLToPlainText converts an HTML email body into clean plain text without length truncation,
// using HTML5 tree parsing (handling implicit tag closures such as omitted </head>), skipping
// <head>/<script>/<style>/<noscript>/<title>/<template> subtrees and comments, preserving
// block/line-break structure, decoding HTML entities, and normalizing whitespace.
func HTMLToPlainText(rawHTML string) string {
	if strings.TrimSpace(rawHTML) == "" {
		return ""
	}
	doc, err := xhtml.Parse(strings.NewReader(rawHTML))
	if err != nil || doc == nil {
		return ""
	}

	var b strings.Builder
	ensureNewline := func() {
		if b.Len() == 0 {
			return
		}
		s := b.String()
		if !strings.HasSuffix(s, "\n") {
			b.WriteByte('\n')
		}
	}

	stack := []htmlWalkFrame{{node: doc}}
	for len(stack) > 0 {
		frame := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if frame.exit {
			tag := strings.ToLower(frame.node.Data)
			if isHTMLBlockBreakTag(tag) {
				ensureNewline()
			}
			continue
		}

		n := frame.node
		switch n.Type {
		case xhtml.DocumentNode:
			for c := n.LastChild; c != nil; c = c.PrevSibling {
				stack = append(stack, htmlWalkFrame{node: c, inPre: frame.inPre})
			}

		case xhtml.ElementNode:
			tag := strings.ToLower(n.Data)
			if isSkippedHTMLSubtree(tag) {
				continue
			}

			switch tag {
			case "br":
				b.WriteByte('\n')
			case "hr":
				ensureNewline()
				b.WriteString("---\n")
			case "li":
				ensureNewline()
				b.WriteString("- ")
			case "td", "th":
				s := b.String()
				if len(s) > 0 && !strings.HasSuffix(s, "\n") && !strings.HasSuffix(s, "\t") && !strings.HasSuffix(s, " ") {
					b.WriteByte('\t')
				}
			default:
				if isHTMLBlockBreakTag(tag) {
					ensureNewline()
				}
			}

			if isHTMLBlockBreakTag(tag) {
				stack = append(stack, htmlWalkFrame{node: n, inPre: frame.inPre, exit: true})
			}
			childInPre := frame.inPre || tag == "pre"
			for c := n.LastChild; c != nil; c = c.PrevSibling {
				stack = append(stack, htmlWalkFrame{node: c, inPre: childInPre})
			}

		case xhtml.TextNode:
			txt := strings.ReplaceAll(n.Data, "\u00a0", " ")
			txt = strings.ReplaceAll(txt, "\r\n", "\n")
			txt = strings.ReplaceAll(txt, "\r", "\n")
			if frame.inPre {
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

	return normalizePlainTextLines(b.String())
}

// HTMLToIndexedPlainText converts rawHTML to plain text and truncates at a valid UTF-8
// rune boundary to at most maxBytes (defaulting to MaxIndexedHTMLTextBytes when <= 0).
func HTMLToIndexedPlainText(rawHTML string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = MaxIndexedHTMLTextBytes
	}
	return truncatePlainTextUTF8(HTMLToPlainText(rawHTML), maxBytes)
}

// ResolveFullPlainText returns the complete plain-text body for a stored message.
// A genuine text/plain body always retains priority over HTMLBody. When TextBody is empty
// or matches the capped 64 KiB HTML-derived index text written by HTMLToIndexedPlainText,
// full HTMLToPlainText(HTMLBody) is returned so long HTML-only emails (>64 KiB) keep their
// tail in reply/forward quotes and report accurate truncation in MCP reads.
func ResolveFullPlainText(textBody, htmlBody string) string {
	trimmedText := strings.TrimSpace(textBody)
	trimmedHTML := strings.TrimSpace(htmlBody)
	if trimmedHTML == "" {
		return trimmedText
	}
	if trimmedText == "" {
		return HTMLToPlainText(htmlBody)
	}
	// Stored text longer than MaxIndexedHTMLTextBytes cannot be a capped HTML-derived extract.
	if len(trimmedText) > MaxIndexedHTMLTextBytes {
		return trimmedText
	}
	// HTML far below the 64 KiB cap cannot expand past MaxIndexedHTMLTextBytes after stripping tags.
	if len(trimmedHTML) < MaxIndexedHTMLTextBytes/2 {
		return trimmedText
	}
	fullFromHTML := HTMLToPlainText(htmlBody)
	if len(fullFromHTML) > MaxIndexedHTMLTextBytes &&
		trimmedText == truncatePlainTextUTF8(fullFromHTML, MaxIndexedHTMLTextBytes) {
		return fullFromHTML
	}
	return trimmedText
}

func truncatePlainTextUTF8(plain string, maxBytes int) string {
	if maxBytes <= 0 || len(plain) <= maxBytes {
		return plain
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(plain[cut]) {
		cut--
	}
	return strings.TrimSpace(plain[:cut])
}

func isSkippedHTMLSubtree(tag string) bool {
	switch tag {
	case "head", "script", "style", "noscript", "title", "template":
		return true
	default:
		return false
	}
}

func isHTMLBlockBreakTag(tag string) bool {
	switch tag {
	case "pre", "p", "div", "tr", "li", "blockquote", "section", "article", "header", "footer", "table", "ul", "ol", "dl", "dt", "dd", "h1", "h2", "h3", "h4", "h5", "h6":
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
