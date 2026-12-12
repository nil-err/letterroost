package smtpsend

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"strings"
	"time"

	gomail "github.com/emersion/go-message/mail"
	"github.com/nil-err/letterroost/internal/mimeparse"
)

// AttachmentPayload describes an attachment to embed in a composed RFC 5322 MIME message.
type AttachmentPayload struct {
	Filename    string
	ContentType string
	Data        []byte
	Open        func() (io.ReadCloser, error)
}

// ComposeInput specifies all fields for building a standards-compliant RFC 5322 message.
type ComposeInput struct {
	From        mimeparse.Address
	ReplyTo     string
	To          []mimeparse.Address
	Cc          []mimeparse.Address
	Bcc         []mimeparse.Address
	Subject     string
	TextBody    string
	HTMLBody    string
	InReplyTo   string
	References  []string
	MessageID   string    // optional override; auto-generated using From domain if empty
	Date        time.Time // defaults to time.Now().UTC()
	Attachments []AttachmentPayload
}

// ComposedMessage holds the wire-ready RFC 5322 bytes (strictly free of any Bcc: header)
// along with aligned SMTP envelope parameters.
type ComposedMessage struct {
	MessageID    string // includes angle brackets, e.g. <...@example.org>
	Date         time.Time
	EnvelopeFrom string
	RcptTo       []string // deduplicated To + Cc + Bcc addresses for SMTP RCPT TO
	Raw          []byte
	BCC          []mimeparse.Address
}

// ComposeMIME builds an RFC 5322 byte stream using github.com/emersion/go-message/mail:
//   - Strictly rejects CR/LF/NUL header injection across all headers and attachment metadata.
//   - Generates a unique Message-ID using the resolved From address domain.
//   - Encodes non-ASCII display names and Subject via RFC 2047 automatically.
//   - Sets In-Reply-To and deduplicated References headers when replying.
//   - NEVER writes Bcc addresses into any outgoing RFC 5322 header (Bcc is placed ONLY in RcptTo).
func ComposeMIME(in ComposeInput) (*ComposedMessage, error) {
	if err := CheckNoCRLF("From.Name", in.From.Name); err != nil {
		return nil, err
	}
	fromAddr, fromDomain, err := ValidateEmailAddress(in.From.Address)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidFromAddress, err)
	}
	fromName := strings.TrimSpace(in.From.Name)

	if err := CheckNoCRLF("Subject", in.Subject); err != nil {
		return nil, err
	}
	if err := CheckNoCRLF("Reply-To", in.ReplyTo); err != nil {
		return nil, err
	}
	if err := CheckNoCRLF("In-Reply-To", in.InReplyTo); err != nil {
		return nil, err
	}
	if err := CheckNoCRLF("Message-ID", in.MessageID); err != nil {
		return nil, err
	}

	var replyToAddr string
	if rt := strings.TrimSpace(in.ReplyTo); rt != "" {
		replyToAddr, _, err = ValidateEmailAddress(rt)
		if err != nil {
			return nil, fmt.Errorf("invalid Reply-To: %w", err)
		}
	}

	toList, err := validateAddressSlice("To", in.To)
	if err != nil {
		return nil, err
	}
	ccList, err := validateAddressSlice("Cc", in.Cc)
	if err != nil {
		return nil, err
	}
	bccList, err := validateAddressSlice("Bcc", in.Bcc)
	if err != nil {
		return nil, err
	}

	// Build deduplicated SMTP RCPT TO list across To + Cc + Bcc.
	rcptSeen := make(map[string]struct{}, len(toList)+len(ccList)+len(bccList))
	rcptTo := make([]string, 0, len(toList)+len(ccList)+len(bccList))
	addRcpt := func(list []*gomail.Address) {
		for _, a := range list {
			low := strings.ToLower(a.Address)
			if _, ok := rcptSeen[low]; !ok {
				rcptSeen[low] = struct{}{}
				rcptTo = append(rcptTo, a.Address)
			}
		}
	}
	addRcpt(toList)
	addRcpt(ccList)
	addRcpt(bccList)
	if len(rcptTo) == 0 {
		return nil, ErrNoRecipients
	}

	// Validate attachment filenames and content types before writing.
	for i, att := range in.Attachments {
		if err := CheckNoCRLF(fmt.Sprintf("attachment[%d].filename", i), att.Filename); err != nil {
			return nil, err
		}
		if err := CheckNoCRLF(fmt.Sprintf("attachment[%d].content_type", i), att.ContentType); err != nil {
			return nil, err
		}
		if strings.TrimSpace(att.Filename) == "" {
			return nil, fmt.Errorf("attachment[%d] filename must not be empty", i)
		}
	}

	date := in.Date.UTC()
	if date.IsZero() {
		date = time.Now().UTC()
	}

	bareMsgID := strings.Trim(strings.TrimSpace(in.MessageID), "<>")
	if bareMsgID == "" {
		bareMsgID, err = generateBareMessageID(date, fromDomain)
		if err != nil {
			return nil, fmt.Errorf("generate message-id: %w", err)
		}
	} else if strings.ContainsAny(bareMsgID, " \t\r\n<>") || !strings.Contains(bareMsgID, "@") {
		return nil, fmt.Errorf("invalid Message-ID %q", in.MessageID)
	}

	var hdr gomail.Header
	hdr.SetDate(date)
	hdr.SetMessageID(bareMsgID)
	hdr.SetAddressList("From", []*gomail.Address{{Name: fromName, Address: fromAddr}})
	if len(toList) > 0 {
		hdr.SetAddressList("To", toList)
	}
	if len(ccList) > 0 {
		hdr.SetAddressList("Cc", ccList)
	}
	if replyToAddr != "" {
		hdr.SetAddressList("Reply-To", []*gomail.Address{{Address: replyToAddr}})
	}
	hdr.SetSubject(in.Subject)

	if inReply := strings.Trim(strings.TrimSpace(in.InReplyTo), "<>"); inReply != "" {
		if err := CheckNoCRLF("In-Reply-To", inReply); err != nil {
			return nil, err
		}
		if strings.ContainsAny(inReply, " \t<>") {
			return nil, fmt.Errorf("invalid In-Reply-To message-id %q", in.InReplyTo)
		}
		hdr.SetMsgIDList("In-Reply-To", []string{inReply})
	}
	if len(in.References) > 0 {
		bareRefs := make([]string, 0, len(in.References))
		seenRef := make(map[string]struct{}, len(in.References))
		for _, r := range in.References {
			if err := CheckNoCRLF("References", r); err != nil {
				return nil, err
			}
			clean := strings.Trim(strings.TrimSpace(r), "<>")
			if clean == "" || strings.ContainsAny(clean, " \t<>") {
				continue
			}
			if _, dup := seenRef[clean]; dup {
				continue
			}
			seenRef[clean] = struct{}{}
			bareRefs = append(bareRefs, clean)
		}
		if len(bareRefs) > 0 {
			hdr.SetMsgIDList("References", bareRefs)
		}
	}

	// SECURITY INVARIANT: Bcc MUST NEVER be present in outgoing RFC 5322 headers.
	hdr.Del("Bcc")

	hasHTML := strings.TrimSpace(in.HTMLBody) != ""
	textBody := in.TextBody
	if hasHTML && strings.TrimSpace(textBody) == "" {
		textBody = "Please view this message in an HTML-capable email client."
	}

	var buf bytes.Buffer
	if len(in.Attachments) == 0 {
		if !hasHTML {
			hdr.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
			w, err := gomail.CreateSingleInlineWriter(&buf, hdr)
			if err != nil {
				return nil, fmt.Errorf("create plain text writer: %w", err)
			}
			if _, err := io.WriteString(w, textBody); err != nil {
				_ = w.Close()
				return nil, fmt.Errorf("write plain text body: %w", err)
			}
			if err := w.Close(); err != nil {
				return nil, fmt.Errorf("close plain text writer: %w", err)
			}
		} else {
			iw, err := gomail.CreateInlineWriter(&buf, hdr)
			if err != nil {
				return nil, fmt.Errorf("create multipart/alternative writer: %w", err)
			}
			if err := writeAlternativeBodies(iw, textBody, in.HTMLBody); err != nil {
				_ = iw.Close()
				return nil, err
			}
			if err := iw.Close(); err != nil {
				return nil, fmt.Errorf("close multipart/alternative writer: %w", err)
			}
		}
	} else {
		mw, err := gomail.CreateWriter(&buf, hdr)
		if err != nil {
			return nil, fmt.Errorf("create multipart/mixed writer: %w", err)
		}
		if !hasHTML {
			var ih gomail.InlineHeader
			ih.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
			pw, err := mw.CreateSingleInline(ih)
			if err != nil {
				_ = mw.Close()
				return nil, fmt.Errorf("create inline text part: %w", err)
			}
			if _, err := io.WriteString(pw, textBody); err != nil {
				_ = pw.Close()
				_ = mw.Close()
				return nil, fmt.Errorf("write inline text part: %w", err)
			}
			if err := pw.Close(); err != nil {
				_ = mw.Close()
				return nil, fmt.Errorf("close inline text part: %w", err)
			}
		} else {
			iw, err := mw.CreateInline()
			if err != nil {
				_ = mw.Close()
				return nil, fmt.Errorf("create nested multipart/alternative: %w", err)
			}
			if err := writeAlternativeBodies(iw, textBody, in.HTMLBody); err != nil {
				_ = iw.Close()
				_ = mw.Close()
				return nil, err
			}
			if err := iw.Close(); err != nil {
				_ = mw.Close()
				return nil, fmt.Errorf("close nested multipart/alternative: %w", err)
			}
		}

		for _, att := range in.Attachments {
			ct := strings.TrimSpace(att.ContentType)
			if ct == "" {
				ct = "application/octet-stream"
			}
			mediaType, params, perr := mime.ParseMediaType(ct)
			if perr != nil || mediaType == "" {
				mediaType = "application/octet-stream"
				params = nil
			}
			var ah gomail.AttachmentHeader
			ah.SetContentType(mediaType, params)
			ah.SetFilename(strings.TrimSpace(att.Filename))
			aw, err := mw.CreateAttachment(ah)
			if err != nil {
				_ = mw.Close()
				return nil, fmt.Errorf("create attachment part %q: %w", att.Filename, err)
			}
			if att.Open != nil {
				rc, oerr := att.Open()
				if oerr != nil {
					_ = aw.Close()
					_ = mw.Close()
					return nil, fmt.Errorf("open attachment %q: %w", att.Filename, oerr)
				}
				_, cerr := io.Copy(aw, rc)
				_ = rc.Close()
				if cerr != nil {
					_ = aw.Close()
					_ = mw.Close()
					return nil, fmt.Errorf("stream attachment %q: %w", att.Filename, cerr)
				}
			} else {
				if _, werr := aw.Write(att.Data); werr != nil {
					_ = aw.Close()
					_ = mw.Close()
					return nil, fmt.Errorf("write attachment %q: %w", att.Filename, werr)
				}
			}
			if err := aw.Close(); err != nil {
				_ = mw.Close()
				return nil, fmt.Errorf("close attachment %q: %w", att.Filename, err)
			}
		}

		if err := mw.Close(); err != nil {
			return nil, fmt.Errorf("close multipart/mixed writer: %w", err)
		}
	}

	raw := buf.Bytes()
	// Defense-in-depth verification: ensure top-level header section NEVER contains Bcc:.
	if hasTopLevelBCCHeader(raw) {
		return nil, errors.New("internal safety check failed: outgoing RFC 5322 headers contain Bcc")
	}

	bccMeta := make([]mimeparse.Address, 0, len(bccList))
	for _, a := range bccList {
		bccMeta = append(bccMeta, mimeparse.Address{Name: a.Name, Address: a.Address})
	}

	return &ComposedMessage{
		MessageID:    "<" + bareMsgID + ">",
		Date:         date,
		EnvelopeFrom: fromAddr,
		RcptTo:       rcptTo,
		Raw:          raw,
		BCC:          bccMeta,
	}, nil
}

func writeAlternativeBodies(iw *gomail.InlineWriter, textBody, htmlBody string) error {
	var th gomail.InlineHeader
	th.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	tw, err := iw.CreatePart(th)
	if err != nil {
		return fmt.Errorf("create text/plain part: %w", err)
	}
	if _, err := io.WriteString(tw, textBody); err != nil {
		_ = tw.Close()
		return fmt.Errorf("write text/plain part: %w", err)
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close text/plain part: %w", err)
	}

	var hh gomail.InlineHeader
	hh.SetContentType("text/html", map[string]string{"charset": "utf-8"})
	hw, err := iw.CreatePart(hh)
	if err != nil {
		return fmt.Errorf("create text/html part: %w", err)
	}
	if _, err := io.WriteString(hw, htmlBody); err != nil {
		_ = hw.Close()
		return fmt.Errorf("write text/html part: %w", err)
	}
	if err := hw.Close(); err != nil {
		return fmt.Errorf("close text/html part: %w", err)
	}
	return nil
}

func validateAddressSlice(field string, addrs []mimeparse.Address) ([]*gomail.Address, error) {
	out := make([]*gomail.Address, 0, len(addrs))
	seen := make(map[string]struct{}, len(addrs))
	for _, a := range addrs {
		if err := CheckNoCRLF(field+".Name", a.Name); err != nil {
			return nil, err
		}
		if strings.TrimSpace(a.Address) == "" {
			continue
		}
		clean, _, err := ValidateEmailAddress(a.Address)
		if err != nil {
			return nil, fmt.Errorf("invalid %s address %q: %w", field, a.Address, err)
		}
		low := strings.ToLower(clean)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, &gomail.Address{
			Name:    strings.TrimSpace(a.Name),
			Address: clean,
		})
	}
	return out, nil
}

func generateBareMessageID(ts time.Time, domain string) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s.%s@%s", ts.UTC().Format("20060102T150405Z"), hex.EncodeToString(rnd[:]), strings.ToLower(domain)), nil
}

func hasTopLevelBCCHeader(raw []byte) bool {
	hdrEnd := bytes.Index(raw, []byte("\r\n\r\n"))
	if hdrEnd < 0 {
		hdrEnd = bytes.Index(raw, []byte("\n\n"))
	}
	if hdrEnd < 0 {
		hdrEnd = len(raw)
	}
	hdrBlock := strings.ReplaceAll(string(raw[:hdrEnd]), "\r\n", "\n")
	for _, line := range strings.Split(hdrBlock, "\n") {
		if len(line) >= 4 && strings.EqualFold(line[:4], "bcc:") {
			return true
		}
	}
	return false
}
