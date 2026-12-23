package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nathanblatter/email-api/internal/ledger"
	"github.com/nathanblatter/email-api/internal/mail"
)

// ledgered is keyedEnv.start with a ledger on the same database.
func (e *keyedEnv) ledgered() *Service {
	e.t.Helper()
	s, pool := e.start()
	l, err := ledger.Open(context.Background(), pool, slog.Default())
	if err != nil {
		e.t.Fatal(err)
	}
	s.opt.Ledger = l
	return s
}

// rows renders the ledger, oldest first: actor|status|reason|attempts|last_error|resent.
func (e *keyedEnv) rows() []string {
	e.t.Helper()
	rs, err := e.db.Query(context.Background(), `SELECT concat_ws('|', actor, status, reason, attempts, last_error, resent) FROM outbound_ledger ORDER BY created_at, id`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rs.Close()
	var out []string
	for rs.Next() {
		var s string
		if err := rs.Scan(&s); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (e *keyedEnv) wantRows(want ...string) {
	e.t.Helper()
	if got := e.rows(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		e.t.Fatalf("ledger:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func (e *keyedEnv) fail(err error) {
	e.snd.mu.Lock()
	defer e.snd.mu.Unlock()
	e.snd.hook = func(context.Context, int) error { return err }
}

func TestLedgerFollowsAMessageThroughTheSpool(t *testing.T) {
	e := newKeyedEnv(t)
	a, b := e.ledgered(), e.ledgered()
	r := mustSend(t, a, actor("one"), msg("a@x.com"), "sent", "")
	e.wantRows("one|sent||1||f")
	var id string
	if err := e.db.QueryRow(context.Background(), `SELECT id FROM outbound_ledger`).Scan(&id); err != nil || id != r.ID {
		t.Fatalf("row id %q, answer id %q, %v", id, r.ID, err)
	}
	e.exec(`DELETE FROM outbound_ledger`)

	// Queued by one container, retried and delivered by the other.
	e.fail(errors.New("smtp dial relay: connection refused"))
	mustSend(t, a, actor("two"), msg("b@x.com"), "queued", "")
	e.wantRows("two|queued|relay_down|1|smtp dial: connection refused|f")
	b.RetryOnce(context.Background())
	e.wantRows("two|queued|relay_down|2|smtp dial: connection refused|f")
	// Even when the row itself was lost, the spool still knows the actor.
	e.exec(`DELETE FROM outbound_ledger`)
	e.fail(nil)
	if d, _, _ := b.RetryOnce(context.Background()); d != 1 {
		t.Fatalf("delivered %d", d)
	}
	e.wantRows("two|sent|relay_down|3||f")
	e.exec(`DELETE FROM outbound_ledger`)

	// Given up on.
	e.fail(errors.New("smtp rcpt c@x.com: 550 5.1.1 c@x.com unknown"))
	mustSend(t, a, actor("three"), msg("c@x.com"), "queued", "")
	b.opt.Now = func() time.Time { return time.Now().Add(49 * time.Hour) }
	if _, _, dead := b.RetryOnce(context.Background()); dead != 1 {
		t.Fatalf("dead %d", dead)
	}
	e.wantRows("three|dead|relay_down|1|smtp rcpt: 550 5.1.1|f")
}

func TestLedgerDailyBudget(t *testing.T) {
	e := newKeyedEnv(t)
	a := e.ledgered()
	a.quota.Budget = 1
	mustSend(t, a, actor("one"), msg("a@x.com", "b@x.com"), "queued", "")
	e.wantRows("one|queued|daily_budget|0||f")
	a.quota.Budget = 10
	a.RetryOnce(context.Background())
	e.wantRows("one|sent|daily_budget|1||f")
}

// A spool file written before the ledger has no actor; it is still loaded and
// delivered, and does not blank out an actor the ledger already has.
func TestSpoolFileWithoutActor(t *testing.T) {
	e := newKeyedEnv(t)
	a := e.ledgered()
	e.fail(errors.New("down"))
	mustSend(t, a, actor("one"), msg("a@x.com"), "queued", "")
	strip := func() {
		t.Helper()
		fs, _ := filepath.Glob(filepath.Join(e.dir, "*.json"))
		if len(fs) != 1 {
			t.Fatalf("spool files: %v", fs)
		}
		old, err := os.ReadFile(fs[0])
		if err != nil {
			t.Fatal(err)
		}
		stripped := bytes.Replace(old, []byte(`"actor":"one",`), nil, 1)
		if bytes.Equal(old, stripped) {
			t.Fatalf("the spool file does not carry the actor: %s", old)
		}
		if err := os.WriteFile(fs[0], stripped, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	strip()
	a.RetryOnce(context.Background())
	e.wantRows("one|queued|relay_down|2|unrecognised error|f")
	e.exec(`DELETE FROM outbound_ledger`)
	e.fail(nil)
	if d, _, _ := a.RetryOnce(context.Background()); d != 1 {
		t.Fatalf("delivered %d", d)
	}
	e.wantRows("unknown|sent|relay_down|3||f")
}

func TestLedgerWithIdempotencyKeys(t *testing.T) {
	e := newKeyedEnv(t)
	a := e.ledgered()
	mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "sent", "")
	mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "sent", KeyReplayed)
	e.wantRows("one|sent||1||f")
	// Refused: the key belongs to another message.
	if _, err := a.Send(actor("one"), keyed("k", "b@x.com")); !IsValidation(err) {
		t.Fatal(err)
	}
	e.wantRows("one|sent||1||f", "one|rejected||0|idempotency key was already used for a different message|f")
	e.exec(`DELETE FROM outbound_ledger`)

	// Cut off mid-send, then sent again: one row, visibly a resend.
	e.snd.hook = func(context.Context, int) error { runtime.Goexit(); return nil }
	died := make(chan struct{})
	go func() { defer close(died); _, _ = a.Send(actor("one"), keyed("crash", "a@x.com")) }()
	<-died
	mustSend(t, a, actor("one"), keyed("crash", "a@x.com"), StatusInProgress, "")
	e.wantRows()
	e.exec(leaseOver)
	e.fail(nil)
	mustSend(t, a, actor("one"), keyed("crash", "a@x.com"), "sent", KeyResent)
	e.wantRows("one|sent||1||t")
}

func TestLedgerRefusals(t *testing.T) {
	e := newKeyedEnv(t)
	a := e.ledgered()
	for _, m := range []*mail.Message{
		{From: "x@gmail.com", To: mail.AddrList{"a@x.com"}, Subject: "s", Text: "t"},
		{To: mail.AddrList{"nope"}, Subject: "s", Text: "t"},
		{To: mail.AddrList{"a@x.com"}, Text: "t"},
	} {
		if _, err := a.Send(actor("one"), m); !IsValidation(err) {
			t.Fatal(err)
		}
	}
	if _, err := a.SendRaw(actor("two"), "", "nathan@nathanblatter.com", nil, []byte("Subject: s\r\n\r\nb")); !IsValidation(err) {
		t.Fatal(err)
	}
	e.wantRows(
		"one|rejected||0|must be under an allowed domain|f",
		"one|rejected||0|invalid to address|f",
		"one|rejected||0|subject is required|f",
		"two|rejected||0|no recipients|f")
	e.relayCalls(0)
}

// Nothing about an outsider may reach the table in the clear, whichever way
// the message went and whatever the relay says about it.
func TestLedgerHoldsNoOutsiderInTheClear(t *testing.T) {
	e := newKeyedEnv(t)
	a := e.ledgered()
	const who = "planted.person@outside.example"
	echo := errors.New("smtp rcpt " + who + `: 550 5.1.1 <` + who + `> planted.person=outside.example "Secret Plan" secretfile.pdf rejected`)
	mixed := func(to, cc, bcc string) *mail.Message {
		return &mail.Message{To: mail.AddrList{to}, Cc: mail.AddrList{cc}, Bcc: mail.AddrList{bcc}, Subject: "Secret Plan", Text: "secretbody",
			Attachments: []mail.Attachment{{Filename: "secretfile.pdf", Content: []byte("x")}}}
	}
	own := "nathan@nathanblatter.com"
	raw := func(to string) []byte {
		return []byte("From: " + own + "\r\nTo: " + to + "\r\nSubject: Secret Plan\r\n\r\nsecretbody\r\n")
	}
	send := func() {
		for _, m := range []*mail.Message{mixed("Planted <"+who+">", own, own), mixed(own, who, own), mixed(own, own, who)} {
			_, _ = a.Send(actor("one"), m)
		}
		// The envelope is all ours; the headers name the outsider.
		_, _ = a.SendRaw(actor("one"), "", own, []string{own}, raw(own+", "+who))
		_, _ = a.SendRaw(actor("one"), "", own, []string{who}, raw(who))
	}
	send()
	e.fail(echo)
	send()
	a.RetryOnce(context.Background())
	a.opt.Now = func() time.Time { return time.Now().Add(49 * time.Hour) }
	if _, _, dead := a.RetryOnce(context.Background()); dead != 5 {
		t.Fatalf("dead %d, want 5", dead)
	}
	// Refusals quote what they refuse.
	bad := mixed(own, own, own)
	bad.To = mail.AddrList{who + "@", own}
	_, _ = a.Send(actor("one"), bad)
	bad = mixed(own, who, own)
	bad.Attachments[0].Content = nil
	_, _ = a.Send(actor("one"), bad)
	bad = mixed(own, who, own)
	bad.From = who
	_, _ = a.Send(actor("one"), bad)
	_, _ = a.SendRaw(actor("one"), "", who, []string{who}, raw(who))

	var n int
	var all string
	if err := e.db.QueryRow(context.Background(), `SELECT count(*), string_agg(l::text, E'\n') FROM outbound_ledger l`).Scan(&n, &all); err != nil {
		t.Fatal(err)
	}
	if n != 14 {
		t.Fatalf("%d rows, want 14:\n%s", n, all)
	}
	low := strings.ToLower(all)
	for _, plant := range []string{"planted", "person", "secret"} {
		if strings.Contains(low, plant) {
			t.Errorf("the ledger holds %q:\n%s", plant, all)
		}
	}
	if !strings.Contains(all, ledger.HashAddress(who)) || !strings.Contains(all, "smtp rcpt: 550 5.1.1") {
		t.Errorf("hash or error summary missing:\n%s", all)
	}

	// Mail that stays at home is kept readable, except bodies and files.
	e.exec(`DELETE FROM outbound_ledger`)
	e.fail(nil)
	_, _ = a.Send(actor("one"), mixed(own, own, own))
	if err := e.db.QueryRow(context.Background(), `SELECT l::text FROM outbound_ledger l`).Scan(&all); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(all, own) || !strings.Contains(all, "Secret Plan") || strings.Contains(all, "secretbody") || strings.Contains(all, "secretfile") {
		t.Errorf("own mail: %s", all)
	}
}

func TestLedgerFailureDoesNotTouchSending(t *testing.T) {
	e := newKeyedEnv(t)
	a := e.ledgered()
	if h := a.Health(context.Background()); h.Status != "ok" || h.LedgerError != "" {
		t.Fatalf("%+v", h)
	}
	var logged bytes.Buffer
	l, err := ledger.Open(context.Background(), e.db, slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}
	a.opt.Ledger = l

	// The table is there but does not answer.
	ctx := context.Background()
	tx, err := e.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE outbound_ledger IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	for i := 0; i < 10; i++ {
		mustSend(t, a, actor("one"), msg("a@x.com"), "sent", "")
	}
	if took := time.Since(began); took > 4*time.Second {
		t.Fatalf("10 sends took %s with a hung ledger", took)
	}
	e.relayCalls(10)
	_ = tx.Rollback(ctx)
	if !strings.Contains(logged.String(), "level=ERROR") || !strings.Contains(logged.String(), "ledger write failed") || !strings.Contains(logged.String(), "actor=one") {
		t.Fatalf("log: %s", logged.String())
	}
	// A later good write does not hide the gap.
	mustSend(t, a, actor("one"), msg("a@x.com"), "sent", "")
	e.wantRows("one|sent||1||f")
	h := a.Health(ctx)
	if h.Status != "degraded" || h.Relay != "ok" || !strings.HasPrefix(h.LedgerError, "10 ledger write(s) failed") {
		t.Fatalf("health: %+v", h)
	}

	e.exec(`DROP TABLE outbound_ledger`)
	mustSend(t, a, actor("one"), msg("a@x.com"), "sent", "")
	if h := fmt.Sprint(a.Health(ctx).LedgerError); !strings.HasPrefix(h, "11 ") {
		t.Fatalf("health: %s", h)
	}
}
