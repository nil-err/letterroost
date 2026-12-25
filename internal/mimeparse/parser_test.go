package mimeparse

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

func encodeGBK(t *testing.T, s string) []byte {
	t.Helper()
	b, _, err := transform.Bytes(simplifiedchinese.GB18030.NewEncoder(), []byte(s))
	if err != nil {
		t.Fatalf("encodeGBK: %v", err)
	}
	return b
}

func TestParseUTF8SimpleAndHeaders(t *testing.T) {
	raw := strings.Join([]string{
		"Message-ID: <msg-001@example.com>",
		"In-Reply-To: <msg-000@example.com>",
		"References: <root@example.com> <msg-000@example.com>",
		"Delivered-To: billing@sample.test",
		"From: =?UTF-8?B?5byg5LiJ?= <alice@example.com>",
		"To: Owner <billing@sample.test>, Ops <ops@sample.test>",
		"Cc: manager@example.com",
		"Subject: =?UTF-8?B?5rWL6K+V57O757uf6YCa55+l?=",
		"Date: Tue, 08 Dec 2026 07:30:00 +0800",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"这是一封 UTF-8 合成测试邮件正文，包含多行内容。",
		"第二行信息。",
	}, "\r\n")

	p := ParseBytes([]byte(raw))
	if p.ParseWarning != "" {
		t.Fatalf("unexpected parse warning: %q", p.ParseWarning)
	}
	if p.MessageID != "<msg-001@example.com>" {
		t.Fatalf("MessageID = %q", p.MessageID)
	}
	if p.InReplyTo != "<msg-000@example.com>" || len(p.References) != 2 {
		t.Fatalf("threading headers wrong: InReplyTo=%q Refs=%v", p.InReplyTo, p.References)
	}
	if p.DeliveredTo != "billing@sample.test" {
		t.Fatalf("DeliveredTo = %q", p.DeliveredTo)
	}
	if p.Subject != "测试系统通知" {
		t.Fatalf("Subject = %q", p.Subject)
	}
	if len(p.From) != 1 || p.From[0].Name != "张三" || p.From[0].Address != "alice@example.com" {
		t.Fatalf("From = %+v", p.From)
	}
	if len(p.To) != 2 || len(p.CC) != 1 {
		t.Fatalf("To=%+v CC=%+v", p.To, p.CC)
	}
	wantDate := time.Date(2026, 12, 7, 23, 30, 0, 0, time.UTC)
	if !p.HasDate || !p.DateUTC.Equal(wantDate) {
		t.Fatalf("DateUTC = %v (HasDate=%v), want %v", p.DateUTC, p.HasDate, wantDate)
	}
	if !strings.Contains(p.TextBody, "合成测试邮件正文") {
		t.Fatalf("TextBody = %q", p.TextBody)
	}
	if !strings.Contains(p.Snippet, "第二行信息") {
		t.Fatalf("Snippet = %q", p.Snippet)
	}
}

func TestParseGBKAndGB18030Chinese(t *testing.T) {
	subjGBK := base64.StdEncoding.EncodeToString(encodeGBK(t, "财务发票报销回执—GB18030测试"))
	bodyGBK := encodeGBK(t, "您好，附件是 2026 年 12 月合成测试发票，请及时查收。")

	var buf bytes.Buffer
	buf.WriteString("Message-ID: <gbk-1@corp.test>\r\n")
	buf.WriteString("From: finance@corp.test\r\n")
	buf.WriteString("To: user@example.com\r\n")
	buf.WriteString("Subject: =?GB2312?B?" + subjGBK + "?=\r\n")
	buf.WriteString("Date: Mon, 07 Dec 2026 10:00:00 +0800\r\n")
	buf.WriteString("Content-Type: text/plain; charset=gb2312\r\n")
	buf.WriteString("\r\n")
	buf.Write(bodyGBK)

	p := ParseBytes(buf.Bytes())
	if p.ParseWarning != "" {
		t.Fatalf("unexpected parse warning: %q", p.ParseWarning)
	}
	if p.Subject != "财务发票报销回执—GB18030测试" {
		t.Fatalf("GBK subject decode mismatch: got %q", p.Subject)
	}
	if !strings.Contains(p.TextBody, "合成测试发票") {
		t.Fatalf("GBK body decode mismatch: got %q", p.TextBody)
	}
	if !utf8.ValidString(p.Subject) || !utf8.ValidString(p.TextBody) {
		t.Fatal("decoded fields must be valid UTF-8")
	}
}

func TestParseMultipartAlternativeAndMixedAttachments(t *testing.T) {
	attContent := bytes.Repeat([]byte("PDFDATA123456789"), 64) // 1024 bytes
	attB64 := base64.StdEncoding.EncodeToString(attContent)

	raw := strings.Join([]string{
		"Message-ID: <multi-1@example.com>",
		"X-Original-To: alias@sample.test",
		"From: Sender <sender@example.com>",
		"To: alias@sample.test",
		"Subject: Quarterly Report & Attachment",
		"Date: Tue, 08 Dec 2026 09:00:00 +0000",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="MIXED_BOUND"`,
		"",
		"--MIXED_BOUND",
		`Content-Type: multipart/alternative; boundary="ALT_BOUND"`,
		"",
		"--ALT_BOUND",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Plain text summary of the synthetic report.",
		"--ALT_BOUND",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<html><body><h1>Synthetic Report</h1><p>HTML summary.</p></body></html>",
		"--ALT_BOUND--",
		"--MIXED_BOUND",
		`Content-Type: application/pdf; name="report_2026.pdf"`,
		`Content-Disposition: attachment; filename="report_2026.pdf"`,
		"Content-Transfer-Encoding: base64",
		"",
		attB64,
		"--MIXED_BOUND",
		`Content-Type: image/png; name="logo.png"`,
		`Content-Disposition: inline; filename="logo.png"`,
		"Content-ID: <logo@example.com>",
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString([]byte("PNG-BYTES")),
		"--MIXED_BOUND--",
	}, "\r\n")

	p := ParseBytes([]byte(raw))
	if p.ParseWarning != "" {
		t.Fatalf("unexpected parse warning: %q", p.ParseWarning)
	}
	if p.DeliveredTo != "alias@sample.test" {
		t.Fatalf("expected X-Original-To fallback in DeliveredTo, got %q", p.DeliveredTo)
	}
	if !strings.Contains(p.TextBody, "Plain text summary") {
		t.Fatalf("TextBody = %q", p.TextBody)
	}
	if !strings.Contains(p.HTMLBody, "<h1>Synthetic Report</h1>") {
		t.Fatalf("HTMLBody = %q", p.HTMLBody)
	}
	if len(p.Attachments) != 2 {
		t.Fatalf("expected 2 attachments, got %d: %+v", len(p.Attachments), p.Attachments)
	}
	if p.Attachments[0].Filename != "report_2026.pdf" || p.Attachments[0].Size != int64(len(attContent)) || p.Attachments[0].IsInline {
		t.Fatalf("unexpected first attachment: %+v", p.Attachments[0])
	}
	if p.Attachments[1].Filename != "logo.png" || p.Attachments[1].ContentID != "logo@example.com" || !p.Attachments[1].IsInline {
		t.Fatalf("unexpected inline attachment: %+v", p.Attachments[1])
	}
}

func TestParseHTMLOnlySnippetAndMalformedTolerance(t *testing.T) {
	// HTML-only email builds clean snippet without tags or style blocks.
	htmlOnly := strings.Join([]string{
		"From: news@example.com",
		"To: reader@example.com",
		"Subject: HTML Newsletter",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<html><head><style>body{color:red}</style></head><body><p>Hello&nbsp;<b>World</b>!</p></body></html>",
	}, "\r\n")
	pHTML := ParseBytes([]byte(htmlOnly))
	if pHTML.Snippet != "Hello World!" {
		t.Fatalf("HTML snippet = %q, want %q", pHTML.Snippet, "Hello World!")
	}
	if pHTML.TextBody != "Hello World!" {
		t.Fatalf("HTML-only TextBody = %q, want %q", pHTML.TextBody, "Hello World!")
	}

	// Malformed headers, bad charset, bad date, broken From must NEVER panic and must record ParseWarning.
	malformed := strings.Join([]string{
		"From: Broken <<>> Display Name broken@example.com",
		"To: someone@example.com",
		"Subject: Broken Charset Test",
		"Date: Not-A-Real-Date-At-All",
		"Content-Type: text/plain; charset=x-unknown-fake-charset-999",
		"",
		"Raw payload still preserved.",
	}, "\r\n")
	pBad := ParseBytes([]byte(malformed))
	if pBad.ParseWarning == "" {
		t.Fatalf("expected non-empty ParseWarning for malformed message")
	}
	if pBad.Subject != "Broken Charset Test" {
		t.Fatalf("expected best-effort subject preserved, got %q", pBad.Subject)
	}
	if len(pBad.From) == 0 || pBad.From[0].Address != "broken@example.com" {
		t.Fatalf("expected fallback address extraction, got %+v", pBad.From)
	}
	if !strings.Contains(pBad.TextBody, "Raw payload still preserved") {
		t.Fatalf("expected body preserved on unknown charset, got %q", pBad.TextBody)
	}

	// Completely broken non-RFC5322 garbage must not panic either.
	garbage := ParseBytes([]byte{0xff, 0xfe, 0x00, 0x01, 'b', 'a', 'd'})
	if garbage == nil {
		t.Fatal("ParseBytes returned nil on garbage")
	}
	if !utf8.ValidString(garbage.TextBody) {
		t.Fatal("garbage fallback body must be valid UTF-8")
	}
}

func TestParseFlexibleDateHeaders(t *testing.T) {
	validCases := []struct {
		name string
		date string
		want time.Time
	}{
		{
			name: "no_weekday_no_tz_oct",
			date: "20 Oct 2025 19:13:08",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "no_weekday_no_tz_nov",
			date: "20 Nov 2025 19:46:59",
			want: time.Date(2025, 11, 20, 19, 46, 59, 0, time.UTC),
		},
		{
			name: "multiple_spaces",
			date: "20  Oct  2025  19:13:08",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "tabs_and_folded_whitespace",
			date: "Mon,20\tOct\r\n  2025   19:13:08",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "trailing_utc_comment",
			date: "20 Oct 2025 19:13:08 (UTC)",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "trailing_hkt_comment_with_offset",
			date: "Mon, 20 Oct 2025 19:13:08 +0800 (HKT)",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "trailing_gmt_comment_with_offset",
			date: "20 Oct 2025 19:13:08 +0800 (GMT+08:00)",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "colon_offset_no_weekday",
			date: "20 Oct 2025 19:13:08 +08:00",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "colon_offset_with_weekday_and_comment",
			date: "Mon, 20 Oct 2025 19:13:08 +08:00 (CST)",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "gmt_colon_offset",
			date: "20 Oct 2025 19:13:08 GMT+08:00",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "gmt_compact_offset",
			date: "20 Oct 2025 19:13:08 GMT+0800",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "utc_short_positive_offset",
			date: "20 Oct 2025 19:13:08 UTC+8",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "utc_short_negative_offset",
			date: "20 Oct 2025 19:13:08 UTC-5",
			want: time.Date(2025, 10, 21, 0, 13, 8, 0, time.UTC),
		},
		{
			name: "gmt_half_hour_offset",
			date: "20 Oct 2025 19:13:08 GMT+5:30",
			want: time.Date(2025, 10, 20, 13, 43, 8, 0, time.UTC),
		},
		{
			name: "bare_gmt_preserved",
			date: "20  Oct  2025  19:13:08  GMT",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "bare_utc_preserved",
			date: "20  Oct  2025  19:13:08  UTC",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "explicit_negative_offset_with_est_comment",
			date: "20  Oct  2025  19:13:08  -0500  (EST)",
			want: time.Date(2025, 10, 21, 0, 13, 8, 0, time.UTC),
		},
		{
			name: "missing_seconds_no_tz",
			date: "20 Oct 2025 19:13",
			want: time.Date(2025, 10, 20, 19, 13, 0, 0, time.UTC),
		},
		{
			name: "missing_seconds_with_weekday_and_offset",
			date: "Mon, 20 Oct 2025 19:13 +0800",
			want: time.Date(2025, 10, 20, 11, 13, 0, 0, time.UTC),
		},
		{
			name: "two_digit_year_no_tz",
			date: "20 Oct 25 19:13:08",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "two_digit_year_with_weekday_and_offset",
			date: "Mon, 20 Oct 25 19:13:08 +0800",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "full_month_name_no_tz",
			date: "20 October 2025 19:13:08",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "full_month_name_with_weekday_and_offset",
			date: "Mon, 20 October 2025 19:13:08 +0800",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "iso_without_tz",
			date: "2025-10-20T19:13:08",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "slash_date_with_offset",
			date: "2025/10/20 19:13:08 +0800",
			want: time.Date(2025, 10, 20, 11, 13, 8, 0, time.UTC),
		},
		{
			name: "slash_date_no_tz",
			date: "2025/10/20 19:13:08",
			want: time.Date(2025, 10, 20, 19, 13, 8, 0, time.UTC),
		},
		{
			name: "ansic_double_space_single_digit_day",
			date: "Mon Jan  2 15:04:05 2006",
			want: time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC),
		},
	}

	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			raw := strings.Join([]string{
				"Message-ID: <date-valid-" + tc.name + "@example.com>",
				"From: sender@example.com",
				"To: recipient@example.com",
				"Subject: Synthetic Date Test",
				"Date: " + tc.date,
				"",
				"Synthetic body.",
			}, "\r\n")
			p := ParseBytes([]byte(raw))
			if !p.HasDate {
				t.Fatalf("Date %q: expected HasDate=true, got false (warning=%q)", tc.date, p.ParseWarning)
			}
			if !p.DateUTC.Equal(tc.want) {
				t.Fatalf("Date %q: DateUTC = %v, want %v", tc.date, p.DateUTC, tc.want)
			}
			if p.ParseWarning != "" {
				t.Fatalf("Date %q: unexpected ParseWarning = %q", tc.date, p.ParseWarning)
			}
		})
	}

	invalidCases := []struct {
		name string
		date string
	}{
		{name: "nonsense", date: "invalid-date-foo"},
		{name: "plain_text", date: "not a date"},
		{name: "bad_iso_month_day", date: "2025-99-99"},
		{name: "day_out_of_range", date: "32 Oct 2025 19:13:08"},
		{name: "hour_out_of_range", date: "20 Oct 2025 25:13:08"},
		{name: "invalid_named_tz_hour", date: "20 Oct 2025 19:13:08 UTC+25:00"},
		{name: "invalid_named_tz_minute", date: "20 Oct 2025 19:13:08 GMT+08:99"},
		{name: "only_comment", date: "(UTC)"},
	}

	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			raw := strings.Join([]string{
				"Message-ID: <date-invalid-" + tc.name + "@example.com>",
				"From: sender@example.com",
				"To: recipient@example.com",
				"Subject: Synthetic Invalid Date Test",
				"Date: " + tc.date,
				"",
				"Synthetic body.",
			}, "\r\n")
			p := ParseBytes([]byte(raw))
			if p.HasDate {
				t.Fatalf("Date %q: expected HasDate=false, got true (%v)", tc.date, p.DateUTC)
			}
			if !strings.Contains(p.ParseWarning, "unparseable Date header") {
				t.Fatalf("Date %q: expected unparseable Date header warning, got %q", tc.date, p.ParseWarning)
			}
		})
	}

	if dt, ok := parseFlexibleDate(""); ok || !dt.IsZero() {
		t.Fatalf("parseFlexibleDate(%q) = (%v, %v), want zero/false", "", dt, ok)
	}
}

func TestHTMLToPlainTextAndIndexedCap(t *testing.T) {
	rawHTML := `<!doctype html><html><head><title>Hidden Title</title><style>.x{color:red}</style></head>` +
		`<body><!-- hidden comment --><script>alert("secret")</script><noscript>nojs</noscript>` +
		`<template>ignored-template</template>` +
		`<h1>信用卡账单</h1><p>应付金额：&yen;1,234.50 &amp; &lt;明细&gt;&nbsp;已出账</p>` +
		`<ul><li>商户A</li><li>商户B</li></ul>` +
		`<table><tr><td>列1</td><td>列2</td></tr></table>` +
		`</body></html>`

	plain := HTMLToPlainText(rawHTML)
	for _, want := range []string{"信用卡账单", "应付金额：¥1,234.50 & <明细> 已出账", "- 商户A", "- 商户B", "列1\t列2"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("HTMLToPlainText missing %q:\n%s", want, plain)
		}
	}
	for _, forbidden := range []string{"Hidden Title", "color:red", "hidden comment", "alert(", "nojs", "ignored-template"} {
		if strings.Contains(plain, forbidden) {
			t.Fatalf("HTMLToPlainText leaked %q:\n%s", forbidden, plain)
		}
	}

	// Verify UTF-8 boundary-safe truncation on multi-byte CJK text exceeding MaxIndexedHTMLTextBytes.
	hugeHTML := "<p>" + strings.Repeat("电子发票对账单明细", 4000) + "</p>"
	capped := HTMLToIndexedPlainText(hugeHTML, MaxIndexedHTMLTextBytes)
	if len(capped) == 0 || len(capped) > MaxIndexedHTMLTextBytes {
		t.Fatalf("capped len = %d, want (0, %d]", len(capped), MaxIndexedHTMLTextBytes)
	}
	if !utf8.ValidString(capped) {
		t.Fatal("HTMLToIndexedPlainText produced invalid UTF-8")
	}

	// Verify ParseBytes caps HTML-only TextBody at MaxIndexedHTMLTextBytes while keeping full HTMLBody.
	rawMail := "From: bank@example.org\r\nTo: owner@example.org\r\nSubject: Huge Statement\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + hugeHTML
	parsed := ParseBytes([]byte(rawMail))
	if !parsed.TextBodyDerivedFromHTML {
		t.Fatal("expected TextBodyDerivedFromHTML=true for HTML-only email")
	}
	if len(parsed.TextBody) == 0 || len(parsed.TextBody) > MaxIndexedHTMLTextBytes || !utf8.ValidString(parsed.TextBody) {
		t.Fatalf("HTML-only parsed TextBody len=%d valid=%v", len(parsed.TextBody), utf8.ValidString(parsed.TextBody))
	}
	if len(parsed.HTMLBody) <= MaxIndexedHTMLTextBytes {
		t.Fatalf("expected full HTMLBody preserved, got len=%d", len(parsed.HTMLBody))
	}
}

func TestHTMLToPlainTextImplicitHeadClosure(t *testing.T) {
	// P1-2: Legal HTML5 omitting </head> (and optionally <body>) must never swallow body text.
	cases := []struct {
		name      string
		rawHTML   string
		want      string
		forbidden []string
	}{
		{
			name:      "omitted_head_close_before_body",
			rawHTML:   `<head><title>T</title><body>正文</body>`,
			want:      "正文",
			forbidden: []string{"T"},
		},
		{
			name:      "omitted_head_close_and_body_tag",
			rawHTML:   `<head><style>.hidden{display:none}</style><title>Ignored</title><p>无显式body标签正文</p>`,
			want:      "无显式body标签正文",
			forbidden: []string{"Ignored", "display:none"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := HTMLToPlainText(tc.rawHTML)
			if got != tc.want {
				t.Fatalf("HTMLToPlainText(%q) = %q, want %q", tc.rawHTML, got, tc.want)
			}
			for _, bad := range tc.forbidden {
				if strings.Contains(got, bad) {
					t.Fatalf("HTMLToPlainText leaked %q in %q", bad, got)
				}
			}

			rawMail := "From: bank@example.org\r\nTo: owner@example.org\r\nSubject: Head Closure\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + tc.rawHTML
			parsed := ParseBytes([]byte(rawMail))
			if parsed.TextBody != tc.want {
				t.Fatalf("ParseBytes TextBody = %q, want %q", parsed.TextBody, tc.want)
			}
		})
	}
}

func TestParseBytesTextBodyDerivedFlag(t *testing.T) {
	const tailMarker = "LONG_HTML_TAIL_MARKER_BEYOND_64K"
	hugeHTML := "<html><body><p>" + strings.Repeat("Statement line item details for reconciliation. ", 1800) + "</p><p>" + tailMarker + "</p></body></html>"

	// 1) Long HTML-only email (>64 KiB): TextBody is capped at 64 KiB for FTS5 and
	//    explicitly flagged as TextBodyDerivedFromHTML=true.
	rawHTMLOnly := "From: bank@example.org\r\nTo: owner@example.org\r\nSubject: Long HTML\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + hugeHTML
	parsedHTMLOnly := ParseBytes([]byte(rawHTMLOnly))
	if !parsedHTMLOnly.TextBodyDerivedFromHTML {
		t.Fatal("expected TextBodyDerivedFromHTML=true for HTML-only message")
	}
	if strings.Contains(parsedHTMLOnly.TextBody, tailMarker) {
		t.Fatal("test setup error: indexed TextBody should have been capped before tailMarker")
	}

	// 2) Genuine multipart/alternative whose text/plain equals the exact 64 KiB prefix of
	//    HTMLToPlainText(hugeHTML): MUST still record TextBodyDerivedFromHTML=false.
	exact64KPrefix := HTMLToIndexedPlainText(hugeHTML, MaxIndexedHTMLTextBytes)
	rawMultipart := strings.Join([]string{
		"From: sender@example.org",
		"To: owner@example.org",
		"Subject: Multipart Identical Prefix",
		"MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="b-alt-1"`,
		"",
		"--b-alt-1",
		"Content-Type: text/plain; charset=utf-8",
		"",
		exact64KPrefix,
		"--b-alt-1",
		"Content-Type: text/html; charset=utf-8",
		"",
		hugeHTML,
		"--b-alt-1--",
	}, "\r\n")
	parsedAlt := ParseBytes([]byte(rawMultipart))
	if parsedAlt.TextBodyDerivedFromHTML {
		t.Fatal("expected TextBodyDerivedFromHTML=false for genuine multipart/alternative even when text/plain matches 64 KiB HTML prefix")
	}
	if parsedAlt.TextBody != exact64KPrefix {
		t.Fatalf("expected genuine text/plain preserved verbatim, got len=%d want len=%d", len(parsedAlt.TextBody), len(exact64KPrefix))
	}
}

func TestAttachmentSHA256AndHTMLBodyCache(t *testing.T) {
	raw := strings.Join([]string{
		"From: alice@example.com",
		"To: bob@example.com",
		"Subject: Inline & Attachment",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="M1"`,
		"",
		"--M1",
		"Content-Type: text/html; charset=utf-8",
		"",
		`<p>Hello <img src="cid:logo@example.com"></p>`,
		"--M1",
		"Content-Type: application/pdf; name=\"doc.pdf\"",
		"Content-Disposition: attachment; filename=\"doc.pdf\"",
		"Content-Transfer-Encoding: base64",
		"",
		base64.StdEncoding.EncodeToString([]byte("PDF-BYTES-123")),
		"--M1--",
	}, "\r\n")

	parsed := ParseBytes([]byte(raw))
	if len(parsed.Attachments) != 1 {
		t.Fatalf("expected 1 attachment, got %d", len(parsed.Attachments))
	}
	if len(parsed.Attachments[0].SHA256) != 64 {
		t.Fatalf("expected 64-hex SHA256 on attachment, got %q", parsed.Attachments[0].SHA256)
	}
	htmlBody := ParseHTMLBody(strings.NewReader(raw))
	if !strings.Contains(htmlBody, "cid:logo@example.com") {
		t.Fatalf("ParseHTMLBody got %q", htmlBody)
	}

	cache := NewHTMLBodyCache(2)
	loads := 0
	loader := func(val string) func() (string, error) {
		return func() (string, error) {
			loads++
			return val, nil
		}
	}
	v1, err := cache.GetOrLoad("k1", loader("<p>one</p>"))
	if err != nil || v1 != "<p>one</p>" || loads != 1 {
		t.Fatalf("first load: v=%q loads=%d err=%v", v1, loads, err)
	}
	// Cache hit should not call loader.
	v1Hit, err := cache.GetOrLoad("k1", loader("<p>should-not-run</p>"))
	if err != nil || v1Hit != "<p>one</p>" || loads != 1 {
		t.Fatalf("cache hit failed: v=%q loads=%d err=%v", v1Hit, loads, err)
	}
	// Load k2 and k3 to evict k1 (LRU capacity = 2).
	if _, err := cache.GetOrLoad("k2", loader("<p>two</p>")); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.GetOrLoad("k3", loader("<p>three</p>")); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.GetOrLoad("k1", loader("<p>one-reloaded</p>")); err != nil {
		t.Fatal(err)
	}
	if loads != 4 {
		t.Fatalf("expected k1 evicted and reloaded (loads=4), got %d", loads)
	}
}

func TestParseTotalBodyByteBudget(t *testing.T) {
	// 6 x 1 MiB text/html parts + 6 x 1 MiB text/plain parts MUST be bounded by the
	// message-wide 4 MiB total output budget per body type without exceeding memory limits.
	oneMiBHTML := "<p>" + strings.Repeat("A", 1024*1024-7) + "</p>"
	oneMiBText := strings.Repeat("B", 1024*1024)

	var buf bytes.Buffer
	buf.WriteString("Message-ID: <multipart-budget@example.com>\r\n")
	buf.WriteString("From: sender@example.com\r\n")
	buf.WriteString("To: receiver@example.com\r\n")
	buf.WriteString("Subject: Multi-Part Body Budget\r\n")
	buf.WriteString("MIME-Version: 1.0\r\n")
	buf.WriteString("Content-Type: multipart/mixed; boundary=\"BUDGETB\"\r\n\r\n")
	for i := 0; i < 6; i++ {
		buf.WriteString("--BUDGETB\r\nContent-Type: text/html; charset=utf-8\r\n\r\n")
		buf.WriteString(oneMiBHTML)
		buf.WriteString("\r\n")
		buf.WriteString("--BUDGETB\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
		buf.WriteString(oneMiBText)
		buf.WriteString("\r\n")
	}
	buf.WriteString("--BUDGETB--\r\n")

	parsed := ParseBytes(buf.Bytes())
	if len(parsed.HTMLBody) == 0 || len(parsed.HTMLBody) > maxTotalHTMLBodyBytes {
		t.Fatalf("HTMLBody len=%d exceeded total budget %d", len(parsed.HTMLBody), maxTotalHTMLBodyBytes)
	}
	if len(parsed.TextBody) == 0 || len(parsed.TextBody) > maxTotalTextBodyBytes {
		t.Fatalf("TextBody len=%d exceeded total budget %d", len(parsed.TextBody), maxTotalTextBodyBytes)
	}
	if !utf8.ValidString(parsed.HTMLBody) || !utf8.ValidString(parsed.TextBody) {
		t.Fatal("budget-truncated bodies must remain valid UTF-8")
	}
	if !strings.Contains(parsed.ParseWarning, "budget") {
		t.Fatalf("expected budget truncation warning, got %q", parsed.ParseWarning)
	}
}

func TestHTMLBodyCacheSingleflightAndBoundedConcurrency(t *testing.T) {
	// 1. Same-key concurrent misses coalesce via singleflight so loader runs strictly once.
	sfCache := NewHTMLBodyCacheWithConcurrency(16, 4)
	var sameKeyLoads atomic.Int32
	gate := make(chan struct{})
	var wg sync.WaitGroup
	const callers = 16
	results := make([]string, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-gate
			v, err := sfCache.GetOrLoad("shared-big-eml", func() (string, error) {
				sameKeyLoads.Add(1)
				time.Sleep(25 * time.Millisecond)
				return "<p>parsed-once</p>", nil
			})
			if err != nil {
				t.Errorf("caller %d err: %v", idx, err)
				return
			}
			results[idx] = v
		}(i)
	}
	close(gate)
	wg.Wait()

	if got := sameKeyLoads.Load(); got != 1 {
		t.Fatalf("expected singleflight loader count=1 for %d concurrent callers, got %d", callers, got)
	}
	for i, r := range results {
		if r != "<p>parsed-once</p>" {
			t.Fatalf("caller %d got unexpected result %q", i, r)
		}
	}

	// 2. Distinct-key concurrent parses are bounded by the cache concurrency semaphore (limit=2).
	semCache := NewHTMLBodyCacheWithConcurrency(32, 2)
	var active atomic.Int32
	var maxObserved atomic.Int32
	var wg2 sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg2.Add(1)
		go func(idx int) {
			defer wg2.Done()
			key := fmt.Sprintf("distinct-key-%d", idx)
			val, err := semCache.GetOrLoad(key, func() (string, error) {
				cur := active.Add(1)
				for {
					prev := maxObserved.Load()
					if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(20 * time.Millisecond)
				active.Add(-1)
				return "<p>" + key + "</p>", nil
			})
			if err != nil || val != "<p>"+key+"</p>" {
				t.Errorf("distinct key %s failed: val=%q err=%v", key, val, err)
			}
		}(i)
	}
	wg2.Wait()

	if peak := maxObserved.Load(); peak > 2 {
		t.Fatalf("concurrency limit exceeded: max concurrent parses = %d, want <= 2", peak)
	}
}

func TestParseUTF8MultibyteBudgetBoundaryNoGB18030Mojibake(t *testing.T) {
	// Test all 3 cut alignments (0, 1, 2 dangling bytes of a 3-byte Chinese UTF-8 char) across
	// the 4 MiB message-wide budget boundary, plus 4-byte emoji cut, for both text/plain and text/html.
	// Without trimming incomplete trailing UTF-8 bytes before ensureUTF8, utf8.Valid returns false
	// and GB18030 fallback corrupts the entire Chinese body into mojibake.
	const cnPhrase = "电子发票明细确认" // 8 chars * 3 bytes = 24 bytes
	for _, padLen := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("utf8_chinese_cut_pad_%d", padLen), func(t *testing.T) {
			part1ASCII := strings.Repeat("A", maxTotalTextBodyBytes-100-padLen)
			// Part 2 has 100+ bytes of pure Chinese UTF-8 so readLimit cuts right inside a 3-byte rune
			// for padLen=1 and padLen=2 (100+1=101 -> 101%3=2 dangling bytes; 100+2=102 -> 0; 100+0=100 -> 1 dangling byte).
			part2Chinese := strings.Repeat(cnPhrase, 20) + "🎉尾部测试"

			var buf bytes.Buffer
			buf.WriteString("Message-ID: <cn-budget-" + fmt.Sprintf("%d", padLen) + "@example.com>\r\n")
			buf.WriteString("From: finance@example.com\r\n")
			buf.WriteString("To: owner@example.com\r\n")
			buf.WriteString("Subject: Chinese UTF-8 Budget Boundary\r\n")
			buf.WriteString("MIME-Version: 1.0\r\n")
			buf.WriteString("Content-Type: multipart/mixed; boundary=\"CNBND\"\r\n\r\n")
			buf.WriteString("--CNBND\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
			buf.WriteString(part1ASCII)
			buf.WriteString("\r\n--CNBND\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
			buf.WriteString(part2Chinese)
			buf.WriteString("\r\n--CNBND\r\nContent-Type: text/html; charset=utf-8\r\n\r\n")
			buf.WriteString("<p>" + strings.Repeat("B", maxTotalHTMLBodyBytes-103-padLen) + "</p>")
			buf.WriteString("\r\n--CNBND\r\nContent-Type: text/html; charset=utf-8\r\n\r\n")
			buf.WriteString("<p>" + part2Chinese + "</p>")
			buf.WriteString("\r\n--CNBND--\r\n")

			parsed := ParseBytes(buf.Bytes())
			if len(parsed.TextBody) > maxTotalTextBodyBytes {
				t.Fatalf("TextBody len=%d exceeded %d", len(parsed.TextBody), maxTotalTextBodyBytes)
			}
			if len(parsed.HTMLBody) > maxTotalHTMLBodyBytes {
				t.Fatalf("HTMLBody len=%d exceeded %d", len(parsed.HTMLBody), maxTotalHTMLBodyBytes)
			}
			if !utf8.ValidString(parsed.TextBody) || !utf8.ValidString(parsed.HTMLBody) {
				t.Fatal("truncated Chinese UTF-8 bodies must remain valid UTF-8")
			}
			if !strings.Contains(parsed.TextBody, cnPhrase) {
				t.Fatalf("TextBody Chinese was corrupted (mojibake): tail=%q", parsed.TextBody[len(parsed.TextBody)-80:])
			}
			if !strings.Contains(parsed.HTMLBody, cnPhrase) {
				t.Fatalf("HTMLBody Chinese was corrupted (mojibake): tail=%q", parsed.HTMLBody[len(parsed.HTMLBody)-80:])
			}
			if strings.ContainsRune(parsed.TextBody, '\uFFFD') || strings.ContainsRune(parsed.HTMLBody, '\uFFFD') {
				t.Fatal("unexpected replacement character U+FFFD in truncated valid UTF-8 Chinese body")
			}
		})
	}

	// Single-part >4 MiB pure Chinese UTF-8 body (4194304 % 3 == 1 -> guaranteed 1 dangling UTF-8 byte).
	singlePartCN := strings.Repeat(cnPhrase, (maxTotalTextBodyBytes/len(cnPhrase))+100)
	rawSingle := "Message-ID: <cn-single-4m@example.com>\r\nFrom: a@example.com\r\nTo: b@example.com\r\nSubject: Single 4M CN\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + singlePartCN
	parsedSingle := ParseBytes([]byte(rawSingle))
	if len(parsedSingle.TextBody) > maxTotalTextBodyBytes || !utf8.ValidString(parsedSingle.TextBody) {
		t.Fatalf("single 4MiB CN invalid: len=%d valid=%v", len(parsedSingle.TextBody), utf8.ValidString(parsedSingle.TextBody))
	}
	if !strings.HasPrefix(parsedSingle.TextBody, cnPhrase) || strings.ContainsRune(parsedSingle.TextBody, '\uFFFD') {
		t.Fatalf("single 4MiB CN suffered GB18030 mojibake! prefix=%q", parsedSingle.TextBody[:60])
	}

	// Verify 4-byte UTF-8 emoji cut at 1, 2, and 3 dangling bytes trims cleanly without mojibake.
	emojiBytes := []byte("前缀🎉")
	for cut := len(emojiBytes) - 3; cut < len(emojiBytes); cut++ {
		trimmed := trimIncompleteTrailingUTF8(emojiBytes[:cut])
		if string(trimmed) != "前缀" {
			t.Fatalf("cut=%d: trimIncompleteTrailingUTF8 got %q, want %q", cut, string(trimmed), "前缀")
		}
	}

	// Verify genuine unlabelled GB18030 Chinese bytes are NOT broken by trimIncompleteTrailingUTF8.
	gbkRaw := encodeGBK(t, "电子发票对账单")
	if got := ensureUTF8(trimIncompleteTrailingUTF8(gbkRaw)); got != "电子发票对账单" {
		t.Fatalf("GB18030 fallback regressed: got %q, want %q", got, "电子发票对账单")
	}
}
