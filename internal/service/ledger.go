package service

import (
	"bytes"
	"context"
	stdmail "net/mail"

	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/ledger"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/spool"
)

// recordEntry writes an accepted message's state to the ledger. It is always
// called after the relay, the spool and the idempotency key are dealt with:
// time spent here must not widen the window in which a crash duplicates mail.
func (s *Service) recordEntry(e *spool.Entry, status string) {
	if s.opt.Ledger == nil {
		return
	}
	s.opt.Ledger.Record(ledger.Message{
		ID: e.ID, Actor: e.Actor, From: ledger.Normalize(e.From), Recipients: e.Rcpts, Withhold: !headersOurs(e.Raw), Subject: e.Subject,
		Status: status, Reason: string(e.Reason), Attempts: e.Attempts, Err: e.LastError, CreatedAt: e.CreatedAt,
	})
}

// headersOurs reports whether everyone the message says it is addressed to is
// at our own domain. A mail client may submit a message in parts, so the
// envelope alone does not show who else gets it.
func headersOurs(raw []byte) bool {
	msg, err := stdmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	for _, h := range []string{"To", "Cc"} {
		addrs, unparsed := ledger.ParseRecipients(msg.Header[h])
		if len(unparsed) > 0 {
			return false
		}
		for _, a := range addrs {
			if !ledger.Ours(a) {
				return false
			}
		}
	}
	return true
}

// recordRefused writes a message that was turned down before the relay or the
// spool saw it. Nothing about it is trusted: from and recipients are as given.
func (s *Service) recordRefused(ctx context.Context, from string, rcpts []string, withhold bool, subject string, cause error) {
	if s.opt.Ledger == nil {
		return
	}
	id, err := rawID()
	if err != nil {
		s.log.Error("ledger: no id for a refused message", "err", err)
		return
	}
	if from == "" {
		from = s.opt.Policy.DefaultFrom
	}
	if a, err := stdmail.ParseAddress(from); err != nil {
		from = "unparsed"
	} else if from = ledger.Normalize(a.Address); !domainAllowed(from, s.opt.Policy.AllowedDomains, s.opt.UnmeteredDomains) {
		from = ledger.HashAddress(from)
	}
	addrs, unparsed := ledger.ParseRecipients(rcpts)
	s.opt.Ledger.Record(ledger.Message{
		ID: id, Actor: auth.ActorFrom(ctx), From: from, Recipients: addrs, Unparsed: unparsed, Withhold: withhold, Subject: subject,
		Status: ledger.Rejected, Err: cause.Error(), CreatedAt: s.opt.Now(),
	})
}

func (s *Service) recordRefusedMessage(ctx context.Context, m *mail.Message, cause error) {
	if m == nil {
		m = &mail.Message{}
	}
	var rcpts []string
	for _, l := range []mail.AddrList{m.To, m.Cc, m.Bcc} {
		rcpts = append(rcpts, l...)
	}
	s.recordRefused(ctx, m.From, rcpts, false, m.Subject, cause)
}

func (s *Service) recordRefusedRaw(ctx context.Context, from string, rcpts []string, raw []byte, cause error) {
	subject := ""
	if msg, err := stdmail.ReadMessage(bytes.NewReader(raw)); err == nil {
		subject = decodeSubject(msg)
	}
	s.recordRefused(ctx, from, rcpts, !headersOurs(raw), subject, cause)
}

func decodeSubject(msg *stdmail.Message) string {
	subject := msg.Header.Get("Subject")
	if dec, err := new(mimeDecoder).DecodeHeader(subject); err == nil {
		subject = dec
	}
	return subject
}
