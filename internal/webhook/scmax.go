package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
)

const (
	SCMaxMaxTags       = 10
	SCMaxMaxTagRunes   = 32
	scmaxMaxDespBytes  = 32 * 1024
	scmaxTruncatedNote = "\n\n…（内容超 32KB 已截断）"
)

var (
	scmaxKeyPattern = regexp.MustCompile(`^scx-(\d+)-[A-Za-z0-9]+$`)
	scmaxKeyInText  = regexp.MustCompile(`scx-\d+-[A-Za-z0-9]+`)
	bearerInText    = regexp.MustCompile(`(?i)Bearer\s+\S+`)
	percentEscape   = regexp.MustCompile(`%[0-9a-fA-F]{2}`)
	keyPairInText   = regexp.MustCompile(`(?i)(["']?(?:readkey|sendkey)["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"?|'(?:\\.|[^'\\])*'?|[^\s"',;&<>}\]]+)`)
)

// SCMaxEndpoint validates the SendKey and derives its credential-free endpoint.
func SCMaxEndpoint(sendKey string) (string, error) {
	uid, err := scmaxUID(sendKey)
	if err != nil {
		return "", err
	}
	return scmaxEndpointForUID(uid), nil
}

func scmaxUID(sendKey string) (string, error) {
	match := scmaxKeyPattern.FindStringSubmatch(sendKey)
	if match == nil {
		return "", errors.New("SCMax SendKey must match scx-<numeric uid>-<alphanumeric token> without whitespace; SCT and sctp keys are unsupported")
	}
	return match[1], nil
}

func scmaxEndpointForUID(uid string) string {
	return "https://" + uid + ".max.ft07.com/v1/send"
}

// redactDeliveryDiagnostic runs before truncation so a secret crossing the
// storage limit cannot leave its prefix in the delivery record.
func redactDeliveryDiagnostic(value, sendKey string) string {
	scrub := func(s string) string {
		s = keyPairInText.ReplaceAllString(s, `${1}"[redacted]"`)
		s = bearerInText.ReplaceAllString(s, "[redacted]")
		if sendKey != "" {
			s = strings.ReplaceAll(s, sendKey, "[redacted]")
		}
		return scmaxKeyInText.ReplaceAllString(s, "[redacted]")
	}
	if strings.Contains(value, "%") {
		decoded := percentEscape.ReplaceAllStringFunc(value, func(escape string) string {
			char, _ := url.PathUnescape(escape)
			return char
		})
		if safe := scrub(decoded); safe != decoded {
			return safe
		}
	}
	return scrub(value)
}

// CleanSCMaxTags trims, bounds and deduplicates tags in priority order.
func CleanSCMaxTags(tags []string) []string {
	out := make([]string, 0, min(len(tags), SCMaxMaxTags))
	seen := make(map[string]bool, SCMaxMaxTags)
	for _, tag := range tags {
		tag = strings.TrimSpace(archive.TruncateRunes(singleLine(tag), SCMaxMaxTagRunes))
		if tag == "" || seen[tag] {
			continue
		}
		out = append(out, tag)
		seen[tag] = true
		if len(out) == SCMaxMaxTags {
			break
		}
	}
	return out
}

type scmaxRequest struct {
	Title string   `json:"title"`
	Short string   `json:"short,omitempty"`
	Desp  string   `json:"desp"`
	Tags  []string `json:"tags"`
}

type scmaxEvent struct {
	OccurredAt string `json:"occurred_at"`
	Error      string `json:"error"`
	Account    struct {
		Name    string `json:"name"`
		Address string `json:"address"`
	} `json:"account"`
	Message struct {
		From     string   `json:"from"`
		To       string   `json:"to"`
		Subject  string   `json:"subject"`
		Date     string   `json:"date"`
		Folders  []string `json:"folders"`
		BodyMode string   `json:"body_mode"`
		Snippet  string   `json:"snippet"`
		TextBody string   `json:"text_body"`
	} `json:"message"`
}

func buildSCMaxRequest(ctx context.Context, sub *db.WebhookSubscription, eventType string, raw []byte, publicBaseURL string) ([]byte, error) {
	var event scmaxEvent
	if eventType == EventWebhookTest {
		var test testEventPayload
		if err := json.Unmarshal(raw, &test); err != nil {
			return nil, errors.New("invalid SCMax test event payload")
		}
		event.OccurredAt = test.OccurredAt
	} else if err := json.Unmarshal(raw, &event); err != nil {
		return nil, errors.New("invalid SCMax event payload")
	}
	name := singleLine(event.Account.Name)
	if name == "" && eventType != EventWebhookTest {
		name = singleLine(event.Account.Address)
	}
	var request scmaxRequest
	var eventLabel, button string
	switch eventType {
	case EventWebhookTest:
		eventLabel = "测试推送"
		request.Title = "[LetterRoost] 测试推送：" + sub.Name
		request.Desp = "LetterRoost 测试推送\n\n- 时间：" + markdownText(event.OccurredAt)
	case archive.EventAccountAuthError:
		eventLabel = "认证异常"
		request.Title = "[LetterRoost 认证异常] " + name
		request.Desp = fmt.Sprintf("- 邮箱账号：%s\n- 邮箱地址：%s\n- 错误摘要：%s\n- 时间：%s",
			markdownText(name), markdownText(event.Account.Address), markdownText(event.Error), markdownText(event.OccurredAt))
		button = scmaxActionButton(ctx, publicBaseURL, "检查 LetterRoost 账号设置", "danger", "bell", "/settings")
	case archive.EventMailReceived, archive.EventMailArchived, archive.EventMailCollected, archive.EventMailSent:
		msg := event.Message
		eventLabel = map[string]string{
			archive.EventMailReceived: "已收信", archive.EventMailArchived: "已归档",
			archive.EventMailCollected: "已分拣", archive.EventMailSent: "已发送",
		}[eventType]
		subject := singleLine(msg.Subject)
		if subject == "" {
			subject = "(无主题)"
		}
		prefix := name
		if eventType != archive.EventMailReceived {
			prefix += "·" + eventLabel
		}
		request.Title = "[" + prefix + "] " + subject
		request.Short = eventLabel
		if from := singleLine(msg.From); from != "" {
			request.Short = "发件人：" + from
		}
		date := msg.Date
		if date == "" {
			date = event.OccurredAt
		}
		request.Desp = fmt.Sprintf("- 发件人：%s\n- 收件人：%s\n- 邮箱账号：%s\n- 邮箱地址：%s\n- 时间：%s\n- 处理夹：%s",
			markdownText(msg.From), markdownText(msg.To), markdownText(name), markdownText(event.Account.Address),
			markdownText(date), markdownText(strings.Join(msg.Folders, "、")))
		if msg.BodyMode == db.WebhookBodyModeFull || msg.BodyMode == db.WebhookBodyModeSnippet200 {
			snippet := msg.Snippet
			if snippet == "" && msg.BodyMode == db.WebhookBodyModeFull {
				snippet = msg.TextBody
			}
			snippet = archive.TruncateRunes(singleLine(snippet), 200)
			if snippet != "" {
				request.Short += " · " + snippet
			}
			if msg.BodyMode == db.WebhookBodyModeFull && msg.TextBody != "" {
				request.Desp += "\n\n**正文**\n\n" + scmaxMarkdownEscaper.Replace(msg.TextBody)
			} else if snippet != "" {
				request.Desp += "\n\n**摘要**\n\n" + markdownText(snippet)
			}
		}
		button = scmaxActionButton(ctx, publicBaseURL, "打开 LetterRoost", "primary", "external-link", "")
	default:
		return nil, errors.New("unsupported SCMax event type")
	}
	var tags []string
	_ = json.Unmarshal([]byte(sub.SCMaxTagsJSON), &tags)
	request.Tags = CleanSCMaxTags(append([]string{"LetterRoost", name, eventLabel}, tags...))
	request.Title = ellipsizeRunes(singleLine(request.Title), 100)
	request.Short = ellipsizeRunes(request.Short, 200)
	if len(request.Desp)+len(button) > scmaxMaxDespBytes {
		request.Desp = truncateUTF8(request.Desp, scmaxMaxDespBytes-len(button)-len(scmaxTruncatedNote)) + scmaxTruncatedNote
	}
	request.Desp += button
	return json.Marshal(request)
}

var scmaxMarkdownEscaper = strings.NewReplacer(
	"&", "&amp;", "<", "&lt;", ">", "&gt;", "\\", "&#92;", "[", "&#91;", "]", "&#93;",
	"!", "&#33;", "*", "&#42;", "_", "&#95;", "\x60", "&#96;", "~", "&#126;",
)

func singleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func markdownText(s string) string {
	return scmaxMarkdownEscaper.Replace(singleLine(s))
}

func ellipsizeRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) > limit {
		return archive.TruncateRunes(s, limit-1) + "…"
	}
	return s
}

func scmaxActionButton(ctx context.Context, baseURL, label, style, icon, fragment string) string {
	policy := SSRFPolicy{AllowPrivateNetworks: false}
	u, err := ValidateURL(baseURL, policy)
	if err != nil || u.Scheme != "https" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".home.arpa") {
		return ""
	}
	if ip, err := netip.ParseAddr(host); err != nil {
		if !strings.Contains(host, ".") {
			return ""
		}
		dnsCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		ips, err := net.DefaultResolver.LookupNetIP(dnsCtx, "ip", host)
		if err != nil || len(ips) == 0 {
			return ""
		}
		for _, ip := range ips {
			if ValidateIP(ip, policy) != nil || !ip.IsGlobalUnicast() {
				return ""
			}
		}
	} else if !ip.IsGlobalUnicast() {
		return ""
	}

	escapedPath := strings.TrimRight(u.EscapedPath(), "/") + "/"
	u.Path = strings.TrimRight(u.Path, "/") + "/"
	u.RawPath = escapedPath
	u.RawQuery = "sc.button=1&sc.style=" + style + "&sc.icon=" + icon
	u.Fragment = fragment
	// Percent-encode parentheses so a configured path cannot break the link.
	link := strings.NewReplacer("(", "%28", ")", "%29").Replace(u.String())
	button := "\n\n[" + label + "](" + link + ")"
	if len(button)+len(scmaxTruncatedNote) >= scmaxMaxDespBytes {
		return ""
	}
	return button
}

type scmaxResponse struct {
	PushID    string          `json:"pushid"`
	MessageID string          `json:"message_id"`
	Code      json.RawMessage `json:"code"`
	Message   string          `json:"message"`
	Error     string          `json:"error"`
}

func summarizeSCMaxResponse(resp *http.Response, body []byte, validBody bool, snippet, secret string) (
	delivered bool, forceDeadLetter bool, errMsg string, respSnippet string,
) {
	respSnippet = snippet
	result := scmaxResponse{}
	valid := validBody && json.Unmarshal(body, &result) == nil
	delivered = resp.StatusCode == http.StatusOK && valid &&
		(strings.TrimSpace(result.PushID) != "" || strings.TrimSpace(result.MessageID) != "")
	errMsg = fmt.Sprintf("SCMax returned HTTP %d", resp.StatusCode)
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		errMsg += " (redirects are blocked)"
	}
	if id := redactDeliveryDiagnostic(resp.Header.Get("X-Request-ID"), secret); id != "" {
		requestID := "X-Request-ID: " + truncateUTF8(id, 128)
		respSnippet = requestID + "\n" + respSnippet
		errMsg += " (" + requestID + ")"
	}
	if valid && len(result.Code) != 0 {
		errMsg += " code=" + truncateUTF8(redactDeliveryDiagnostic(string(result.Code), secret), 100)
	}
	if valid {
		message := result.Message
		if message == "" {
			message = result.Error
		}
		if message != "" {
			errMsg += ": " + redactDeliveryDiagnostic(message, secret)
		}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		if !delivered {
			errMsg += " (missing valid pushid or message_id)"
		}
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		forceDeadLetter = true
	}
	return delivered, forceDeadLetter, errMsg, respSnippet
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		const maxDelay = time.Duration(1<<63 - 1)
		return time.Duration(min(seconds, uint64(maxDelay/time.Second))) * time.Second
	}
	retryAt, err := http.ParseTime(value)
	if err != nil {
		retryAt, err = time.Parse(time.RFC1123, value)
	}
	if err == nil {
		return max(retryAt.Sub(now), 0)
	}
	return 0
}
