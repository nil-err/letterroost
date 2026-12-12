package httpapi

import (
	"strings"
	"time"
	"unicode"

	"github.com/nil-err/letterroost/internal/db"
)

// ParseSearchQuery parses structured search qualifiers (account:, from:, to:, folder:,
// has:attachment, state:, after:, before:) alongside free-text FTS5/LIKE query terms.
// Quoted values like folder:"项目 分类/学术论文" are supported.
func ParseSearchQuery(raw string, base db.SearchFilter) db.SearchFilter {
	tokens := tokenizeSearch(raw)
	var freeTerms []string

	for _, tok := range tokens {
		colon := strings.IndexByte(tok, ':')
		if colon <= 0 {
			freeTerms = append(freeTerms, tok)
			continue
		}
		key := strings.ToLower(tok[:colon])
		val := strings.Trim(tok[colon+1:], `"'`)
		if val == "" {
			freeTerms = append(freeTerms, tok)
			continue
		}

		switch key {
		case "account":
			base.AccountName = val
		case "from":
			base.From = val
		case "to":
			base.To = val
		case "folder":
			if clean, err := db.CleanFolderPath(val); err == nil {
				base.FolderPath = clean
			} else {
				base.FolderPath = val
			}
		case "has":
			if strings.EqualFold(val, "attachment") || strings.EqualFold(val, "attachments") {
				base.HasAttachment = true
			} else {
				freeTerms = append(freeTerms, tok)
			}
		case "state":
			base.State = strings.ToUpper(val)
		case "after":
			if t, ok := parseQueryDate(val); ok {
				base.After = &t
			}
		case "before":
			if t, ok := parseQueryDate(val); ok {
				base.Before = &t
			}
		default:
			freeTerms = append(freeTerms, tok)
		}
	}

	base.Query = strings.TrimSpace(strings.Join(freeTerms, " "))
	return base
}

func tokenizeSearch(raw string) []string {
	var tokens []string
	var cur strings.Builder
	var quote rune

	for _, r := range raw {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
		case unicode.IsSpace(r):
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func parseQueryDate(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02",
		"2006/01/02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
