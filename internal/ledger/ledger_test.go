package ledger

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nathanblatter/email-api/internal/testenv"
)

func TestRedact(t *testing.T) {
	ours, theirs := "Nathan@NathanBlatter.com", "Bob@Example.com"
	for name, c := range map[string]struct {
		m    Message
		want string // recipients, comma-separated
		full bool
	}{
		"all ours":               {Message{Recipients: []string{ours, " nathan@nathanblatter.com "}}, "nathan@nathanblatter.com", true},
		"one outsider hides all": {Message{Recipients: []string{ours, theirs}}, HashAddress(ours) + "," + HashAddress(theirs), false},
		"other own domain":       {Message{Recipients: []string{"p@byuisresearch.com"}}, HashAddress("p@byuisresearch.com"), false},
		"subdomain":              {Message{Recipients: []string{"p@x.nathanblatter.com"}}, HashAddress("p@x.nathanblatter.com"), false},
		"lookalike":              {Message{Recipients: []string{"p@notnathanblatter.com"}}, HashAddress("p@notnathanblatter.com"), false},
		"unparsed":               {Message{Recipients: []string{ours}, Unparsed: []string{"bob example.com"}}, HashAddress(ours) + "," + hashUnparsed("bob example.com"), false},
		"withheld":               {Message{Recipients: []string{ours}, Withhold: true}, HashAddress(ours), false},
		"nobody":                 {Message{}, "", false},
		"address inside ours":    {Message{Recipients: []string{"bob@example.com@nathanblatter.com"}}, HashAddress("bob@example.com@nathanblatter.com"), false},
	} {
		c.m.Subject = "Hi \x00there"
		got, subject := redact(c.m)
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s: recipients %v, want %s", name, got, c.want)
		}
		if (subject != nil) != c.full || c.full && *subject != "Hi there" {
			t.Errorf("%s: subject %v, want full = %v", name, subject, c.full)
		}
	}
	if h := HashAddress(" BOB@example.com"); h != "5ff860bf1190596c@example.com" {
		t.Errorf("hash = %s (the README's lookup depends on it)", h)
	}
}

func TestErrorSummaryKeepsOnlyKnownParts(t *testing.T) {
	for in, want := range map[string]string{
		"": "",
		"smtp rcpt bob@example.com: 550 5.1.1 <bob@example.com>: user bob unknown":                                    "smtp rcpt: 550 5.1.1",
		"smtp end of data: 554-5.7.1 bob%example.com@relay, bob=example.com, subject 'Secret plan' refused":           "smtp end of data: 554-5.7.1",
		"smtp dial postfix:25: dial tcp 172.18.0.5:25: connect: connection refused":                                   "smtp dial: connection refused",
		"ses send: operation error SESv2: SendEmail, StatusCode: 400, MessageRejected: not verified: bob@example.com": "ses send: 400: MessageRejected",
		`attachments[0] (bob-results.pdf): content is empty`:                                                          "content is empty",
		"upload bob-results.pdf: context deadline exceeded":                                                           "upload: deadline exceeded",
		`invalid to address "bob@@example.com": mail: no angle-addr`:                                                  "invalid to address",
		"bob@example.com says no": "unrecognised error",
	} {
		if got := errorSummary(in); got != want {
			t.Errorf("errorSummary(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestLedgerRows(t *testing.T) {
	ctx := context.Background()
	pool := testenv.Pool(t, testenv.CreateDatabase(t))
	l, err := Open(ctx, pool, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("second container: %v", err)
	}
	m := Message{ID: "1", Actor: "a", From: "f@nathanblatter.com", Recipients: []string{"bob@example.com"}, Subject: "h\xffi\x00",
		Status: Queued, Reason: "daily_budget", CreatedAt: time.Now()}
	l.Record(m)
	state := func() (actor, status, reason string, attempts, rows int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT actor, status, reason, attempts, count(*) OVER () FROM outbound_ledger`).Scan(&actor, &status, &reason, &attempts, &rows); err != nil {
			t.Fatal(err)
		}
		return
	}
	// The retry pass of a process that does not know the actor.
	m.Actor, m.Status, m.Reason, m.Attempts = "", Sent, "relay_down", 2
	l.Record(m)
	if a, st, r, n, rows := state(); a != "a" || st != Sent || r != "daily_budget" || n != 2 || rows != 1 {
		t.Fatalf("after delivery: %s %s %s %d, %d rows", a, st, r, n, rows)
	}
	// The first container's own, late "queued".
	m.Status, m.Attempts = Queued, 1
	l.Record(m)
	if _, st, _, n, _ := state(); st != Sent || n != 2 {
		t.Fatalf("a late queued undid the delivery: %s %d", st, n)
	}

	// The lookup the README documents.
	var found int
	if err := pool.QueryRow(ctx, `
		WITH q AS (SELECT lower('Bob@Example.com') AS a)
		SELECT count(*) FROM outbound_ledger, q
		WHERE recipients && ARRAY[a, left(encode(sha256(convert_to(a, 'UTF8')), 'hex'), 16) || '@' || split_part(a, '@', 2)]`).Scan(&found); err != nil || found != 1 {
		t.Fatalf("documented lookup found %d rows, %v", found, err)
	}

	l.InboxAction("a", "delete", "m1")
	if n, err := l.Purge(ctx); n != 0 || err != nil {
		t.Fatalf("purged %d fresh rows, %v", n, err)
	}
	for _, sql := range []string{`UPDATE outbound_ledger SET created_at = now() - interval '91 days'`, `UPDATE inbox_actions SET at = now() - interval '91 days'`} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := l.Purge(ctx); n != 2 || err != nil {
		t.Fatalf("purged %d, %v; want 2", n, err)
	}
	if s := l.Trouble(); s != "" {
		t.Fatalf("trouble: %s", s)
	}
}
