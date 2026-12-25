package httpapi

import (
	"bytes"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/microcosm-cc/bluemonday"
	"github.com/nil-err/letterroost/internal/db"
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var (
	htmlPolicyOnce sync.Once
	htmlPolicy     *bluemonday.Policy
)

func emailHTMLPolicy() *bluemonday.Policy {
	htmlPolicyOnce.Do(func() {
		p := bluemonday.UGCPolicy()
		// Allow safe email layout markup & inline images while stripping scripts/forms/iframes/handlers.
		p.AllowElements("font", "center", "hr", "small", "big", "article", "section", "header", "footer", "main")
		p.AllowAttrs("align", "valign", "bgcolor", "width", "height", "border", "cellpadding", "cellspacing").
			OnElements("table", "thead", "tbody", "tfoot", "tr", "td", "th", "div", "p", "img")
		p.AllowAttrs("colspan", "rowspan").OnElements("td", "th")
		p.AllowAttrs("color", "size", "face").OnElements("font")
		p.AllowAttrs("alt", "title", "width", "height").OnElements("img")
		p.AllowURLSchemes("http", "https", "mailto", "cid")
		// Allow safe data:image/* (raster only, never data:image/svg+xml or data:text/html).
		p.AllowDataURIImages()
		p.AllowAttrs("src").Matching(regexp.MustCompile(`(?i)^(https?://|cid:|data:image/(png|jpeg|jpg|gif|webp);base64,)`)).OnElements("img")
		p.RequireNoReferrerOnLinks(true)
		p.AddTargetBlankToFullyQualifiedLinks(true)
		htmlPolicy = p
	})
	return htmlPolicy
}

// SanitizeEmailHTML performs server-side HTML sanitization prior to client DOMPurify + sandboxed iframe rendering.
func SanitizeEmailHTML(rawHTML string) string {
	if rawHTML == "" {
		return ""
	}
	return emailHTMLPolicy().Sanitize(rawHTML)
}

func normalizeContentID(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "<")
	s = strings.TrimSuffix(s, ">")
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "\r\n\t \x00/\\") {
		return ""
	}
	return strings.ToLower(s)
}

// RewriteInlineCIDImages rewrites <img src="cid:..."> in sanitized email HTML to authenticated
// relative inline attachment URLs ("./api/messages/{id}/attachments/{attId}?inline=1") strictly
// for attachments owned by messageID with safe raster image MIME types. Unmatched or unsafe cid:
// references have their src removed; non-cid URLs are left untouched.
func RewriteInlineCIDImages(sanitizedHTML, messageID string, atts []*db.Attachment) string {
	if strings.TrimSpace(sanitizedHTML) == "" || strings.TrimSpace(messageID) == "" {
		return sanitizedHTML
	}
	if !strings.Contains(strings.ToLower(sanitizedHTML), "cid:") {
		return sanitizedHTML
	}

	cidToAttID := make(map[string]string, len(atts))
	for _, att := range atts {
		if att == nil || att.ID == "" {
			continue
		}
		ct := strings.ToLower(strings.TrimSpace(att.ContentType))
		if semi := strings.IndexByte(ct, ';'); semi >= 0 {
			ct = strings.TrimSpace(ct[:semi])
		}
		if !isSafeInlineImageType(ct) {
			continue
		}
		norm := normalizeContentID(att.ContentID)
		if norm == "" {
			continue
		}
		if _, exists := cidToAttID[norm]; !exists {
			cidToAttID[norm] = att.ID
		}
	}

	bodyCtx := &xhtml.Node{
		Type:     xhtml.ElementNode,
		DataAtom: atom.Body,
		Data:     "body",
	}
	nodes, err := xhtml.ParseFragment(strings.NewReader(sanitizedHTML), bodyCtx)
	if err != nil {
		return sanitizedHTML
	}

	escapedMsgID := url.PathEscape(messageID)
	changed := false
	var walk func(n *xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, "img") {
			outAttrs := n.Attr[:0]
			for _, attr := range n.Attr {
				if attr.Namespace == "" && strings.EqualFold(attr.Key, "src") {
					rawSrc := strings.TrimSpace(attr.Val)
					if len(rawSrc) >= 4 && strings.EqualFold(rawSrc[:4], "cid:") {
						cidVal := rawSrc[4:]
						if unesc, uerr := url.PathUnescape(cidVal); uerr == nil {
							cidVal = unesc
						}
						norm := normalizeContentID(cidVal)
						if attID, ok := cidToAttID[norm]; ok {
							attr.Val = "./api/messages/" + escapedMsgID + "/attachments/" + url.PathEscape(attID) + "?inline=1"
							outAttrs = append(outAttrs, attr)
						}
						// Drop unmatched or unsafe cid: src rather than leaving a broken/unsafe reference.
						changed = true
						continue
					}
				}
				outAttrs = append(outAttrs, attr)
			}
			n.Attr = outAttrs
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	for _, n := range nodes {
		walk(n)
	}
	if !changed {
		return sanitizedHTML
	}

	var buf bytes.Buffer
	for _, n := range nodes {
		if err := xhtml.Render(&buf, n); err != nil {
			return sanitizedHTML
		}
	}
	return buf.String()
}
