package mimeparse

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"
)

func init() {
	message.CharsetReader = charsetReader
}

// Address represents a parsed RFC 5322 name + email address pair.
type Address struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address"`
}

// AttachmentMeta holds lightweight attachment metadata without keeping binary content in memory.
type AttachmentMeta struct {
	PartID      string
	Filename    string
	ContentType string
	Size        int64
	ContentID   string
	IsInline    bool
	SHA256      string
}

// ParsedMessage holds extracted metadata, bodies, and non-fatal parse warnings for an RFC 5322 email.
type ParsedMessage struct {
	MessageID               string
	InReplyTo               string
	References              []string
	DeliveredTo             string
	XOriginalTo             string
	EnvelopeTo              string
	From                    []Address
	FromText                string
	To                      []Address
	ToText                  string
	CC                      []Address
	BCC                     []Address
	Subject                 string
	DateUTC                 time.Time
	HasDate                 bool
	TextBody                string
	TextBodyDerivedFromHTML bool
	HTMLBody                string
	Snippet                 string
	Attachments             []AttachmentMeta
	ParseWarning            string
}

// FormatAddressesJSON serializes an address slice to compact JSON ("[]" when empty).
func FormatAddressesJSON(addrs []Address) string {
	if len(addrs) == 0 {
		return "[]"
	}
	b, err := json.Marshal(addrs)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// FormatStringsJSON serializes a string slice to compact JSON ("[]" when empty).
func FormatStringsJSON(vals []string) string {
	if len(vals) == 0 {
		return "[]"
	}
	b, err := json.Marshal(vals)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func lookupEncoding(charset string) encoding.Encoding {
	cs := strings.ToLower(strings.TrimSpace(strings.Trim(charset, `"'`)))
	switch cs {
	case "", "utf-8", "utf8", "us-ascii", "ascii", "ansi_x3.4-1968":
		return nil // UTF-8 / ASCII passthrough
	case "gb2312", "gbk", "gb18030", "gb_2312", "gb_2312-80", "x-gbk", "cp936", "ms936", "csgb2312", "chinese":
		// GB18030 is a strict superset of GB2312 and GBK used across legacy Chinese mailers.
		return simplifiedchinese.GB18030
	case "big5", "big5-hkscs", "csbig5", "cp950":
		return traditionalchinese.Big5
	case "iso-2022-jp", "csiso2022jp":
		return japanese.ISO2022JP
	case "shift_jis", "shift-jis", "sjis", "cp932", "ms932", "windows-31j":
		return japanese.ShiftJIS
	case "euc-jp", "eucjp":
		return japanese.EUCJP
	case "euc-kr", "euckr", "ks_c_5601-1987", "cp949":
		return korean.EUCKR
	case "windows-1252", "cp1252", "latin1", "iso-8859-1", "iso_8859-1":
		return charmap.Windows1252
	}
	if enc, err := htmlindex.Get(cs); err == nil && enc != nil {
		return enc
	}
	if enc, err := ianaindex.MIME.Encoding(cs); err == nil && enc != nil {
		return enc
	}
	if enc, err := ianaindex.IANA.Encoding(cs); err == nil && enc != nil {
		return enc
	}
	return nil
}

func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	cs := strings.ToLower(strings.TrimSpace(strings.Trim(charset, `"'`)))
	if cs == "" || cs == "utf-8" || cs == "utf8" || cs == "us-ascii" || cs == "ascii" || cs == "ansi_x3.4-1968" {
		return input, nil
	}
	enc := lookupEncoding(cs)
	if enc == nil {
		return nil, fmt.Errorf("unsupported charset %q", charset)
	}
	return transform.NewReader(input, enc.NewDecoder()), nil
}

var wordDecoder = &mime.WordDecoder{
	CharsetReader: charsetReader,
}

// ParseBytes parses an in-memory RFC 5322 email byte slice.
func ParseBytes(raw []byte) *ParsedMessage {
	return Parse(bytes.NewReader(raw))
}

// Parse parses an RFC 5322 byte stream defensively: malformed headers, unknown charsets,
// or broken MIME boundaries never panic; instead ParseWarning records diagnostic notes
// while extracting as many fields as possible.
func Parse(r io.Reader) *ParsedMessage {
	res := &ParsedMessage{}
	var warnings []string
	addWarn := func(msg string) {
		msg = strings.TrimSpace(msg)
		if msg == "" {
			return
		}
		for _, w := range warnings {
			if w == msg {
				return
			}
		}
		warnings = append(warnings, msg)
	}

	// Read headers/body safely. We spool the stream only if fallback parsing is needed,
	// while still streaming large attachment bodies through io.Discard during MIME walk.
	// To avoid loading huge multi-10MB emails fully into RAM just for fallback, we peek
	// only the first 64 KiB for fallback header recovery if message.Read fails outright.
	const peekLimit = 64 * 1024
	var peekBuf bytes.Buffer
	tee := io.TeeReader(r, &limitedWriter{w: &peekBuf, limit: peekLimit})

	entity, err := message.Read(tee)
	if err != nil {
		if message.IsUnknownCharset(err) {
			addWarn("top-level charset: " + err.Error())
		} else {
			addWarn("mime parse error: " + err.Error())
			// Drain remainder if small? No, fallback strictly from peekBuf so we never OOM.
			fallbackParseFromBytes(peekBuf.Bytes(), res, addWarn)
			finalizeParsedMessage(res, warnings)
			return res
		}
	}
	if entity == nil {
		addWarn("empty message entity")
		fallbackParseFromBytes(peekBuf.Bytes(), res, addWarn)
		finalizeParsedMessage(res, warnings)
		return res
	}

	extractHeaders(&entity.Header, res, addWarn)

	var textParts []string
	var htmlParts []string
	budget := &bodyBudget{
		textRemain: maxTotalTextBodyBytes,
		htmlRemain: maxTotalHTMLBodyBytes,
	}
	walkEntity(entity, "1", res, &textParts, &htmlParts, budget, addWarn, 0)

	res.TextBody = truncateUTF8Bytes(strings.TrimSpace(strings.Join(textParts, "\n\n")), maxTotalTextBodyBytes)
	res.HTMLBody = truncateUTF8Bytes(strings.TrimSpace(strings.Join(htmlParts, "\n")), maxTotalHTMLBodyBytes)
	finalizeParsedMessage(res, warnings)
	return res
}

type limitedWriter struct {
	w     io.Writer
	limit int
	wrote int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	origLen := len(p)
	if l.wrote < l.limit {
		remain := l.limit - l.wrote
		chunk := p
		if len(chunk) > remain {
			chunk = p[:remain]
		}
		n, err := l.w.Write(chunk)
		l.wrote += n
		if err != nil {
			return origLen, err
		}
	}
	return origLen, nil
}

func extractHeaders(h *message.Header, res *ParsedMessage, addWarn func(string)) {
	res.MessageID = cleanMessageID(h.Get("Message-ID"))
	res.InReplyTo = cleanMessageID(h.Get("In-Reply-To"))
	res.References = parseReferences(h.Get("References"))

	res.DeliveredTo = cleanSingleAddress(h.Get("Delivered-To"))
	res.XOriginalTo = cleanSingleAddress(h.Get("X-Original-To"))
	res.EnvelopeTo = cleanSingleAddress(h.Get("Envelope-To"))
	if res.DeliveredTo == "" {
		if res.XOriginalTo != "" {
			res.DeliveredTo = res.XOriginalTo
		} else if res.EnvelopeTo != "" {
			res.DeliveredTo = res.EnvelopeTo
		}
	}

	res.Subject = decodeHeaderValue(h.Get("Subject"), addWarn)

	res.From, res.FromText = parseAddressHeader(h.Get("From"), "From", addWarn)
	res.To, res.ToText = parseAddressHeader(h.Get("To"), "To", addWarn)
	res.CC, _ = parseAddressHeader(h.Get("Cc"), "Cc", addWarn)
	res.BCC, _ = parseAddressHeader(h.Get("Bcc"), "Bcc", addWarn)

	if dateRaw := strings.TrimSpace(h.Get("Date")); dateRaw != "" {
		if dt, ok := parseFlexibleDate(dateRaw); ok {
			res.DateUTC = dt.UTC()
			res.HasDate = true
		} else {
			addWarn(fmt.Sprintf("unparseable Date header: %q", truncateRunes(dateRaw, 80)))
		}
	}
}

const (
	maxMIMEWalkDepth      = 16
	maxTextBodyBytes      = 4 * 1024 * 1024 // cap indexed text/html per part at 4 MiB to keep DB bounded
	maxTotalTextBodyBytes = 4 * 1024 * 1024 // cap total accumulated text/plain output across all parts
	maxTotalHTMLBodyBytes = 4 * 1024 * 1024 // cap total accumulated text/html output across all parts
)

type bodyBudget struct {
	textRemain int
	htmlRemain int
	textWarned bool
	htmlWarned bool
}

func walkEntity(e *message.Entity, partID string, res *ParsedMessage, textParts, htmlParts *[]string, budget *bodyBudget, addWarn func(string), depth int) {
	if e == nil || depth > maxMIMEWalkDepth {
		if depth > maxMIMEWalkDepth {
			addWarn("max MIME nesting depth exceeded")
		}
		return
	}

	mediaType, params, err := e.Header.ContentType()
	if err != nil {
		addWarn("malformed Content-Type: " + err.Error())
		mediaType = "text/plain"
		params = nil
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" {
		mediaType = "text/plain"
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		mr := e.MultipartReader()
		if mr == nil {
			addWarn("multipart reader nil for " + mediaType)
			return
		}
		idx := 0
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			idx++
			childID := fmt.Sprintf("%s.%d", partID, idx)
			if err != nil {
				if message.IsUnknownCharset(err) {
					addWarn("part " + childID + " charset: " + err.Error())
				} else {
					addWarn("part " + childID + " read error: " + err.Error())
					break
				}
			}
			if part != nil {
				walkEntity(part, childID, res, textParts, htmlParts, budget, addWarn, depth+1)
			}
		}
		return
	}

	disp, dispParams, dispErr := e.Header.ContentDisposition()
	if dispErr != nil && strings.TrimSpace(e.Header.Get("Content-Disposition")) != "" {
		addWarn("malformed Content-Disposition: " + dispErr.Error())
	}
	disp = strings.ToLower(strings.TrimSpace(disp))

	filename := ""
	if dispParams != nil {
		filename = decodeHeaderValue(dispParams["filename"], addWarn)
	}
	if filename == "" && params != nil {
		filename = decodeHeaderValue(params["name"], addWarn)
	}

	contentID := strings.Trim(strings.TrimSpace(e.Header.Get("Content-ID")), "<>")
	isInline := disp == "inline" || (contentID != "" && disp != "attachment")
	isAttachment := disp == "attachment" || filename != "" || (mediaType != "text/plain" && mediaType != "text/html")

	if isAttachment {
		// Stream attachment bytes directly through SHA-256 without buffering in RAM.
		h := sha256.New()
		n, err := io.Copy(h, e.Body)
		if err != nil {
			addWarn(fmt.Sprintf("attachment %s read error: %v", partID, err))
		}
		res.Attachments = append(res.Attachments, AttachmentMeta{
			PartID:      partID,
			Filename:    filename,
			ContentType: mediaType,
			Size:        n,
			ContentID:   contentID,
			IsInline:    isInline && disp != "attachment",
			SHA256:      hex.EncodeToString(h.Sum(nil)),
		})
		return
	}

	var remainPtr *int
	var warnedPtr *bool
	var budgetLabel string
	switch mediaType {
	case "text/plain":
		remainPtr = &budget.textRemain
		warnedPtr = &budget.textWarned
		budgetLabel = "text"
	case "text/html":
		remainPtr = &budget.htmlRemain
		warnedPtr = &budget.htmlWarned
		budgetLabel = "html"
	}

	readLimit := int64(maxTextBodyBytes)
	if remainPtr != nil {
		if *remainPtr <= 0 {
			if !*warnedPtr {
				*warnedPtr = true
				addWarn("total " + budgetLabel + " body budget exceeded; truncated")
			}
			_, _ = io.Copy(io.Discard, e.Body)
			return
		}
		if int64(*remainPtr) < readLimit {
			readLimit = int64(*remainPtr)
		}
	}

	rawBody, err := io.ReadAll(io.LimitReader(e.Body, readLimit+1))
	if err != nil {
		addWarn(fmt.Sprintf("body part %s read error: %v", partID, err))
	}
	truncated := int64(len(rawBody)) > readLimit
	if truncated {
		rawBody = trimIncompleteTrailingUTF8(rawBody[:readLimit])
		if warnedPtr != nil && !*warnedPtr {
			*warnedPtr = true
			addWarn("total " + budgetLabel + " body budget exceeded; truncated")
		}
	}
	// Drain any excess past readLimit cleanly.
	_, _ = io.Copy(io.Discard, e.Body)

	bodyStr := ensureUTF8(rawBody)
	if strings.TrimSpace(bodyStr) == "" {
		return
	}
	if remainPtr != nil {
		sepLen := 0
		if mediaType == "text/plain" && len(*textParts) > 0 {
			sepLen = 2 // "\n\n"
		} else if mediaType == "text/html" && len(*htmlParts) > 0 {
			sepLen = 1 // "\n"
		}
		avail := *remainPtr - sepLen
		if avail <= 0 {
			if !*warnedPtr {
				*warnedPtr = true
				addWarn("total " + budgetLabel + " body budget exceeded; truncated")
			}
			*remainPtr = 0
			return
		}
		if len(bodyStr) > avail {
			// Ensure UTF-8 replacement expansion and part separators cannot breach message-wide budget.
			bodyStr = truncateUTF8Bytes(bodyStr, avail)
			if !*warnedPtr {
				*warnedPtr = true
				addWarn("total " + budgetLabel + " body budget exceeded; truncated")
			}
		}
		*remainPtr -= sepLen + len(bodyStr)
	}
	switch mediaType {
	case "text/plain":
		*textParts = append(*textParts, bodyStr)
	case "text/html":
		*htmlParts = append(*htmlParts, bodyStr)
	}
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut]
}

// trimIncompleteTrailingUTF8 drops an incomplete trailing multi-byte UTF-8 sequence (1–3 bytes)
// introduced by slicing a stream at a hard byte budget, ONLY when the prefix before that sequence
// is valid UTF-8. Genuine non-UTF-8 encodings (e.g. GB18030) are preserved intact for fallback.
func trimIncompleteTrailingUTF8(raw []byte) []byte {
	if len(raw) == 0 || utf8.Valid(raw) {
		return raw
	}
	// Walk back at most 3 bytes over UTF-8 continuation bytes (10xxxxxx) to locate the lead byte.
	i := len(raw) - 1
	minIdx := len(raw) - 4
	if minIdx < 0 {
		minIdx = 0
	}
	for i > minIdx && (raw[i]&0xC0) == 0x80 {
		i--
	}
	if !utf8.FullRune(raw[i:]) && utf8.Valid(raw[:i]) {
		return raw[:i]
	}
	return raw
}

func fallbackParseFromBytes(raw []byte, res *ParsedMessage, addWarn func(string)) {
	if len(raw) == 0 {
		return
	}
	// Try standard net/mail first.
	if m, err := mail.ReadMessage(bytes.NewReader(raw)); err == nil {
		var h message.Header
		for k, vals := range m.Header {
			for _, v := range vals {
				h.Add(k, v)
			}
		}
		extractHeaders(&h, res, addWarn)
		b, _ := io.ReadAll(io.LimitReader(m.Body, maxTextBodyBytes+1))
		if len(b) > maxTextBodyBytes {
			b = trimIncompleteTrailingUTF8(b[:maxTextBodyBytes])
		}
		res.TextBody = strings.TrimSpace(ensureUTF8(b))
		return
	}

	// Best-effort line scanner for severely malformed messages.
	var sepIdx int
	var sepLen int
	if i := bytes.Index(raw, []byte("\r\n\r\n")); i >= 0 {
		sepIdx, sepLen = i, 4
	} else if i := bytes.Index(raw, []byte("\n\n")); i >= 0 {
		sepIdx, sepLen = i, 2
	} else {
		sepIdx, sepLen = len(raw), 0
	}

	headerBlock := string(raw[:sepIdx])
	lines := strings.Split(strings.ReplaceAll(headerBlock, "\r\n", "\n"), "\n")
	var unfolded []string
	for _, line := range lines {
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') && len(unfolded) > 0 {
			unfolded[len(unfolded)-1] += " " + strings.TrimSpace(line)
		} else {
			unfolded = append(unfolded, line)
		}
	}
	var h message.Header
	for _, line := range unfolded {
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		if key != "" && !strings.ContainsAny(key, " \t") {
			h.Add(key, val)
		}
	}
	extractHeaders(&h, res, addWarn)

	if sepIdx+sepLen < len(raw) {
		res.TextBody = strings.TrimSpace(ensureUTF8(raw[sepIdx+sepLen:]))
	} else if res.Subject == "" && res.FromText == "" {
		res.TextBody = strings.TrimSpace(ensureUTF8(raw))
	}
}

func finalizeParsedMessage(res *ParsedMessage, warnings []string) {
	if res.TextBody == "" && res.HTMLBody != "" {
		res.TextBody = HTMLToIndexedPlainText(res.HTMLBody, MaxIndexedHTMLTextBytes)
		if res.TextBody != "" {
			res.TextBodyDerivedFromHTML = true
		}
	}
	if res.TextBody != "" {
		res.Snippet = buildSnippet(res.TextBody, 240)
	}
	if len(warnings) > 0 {
		res.ParseWarning = strings.Join(warnings, "; ")
	}
}

func decodeHeaderValue(raw string, addWarn func(string)) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	decoded, err := wordDecoder.DecodeHeader(raw)
	if err != nil {
		addWarn("header decode warning: " + err.Error())
		decoded = raw
	}
	return ensureUTF8([]byte(decoded))
}

func ensureUTF8(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if utf8.Valid(raw) {
		return string(raw)
	}
	// Try GB18030 fallback for unlabelled legacy Chinese mail headers/bodies.
	if decoded, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), raw); err == nil && utf8.Valid(decoded) {
		return string(decoded)
	}
	return strings.ToValidUTF8(string(raw), "\uFFFD")
}

func parseAddressHeader(raw, headerName string, addWarn func(string)) ([]Address, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, ""
	}
	parser := mail.AddressParser{WordDecoder: wordDecoder}
	parsed, err := parser.ParseList(raw)
	if err != nil {
		// Retry after decoding header words in case quotes/UTF-8 caused strict RFC 5322 failure.
		decodedRaw := decodeHeaderValue(raw, addWarn)
		if parsed2, err2 := parser.ParseList(decodedRaw); err2 == nil {
			parsed = parsed2
		} else {
			addWarn(fmt.Sprintf("malformed %s header: %v", headerName, err))
			return fallbackExtractAddresses(decodedRaw), decodedRaw
		}
	}

	addrs := make([]Address, 0, len(parsed))
	parts := make([]string, 0, len(parsed))
	for _, a := range parsed {
		name := ensureUTF8([]byte(strings.TrimSpace(a.Name)))
		addr := strings.TrimSpace(a.Address)
		addrs = append(addrs, Address{Name: name, Address: addr})
		if name != "" {
			parts = append(parts, fmt.Sprintf("%s <%s>", name, addr))
		} else {
			parts = append(parts, addr)
		}
	}
	return addrs, strings.Join(parts, ", ")
}

var emailRegex = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

func fallbackExtractAddresses(s string) []Address {
	matches := emailRegex.FindAllString(s, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]Address, 0, len(matches))
	for _, m := range matches {
		low := strings.ToLower(m)
		if _, ok := seen[low]; ok {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, Address{Address: m})
	}
	return out
}

func cleanMessageID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if i := strings.IndexByte(raw, '<'); i >= 0 {
		if j := strings.IndexByte(raw[i:], '>'); j > 0 {
			return raw[i : i+j+1]
		}
	}
	fields := strings.Fields(raw)
	if len(fields) > 0 {
		return fields[0]
	}
	return raw
}

func parseReferences(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var refs []string
	for _, tok := range strings.Fields(raw) {
		c := cleanMessageID(tok)
		if c != "" {
			refs = append(refs, c)
		}
	}
	return refs
}

func cleanSingleAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if a, err := mail.ParseAddress(raw); err == nil {
		return strings.TrimSpace(a.Address)
	}
	if m := emailRegex.FindString(raw); m != "" {
		return m
	}
	return strings.Trim(raw, "<>")
}

var (
	trailingParenTZ   = regexp.MustCompile(`(?:\s*\([^)]*\))+\s*$`)
	weekdayCommaRegex = regexp.MustCompile(`^([A-Za-z]{3,9})\s*,\s*`)
	namedTZOffsetRe   = regexp.MustCompile(`(?i)\s+(?:UTC|GMT)\s*([+-])(?:(\d{2})(\d{2})|(\d{1,2}):(\d{2})|(\d{1,2}))$`)

	// Ordered from explicit numeric offsets -> timezone-less UTC -> named zone abbreviations (MST)
	// so explicit offsets always take precedence over Go's permissive MST token.
	flexibleDateLayouts = []string{
		// Explicit numeric timezone offsets.
		time.RFC1123Z,
		time.RFC822Z,
		time.RFC3339,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 -07:00",
		"2 Jan 2006 15:04:05 -07:00",
		"Mon, 2 Jan 2006 15:04 -0700",
		"2 Jan 2006 15:04 -0700",
		"Mon, 2 Jan 2006 15:04 -07:00",
		"2 Jan 2006 15:04 -07:00",
		"Mon, 2 Jan 06 15:04:05 -0700",
		"2 Jan 06 15:04:05 -0700",
		"Mon, 2 Jan 06 15:04:05 -07:00",
		"2 Jan 06 15:04:05 -07:00",
		"Mon, 2 January 2006 15:04:05 -0700",
		"2 January 2006 15:04:05 -0700",
		"Mon, 2 January 2006 15:04:05 -07:00",
		"2 January 2006 15:04:05 -07:00",
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05 -07:00",
		"2006/01/02 15:04:05 -0700",
		"2006/01/02 15:04:05 -07:00",

		// Timezone-less dates (interpreted as UTC by time.Parse).
		"Mon, 2 Jan 2006 15:04:05",
		"2 Jan 2006 15:04:05",
		"Mon, 2 Jan 2006 15:04",
		"2 Jan 2006 15:04",
		"Mon, 2 Jan 06 15:04:05",
		"2 Jan 06 15:04:05",
		"Mon, 2 January 2006 15:04:05",
		"2 January 2006 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006/01/02 15:04:05",
		"Mon Jan 2 15:04:05 2006",
		"Mon Jan _2 15:04:05 2006",

		// Named timezone abbreviation fallbacks.
		time.RFC1123,
		time.RFC822,
		"Mon, 2 Jan 2006 15:04:05 MST",
		"2 Jan 2006 15:04:05 MST",
	}
)

func cleanDateHeader(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = trailingParenTZ.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return ""
	}
	s = weekdayCommaRegex.ReplaceAllString(s, "$1, ")
	s = normalizeNamedTZOffset(s)
	return s
}

func normalizeNamedTZOffset(s string) string {
	sub := namedTZOffsetRe.FindStringSubmatch(s)
	if sub == nil {
		return s
	}
	sign := sub[1]
	var hStr, mStr string
	switch {
	case sub[2] != "":
		hStr, mStr = sub[2], sub[3]
	case sub[4] != "":
		hStr, mStr = sub[4], sub[5]
	default:
		hStr, mStr = sub[6], "00"
	}
	h, err1 := strconv.Atoi(hStr)
	m, err2 := strconv.Atoi(mStr)
	if err1 != nil || err2 != nil || h > 23 || m > 59 {
		return s
	}
	return s[:len(s)-len(sub[0])] + fmt.Sprintf(" %s%02d%02d", sign, h, m)
}

func parseFlexibleDate(raw string) (time.Time, bool) {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}, false
	}
	if dt, err := mail.ParseDate(raw); err == nil {
		return dt.UTC(), true
	}
	cleaned := cleanDateHeader(raw)
	if cleaned == "" {
		return time.Time{}, false
	}
	if dt, err := mail.ParseDate(cleaned); err == nil {
		return dt.UTC(), true
	}
	for _, layout := range flexibleDateLayouts {
		if dt, err := time.Parse(layout, cleaned); err == nil {
			return dt.UTC(), true
		}
	}
	return time.Time{}, false
}

func buildSnippet(s string, maxRunes int) string {
	var b strings.Builder
	inSpace := true
	count := 0
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace && count < maxRunes {
				b.WriteByte(' ')
				count++
				inSpace = true
			}
			continue
		}
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
		inSpace = false
	}
	return strings.TrimSpace(b.String())
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
}
