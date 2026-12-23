package ledger

import (
	"crypto/sha256"
	"encoding/hex"
	stdmail "net/mail"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// This file is the whole privacy policy of the ledger: what is kept, about
// whom, for how long. Message bodies, attachments and attachment names are
// never handed to this package.

// OwnDomain is the one domain whose addresses are stored in full. A message
// keeps its recipients and subject only when every recipient is here; one
// outsider and all recipients are stored as hash@domain and the subject as a
// length.
const OwnDomain = "nathanblatter.com"

// Retention is how long rows are kept.
const Retention = 90 * 24 * time.Hour

// maxSubject caps a stored subject, in characters.
const maxSubject = 500

// Normalize is the form addresses are stored and hashed in.
func Normalize(addr string) string { return clean(strings.ToLower(strings.TrimSpace(addr))) }

// HashAddress is how an address that is not ours is stored: the first 16 hex
// digits of the SHA-256 of the normalized address, then its domain. It has no
// salt on purpose, so that somebody who knows an address can look it up.
func HashAddress(addr string) string {
	addr = Normalize(addr)
	return hash16(addr) + "@" + addr[strings.LastIndex(addr, "@")+1:]
}

// hashUnparsed stands for text that is not an address; even its apparent
// domain is not trusted.
func hashUnparsed(text string) string { return hash16(Normalize(text)) + "@unparsed" }

func hash16(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// Ours reports whether a bare address is at OwnDomain. A quoted local part
// that itself contains an @ may carry somebody else's address, so it is not.
func Ours(addr string) bool {
	local, domain, ok := strings.Cut(Normalize(addr), "@")
	return ok && local != "" && domain == OwnDomain
}

// ParseRecipients splits header- or request-style recipient strings into bare
// addresses and the entries that could not be parsed.
func ParseRecipients(list []string) (addrs, unparsed []string) {
	for _, raw := range list {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		as, err := stdmail.ParseAddressList(raw)
		if err != nil {
			unparsed = append(unparsed, raw)
			continue
		}
		for _, a := range as {
			addrs = append(addrs, a.Address)
		}
	}
	return addrs, unparsed
}

// redact applies the policy to a message's recipients and subject. subject is
// nil when it is withheld.
func redact(m Message) (recipients []string, subject *string) {
	full := !m.Withhold && len(m.Unparsed) == 0 && len(m.Recipients) > 0
	for _, a := range m.Recipients {
		full = full && Ours(a)
	}
	recipients = []string{}
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			recipients = append(recipients, s)
		}
	}
	for _, a := range m.Recipients {
		if full {
			add(Normalize(a))
		} else {
			add(HashAddress(a))
		}
	}
	for _, u := range m.Unparsed {
		add(hashUnparsed(u))
	}
	if full {
		s := clean(m.Subject)
		if utf8.RuneCountInString(s) > maxSubject {
			s = string([]rune(s)[:maxSubject])
		}
		subject = &s
	}
	return recipients, subject
}

// known is everything an error may leave in the ledger: our own phrases,
// network errors, SES error names and SMTP reply codes. The rest of the text
// is dropped, because a relay can echo a recipient in any shape and our own
// errors quote what the caller sent (attachment names included).
var known = regexp.MustCompile(`: [45]\d\d(?:[ -][45]\.\d{1,3}\.\d{1,3})?\b|` +
	`\b(?:` + strings.Join([]string{
	"smtp dial", "smtp greeting", "smtp helo", "smtp mail from", "smtp rcpt", "smtp data", "smtp write", "smtp end of data", "ses send",
	"connection refused", "connection reset", "broken pipe", "no such host", "no route to host", "network is unreachable",
	"i/o timeout", "deadline exceeded", "context canceled", "EOF",
	"MessageRejected", "MailFromDomainNotVerifiedException", "AccountSuspendedException", "SendingPausedException",
	"TooManyRequestsException", "LimitExceededException", "BadRequestException", "NotFoundException", "AccessDeniedException",
	"relay failed and spool failed", "spool", "no space left on device", "read-only file system", "permission denied",
	"invalid from", "invalid to address", "invalid cc address", "invalid bcc address", "invalid reply_to", "invalid recipient",
	"must be under an allowed domain", "from domain not allowed", "at least one recipient", "no recipients",
	"subject is required", "subject must be a single line", "text or html body is required",
	"filename is required", "content is empty", "cannot be set directly", "must be a single line",
	"byte limit", "message limit", "upload limit", "upload", "not an RFC 5322 message", "From header must match",
	"idempotency key must be", "idempotency key was already used for a different message", "empty message",
}, "|") + `)\b`)

// errorSummary reduces an error to its known parts.
func errorSummary(text string) string {
	if text == "" {
		return ""
	}
	var parts []string
	seen := map[string]bool{}
	for _, p := range known.FindAllString(text, -1) {
		if p = strings.TrimPrefix(p, ": "); !seen[p] {
			seen[p] = true
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "unrecognised error"
	}
	return strings.Join(parts, ": ")
}

// clean drops what a Postgres text column refuses.
func clean(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
}
