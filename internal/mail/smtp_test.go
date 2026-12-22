package mail

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nathanblatter/email-api/internal/mail/smtptest"
)

const testRaw = "From: a@nathanblatter.com\r\nTo: b@example.com\r\nSubject: secret subject\r\n\r\nsecret body\r\n"

func sendTo(t *testing.T, srv *smtptest.Server) (string, error) {
	t.Helper()
	var logs bytes.Buffer
	s := &SMTPSender{Addr: srv.Addr, Timeout: 500 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	err := s.Send(context.Background(), "a@nathanblatter.com", []string{"b@example.com"}, []byte(testRaw))
	return logs.String(), err
}

// email-api-44: once the relay answered 2xx to the end of data it owns the
// message; whatever QUIT does must not turn the send into a failure.
func TestSMTPSendQuitFailureAfterAcceptIsSuccess(t *testing.T) {
	for _, tc := range []struct {
		name string
		quit smtptest.Quit
	}{
		{"421", smtptest.Quit421},
		{"connection dropped", smtptest.QuitDrop},
		{"no reply until timeout", smtptest.QuitNoReply},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := smtptest.Start(t, &smtptest.Server{Quit: tc.quit})
			logs, err := sendTo(t, srv)
			if err != nil {
				t.Fatalf("Send returned %v after the relay accepted the message", err)
			}
			if n := len(srv.Accepted()); n != 1 {
				t.Fatalf("relay accepted %d messages, want 1", n)
			}
			if srv.Quits() != 1 {
				t.Fatalf("QUIT sent %d times, want 1", srv.Quits())
			}
			if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "smtp quit failed") {
				t.Fatalf("want a warning about QUIT, logs:\n%s", logs)
			}
			for _, leak := range []string{"b@example.com", "secret subject", "secret body"} {
				if strings.Contains(logs, leak) {
					t.Fatalf("warning leaks %q:\n%s", leak, logs)
				}
			}
		})
	}
}

func TestSMTPSendCleanQuitLogsNothing(t *testing.T) {
	srv := smtptest.Start(t, &smtptest.Server{})
	logs, err := sendTo(t, srv)
	if err != nil || len(srv.Accepted()) != 1 || logs != "" {
		t.Fatalf("err=%v accepted=%d logs=%q", err, len(srv.Accepted()), logs)
	}
}

// Failures before the relay accepted the message stay errors, so the service
// spools and retries them exactly as before.
func TestSMTPSendFailureBeforeAcceptIsError(t *testing.T) {
	for _, tc := range []struct {
		name string
		srv  *smtptest.Server
		want string
	}{
		{"rcpt rejected", &smtptest.Server{RejectRcpt: true}, "smtp rcpt"},
		{"data rejected", &smtptest.Server{RejectData: true}, "smtp end of data"},
		// The reply to the end of data never came: accepted or not is unknown.
		// That stays an error here; sending it at most once is email-api-45.
		{"no reply to end of data", &smtptest.Server{NoDataReply: true}, "smtp end of data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := smtptest.Start(t, tc.srv)
			_, err := sendTo(t, srv)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			if n := len(srv.Accepted()); n != 0 {
				t.Fatalf("relay accepted %d messages, want 0", n)
			}
		})
	}
}

func TestSMTPSendDialFailureIsError(t *testing.T) {
	srv := smtptest.Start(t, &smtptest.Server{})
	addr := srv.Addr
	srv.Close()
	s := &SMTPSender{Addr: addr, Timeout: 500 * time.Millisecond}
	if err := s.Send(context.Background(), "a@nathanblatter.com", []string{"b@example.com"}, []byte(testRaw)); err == nil || !strings.Contains(err.Error(), "smtp dial") {
		t.Fatalf("err = %v", err)
	}
}
