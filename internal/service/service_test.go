package service

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/spool"
)

type fakeSender struct {
	mu   sync.Mutex
	fail error
	sent []string
	raws [][]byte
	// pings counts Ping calls: each one stands for an SMTP session with the
	// relay (and an SES GetAccount call) in production.
	pings    int
	pingHook func(context.Context)
}

func (f *fakeSender) Send(_ context.Context, from string, rcpts []string, raw []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.sent = append(f.sent, strings.Join(rcpts, ","))
	f.raws = append(f.raws, raw)
	return nil
}
func (f *fakeSender) Ping(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pings++
	if f.pingHook != nil {
		f.pingHook(ctx)
	}
	return f.fail
}

func (f *fakeSender) pinged() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pings
}

func (f *fakeSender) setFail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

type fakePager struct {
	mu    sync.Mutex
	pages []string
	pings int
	down  error
}

func (p *fakePager) Page(_ context.Context, text string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pages = append(p.pages, text)
	return nil
}
func (p *fakePager) Ping(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pings++
	return p.down
}

func (p *fakePager) pinged() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pings
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(t *testing.T, budget int) (*Service, *fakeSender, *fakePager, *clock) {
	t.Helper()
	sp, err := spool.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	snd, pg := &fakeSender{}, &fakePager{}
	ck := &clock{t: time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)}
	q := quota.New(budget, "")
	q.Now = ck.now
	svc := New(snd, pg, sp, q, nil, slog.Default(), Options{
		Policy:       mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}},
		SpoolMaxAge:  time.Hour,
		PageInterval: 10 * time.Minute,
		Now:          ck.now,
	})
	return svc, snd, pg, ck
}

func msg(to ...string) *mail.Message {
	return &mail.Message{To: mail.AddrList(to), Subject: "hello", Text: "body text"}
}

func TestSendHappyPath(t *testing.T) {
	svc, snd, pg, _ := setup(t, 100)
	r, err := svc.Send(context.Background(), msg("a@x.com"))
	if err != nil || r.Status != "sent" || r.ID == "" {
		t.Fatalf("%+v %v", r, err)
	}
	if len(snd.sent) != 1 || len(pg.pages) != 0 {
		t.Fatalf("sent=%v pages=%v", snd.sent, pg.pages)
	}
}

func TestValidationErrorIsRejected(t *testing.T) {
	svc, _, _, _ := setup(t, 100)
	r, err := svc.Send(context.Background(), &mail.Message{From: "x@gmail.com", To: mail.AddrList{"a@x.com"}, Subject: "s", Text: "t"})
	if !IsValidation(err) || r.Status != "rejected" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestRelayDownQueuesPagesAndRecovers(t *testing.T) {
	svc, snd, pg, ck := setup(t, 100)
	snd.fail = errors.New("connection refused")

	r, err := svc.Send(context.Background(), msg("a@x.com"))
	if err != nil || r.Status != "queued" || r.Reason != "relay_down" || r.Fallback != "imessage" {
		t.Fatalf("%+v %v", r, err)
	}
	if len(pg.pages) != 1 || !strings.Contains(pg.pages[0], "relay DOWN") || !strings.Contains(pg.pages[0], "body text") {
		t.Fatalf("pages %v", pg.pages)
	}
	// Second failure inside the page interval is folded, not paged.
	ck.t = ck.t.Add(time.Minute)
	if r, _ = svc.Send(context.Background(), msg("b@x.com")); r.Fallback != "none" || len(pg.pages) != 1 {
		t.Fatalf("expected throttled page, got %+v pages=%d", r, len(pg.pages))
	}
	// Still down on retry: nothing delivered, both remain.
	if d, rem, _ := svc.RetryOnce(context.Background()); d != 0 || rem != 2 {
		t.Fatalf("retry while down: delivered=%d remaining=%d", d, rem)
	}
	// Relay recovers: both drain, one recovery page.
	snd.fail = nil
	if d, rem, _ := svc.RetryOnce(context.Background()); d != 2 || rem != 0 {
		t.Fatalf("retry after recovery: delivered=%d remaining=%d", d, rem)
	}
	if len(snd.sent) != 2 || len(pg.pages) != 2 || !strings.Contains(pg.pages[1], "relay back. 2 queued") {
		t.Fatalf("sent=%v pages=%v", snd.sent, pg.pages)
	}
	// Nothing left; a further pass is silent.
	svc.RetryOnce(context.Background())
	if len(pg.pages) != 2 {
		t.Fatalf("unexpected extra page: %v", pg.pages)
	}
}

func TestThrottledPagesCarryCount(t *testing.T) {
	svc, snd, pg, ck := setup(t, 100)
	snd.fail = errors.New("down")
	svc.Send(context.Background(), msg("a@x.com"))
	svc.Send(context.Background(), msg("b@x.com"))
	svc.Send(context.Background(), msg("c@x.com"))
	ck.t = ck.t.Add(11 * time.Minute)
	svc.Send(context.Background(), msg("d@x.com"))
	if len(pg.pages) != 2 || !strings.Contains(pg.pages[1], "+2 more queued") {
		t.Fatalf("pages %v", pg.pages)
	}
}

func TestUnmeteredDomainSkipsBudget(t *testing.T) {
	svc, snd, pg, _ := setup(t, 1)
	svc.opt.Policy.AllowedDomains = append(svc.opt.Policy.AllowedDomains, "byuisresearch.com")
	svc.opt.UnmeteredDomains = []string{"byuisresearch.com"}
	ses := &mail.Message{From: "nathan@ByuIsResearch.com", To: mail.AddrList([]string{"a@x.com", "b@x.com"}), Subject: "s", Text: "t"}
	for i := 0; i < 3; i++ {
		if r, err := svc.Send(context.Background(), ses); err != nil || r.Status != "sent" {
			t.Fatalf("unmetered send %d: %+v %v", i, r, err)
		}
	}
	// The metered domain still has its full budget of 1.
	if r, _ := svc.Send(context.Background(), msg("c@x.com")); r.Status != "sent" {
		t.Fatalf("metered send should fit the untouched budget: %+v", r)
	}
	if r, _ := svc.Send(context.Background(), msg("d@x.com")); r.Status != "queued" || r.Reason != "daily_budget" {
		t.Fatalf("second metered send should be over budget: %+v", r)
	}
	if len(snd.sent) != 4 || len(pg.pages) != 1 {
		t.Fatalf("sent=%d pages=%d", len(snd.sent), len(pg.pages))
	}
}

func TestDailyBudgetSpoolsUntilReset(t *testing.T) {
	svc, snd, pg, ck := setup(t, 2)
	if r, _ := svc.Send(context.Background(), msg("a@x.com", "b@x.com")); r.Status != "sent" {
		t.Fatalf("%+v", r)
	}
	r, err := svc.Send(context.Background(), msg("c@x.com"))
	if err != nil || r.Status != "queued" || r.Reason != "daily_budget" || !strings.HasPrefix(r.RetryAfter, "2026-10-06T00:00:00") {
		t.Fatalf("%+v %v", r, err)
	}
	if len(pg.pages) != 1 || !strings.Contains(pg.pages[0], "budget reached (2/2)") {
		t.Fatalf("pages %v", pg.pages)
	}
	if d, rem, _ := svc.RetryOnce(context.Background()); d != 0 || rem != 1 {
		t.Fatalf("should still be over budget: %d %d", d, rem)
	}
	svc.opt.SpoolMaxAge = 48 * time.Hour
	ck.t = ck.t.Add(13 * time.Hour) // past UTC midnight
	if d, rem, _ := svc.RetryOnce(context.Background()); d != 1 || rem != 0 {
		t.Fatalf("after reset: delivered=%d remaining=%d", d, rem)
	}
	if len(snd.sent) != 2 {
		t.Fatalf("sent %v", snd.sent)
	}
}

func TestGiveUpAfterMaxAge(t *testing.T) {
	svc, snd, pg, ck := setup(t, 100)
	snd.fail = errors.New("down")
	svc.Send(context.Background(), msg("a@x.com"))
	ck.t = ck.t.Add(2 * time.Hour)
	if _, rem, dead := svc.RetryOnce(context.Background()); dead != 1 || rem != 0 {
		t.Fatalf("dead=%d rem=%d", dead, rem)
	}
	if q, _ := svc.Queue(); len(q) != 0 {
		t.Fatalf("queue should be empty: %v", q)
	}
	if !strings.Contains(pg.pages[len(pg.pages)-1], "gave up on 1") {
		t.Fatalf("pages %v", pg.pages)
	}
}

func TestBatchIsIndependent(t *testing.T) {
	svc, snd, _, _ := setup(t, 100)
	rs := svc.SendBatch(context.Background(), []*mail.Message{msg("a@x.com"), {To: mail.AddrList{"x"}, Subject: "s", Text: "t"}, msg("b@x.com")})
	if rs[0].Status != "sent" || rs[1].Status != "rejected" || rs[2].Status != "sent" || len(snd.sent) != 2 {
		t.Fatalf("%+v", rs)
	}
}

func TestHealth(t *testing.T) {
	svc, snd, _, _ := setup(t, 100)
	svc.Send(context.Background(), msg("a@x.com", "b@x.com"))
	h := svc.Health(context.Background())
	if h.Status != "ok" || h.SentToday != 2 || h.DailyBudget != 100 || h.Queued != 0 {
		t.Fatalf("%+v", h)
	}
	snd.fail = errors.New("down")
	svc.Send(context.Background(), msg("c@x.com"))
	if h = svc.Health(context.Background()); h.Status != "degraded" || h.Relay != "down" || h.Queued != 1 {
		t.Fatalf("%+v", h)
	}
}

// slowSender counts sends per message and holds each one long enough that a
// second worker gets to the same spool entry while the first is mid-send.
type slowSender struct {
	mu    sync.Mutex
	fail  error
	sends map[string]int // keyed by recipient list
}

func (f *slowSender) Send(_ context.Context, _ string, rcpts []string, _ []byte) error {
	f.mu.Lock()
	fail := f.fail
	f.mu.Unlock()
	if fail != nil {
		return fail
	}
	time.Sleep(20 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends[strings.Join(rcpts, ",")]++
	return nil
}
func (f *slowSender) Ping(context.Context) error { return nil }

// During a deploy two api containers run a retry loop over one spool volume,
// and a manual retry can overlap the timed pass. Each worker here has its own
// spool handle on a shared directory (no shared lock, like two processes).
func TestSpooledMessageIsSentOnceByConcurrentWorkers(t *testing.T) {
	dir := t.TempDir()
	snd := &slowSender{fail: errors.New("down"), sends: map[string]int{}}
	pg := &fakePager{}
	ck := &clock{t: time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)}
	worker := func() *Service {
		sp, err := spool.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		q := quota.New(1000, "")
		q.Now = ck.now
		return New(snd, pg, sp, q, nil, slog.Default(), Options{
			Policy:      mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}},
			SpoolMaxAge: time.Hour, PageInterval: 10 * time.Minute, Now: ck.now,
		})
	}
	a, b := worker(), worker()

	const queued = 5
	rcpts := []string{"a@x.com", "b@x.com", "c@x.com", "d@x.com", "e@x.com"}
	for _, to := range rcpts {
		if r, _ := a.Send(context.Background(), msg(to)); r.Status != "queued" {
			t.Fatalf("%+v", r)
		}
	}
	snd.mu.Lock()
	snd.fail = nil // relay back
	snd.mu.Unlock()

	// Both containers' timed passes plus a manual retry on each, all at once.
	var wg sync.WaitGroup
	var mu sync.Mutex
	delivered := 0
	start := make(chan struct{})
	for _, svc := range []*Service{a, b, a, b} {
		wg.Add(1)
		go func(svc *Service) {
			defer wg.Done()
			<-start
			d, _, _ := svc.RetryOnce(context.Background())
			mu.Lock()
			delivered += d
			mu.Unlock()
		}(svc)
	}
	close(start)
	wg.Wait()
	// Anything a pass skipped because another worker held it at the time.
	for _, svc := range []*Service{a, b} {
		d, _, _ := svc.RetryOnce(context.Background())
		delivered += d
	}

	for _, to := range rcpts {
		if n := snd.sends[to]; n != 1 {
			t.Errorf("message to %s was sent %d times, want exactly once", to, n)
		}
	}
	if delivered != queued {
		t.Errorf("workers reported %d delivered, want %d", delivered, queued)
	}
	if q, _ := a.Queue(); len(q) != 0 {
		t.Errorf("queue should be empty: %+v", q)
	}
}

// A worker that claimed an entry and died before sending leaves it claimed.
// It is not sent while the claim is live (the worker may still be sending)
// and is sent once after the claim expires.
func TestCrashBetweenClaimAndSendIsRecovered(t *testing.T) {
	svc, snd, _, _ := setup(t, 100)
	snd.fail = errors.New("down")
	svc.Send(context.Background(), msg("a@x.com"))
	snd.fail = nil

	crashed, err := spool.Open(svc.spool.Dir())
	if err != nil {
		t.Fatal(err)
	}
	es, _ := crashed.List()
	if ok, err := crashed.Claim(es[0]); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// ... the claiming process is gone.
	if d, rem, _ := svc.RetryOnce(context.Background()); d != 0 || rem != 1 || len(snd.sent) != 0 {
		t.Fatalf("live claim must be left alone: delivered=%d remaining=%d sent=%v", d, rem, snd.sent)
	}
	if h := svc.Health(context.Background()); h.Queued != 1 {
		t.Fatalf("a claimed message is still queued: %+v", h)
	}
	svc.spool.SetClock(func() time.Time { return time.Now().Add(spool.ClaimTTL + time.Minute) })
	if d, rem, _ := svc.RetryOnce(context.Background()); d != 1 || rem != 0 || len(snd.sent) != 1 {
		t.Fatalf("after the claim expired: delivered=%d remaining=%d sent=%v", d, rem, snd.sent)
	}
	if d, _, _ := svc.RetryOnce(context.Background()); d != 0 || len(snd.sent) != 1 {
		t.Fatalf("sent again: %v", snd.sent)
	}
}

// The spool delete after a successful send used to be ignored: if it failed,
// the message went out again on every pass and nothing said so.
func TestFailedDeleteAfterSendIsReportedAndNotResent(t *testing.T) {
	svc, snd, pg, _ := setup(t, 100)
	snd.fail = errors.New("down")
	svc.Send(context.Background(), msg("a@x.com"))
	snd.fail = nil

	realRemove := svc.removeEntry
	svc.removeEntry = func(*spool.Entry) error { return errors.New("read-only file system") }
	if d, _, _ := svc.RetryOnce(context.Background()); d != 1 || len(snd.sent) != 1 {
		t.Fatalf("delivered=%d sent=%v", d, snd.sent)
	}
	h := svc.Health(context.Background())
	if h.Status != "degraded" || !strings.Contains(h.SpoolError, "read-only file system") {
		t.Fatalf("health should show the failed delete: %+v", h)
	}
	if !strings.Contains(strings.Join(pg.pages, "\n"), "could not remove them from the spool") {
		t.Fatalf("no page about the failed delete: %v", pg.pages)
	}
	for i := 0; i < 3; i++ {
		svc.RetryOnce(context.Background())
	}
	if len(snd.sent) != 1 {
		t.Fatalf("message was sent %d times while its delete kept failing, want once", len(snd.sent))
	}
	if h = svc.Health(context.Background()); h.SpoolError == "" {
		t.Fatalf("still failing, health should still say so: %+v", h)
	}

	svc.removeEntry = realRemove // disk is writable again
	svc.RetryOnce(context.Background())
	h = svc.Health(context.Background())
	if len(snd.sent) != 1 || h.Queued != 0 || h.SpoolError != "" || h.Status != "ok" {
		t.Fatalf("after the delete works: sent=%d health=%+v", len(snd.sent), h)
	}
}

// The rewrite after a failed retry used to be ignored too.
func TestFailedRequeueSurfacesInHealth(t *testing.T) {
	svc, snd, _, _ := setup(t, 100)
	snd.fail = errors.New("down")
	svc.Send(context.Background(), msg("a@x.com"))

	// A directory where the spool's temp file goes makes the rewrite fail.
	files, _ := filepath.Glob(filepath.Join(svc.spool.Dir(), "*.json"))
	if len(files) != 1 {
		t.Fatalf("spool files: %v", files)
	}
	if err := os.Mkdir(files[0]+".tmp", 0o750); err != nil {
		t.Fatal(err)
	}
	if _, rem, _ := svc.RetryOnce(context.Background()); rem != 1 {
		t.Fatalf("remaining=%d", rem)
	}
	h := svc.Health(context.Background())
	if h.SpoolError == "" || h.Queued != 1 {
		t.Fatalf("health should show the failed rewrite and keep the message queued: %+v", h)
	}

	if err := os.Remove(files[0] + ".tmp"); err != nil {
		t.Fatal(err)
	}
	snd.fail = nil
	if d, _, _ := svc.RetryOnce(context.Background()); d != 1 || len(snd.sent) != 1 {
		t.Fatalf("delivered=%d sent=%v", d, snd.sent)
	}
	if h = svc.Health(context.Background()); h.SpoolError != "" || h.Status != "ok" {
		t.Fatalf("%+v", h)
	}
}
