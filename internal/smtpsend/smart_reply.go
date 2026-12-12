package smtpsend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/emersion/go-message"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/storage"
	xhtml "golang.org/x/net/html"
)

// ReplySourceMessage holds the parsed headers and body fields from an original message
// needed for Smart Reply-From resolution and reply/forward prefill.
type ReplySourceMessage struct {
	DeliveredTo []string
	XOriginalTo []string
	EnvelopeTo  []string
	To          []mimeparse.Address
	CC          []mimeparse.Address
	From        []mimeparse.Address
	ReplyTo     []mimeparse.Address
	MessageID   string
	InReplyTo   string
	References  []string
	Subject     string
	TextBody    string
	HTMLBody    string
	DateUTC     time.Time
	IsSent      bool
}

// ReplyFromSuggestion is the result of Smart Reply-From matching.
type ReplyFromSuggestion struct {
	Address     string `json:"address"`
	DisplayName string `json:"display_name"`
	ReplyTo     string `json:"reply_to"`
	Signature   string `json:"signature"`
	IdentityID  string `json:"identity_id,omitempty"`
	MatchSource string `json:"match_source"`
	IsCustom    bool   `json:"is_custom"`
}

// SuggestReplyFrom determines the optimal default From address when replying to origMsg on account.
// Priority order (strictly per architecture):
//  1. Delivered-To
//  2. X-Original-To
//  3. Envelope-To
//  4. To
//  5. Cc
//  6. Fallback: default account_identity -> account.Email -> first identity
//
// A candidate matches if it equals a configured account_identity, equals account.Email, or
// (when account.AllowCustomFrom is true) has a domain present in account.AllowedFromDomainsJSON.
func SuggestReplyFrom(
	account *db.Account,
	identities []*db.AccountIdentity,
	origMsg ReplySourceMessage,
) ReplyFromSuggestion {
	if account == nil {
		return ReplyFromSuggestion{}
	}

	var defaultIDN *db.AccountIdentity
	for _, idn := range identities {
		if idn != nil && idn.IsDefault {
			defaultIDN = idn
			break
		}
	}

	allowedDomains := ParseAllowedDomainsJSON(account.AllowedFromDomainsJSON)

	type candidateBucket struct {
		source string
		addrs  []string
	}
	toAddrs := make([]string, 0, len(origMsg.To))
	for _, a := range origMsg.To {
		toAddrs = append(toAddrs, a.Address)
	}
	ccAddrs := make([]string, 0, len(origMsg.CC))
	for _, a := range origMsg.CC {
		ccAddrs = append(ccAddrs, a.Address)
	}

	buckets := []candidateBucket{
		{source: "delivered_to", addrs: origMsg.DeliveredTo},
		{source: "x_original_to", addrs: origMsg.XOriginalTo},
		{source: "envelope_to", addrs: origMsg.EnvelopeTo},
		{source: "to", addrs: toAddrs},
		{source: "cc", addrs: ccAddrs},
	}

	matchCandidate := func(raw, source string) (ReplyFromSuggestion, bool) {
		cand := extractBareAddress(raw)
		if cand == "" {
			return ReplyFromSuggestion{}, false
		}
		cleanAddr, domain, err := ValidateEmailAddress(cand)
		if err != nil {
			return ReplyFromSuggestion{}, false
		}

		// 1) Configured account_identity match (highest fidelity: includes display_name/reply_to/signature).
		for _, idn := range identities {
			if idn != nil && strings.EqualFold(strings.TrimSpace(idn.Email), cleanAddr) {
				return ReplyFromSuggestion{
					Address:     cleanAddr,
					DisplayName: strings.TrimSpace(idn.DisplayName),
					ReplyTo:     strings.TrimSpace(idn.ReplyTo),
					Signature:   idn.Signature,
					IdentityID:  idn.ID,
					MatchSource: source,
					IsCustom:    false,
				}, true
			}
		}

		// 2) Account primary email match.
		if strings.TrimSpace(account.Email) != "" && strings.EqualFold(strings.TrimSpace(account.Email), cleanAddr) {
			s := ReplyFromSuggestion{
				Address:     cleanAddr,
				MatchSource: source,
				IsCustom:    false,
			}
			if defaultIDN != nil && strings.EqualFold(strings.TrimSpace(defaultIDN.Email), cleanAddr) {
				s.DisplayName = strings.TrimSpace(defaultIDN.DisplayName)
				s.ReplyTo = strings.TrimSpace(defaultIDN.ReplyTo)
				s.Signature = defaultIDN.Signature
				s.IdentityID = defaultIDN.ID
			}
			return s, true
		}

		// 3) Dynamic custom alias match when allow_custom_from=true and domain is whitelisted.
		if account.AllowCustomFrom && domainInWhitelist(domain, allowedDomains) {
			s := ReplyFromSuggestion{
				Address:     cleanAddr,
				MatchSource: source,
				IsCustom:    true,
			}
			if defaultIDN != nil {
				s.DisplayName = strings.TrimSpace(defaultIDN.DisplayName)
				s.Signature = defaultIDN.Signature
			}
			return s, true
		}

		return ReplyFromSuggestion{}, false
	}

	for _, b := range buckets {
		for _, raw := range b.addrs {
			if sug, ok := matchCandidate(raw, b.source); ok {
				return sug
			}
		}
	}

	// Fallback: default identity -> account primary email -> first identity.
	if defaultIDN != nil && strings.TrimSpace(defaultIDN.Email) != "" {
		return ReplyFromSuggestion{
			Address:     strings.TrimSpace(defaultIDN.Email),
			DisplayName: strings.TrimSpace(defaultIDN.DisplayName),
			ReplyTo:     strings.TrimSpace(defaultIDN.ReplyTo),
			Signature:   defaultIDN.Signature,
			IdentityID:  defaultIDN.ID,
			MatchSource: "default_identity",
		}
	}
	if strings.TrimSpace(account.Email) != "" {
		return ReplyFromSuggestion{
			Address:     strings.TrimSpace(account.Email),
			MatchSource: "account_email",
		}
	}
	if len(identities) > 0 && identities[0] != nil {
		return ReplyFromSuggestion{
			Address:     strings.TrimSpace(identities[0].Email),
			DisplayName: strings.TrimSpace(identities[0].DisplayName),
			ReplyTo:     strings.TrimSpace(identities[0].ReplyTo),
			Signature:   identities[0].Signature,
			IdentityID:  identities[0].ID,
			MatchSource: "default_identity",
		}
	}
	return ReplyFromSuggestion{}
}

// ExtractReplySourceFromMessage extracts full multi-value delivery/routing headers from rawEML
// when available, falling back cleanly to the indexed db.Message metadata.
func ExtractReplySourceFromMessage(msg *db.Message, rawEML io.Reader) ReplySourceMessage {
	src := ReplySourceMessage{}
	if msg != nil {
		src.MessageID = strings.TrimSpace(msg.MessageIDHeader)
		src.InReplyTo = strings.TrimSpace(msg.InReplyTo)
		src.References = parseJSONStringSlice(msg.ReferencesJSON)
		src.From = parseJSONAddresses(msg.FromJSON)
		src.To = parseJSONAddresses(msg.ToJSON)
		src.CC = parseJSONAddresses(msg.CCJSON)
		src.Subject = msg.Subject
		src.TextBody = msg.TextBody
		src.HTMLBody = msg.HTMLBody
		src.DateUTC = msg.DateUTC
		src.IsSent = msg.IsSent
		if strings.TrimSpace(msg.DeliveredTo) != "" {
			src.DeliveredTo = []string{strings.TrimSpace(msg.DeliveredTo)}
		}
		if strings.TrimSpace(msg.XOriginalTo) != "" {
			src.XOriginalTo = []string{strings.TrimSpace(msg.XOriginalTo)}
		}
		if strings.TrimSpace(msg.EnvelopeTo) != "" {
			src.EnvelopeTo = []string{strings.TrimSpace(msg.EnvelopeTo)}
		}
	}

	if rawEML == nil {
		return src
	}

	// Read only top-level header section (never buffers large attachments).
	entity, err := message.Read(io.LimitReader(rawEML, 256*1024))
	if err != nil && !message.IsUnknownCharset(err) {
		return src
	}
	if entity == nil {
		return src
	}
	h := entity.Header

	// Extract ALL occurrences of delivery headers in order.
	if vals := collectHeaderAddresses(&h, "Delivered-To"); len(vals) > 0 {
		src.DeliveredTo = vals
	} else if len(src.XOriginalTo) > 0 || len(src.EnvelopeTo) > 0 {
		// If raw .eml has no Delivered-To header, clear collapsed fallback from DB so
		// X-Original-To and Envelope-To preserve their exact distinct MatchSource!
		src.DeliveredTo = nil
	}
	if vals := collectHeaderAddresses(&h, "X-Original-To"); len(vals) > 0 {
		src.XOriginalTo = vals
	}
	if vals := collectHeaderAddresses(&h, "Envelope-To"); len(vals) > 0 {
		src.EnvelopeTo = vals
	}
	if inReplyRaw := strings.TrimSpace(h.Get("In-Reply-To")); inReplyRaw != "" {
		src.InReplyTo = inReplyRaw
	}
	if replyToRaw := strings.TrimSpace(h.Get("Reply-To")); replyToRaw != "" {
		if list, perr := mail.ParseAddressList(replyToRaw); perr == nil && len(list) > 0 {
			out := make([]mimeparse.Address, 0, len(list))
			for _, a := range list {
				out = append(out, mimeparse.Address{Name: strings.TrimSpace(a.Name), Address: strings.TrimSpace(a.Address)})
			}
			src.ReplyTo = out
		}
	}
	return src
}

func collectHeaderAddresses(h *message.Header, key string) []string {
	var out []string
	fields := h.FieldsByKey(key)
	for fields.Next() {
		raw := strings.TrimSpace(fields.Value())
		if raw == "" {
			continue
		}
		if list, err := mail.ParseAddressList(raw); err == nil && len(list) > 0 {
			for _, a := range list {
				if addr := strings.TrimSpace(a.Address); addr != "" {
					out = append(out, addr)
				}
			}
			continue
		}
		if addr := extractBareAddress(raw); addr != "" {
			out = append(out, addr)
		}
	}
	return out
}

func extractBareAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if a, err := mail.ParseAddress(raw); err == nil && a != nil {
		return strings.TrimSpace(a.Address)
	}
	return strings.TrimSpace(strings.Trim(raw, "<>"))
}

// ForwardAttachmentInfo describes an original attachment offered for inclusion during forwarding.
type ForwardAttachmentInfo struct {
	ID          string `json:"id"`
	PartID      string `json:"part_id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	IsInline    bool   `json:"is_inline"`
}

// ComposeContext is returned by GET /api/messages/:id/compose-context for reply, reply_all, and forward.
type ComposeContext struct {
	Mode                   string                  `json:"mode"`
	AccountID              string                  `json:"account_id"`
	AccountName            string                  `json:"account_name"`
	AccountEmail           string                  `json:"account_email"`
	AccountSensitivity     string                  `json:"account_sensitivity"`
	AllowCustomFrom        bool                    `json:"allow_custom_from"`
	AllowedFromDomains     []string                `json:"allowed_from_domains"`
	SuggestedFrom          ReplyFromSuggestion     `json:"suggested_from"`
	Identities             []*db.AccountIdentity   `json:"-"`
	To                     []mimeparse.Address     `json:"to"`
	CC                     []mimeparse.Address     `json:"cc"`
	Subject                string                  `json:"subject"`
	InReplyTo              string                  `json:"in_reply_to"`
	References             []string                `json:"references"`
	TextBody               string                  `json:"text_body"`
	ReplyToMessageID       string                  `json:"reply_to_message_id"`
	ForwardSourceMessageID string                  `json:"forward_source_message_id"`
	ForwardAttachments     []ForwardAttachmentInfo `json:"forward_attachments"`
}

// BuildComposeContext computes reply, reply_all, or forward compose defaults for messageID,
// including Smart Reply-From, RFC 5322 threading headers, self-excluded recipients, and quoted text.
func BuildComposeContext(
	ctx context.Context,
	store *db.Store,
	storageMgr *storage.Manager,
	messageID string,
	mode string,
) (*ComposeContext, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "", db.DraftModeReply:
		mode = db.DraftModeReply
	case db.DraftModeReplyAll, db.DraftModeForward:
	default:
		return nil, fmt.Errorf("invalid compose mode %q (expected reply, reply_all, or forward)", mode)
	}

	msg, err := db.GetMessageByID(ctx, store.DB(), messageID)
	if err != nil {
		return nil, err
	}
	account, err := db.GetAccountByID(ctx, store.DB(), msg.AccountID)
	if err != nil {
		return nil, err
	}
	identities, err := db.ListIdentitiesByAccount(ctx, store.DB(), account.ID)
	if err != nil {
		return nil, err
	}
	attachments, err := db.ListAttachmentsByMessage(ctx, store.DB(), msg.ID)
	if err != nil {
		return nil, err
	}

	var rawReader io.ReadCloser
	if storageMgr != nil && strings.TrimSpace(msg.ArchiveRelPath) != "" {
		if f, oerr := storageMgr.OpenArchive(msg.ArchiveRelPath); oerr == nil {
			rawReader = f
			defer rawReader.Close()
		}
	}

	origSrc := ExtractReplySourceFromMessage(msg, rawReader)
	suggested := SuggestReplyFrom(account, identities, origSrc)

	// Build set of our own addresses to exclude from reply_all Cc.
	selfAddrs := make(map[string]struct{})
	addSelf := func(a string) {
		a = strings.ToLower(strings.TrimSpace(a))
		if a != "" {
			selfAddrs[a] = struct{}{}
		}
	}
	addSelf(suggested.Address)
	addSelf(account.Email)
	for _, idn := range identities {
		if idn != nil {
			addSelf(idn.Email)
		}
	}

	var toList []mimeparse.Address
	var ccList []mimeparse.Address
	var subject string
	var inReplyTo string
	var references []string
	var replyToMsgID string
	var forwardSrcMsgID string
	var fwdAtts []ForwardAttachmentInfo

	switch mode {
	case db.DraftModeReply, db.DraftModeReplyAll:
		if msg.IsSent {
			toList = dedupAddresses(origSrc.To, nil)
		} else if len(origSrc.ReplyTo) > 0 {
			toList = dedupAddresses(origSrc.ReplyTo, nil)
		} else {
			toList = dedupAddresses(origSrc.From, nil)
		}
		if mode == db.DraftModeReplyAll {
			excludeForCC := make(map[string]struct{}, len(selfAddrs)+len(toList))
			for k := range selfAddrs {
				excludeForCC[k] = struct{}{}
			}
			for _, a := range toList {
				excludeForCC[strings.ToLower(strings.TrimSpace(a.Address))] = struct{}{}
			}
			combined := make([]mimeparse.Address, 0, len(origSrc.To)+len(origSrc.CC))
			combined = append(combined, origSrc.To...)
			combined = append(combined, origSrc.CC...)
			ccList = dedupAddresses(combined, excludeForCC)
		} else {
			ccList = []mimeparse.Address{}
		}
		subject = ensureReplySubject(msg.Subject)
		inReplyTo = normalizeAngleMessageID(origSrc.MessageID)
		references = BuildReplyReferences(origSrc.References, origSrc.InReplyTo, origSrc.MessageID)
		replyToMsgID = msg.ID
		fwdAtts = []ForwardAttachmentInfo{}

	case db.DraftModeForward:
		toList = []mimeparse.Address{}
		ccList = []mimeparse.Address{}
		subject = ensureForwardSubject(msg.Subject)
		references = []string{}
		forwardSrcMsgID = msg.ID
		fwdAtts = make([]ForwardAttachmentInfo, 0, len(attachments))
		for _, a := range attachments {
			fwdAtts = append(fwdAtts, ForwardAttachmentInfo{
				ID:          a.ID,
				PartID:      a.PartID,
				Filename:    a.Filename,
				ContentType: a.ContentType,
				Size:        a.Size,
				IsInline:    a.IsInline,
			})
		}
	}

	if toList == nil {
		toList = []mimeparse.Address{}
	}
	if ccList == nil {
		ccList = []mimeparse.Address{}
	}
	if references == nil {
		references = []string{}
	}

	textBody := buildQuotedComposeBody(mode, msg, suggested.Signature)
	allowedDomains := ParseAllowedDomainsJSON(account.AllowedFromDomainsJSON)
	if allowedDomains == nil {
		allowedDomains = []string{}
	}

	return &ComposeContext{
		Mode:                   mode,
		AccountID:              account.ID,
		AccountName:            account.Name,
		AccountEmail:           account.Email,
		AccountSensitivity:     account.Sensitivity,
		AllowCustomFrom:        account.AllowCustomFrom,
		AllowedFromDomains:     allowedDomains,
		SuggestedFrom:          suggested,
		Identities:             identities,
		To:                     toList,
		CC:                     ccList,
		Subject:                subject,
		InReplyTo:              inReplyTo,
		References:             references,
		TextBody:               textBody,
		ReplyToMessageID:       replyToMsgID,
		ForwardSourceMessageID: forwardSrcMsgID,
		ForwardAttachments:     fwdAtts,
	}, nil
}

// BuildReplyReferences constructs a deduplicated RFC 5322 §3.6.4 References chain:
//   - If parentRefs contains valid message identifiers, preserve them and append parentMessageID.
//   - If parentRefs is empty and parentInReplyTo contains a single valid message identifier,
//     start References with that parentInReplyTo followed by parentMessageID (deduplicated).
func BuildReplyReferences(parentRefs []string, parentInReplyTo string, parentMessageID string) []string {
	seen := make(map[string]struct{}, len(parentRefs)+2)
	out := make([]string, 0, len(parentRefs)+2)
	appendUnique := func(raw string) {
		norm := normalizeAngleMessageID(raw)
		if norm == "" {
			return
		}
		if _, ok := seen[norm]; ok {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	for _, r := range parentRefs {
		appendUnique(r)
	}
	if len(out) == 0 {
		if singleInReplyTo := parseSingleValidMessageID(parentInReplyTo); singleInReplyTo != "" {
			appendUnique(singleInReplyTo)
		}
	}
	appendUnique(parentMessageID)
	// Per RFC 5322 guidance, keep chain bounded while preserving root + latest references.
	const maxRefs = 40
	if len(out) > maxRefs {
		trimmed := make([]string, 0, maxRefs)
		trimmed = append(trimmed, out[0])
		trimmed = append(trimmed, out[len(out)-(maxRefs-1):]...)
		return trimmed
	}
	return out
}

// parseSingleValidMessageID validates that raw contains exactly ONE RFC 5322 msg-id
// (id-left@id-right, optionally enclosed in angle brackets) with no control characters
// or multiple whitespace-separated identifiers.
func parseSingleValidMessageID(raw string) string {
	if strings.ContainsAny(raw, "\r\n\x00") {
		return ""
	}
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) != 1 {
		return ""
	}
	tok := fields[0]
	var bare string
	switch {
	case strings.HasPrefix(tok, "<") && strings.HasSuffix(tok, ">"):
		bare = tok[1 : len(tok)-1]
	case !strings.ContainsAny(tok, "<>"):
		bare = tok
	default:
		return ""
	}
	if bare == "" || strings.ContainsAny(bare, " \t<>") {
		return ""
	}
	at := strings.IndexByte(bare, '@')
	if at <= 0 || at == len(bare)-1 || strings.LastIndexByte(bare, '@') != at {
		return ""
	}
	return "<" + bare + ">"
}

func normalizeAngleMessageID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.ContainsAny(s, "\r\n\x00") {
		return ""
	}
	s = strings.Trim(s, "<>")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return "<" + s + ">"
}

var (
	replyPrefixRe   = regexp.MustCompile(`(?i)^\s*(re|回复)\s*[:：]`)
	forwardPrefixRe = regexp.MustCompile(`(?i)^\s*(fwd?|转发)\s*[:：]`)
)

func ensureReplySubject(subj string) string {
	subj = strings.TrimSpace(subj)
	if subj == "" {
		return "Re: "
	}
	if replyPrefixRe.MatchString(subj) {
		return subj
	}
	return "Re: " + subj
}

func ensureForwardSubject(subj string) string {
	subj = strings.TrimSpace(subj)
	if subj == "" {
		return "Fwd: "
	}
	if forwardPrefixRe.MatchString(subj) {
		return subj
	}
	return "Fwd: " + subj
}

func dedupAddresses(addrs []mimeparse.Address, exclude map[string]struct{}) []mimeparse.Address {
	seen := make(map[string]struct{}, len(addrs))
	out := make([]mimeparse.Address, 0, len(addrs))
	for _, a := range addrs {
		clean := strings.TrimSpace(a.Address)
		if clean == "" {
			continue
		}
		low := strings.ToLower(clean)
		if _, skip := exclude[low]; skip {
			continue
		}
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, mimeparse.Address{Name: strings.TrimSpace(a.Name), Address: clean})
	}
	return out
}

func buildQuotedComposeBody(mode string, msg *db.Message, signature string) string {
	var b strings.Builder
	if sig := strings.TrimSpace(signature); sig != "" {
		b.WriteString("\n\n-- \n")
		b.WriteString(sig)
	}

	origBody := strings.TrimSpace(msg.TextBody)
	if origBody == "" && strings.TrimSpace(msg.HTMLBody) != "" {
		origBody = htmlToPlainText(msg.HTMLBody)
	}
	if origBody == "" && strings.TrimSpace(msg.Snippet) != "" {
		origBody = strings.TrimSpace(msg.Snippet)
	}
	dateStr := msg.DateUTC.UTC().Format("2006-01-02 15:04 UTC")
	fromStr := strings.TrimSpace(msg.FromText)
	if fromStr == "" {
		fromStr = "(unknown)"
	}

	if mode == db.DraftModeForward {
		b.WriteString("\n\n---------- Forwarded message ---------\n")
		b.WriteString("From: " + fromStr + "\n")
		b.WriteString("Date: " + dateStr + "\n")
		b.WriteString("Subject: " + msg.Subject + "\n")
		if strings.TrimSpace(msg.ToText) != "" {
			b.WriteString("To: " + strings.TrimSpace(msg.ToText) + "\n")
		}
		b.WriteString("\n")
		b.WriteString(origBody)
		return b.String()
	}

	b.WriteString(fmt.Sprintf("\n\nOn %s, %s wrote:\n", dateStr, fromStr))
	if origBody != "" {
		for _, line := range strings.Split(strings.ReplaceAll(origBody, "\r\n", "\n"), "\n") {
			b.WriteString("> ")
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// htmlToPlainText converts an HTML email body into complete plain text without length truncation,
// stripping <script>/<style>/<head>/<noscript>/<title>/<template> blocks and comments, preserving
// block/line-break structure, and decoding HTML entities.
func htmlToPlainText(rawHTML string) string {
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

func parseJSONAddresses(raw string) []mimeparse.Address {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []mimeparse.Address
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func parseJSONStringSlice(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}
