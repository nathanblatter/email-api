package service

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/mail/smtptest"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/spool"
)

// setupSMTP wires the service to the real SMTPSender talking to an in-process
// fake relay.
func setupSMTP(t *testing.T, srv *smtptest.Server) (*Service, *fakePager) {
	t.Helper()
	sp, err := spool.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pg := &fakePager{}
	snd := &mail.SMTPSender{Addr: srv.Addr, Timeout: 500 * time.Millisecond, Log: slog.Default()}
	svc := New(snd, pg, sp, quota.New(100, ""), nil, slog.Default(), Options{
		Policy:       mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}},
		SpoolMaxAge:  time.Hour,
		PageInterval: 10 * time.Minute,
	})
	return svc, pg
}

func spooled(t *testing.T, svc *Service) int {
	t.Helper()
	return svc.spool.Count()
}

// email-api-44: the relay accepted the message and then QUIT failed. That is
// a sent message: not queued, not paged, and never sent again.
func TestQuitFailureAfterAcceptIsSentOnce(t *testing.T) {
	for _, q := range []smtptest.Quit{smtptest.Quit421, smtptest.QuitDrop, smtptest.QuitNoReply} {
		srv := smtptest.Start(t, &smtptest.Server{Quit: q})
		svc, pg := setupSMTP(t, srv)
		r, err := svc.Send(context.Background(), msg("a@x.com"))
		if err != nil || r.Status != "sent" || r.Error != "" {
			t.Fatalf("quit mode %d: %+v %v", q, r, err)
		}
		if n := spooled(t, svc); n != 0 {
			t.Fatalf("quit mode %d: %d spooled, want 0", q, n)
		}
		if len(pg.pages) != 0 {
			t.Fatalf("quit mode %d: paged %v", q, pg.pages)
		}
		if d, rem, _ := svc.RetryOnce(context.Background()); d != 0 || rem != 0 {
			t.Fatalf("quit mode %d: retry delivered=%d remaining=%d", q, d, rem)
		}
		if n := len(srv.Accepted()); n != 1 {
			t.Fatalf("quit mode %d: relay accepted %d messages, want exactly 1", q, n)
		}
	}
}

// A spooled message whose retry is accepted but whose QUIT fails is removed
// from the spool, not sent again on the next pass.
func TestQuitFailureOnSpoolRetryIsDeliveredOnce(t *testing.T) {
	srv := smtptest.Start(t, &smtptest.Server{RejectData: true, Quit: smtptest.QuitDrop})
	svc, _ := setupSMTP(t, srv)
	if r, err := svc.Send(context.Background(), msg("a@x.com")); err != nil || r.Status != "queued" {
		t.Fatalf("%+v %v", r, err)
	}
	srv.Close()
	srv2 := smtptest.Start(t, &smtptest.Server{Quit: smtptest.QuitDrop})
	svc.sender = &mail.SMTPSender{Addr: srv2.Addr, Timeout: 500 * time.Millisecond, Log: slog.Default()}
	if d, rem, _ := svc.RetryOnce(context.Background()); d != 1 || rem != 0 {
		t.Fatalf("retry: delivered=%d remaining=%d", d, rem)
	}
	if d, rem, _ := svc.RetryOnce(context.Background()); d != 0 || rem != 0 {
		t.Fatalf("second retry: delivered=%d remaining=%d", d, rem)
	}
	if n := len(srv2.Accepted()); n != 1 {
		t.Fatalf("relay accepted %d messages, want exactly 1", n)
	}
	if n := spooled(t, svc); n != 0 {
		t.Fatalf("%d spooled, want 0", n)
	}
}

// Rejections before the end of data was accepted still queue and page, as
// before email-api-44.
func TestRejectBeforeAcceptStillSpools(t *testing.T) {
	for name, s := range map[string]*smtptest.Server{
		"rcpt rejected": {RejectRcpt: true},
		"data rejected": {RejectData: true},
	} {
		srv := smtptest.Start(t, s)
		svc, pg := setupSMTP(t, srv)
		r, err := svc.Send(context.Background(), msg("a@x.com"))
		if err != nil || r.Status != "queued" || r.Reason != "relay_down" || r.Error == "" {
			t.Fatalf("%s: %+v %v", name, r, err)
		}
		if n := spooled(t, svc); n != 1 {
			t.Fatalf("%s: %d spooled, want 1", name, n)
		}
		if len(pg.pages) != 1 {
			t.Fatalf("%s: pages %v", name, pg.pages)
		}
		if n := len(srv.Accepted()); n != 0 {
			t.Fatalf("%s: relay accepted %d", name, n)
		}
	}
}
