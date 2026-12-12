package httpapi

import (
	"regexp"
	"sync"

	"github.com/microcosm-cc/bluemonday"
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
