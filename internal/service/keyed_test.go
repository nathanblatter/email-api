package service

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/idempotency"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/spool"
	"github.com/nathanblatter/email-api/internal/testenv"
)

// hookSender runs hook inside every relay call.
type hookSender struct {
	mu   sync.Mutex
	raws []string
	hook func(ctx context.Context, n int) error
}

func (h *hookSender) Send(ctx context.Context, _ string, _ []string, raw []byte) error {
	h.mu.Lock()
	h.raws = append(h.raws, string(raw))
	n, hook := len(h.raws), h.hook
	h.mu.Unlock()
	if hook != nil {
		return hook(ctx, n)
	}
	return nil
}
func (h *hookSender) Ping(context.Context) error { return nil }
func (h *hookSender) calls() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.raws)
}

// keyedEnv is one database, one spool directory and one relay, shared by as
// many Service instances as a test starts (two api containers, or one before
// and after a restart).
type keyedEnv struct {
	t     *testing.T
	dsn   string
	dir   string
	snd   *hookSender
	pager *fakePager
	db    *pgxpool.Pool
}

func newKeyedEnv(t *testing.T) *keyedEnv {
	t.Helper()
	e := &keyedEnv{t: t, dsn: testenv.CreateDatabase(t), dir: t.TempDir(), snd: &hookSender{}, pager: &fakePager{}}
	e.db = testenv.Pool(t, e.dsn)
	return e
}

func (e *keyedEnv) start() (*Service, *pgxpool.Pool) {
	e.t.Helper()
	pool := testenv.Pool(e.t, e.dsn)
	keys, err := idempotency.Open(context.Background(), pool)
	if err != nil {
		e.t.Fatal(err)
	}
	sp, err := spool.Open(e.dir)
	if err != nil {
		e.t.Fatal(err)
	}
	return New(e.snd, e.pager, sp, quota.New(100, ""), nil, slog.Default(), Options{
		Policy: mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}},
		Keys:   keys, KeyWait: 50 * time.Millisecond,
	}), pool
}

func (e *keyedEnv) exec(sql string) {
	e.t.Helper()
	if _, err := e.db.Exec(context.Background(), sql); err != nil {
		e.t.Fatal(err)
	}
}

func (e *keyedEnv) relayCalls(want int) {
	e.t.Helper()
	if n := e.snd.calls(); n != want {
		e.t.Fatalf("relay was called %d times, want %d", n, want)
	}
}

const leaseOver = `UPDATE send_keys SET claimed_at = now() - interval '4 minutes'`

func keyed(key, to string) *mail.Message {
	m := msg(to)
	m.IdempotencyKey = key
	return m
}

func actor(name string) context.Context { return auth.WithActor(context.Background(), name) }

func mustSend(t *testing.T, s *Service, ctx context.Context, m *mail.Message, status, flag string) Result {
	t.Helper()
	r, err := s.Send(ctx, m)
	if err != nil || r.Status != status || r.Idempotency != flag {
		t.Fatalf("got %+v, %v; want status %q idempotency %q", r, err, status, flag)
	}
	return r
}

func TestKeyedRepeatReturnsFirstResultAcrossInstances(t *testing.T) {
	e := newKeyedEnv(t)
	a, _ := e.start()
	b, _ := e.start()
	var during string
	e.snd.hook = func(ctx context.Context, _ int) error {
		return e.db.QueryRow(ctx, `SELECT status FROM send_keys`).Scan(&during)
	}
	m := keyed("welcome-secret@x.com", "Ann <a@x.com>")
	m.Bcc = mail.AddrList{"hidden@x.com, a@x.com"}
	first := mustSend(t, a, actor("one"), m, "sent", "")
	if during != "sending" {
		t.Fatalf("status during the relay call = %q; the key must be recorded before it", during)
	}
	for _, s := range []*Service{a, b} {
		m := keyed("welcome-secret@x.com", "Ann <a@x.com>")
		m.Bcc = mail.AddrList{"hidden@x.com, a@x.com"}
		r := mustSend(t, s, actor("one"), m, "sent", KeyReplayed)
		if r.ID != first.ID || strings.Join(r.Recipients, ",") != "a@x.com,hidden@x.com" {
			t.Fatalf("repeat = %+v, first = %+v", r, first)
		}
	}
	e.relayCalls(1)

	var row string
	if err := e.db.QueryRow(context.Background(), `SELECT send_keys::text FROM send_keys`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"x.com", "hello", "body", "welcome"} {
		if strings.Contains(row, private) {
			t.Errorf("the key table holds %q: %s", private, row)
		}
	}

	// Another actor's identical key is another key; so is one 24 h later.
	mustSend(t, b, actor("two"), keyed("welcome-secret@x.com", "a@x.com"), "sent", "")
	e.relayCalls(2)
	e.exec(`UPDATE send_keys SET created_at = now() - interval '25 hours'`)
	mustSend(t, b, actor("two"), keyed("welcome-secret@x.com", "a@x.com"), "sent", "")
	e.relayCalls(3)
	// No key: every call sends.
	mustSend(t, a, actor("one"), msg("a@x.com"), "sent", "")
	mustSend(t, a, actor("one"), msg("a@x.com"), "sent", "")
	e.relayCalls(5)
}

func TestKeyedRepeatWhileInFlight(t *testing.T) {
	e := newKeyedEnv(t)
	a, _ := e.start()
	b, _ := e.start()
	entered, release := make(chan struct{}), make(chan struct{})
	e.snd.hook = func(context.Context, int) error { close(entered); <-release; return nil }
	firstDone := make(chan Result, 1)
	go func() { r, _ := a.Send(actor("one"), keyed("k", "a@x.com")); firstDone <- r }()
	<-entered

	r := mustSend(t, b, actor("one"), keyed("k", "a@x.com"), StatusInProgress, "")
	if r.ID != "" || r.Error == "" {
		t.Fatalf("an undecided answer must say so: %+v", r)
	}
	// A repeat that can wait gets the first result as soon as there is one.
	b.opt.KeyWait = 20 * time.Second
	waited := make(chan Result, 1)
	go func() { r, _ := b.Send(actor("one"), keyed("k", "a@x.com")); waited <- r }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	first, second := <-firstDone, <-waited
	if first.Status != "sent" || second.Status != "sent" || second.ID != first.ID || second.Idempotency != KeyReplayed {
		t.Fatalf("first %+v, waiting repeat %+v", first, second)
	}
	e.relayCalls(1)
}

// The process dies after the relay took the message and before the result is
// recorded: nobody knows whether it went out.
func TestKeyedRepeatAfterCrashMidSend(t *testing.T) {
	e := newKeyedEnv(t)
	a, _ := e.start()
	b, _ := e.start()
	e.snd.hook = func(_ context.Context, n int) error {
		if n == 1 {
			runtime.Goexit()
		}
		return nil
	}
	died := make(chan struct{})
	go func() { defer close(died); _, _ = a.Send(actor("one"), keyed("k", "a@x.com")) }()
	<-died

	mustSend(t, b, actor("one"), keyed("k", "a@x.com"), StatusInProgress, "")
	e.relayCalls(1)
	e.exec(leaseOver)
	r := mustSend(t, b, actor("one"), keyed("k", "a@x.com"), "sent", KeyResent)
	e.relayCalls(2)
	for i, raw := range e.snd.raws {
		if !strings.Contains(raw, "<"+r.ID+"@nathanblatter.com>") {
			t.Errorf("copy %d has another Message-ID than %s:\n%s", i, r.ID, raw)
		}
	}
	mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "sent", KeyReplayed)
	e.relayCalls(2)
}

// Same, but the dead attempt had put the message in the spool, which will
// deliver it.
func TestKeyedRepeatAfterCrashFindsSpooledMessage(t *testing.T) {
	e := newKeyedEnv(t)
	a, _ := e.start()
	e.snd.hook = func(context.Context, int) error { return errors.New("down") }
	first := mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "queued", "")
	e.exec(leaseOver + `, status = 'sending', reason = ''`)
	r := mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "queued", KeyReplayed)
	if r.ID != first.ID || r.Reason != "relay_down" {
		t.Fatalf("%+v", r)
	}
	e.relayCalls(1)
}

func TestKeyedQueuedResultIsReplayed(t *testing.T) {
	e := newKeyedEnv(t)
	a, _ := e.start()
	e.snd.hook = func(context.Context, int) error { return errors.New("down") }
	first := mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "queued", "")
	r := mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "queued", KeyReplayed)
	if r.ID != first.ID || r.Reason != first.Reason || r.Fallback != "imessage" || first.Fallback != "imessage" {
		t.Fatalf("first %+v, repeat %+v", first, r)
	}
	if q, _ := a.Queue(); len(q) != 1 || len(e.pager.pages) != 1 {
		t.Fatalf("%d queued, %d pages; want 1 and 1", len(q), len(e.pager.pages))
	}
}

func TestKeyReusedForDifferentMessage(t *testing.T) {
	e := newKeyedEnv(t)
	a, _ := e.start()
	first := mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "sent", "")
	r, err := a.Send(actor("one"), keyed("k", "b@x.com"))
	if !IsValidation(err) || r.Status != "rejected" || !strings.Contains(r.Error, first.ID) || !strings.Contains(r.Error, "was not sent") {
		t.Fatalf("%+v %v", r, err)
	}
	e.relayCalls(1)
}

func TestKeyedSendWithoutKeyStoreStillGoesOut(t *testing.T) {
	e := newKeyedEnv(t)
	a, pool := e.start()
	pool.Close()
	mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "sent", KeyUnavailable)
	a.opt.Keys = nil // no database configured at all
	mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "sent", KeyUnavailable)
	e.relayCalls(2)

	// The store goes away between the claim and the result: the message is
	// sent and the caller is told the key does not protect it.
	b, pool := e.start()
	e.snd.hook = func(context.Context, int) error { pool.Close(); return nil }
	mustSend(t, b, actor("two"), keyed("k", "a@x.com"), "sent", KeyUnavailable)
}

func TestKeyIsFreeAfterRejection(t *testing.T) {
	e := newKeyedEnv(t)
	a, _ := e.start()
	bad := keyed("k", "a@x.com")
	bad.From = "x@gmail.com"
	if r, err := a.Send(actor("one"), bad); !IsValidation(err) || r.Status != "rejected" {
		t.Fatalf("%+v %v", r, err)
	}
	mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "sent", "")
	if r, err := a.Send(actor("one"), keyed(strings.Repeat("k", 256), "a@x.com")); !IsValidation(err) || r.Status != "rejected" {
		t.Fatalf("overlong key: %+v %v", r, err)
	}
	e.relayCalls(1)
}

// A client timeout cancels the request; the send it started must still finish
// and be recorded, or the retry could not be answered.
func TestKeyedSendSurvivesCallerHangingUp(t *testing.T) {
	e := newKeyedEnv(t)
	a, _ := e.start()
	ctx, hangUp := context.WithCancel(actor("one"))
	e.snd.hook = func(ctx context.Context, _ int) error { hangUp(); return ctx.Err() }
	mustSend(t, a, ctx, keyed("k", "a@x.com"), "sent", "")
	mustSend(t, a, actor("one"), keyed("k", "a@x.com"), "sent", KeyReplayed)
	e.relayCalls(1)
}

func TestKeyedRawSend(t *testing.T) {
	e := newKeyedEnv(t)
	a, _ := e.start()
	raw := []byte("From: nathan@nathanblatter.com\r\nSubject: s\r\n\r\nbody\r\n")
	send := func(raw []byte) (Result, error) {
		return a.SendRaw(actor("one"), "k", "nathan@nathanblatter.com", []string{"a@x.com"}, raw)
	}
	first, err := send(raw)
	if err != nil || first.Status != "sent" {
		t.Fatalf("%+v %v", first, err)
	}
	r, err := send(raw)
	if err != nil || r.ID != first.ID || r.Idempotency != KeyReplayed || strings.Join(r.Recipients, ",") != "a@x.com" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := send(append(raw, 'x')); !IsValidation(err) {
		t.Fatalf("different raw message: %v", err)
	}
	e.relayCalls(1)
}

func TestFingerprint(t *testing.T) {
	att := func(name, content string) mail.Attachment {
		return mail.Attachment{Filename: name, Content: []byte(content)}
	}
	base := func() *mail.Message {
		m := keyed("k", "a@x.com")
		m.Headers = map[string]string{"X-A": "1", "X-B": "2"}
		m.Attachments = []mail.Attachment{att("a", "1"), att("b", "2")}
		return m
	}
	want := fingerprint(base())
	m := base()
	m.Attachments[0], m.Attachments[1] = m.Attachments[1], m.Attachments[0]
	m.IdempotencyKey = "other"
	if fingerprint(m) != want {
		t.Error("attachment order or the key itself changed the fingerprint")
	}
	for name, change := range map[string]func(*mail.Message){
		"to":         func(m *mail.Message) { m.To = mail.AddrList{"b@x.com"} },
		"bcc":        func(m *mail.Message) { m.Bcc = mail.AddrList{"b@x.com"} },
		"subject":    func(m *mail.Message) { m.Subject = "x" },
		"text":       func(m *mail.Message) { m.Text = "x" },
		"header":     func(m *mail.Message) { m.Headers["X-A"] = "3" },
		"attachment": func(m *mail.Message) { m.Attachments[0].Content = []byte("9") },
		"dropped":    func(m *mail.Message) { m.Attachments = m.Attachments[:1] },
	} {
		m := base()
		change(m)
		if fingerprint(m) == want {
			t.Errorf("a different %s kept the fingerprint", name)
		}
	}
}
