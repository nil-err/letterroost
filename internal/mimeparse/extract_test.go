package mimeparse

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestExtractPartMatchesParsedPartIDs(t *testing.T) {
	pdfBytes := []byte("%PDF-1.7 synthetic invoice payload\n%%EOF")
	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x01, 0x02}

	raw := strings.Join([]string{
		"From: Billing <billing@example.com>",
		"To: Owner <owner@example.com>",
		"Subject: Synthetic Invoice & Inline Image",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="mix-bound"`,
		"",
		"--mix-bound",
		`Content-Type: multipart/related; boundary="rel-bound"`,
		"",
		"--rel-bound",
		"Content-Type: text/html; charset=utf-8",
		"",
		`<p>Hello <img src="cid:logo1"></p>`,
		"--rel-bound",
		"Content-Type: image/png; name=logo.png",
		"Content-ID: <logo1>",
		"Content-Disposition: inline; filename=logo.png",
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(pngBytes),
		"--rel-bound--",
		"--mix-bound",
		"Content-Type: application/pdf; name=invoice.pdf",
		`Content-Disposition: attachment; filename="invoice.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString(pdfBytes),
		"--mix-bound--",
		"",
	}, "\r\n")

	parsed := ParseBytes([]byte(raw))
	if len(parsed.Attachments) != 2 {
		t.Fatalf("expected 2 attachments, got %+v", parsed.Attachments)
	}

	for _, att := range parsed.Attachments {
		var buf bytes.Buffer
		meta, err := ExtractPart(strings.NewReader(raw), att.PartID, &buf)
		if err != nil {
			t.Fatalf("ExtractPart(%s): %v", att.PartID, err)
		}
		switch att.Filename {
		case "logo.png":
			if !bytes.Equal(buf.Bytes(), pngBytes) || meta.ContentType != "image/png" || !meta.IsInline {
				t.Fatalf("unexpected inline png extraction: meta=%+v bytes=%x", meta, buf.Bytes())
			}
		case "invoice.pdf":
			if !bytes.Equal(buf.Bytes(), pdfBytes) || meta.ContentType != "application/pdf" || meta.IsInline {
				t.Fatalf("unexpected pdf extraction: meta=%+v bytes=%q", meta, buf.String())
			}
		default:
			t.Fatalf("unexpected attachment filename %q", att.Filename)
		}
	}

	var empty bytes.Buffer
	if _, err := ExtractPart(strings.NewReader(raw), "1.99", &empty); !errors.Is(err, ErrPartNotFound) {
		t.Fatalf("expected ErrPartNotFound for missing part, got %v", err)
	}
}
