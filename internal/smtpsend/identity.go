package smtpsend

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"

	"github.com/nil-err/letterroost/internal/db"
)

var (
	// ErrHeaderInjection is returned when any RFC 5322 header field contains CR, LF, or NUL bytes.
	ErrHeaderInjection = errors.New("header injection rejected: CR/LF/NUL characters are forbidden")
	// ErrInvalidEmail is returned when an email address is syntactically invalid.
	ErrInvalidEmail = errors.New("invalid email address")
	// ErrInvalidFromAddress is returned when no valid From address can be resolved.
	ErrInvalidFromAddress = errors.New("invalid or missing From address")
	// ErrCustomFromNotAllowed is returned when a custom alias is requested on an account with allow_custom_from=false.
	ErrCustomFromNotAllowed = errors.New("custom From address is not enabled for this account")
	// ErrDomainNotAllowed is returned when a custom From address domain is not in allowed_from_domains.
	ErrDomainNotAllowed = errors.New("From address domain is not in account allowed_from_domains")
	// ErrNoRecipients is returned when To, Cc, and Bcc are all empty.
	ErrNoRecipients = errors.New("at least one recipient (To, Cc, or Bcc) is required")
	// ErrAccountDisabled is returned when attempting to send via a disabled account.
	ErrAccountDisabled = errors.New("account is disabled")
	// ErrSMTPNotConfigured is returned when SMTP host or credentials are missing.
	ErrSMTPNotConfigured = errors.New("account SMTP host or credentials not configured")
	// ErrSendInProgress is returned when a concurrent request is already sending with the same idempotency_key.
	ErrSendInProgress = errors.New("a send request with this idempotency_key is already in progress")
	// ErrSMTPDeliveryFailed wraps definitive pre-DATA SMTP protocol/network delivery errors.
	ErrSMTPDeliveryFailed = errors.New("smtp delivery failed")
	// ErrSMTPDeliveryAmbiguous is returned when SMTP DATA finalization encountered an ambiguous I/O error
	// (such as EOF/timeout awaiting 250 OK) so automatic retries with the same idempotency_key are blocked.
	ErrSMTPDeliveryAmbiguous = errors.New("smtp delivery outcome uncertain after DATA submission; do not automatically re-send with same idempotency_key")
	// ErrSentArchivePending is returned when SMTP DATA succeeded (250 OK) but local Sent archival failed;
	// retrying with the same idempotency_key will only recover local Sent archival without re-sending SMTP.
	ErrSentArchivePending = errors.New("message delivered via smtp but local Sent archival is pending; retry with same idempotency_key to complete archival")
)

// ResolvedIdentity represents the validated sender identity used for both RFC 5322 From and SMTP MAIL FROM.
type ResolvedIdentity struct {
	Address     string
	DisplayName string
	ReplyTo     string
	Signature   string
	IdentityID  string
	IsCustom    bool
}

// CheckNoCRLF rejects any CR (\r), LF (\n), or NUL (\x00) characters in header-bound strings.
func CheckNoCRLF(field, val string) error {
	if strings.ContainsAny(val, "\r\n\x00") {
		return fmt.Errorf("%w in %s", ErrHeaderInjection, field)
	}
	return nil
}

// ValidateEmailAddress strictly validates a bare email address (local@domain) and returns
// the cleaned address and lowercased domain. It rejects display-name wrappers, whitespace,
// angle brackets, control characters, and missing/malformed domains.
func ValidateEmailAddress(raw string) (addr string, domain string, err error) {
	if err := CheckNoCRLF("email", raw); err != nil {
		return "", "", err
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", fmt.Errorf("%w: empty address", ErrInvalidEmail)
	}
	if strings.ContainsAny(trimmed, " \t<>(),;:\"'") {
		return "", "", fmt.Errorf("%w: %q must be a bare email address", ErrInvalidEmail, trimmed)
	}
	parsed, perr := mail.ParseAddress(trimmed)
	if perr != nil || parsed == nil || parsed.Name != "" || !strings.EqualFold(parsed.Address, trimmed) {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidEmail, trimmed)
	}
	at := strings.LastIndexByte(parsed.Address, '@')
	if at <= 0 || at == len(parsed.Address)-1 {
		return "", "", fmt.Errorf("%w: %q", ErrInvalidEmail, trimmed)
	}
	local := parsed.Address[:at]
	dom := strings.ToLower(parsed.Address[at+1:])
	if local == "" || !isValidDomain(dom) {
		return "", "", fmt.Errorf("%w: invalid domain in %q", ErrInvalidEmail, trimmed)
	}
	return parsed.Address, dom, nil
}

func isValidDomain(dom string) bool {
	dom = strings.ToLower(strings.TrimSpace(dom))
	if len(dom) < 3 || len(dom) > 253 || !strings.Contains(dom, ".") {
		return false
	}
	if strings.HasPrefix(dom, ".") || strings.HasSuffix(dom, ".") {
		return false
	}
	labels := strings.Split(dom, ".")
	for _, lbl := range labels {
		if len(lbl) == 0 || len(lbl) > 63 {
			return false
		}
		if lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return false
		}
		for i := 0; i < len(lbl); i++ {
			c := lbl[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

// NormalizeAllowedDomains trims, lowercases, strips optional leading '@', validates, and deduplicates
// an account's allowed_from_domains list.
func NormalizeAllowedDomains(domains []string) ([]string, error) {
	seen := make(map[string]struct{}, len(domains))
	out := make([]string, 0, len(domains))
	for _, raw := range domains {
		if err := CheckNoCRLF("allowed_from_domains", raw); err != nil {
			return nil, err
		}
		d := strings.ToLower(strings.TrimSpace(raw))
		d = strings.TrimPrefix(d, "@")
		if d == "" {
			continue
		}
		if !isValidDomain(d) {
			return nil, fmt.Errorf("invalid domain in allowed_from_domains: %q", raw)
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return out, nil
}

// ParseAllowedDomainsJSON parses accounts.allowed_from_domains_json into lowercased validated domains.
func ParseAllowedDomainsJSON(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil
	}
	norm, err := NormalizeAllowedDomains(list)
	if err != nil {
		// Defensive fallback: filter valid items individually if legacy row contained an odd entry.
		seen := make(map[string]struct{}, len(list))
		out := make([]string, 0, len(list))
		for _, item := range list {
			d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(item), "@"))
			if isValidDomain(d) {
				if _, ok := seen[d]; !ok {
					seen[d] = struct{}{}
					out = append(out, d)
				}
			}
		}
		return out
	}
	return norm
}

func domainInWhitelist(domain string, allowed []string) bool {
	domain = strings.ToLower(strings.TrimSpace(domain))
	for _, a := range allowed {
		if strings.EqualFold(domain, a) {
			return true
		}
	}
	return false
}

// ValidateIdentityInput validates fields for creating/updating an account_identity.
// Note: signature is body text and may contain newlines; email, displayName, and replyTo are header-bound.
func ValidateIdentityInput(email, displayName, replyTo string) (cleanEmail, cleanName, cleanReplyTo string, err error) {
	if err := CheckNoCRLF("display_name", displayName); err != nil {
		return "", "", "", err
	}
	if err := CheckNoCRLF("reply_to", replyTo); err != nil {
		return "", "", "", err
	}
	cleanEmail, _, err = ValidateEmailAddress(email)
	if err != nil {
		return "", "", "", err
	}
	cleanName = strings.TrimSpace(displayName)
	cleanReplyTo = strings.TrimSpace(replyTo)
	if cleanReplyTo != "" {
		cleanReplyTo, _, err = ValidateEmailAddress(cleanReplyTo)
		if err != nil {
			return "", "", "", fmt.Errorf("invalid reply_to: %w", err)
		}
	}
	return cleanEmail, cleanName, cleanReplyTo, nil
}

// ResolveFrom validates and resolves the final outbound From identity for account.
//   - If requestedAddress is empty, falls back to the account's default identity, then account.Email.
//   - If requestedAddress matches a configured account_identity or account.Email, it is allowed.
//   - Otherwise, account.AllowCustomFrom MUST be true AND the domain MUST match account.AllowedFromDomainsJSON
//     (empty whitelist or non-matching domain is strictly rejected).
//   - Strictly rejects CR/LF/NUL header injection in all header-bound fields.
func ResolveFrom(
	account *db.Account,
	identities []*db.AccountIdentity,
	requestedAddress string,
	requestedName string,
	requestedReplyTo string,
) (*ResolvedIdentity, error) {
	if account == nil {
		return nil, errors.New("account is required")
	}
	if err := CheckNoCRLF("from_address", requestedAddress); err != nil {
		return nil, err
	}
	if err := CheckNoCRLF("from_name", requestedName); err != nil {
		return nil, err
	}
	if err := CheckNoCRLF("reply_to", requestedReplyTo); err != nil {
		return nil, err
	}

	reqAddr := strings.TrimSpace(requestedAddress)
	reqName := strings.TrimSpace(requestedName)
	reqReplyTo := strings.TrimSpace(requestedReplyTo)
	if reqReplyTo != "" {
		var err error
		reqReplyTo, _, err = ValidateEmailAddress(reqReplyTo)
		if err != nil {
			return nil, fmt.Errorf("invalid reply_to: %w", err)
		}
	}

	var defaultIDN *db.AccountIdentity
	for _, idn := range identities {
		if idn != nil && idn.IsDefault {
			defaultIDN = idn
			break
		}
	}

	// Default selection when caller omitted from_address.
	if reqAddr == "" {
		if defaultIDN != nil && strings.TrimSpace(defaultIDN.Email) != "" {
			cleanEmail, _, err := ValidateEmailAddress(defaultIDN.Email)
			if err != nil {
				return nil, fmt.Errorf("%w: default identity %q invalid: %v", ErrInvalidFromAddress, defaultIDN.Email, err)
			}
			res := &ResolvedIdentity{
				Address:     cleanEmail,
				DisplayName: strings.TrimSpace(defaultIDN.DisplayName),
				ReplyTo:     strings.TrimSpace(defaultIDN.ReplyTo),
				Signature:   defaultIDN.Signature,
				IdentityID:  defaultIDN.ID,
			}
			if reqName != "" {
				res.DisplayName = reqName
			}
			if reqReplyTo != "" {
				res.ReplyTo = reqReplyTo
			}
			return res, nil
		}
		if strings.TrimSpace(account.Email) != "" {
			cleanEmail, _, err := ValidateEmailAddress(account.Email)
			if err != nil {
				return nil, fmt.Errorf("%w: account email %q invalid: %v", ErrInvalidFromAddress, account.Email, err)
			}
			return &ResolvedIdentity{
				Address:     cleanEmail,
				DisplayName: reqName,
				ReplyTo:     reqReplyTo,
			}, nil
		}
		if len(identities) > 0 && identities[0] != nil {
			cleanEmail, _, err := ValidateEmailAddress(identities[0].Email)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrInvalidFromAddress, err)
			}
			res := &ResolvedIdentity{
				Address:     cleanEmail,
				DisplayName: strings.TrimSpace(identities[0].DisplayName),
				ReplyTo:     strings.TrimSpace(identities[0].ReplyTo),
				Signature:   identities[0].Signature,
				IdentityID:  identities[0].ID,
			}
			if reqName != "" {
				res.DisplayName = reqName
			}
			if reqReplyTo != "" {
				res.ReplyTo = reqReplyTo
			}
			return res, nil
		}
		return nil, fmt.Errorf("%w: account has no email or configured identity", ErrInvalidFromAddress)
	}

	// Validate requested From address syntax first.
	cleanAddr, domain, err := ValidateEmailAddress(reqAddr)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidFromAddress, err)
	}

	// 1) Exact match against configured account_identities.
	for _, idn := range identities {
		if idn == nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(idn.Email), cleanAddr) {
			if err := CheckNoCRLF("identity.display_name", idn.DisplayName); err != nil {
				return nil, err
			}
			if err := CheckNoCRLF("identity.reply_to", idn.ReplyTo); err != nil {
				return nil, err
			}
			res := &ResolvedIdentity{
				Address:     cleanAddr,
				DisplayName: strings.TrimSpace(idn.DisplayName),
				ReplyTo:     strings.TrimSpace(idn.ReplyTo),
				Signature:   idn.Signature,
				IdentityID:  idn.ID,
			}
			if reqName != "" {
				res.DisplayName = reqName
			}
			if reqReplyTo != "" {
				res.ReplyTo = reqReplyTo
			}
			return res, nil
		}
	}

	// 2) Exact match against primary account email.
	if strings.TrimSpace(account.Email) != "" && strings.EqualFold(strings.TrimSpace(account.Email), cleanAddr) {
		return &ResolvedIdentity{
			Address:     cleanAddr,
			DisplayName: reqName,
			ReplyTo:     reqReplyTo,
		}, nil
	}

	// 3) Dynamic custom From address (e.g. Purelymail catch-all / arbitrary alias on allowed_from_domains).
	if !account.AllowCustomFrom {
		return nil, fmt.Errorf("%w: %q is not a configured identity for account %q", ErrCustomFromNotAllowed, cleanAddr, account.Name)
	}
	allowedDomains := ParseAllowedDomainsJSON(account.AllowedFromDomainsJSON)
	if len(allowedDomains) == 0 {
		return nil, fmt.Errorf("%w: account %q has empty allowed_from_domains", ErrDomainNotAllowed, account.Name)
	}
	if !domainInWhitelist(domain, allowedDomains) {
		return nil, fmt.Errorf("%w: domain %q is not in %v", ErrDomainNotAllowed, domain, allowedDomains)
	}

	displayName := reqName
	signature := ""
	if defaultIDN != nil {
		if displayName == "" {
			displayName = strings.TrimSpace(defaultIDN.DisplayName)
		}
		signature = defaultIDN.Signature
	}
	if err := CheckNoCRLF("display_name", displayName); err != nil {
		return nil, err
	}

	return &ResolvedIdentity{
		Address:     cleanAddr,
		DisplayName: displayName,
		ReplyTo:     reqReplyTo,
		Signature:   signature,
		IsCustom:    true,
	}, nil
}
