// Package service is the delivery policy: try the relay; if it refuses or
// the daily budget is spent, spool the message, keep retrying, and page the
// phone so nothing silently waits. This is where the robustness lives; the
// HTTP and MCP layers are thin.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/fallback"
	"github.com/nathanblatter/email-api/internal/files"
	"github.com/nathanblatter/email-api/internal/idempotency"
	"github.com/nathanblatter/email-api/internal/ledger"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/spool"
)

type Options struct {
	Policy       mail.Policy
	MaxLinkBytes int64 // largest single file that may become a link (0 = unlimited)
	// UnmeteredDomains are From domains whose sends do not count against the
	// daily budget: the budget guards the Brevo relay's free tier, and mail
	// routed elsewhere (SES for byuisresearch.com) has its own limits.
	UnmeteredDomains []string
	SpoolMaxAge      time.Duration
	PageInterval     time.Duration
	// HealthTTL is how long Health reuses its dependency checks (relay, SES,
	// iMessage API, Redis) before asking them again. Default 30 s.
	HealthTTL time.Duration
	// Keys remembers idempotency keys. Nil: keys are accepted but not honoured,
	// and results say so.
	Keys *idempotency.Store
	// KeyWait is how long a repeat waits for the first request's result before
	// it is told in_progress. Default 25 s.
	KeyWait time.Duration
	// Ledger is the durable record of outgoing mail. Nil: none is kept.
	Ledger *ledger.Ledger
	Now    func() time.Time
}

type Service struct {
	opt    Options
	files  files.Store
	sender mail.Sender
	pager  fallback.Pager
	spool  *spool.Spool
	quota  *quota.Counter
	log    *slog.Logger

	// Paging is throttled: during an outage every queued message would
	// otherwise fire a text. First failure pages immediately; later ones
	// within PageInterval are folded into the next page as a count.
	mu         sync.Mutex
	lastPage   time.Time
	suppressed int

	// Spool bookkeeping trouble, for /health: the last retry pass's failed
	// rewrites/deletes, and entries that were sent but could not be removed
	// (held here so this process never sends them twice).
	spoolErr string
	stuck    map[string]*spool.Entry
	// removeEntry is spool.Delete; a field only so tests can make it fail.
	removeEntry func(*spool.Entry) error

	stopping atomic.Bool // shutdown has begun: start no more queued deliveries

	// Health's dependency checks, cached for HealthTTL (see deps).
	hmu       sync.Mutex
	hDeps     depState
	hAt       time.Time
	hValid    bool
	hGen      uint64        // bumped by every invalidation
	hWait     chan struct{} // non-nil while a check is running; closed when it ends
	usedStale bool          // a send changed today's count since hDeps.used was read
}

func New(sender mail.Sender, pager fallback.Pager, sp *spool.Spool, q *quota.Counter, fs files.Store, log *slog.Logger, opt Options) *Service {
	if fs == nil {
		fs = files.Nop{}
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.PageInterval <= 0 {
		opt.PageInterval = 10 * time.Minute
	}
	if opt.SpoolMaxAge <= 0 {
		opt.SpoolMaxAge = 48 * time.Hour
	}
	if opt.HealthTTL <= 0 {
		opt.HealthTTL = 30 * time.Second
	}
	if opt.KeyWait <= 0 {
		opt.KeyWait = defaultKeyWait
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{opt: opt, files: fs, sender: sender, pager: pager, spool: sp, quota: q, log: log, removeEntry: sp.Delete}
}

// Result is what every send reports, for HTTP and MCP alike.
type Result struct {
	ID         string   `json:"id,omitempty"`
	Status     string   `json:"status"` // sent | queued | rejected | in_progress
	Recipients []string `json:"recipients,omitempty"`
	Reason     string   `json:"reason,omitempty"`   // for queued: relay_down | daily_budget
	Fallback   string   `json:"fallback,omitempty"` // for queued: imessage | none
	RetryAfter string   `json:"retry_after,omitempty"`
	Error      string   `json:"error,omitempty"`
	// Links are attachments that were uploaded and linked instead of attached.
	Links []files.Link `json:"links,omitempty"`
	// Idempotency says what the caller's key did: see KeyReplayed and friends.
	Idempotency string `json:"idempotency,omitempty"`
}

// Send validates and delivers one message. A *mail.ValidationError means the
// caller's input was bad; any other error is internal. A queued message is
// not an error: it is accepted and will be retried. With an idempotency key,
// a repeat of the same message returns the first result instead of sending.
func (s *Service) Send(ctx context.Context, m *mail.Message) (Result, error) {
	if m == nil || strings.TrimSpace(m.IdempotencyKey) == "" {
		return s.send(ctx, m, nil)
	}
	refused := func(err error) { s.recordRefusedMessage(ctx, m, err) }
	return s.once(ctx, m.IdempotencyKey, fingerprint(m), m.Recipients, refused, func(ctx context.Context, id string, record func(Result)) (Result, error) {
		m.ID = id
		return s.send(ctx, m, record)
	})
}

func (s *Service) send(ctx context.Context, m *mail.Message, record func(Result)) (Result, error) {
	links, err := s.linkify(ctx, m)
	if err != nil {
		s.recordRefusedMessage(ctx, m, err)
		return Result{Status: "rejected", Error: err.Error()}, err
	}
	p, err := mail.Prepare(m, s.opt.Policy)
	if err != nil {
		s.recordRefusedMessage(ctx, m, err)
		return Result{Status: "rejected", Error: err.Error()}, err
	}
	res, err := s.deliver(ctx, p, record)
	res.Links = links
	return res, err
}

// linkify uploads attachments flagged as_link, then (largest first) any
// others needed to bring the message under the size limit, and appends a
// download section to the body. m is modified in place.
func (s *Service) linkify(ctx context.Context, m *mail.Message) ([]files.Link, error) {
	if m == nil || len(m.Attachments) == 0 {
		return nil, nil
	}
	limit := s.opt.Policy.MaxBytes
	var keep []mail.Attachment
	var toLink []mail.Attachment
	for _, a := range m.Attachments {
		if a.AsLink && a.ContentID == "" {
			toLink = append(toLink, a)
		} else {
			keep = append(keep, a)
		}
	}
	m.Attachments = keep
	if limit > 0 {
		for m.EncodedSize() > limit && len(m.Attachments) > 0 {
			// Pick the largest non-inline attachment to convert.
			idx := -1
			for i, a := range m.Attachments {
				if a.ContentID == "" && (idx < 0 || len(a.Content) > len(m.Attachments[idx].Content)) {
					idx = i
				}
			}
			if idx < 0 {
				break // only inline images left; Prepare will report the size error
			}
			toLink = append(toLink, m.Attachments[idx])
			m.Attachments = append(m.Attachments[:idx:idx], m.Attachments[idx+1:]...)
		}
	}
	if len(toLink) == 0 {
		return nil, nil
	}
	if !s.files.Configured() {
		return nil, &mail.ValidationError{Msg: fmt.Sprintf("attachments exceed the %d MB message limit and download links are not configured", limit>>20)}
	}
	var links []files.Link
	for _, a := range toLink {
		if int64(len(a.Content)) > s.opt.MaxLinkBytes && s.opt.MaxLinkBytes > 0 {
			return nil, &mail.ValidationError{Msg: fmt.Sprintf("%s is %d MB, over the %d MB upload limit", a.Filename, len(a.Content)>>20, s.opt.MaxLinkBytes>>20)}
		}
		l, err := s.files.Put(ctx, a.Filename, a.ContentType, a.Content)
		if err != nil {
			return nil, fmt.Errorf("upload %s: %w", a.Filename, err)
		}
		links = append(links, l)
		s.log.Info("attachment linked", "file", l.Filename, "size", l.Size, "expires", l.Expires)
	}
	appendLinks(m, links)
	return links, nil
}

func appendLinks(m *mail.Message, links []files.Link) {
	var txt, htm strings.Builder
	txt.WriteString("\n\n---\nAttachments (download links):\n")
	htm.WriteString(`<hr style="margin-top:24px;border:0;border-top:1px solid #e5e7eb"><p style="font-size:13px;color:#374151"><strong>Attachments</strong> (download links)</p><ul style="font-size:13px">`)
	for _, l := range links {
		exp := l.Expires.UTC().Format("Jan 2, 2006")
		fmt.Fprintf(&txt, "  %s (%s, available until %s)\n  %s\n", l.Filename, humanSize(l.Size), exp, l.URL)
		fmt.Fprintf(&htm, `<li><a href="%s">%s</a> <span style="color:#6b7280">(%s, available until %s)</span></li>`, l.URL, htmlEscape(l.Filename), humanSize(l.Size), exp)
	}
	htm.WriteString("</ul>")
	if strings.TrimSpace(m.Text) != "" || strings.TrimSpace(m.HTML) == "" {
		m.Text += txt.String()
	}
	if strings.TrimSpace(m.HTML) != "" {
		m.HTML += htm.String()
	}
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}

// reserve charges n recipients to the daily budget unless the sender's domain
// is unmetered.
func (s *Service) reserve(ctx context.Context, from string, n int) (ok bool, used int) {
	if at := strings.LastIndex(from, "@"); at >= 0 {
		d := strings.ToLower(from[at+1:])
		for _, u := range s.opt.UnmeteredDomains {
			if strings.EqualFold(u, d) {
				return true, s.quota.Used(ctx)
			}
		}
	}
	ok, used = s.quota.Reserve(ctx, n)
	if ok {
		s.hmu.Lock()
		s.usedStale = true
		s.hmu.Unlock()
	}
	return ok, used
}

// deliver hands the message to the relay or, failing that, the spool. record
// (nil without an idempotency key) is called the moment either has it, before
// the slow page to the phone, and again once the page's outcome is known.
func (s *Service) deliver(ctx context.Context, p *mail.Prepared, record func(Result)) (Result, error) {
	if record == nil {
		record = func(Result) {}
	}
	rcpts := p.Recipients()
	entry := &spool.Entry{
		ID: p.ID, Actor: auth.ActorFrom(ctx), From: p.From.Address, Rcpts: rcpts, Subject: p.Subject,
		Preview: spool.Preview(p.Text, 400), Raw: p.Raw, CreatedAt: s.opt.Now(),
	}

	if ok, used := s.reserve(ctx, p.From.Address, len(rcpts)); !ok {
		entry.Reason = spool.ReasonBudget
		reset := quota.NextReset(s.opt.Now())
		if err := s.spool.Put(entry); err != nil {
			entry.LastError = "spool: " + err.Error()
			s.recordEntry(entry, ledger.Rejected)
			return Result{Status: "rejected", Error: "spool: " + err.Error()}, err
		}
		s.log.Warn("daily budget reached; queued", "id", p.ID, "actor", entry.Actor, "used", used, "budget", s.quota.Budget, "retry_after", reset)
		res := Result{ID: p.ID, Status: "queued", Recipients: rcpts, Reason: string(entry.Reason), RetryAfter: reset.Format(time.RFC3339)}
		record(res)
		s.recordEntry(entry, ledger.Queued)
		res.Fallback = s.page(ctx, fmt.Sprintf("📧 email-api: daily send budget reached (%d/%d). Queued until %s UTC:\n\nFrom: %s\nTo: %s\nSubject: %s",
			used, s.quota.Budget, reset.Format("Jan 2 15:04"), p.From.Address, strings.Join(rcpts, ", "), p.Subject))
		record(res)
		return res, nil
	}

	if err := s.sender.Send(ctx, p.From.Address, rcpts, p.Raw); err != nil {
		s.relaySeen(false)
		entry.Reason = spool.ReasonRelayDown
		entry.Attempts, entry.LastError, entry.LastTry = 1, err.Error(), s.opt.Now()
		if perr := s.spool.Put(entry); perr != nil {
			entry.LastError = "relay failed and spool failed: " + entry.LastError
			s.recordEntry(entry, ledger.Rejected)
			return Result{Status: "rejected", Error: "relay failed and spool failed: " + perr.Error()}, perr
		}
		s.log.Error("relay failed; queued", "id", p.ID, "actor", entry.Actor, "err", err)
		res := Result{ID: p.ID, Status: "queued", Recipients: rcpts, Reason: string(entry.Reason), Error: err.Error()}
		record(res)
		s.recordEntry(entry, ledger.Queued)
		res.Fallback = s.page(ctx, fmt.Sprintf("📧 email-api: mail relay DOWN (%s). Queued, will retry for %s:\n\nFrom: %s\nTo: %s\nSubject: %s\n\n%s",
			shortErr(err), s.opt.SpoolMaxAge, p.From.Address, strings.Join(rcpts, ", "), p.Subject, entry.Preview))
		record(res)
		return res, nil
	}
	s.relaySeen(true)
	s.log.Info("sent", "id", p.ID, "actor", entry.Actor, "from", p.From.Address, "to", rcpts, "subject", p.Subject)
	res := Result{ID: p.ID, Status: "sent", Recipients: rcpts}
	record(res)
	entry.Attempts = 1
	s.recordEntry(entry, ledger.Sent)
	return res, nil
}

// SendBatch sends messages in order. One bad message does not stop the rest;
// its result carries the error.
func (s *Service) SendBatch(ctx context.Context, msgs []*mail.Message) []Result {
	out := make([]Result, len(msgs))
	for i, m := range msgs {
		r, _ := s.Send(ctx, m)
		out[i] = r
	}
	return out
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

// page sends an iMessage, throttled. Returns "imessage" if a text went out,
// "none" otherwise (throttled, unconfigured, or failed).
func (s *Service) page(ctx context.Context, text string) string {
	s.mu.Lock()
	now := s.opt.Now()
	if !s.lastPage.IsZero() && now.Sub(s.lastPage) < s.opt.PageInterval {
		s.suppressed++
		s.mu.Unlock()
		return "none"
	}
	if s.suppressed > 0 {
		text += fmt.Sprintf("\n\n(+%d more queued since last page)", s.suppressed)
	}
	s.lastPage, s.suppressed = now, 0
	s.mu.Unlock()

	if s.pager == nil {
		return "none"
	}
	if err := s.pager.Page(ctx, text); err != nil {
		s.log.Error("imessage page failed", "err", err)
		return "none"
	}
	return "imessage"
}

// RunRetries drains the spool every interval until ctx ends, which is shutdown:
// no pass, timed or manual, starts another delivery after that. It returns once
// its own delivery in progress has finished.
func (s *Service) RunRetries(ctx context.Context, interval time.Duration) {
	context.AfterFunc(ctx, func() { s.stopping.Store(true) })
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.RetryOnce(ctx)
		}
	}
}

// RetryOnce makes one pass over the spool. Exported for tests and for the
// manual POST /queue/retry endpoint. When ctx ends the pass stops before the
// next entry; the delivery in progress is finished, because cutting it off
// would leave it unknown whether the mail went out.
func (s *Service) RetryOnce(ctx context.Context) (delivered, remaining, dead int) {
	caller := ctx
	ctx = context.WithoutCancel(ctx)
	entries, err := s.spool.List()
	if err != nil {
		s.log.Error("spool list failed", "err", err)
		return
	}
	if len(entries) == 0 {
		s.setSpoolErr(nil)
		return
	}
	now := s.opt.Now()
	var busy, undeleted int
	var spoolErr error
	for i, e := range entries {
		if caller.Err() != nil || s.stopping.Load() {
			remaining += len(entries) - i
			break
		}
		// Already sent, but its file would not go away: never send it again
		// from this process, just keep trying to remove it.
		if stuck := s.stuckEntry(e.ID); stuck != nil {
			if err := s.removeEntry(stuck); err != nil {
				spoolErr = errors.Join(spoolErr, fmt.Errorf("delete sent message %s: %w", e.ID, err))
				remaining++
				busy++
				continue
			}
			s.setStuck(e.ID, nil)
			s.log.Info("removed sent message from spool", "id", e.ID)
			continue
		}
		if e.Busy() {
			// Another worker (the other api container during a deploy, or a
			// manual retry racing the timed pass) is sending this one.
			remaining++
			busy++
			continue
		}
		if now.Sub(e.CreatedAt) > s.opt.SpoolMaxAge {
			if err := s.spool.Dead(e); err == nil {
				dead++
				s.log.Error("gave up on queued message", "id", e.ID, "actor", e.Actor, "subject", e.Subject, "last_error", e.LastError)
				s.recordEntry(e, ledger.Dead)
			}
			continue
		}
		// Claim before touching the budget or the relay: whoever wins the
		// rename is the only one that sends this entry.
		ok, err := s.spool.Claim(e)
		if err != nil {
			spoolErr = errors.Join(spoolErr, fmt.Errorf("claim %s: %w", e.ID, err))
			s.log.Error("spool claim failed; not sending", "id", e.ID, "err", err)
			remaining++
			continue
		}
		if !ok {
			remaining++
			busy++
			continue
		}
		if e.Reason == spool.ReasonBudget {
			if ok, _ := s.reserve(ctx, e.From, len(e.Rcpts)); !ok {
				if err := s.spool.Release(e); err != nil {
					spoolErr = errors.Join(spoolErr, fmt.Errorf("requeue %s: %w", e.ID, err))
					s.log.Error("spool release failed", "id", e.ID, "err", err)
				}
				remaining++
				continue
			}
			// Budget is reserved; from here it behaves like a normal send.
			e.Reason = spool.ReasonRelayDown
		}
		e.Attempts++
		e.LastTry = now
		if err := s.sender.Send(ctx, e.From, e.Rcpts, e.Raw); err != nil {
			s.relaySeen(false)
			e.LastError = err.Error()
			if perr := s.spool.Put(e); perr != nil {
				spoolErr = errors.Join(spoolErr, fmt.Errorf("requeue %s: %w", e.ID, perr))
				s.log.Error("spool rewrite failed", "id", e.ID, "err", perr)
			}
			s.recordEntry(e, ledger.Queued)
			remaining++
			continue
		}
		delivered++
		s.relaySeen(true)
		s.log.Info("delivered from spool", "id", e.ID, "actor", e.Actor, "attempts", e.Attempts)
		if err := s.removeEntry(e); err != nil {
			// The mail went out but its file is still there. Without this it
			// would be sent again on every pass.
			s.setStuck(e.ID, e)
			spoolErr = errors.Join(spoolErr, fmt.Errorf("delete sent message %s: %w", e.ID, err))
			s.log.Error("spool delete failed after a successful send; holding it back from further passes", "id", e.ID, "err", err)
			undeleted++
			remaining++
			busy++
		}
		e.LastError = "" // it went out; what failed before is history
		s.recordEntry(e, ledger.Sent)
	}
	s.setSpoolErr(spoolErr)

	if undeleted > 0 {
		// One unthrottled page per pass: this is the failure that turns into
		// duplicate mail after a restart, and it must not be folded away.
		s.pageNow(ctx, fmt.Sprintf("📧 email-api: sent %d queued email(s) but could not remove them from the spool (%s). This process will not send them again, but a restart or deploy would: check the spool volume first.", undeleted, shortErr(spoolErr)))
	}
	if dead > 0 {
		s.page(ctx, fmt.Sprintf("📧 email-api: gave up on %d queued email(s) older than %s. They are kept in the spool's dead/ folder.", dead, s.opt.SpoolMaxAge))
	}
	// Entries another worker holds do not count against "relay back": that
	// worker reports its own.
	if delivered > 0 && remaining == busy {
		s.pageNow(ctx, fmt.Sprintf("📧 email-api: mail relay back. %d queued email(s) delivered.", delivered))
	}
	return
}

func (s *Service) setSpoolErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spoolErr = ""
	if err != nil {
		s.spoolErr = err.Error()
	}
}

func (s *Service) stuckEntry(id string) *spool.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stuck[id]
}

// setStuck records (or, with nil, clears) an entry that was sent but whose
// spool file could not be removed.
func (s *Service) setStuck(id string, e *spool.Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e == nil {
		delete(s.stuck, id)
		return
	}
	if s.stuck == nil {
		s.stuck = map[string]*spool.Entry{}
	}
	s.stuck[id] = e
}

// pageNow bypasses the throttle for recovery notices (they are rare and the
// one message you always want).
func (s *Service) pageNow(ctx context.Context, text string) {
	s.mu.Lock()
	s.lastPage, s.suppressed = s.opt.Now(), 0
	s.mu.Unlock()
	if s.pager == nil {
		return
	}
	if err := s.pager.Page(ctx, text); err != nil {
		s.log.Error("imessage page failed", "err", err)
	}
}

// QueueEntry is the operator view of a spooled message (no raw bytes).
type QueueEntry struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	Rcpts     []string  `json:"rcpts"`
	Subject   string    `json:"subject"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
	Attempts  int       `json:"attempts"`
	LastError string    `json:"last_error,omitempty"`
}

func (s *Service) Queue() ([]QueueEntry, error) {
	es, err := s.spool.List()
	if err != nil {
		return nil, err
	}
	out := make([]QueueEntry, 0, len(es))
	for _, e := range es {
		out = append(out, QueueEntry{ID: e.ID, From: e.From, Rcpts: e.Rcpts, Subject: e.Subject, Reason: string(e.Reason),
			CreatedAt: e.CreatedAt, Attempts: e.Attempts, LastError: e.LastError})
	}
	return out, nil
}

type Health struct {
	Status      string `json:"status"` // ok | degraded
	Relay       string `json:"relay"`  // ok | down
	IMessage    string `json:"imessage"`
	Quota       string `json:"quota"` // redis | memory | redis-unreachable
	Files       string `json:"files"` // minio | unconfigured
	Queued      int    `json:"queued"`
	SentToday   int    `json:"sent_today"`
	DailyBudget int    `json:"daily_budget"`
	RelayError  string `json:"relay_error,omitempty"`
	// SpoolError is set when the last retry pass could not rewrite or delete
	// a spool file (the queue's bookkeeping is off; see the logs).
	SpoolError string `json:"spool_error,omitempty"`
	// LedgerError is set for 24 h after a send or an inbox action could not be
	// written to the ledger. Mail is not affected.
	LedgerError string `json:"ledger_error,omitempty"`
}

// Health is the deep check behind GET /health and the email_health tool.
// What this process knows by itself (queue depth, spool trouble) is read on
// every call. What costs a call to something else (an SMTP session with the
// relay, SES GetAccount, the iMessage API, Redis) is asked at most once per
// HealthTTL and shared by every caller in between, so a dashboard or a probe
// cannot turn into thousands of outside calls a day. A send that contradicts
// the cached relay state drops it, so an outage that mail has already hit
// shows on the next call rather than a TTL later.
func (s *Service) Health(ctx context.Context) Health {
	d := s.deps(ctx)
	h := Health{Status: "ok", Relay: "ok", IMessage: d.imessage, Quota: s.quota.Backend(), Files: "unconfigured",
		Queued: s.spool.Count(), SentToday: d.used, DailyBudget: s.quota.Budget}
	if d.relayErr != "" {
		h.Relay, h.RelayError, h.Status = "down", d.relayErr, "degraded"
	}
	if s.files.Configured() {
		h.Files = "minio"
	}
	if d.quotaDown {
		h.Quota, h.Status = "redis-unreachable", "degraded"
	}
	if h.Queued > 0 {
		h.Status = "degraded"
	}
	s.mu.Lock()
	h.SpoolError = s.spoolErr
	s.mu.Unlock()
	h.LedgerError = s.opt.Ledger.Trouble()
	if h.SpoolError != "" || h.LedgerError != "" {
		h.Status = "degraded"
	}
	return h
}

// depState is one round of dependency checks.
type depState struct {
	relayErr  string // "" = every relay answered
	imessage  string // ok | down | unconfigured
	quotaDown bool   // Redis configured but unreachable
	used      int    // recipients counted today
}

// probeTimeout bounds one round of checks. Each check has its own shorter
// limits; this is the backstop that keeps a hung dependency from holding
// every /health caller.
const probeTimeout = 10 * time.Second

// deps returns the cached checks, refreshing them when they are older than
// HealthTTL. Concurrent callers share one refresh.
func (s *Service) deps(ctx context.Context) depState {
	for {
		s.hmu.Lock()
		if s.hValid && s.opt.Now().Sub(s.hAt) < s.opt.HealthTTL {
			if !s.usedStale {
				d := s.hDeps
				s.hmu.Unlock()
				return d
			}
			// Only the count moved (this process sent mail): re-read it and
			// keep the rest. Sends that land meanwhile set the flag again.
			s.usedStale = false
			s.hmu.Unlock()
			used := s.quota.Used(ctx)
			s.hmu.Lock()
			s.hDeps.used = used
			d := s.hDeps
			s.hmu.Unlock()
			return d
		}
		wait := s.hWait
		if wait == nil {
			break // still holding hmu: this caller runs the check
		}
		s.hmu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			// The caller gave up; hand back the last round, marked as such
			// if there has never been one.
			s.hmu.Lock()
			d := s.hDeps
			s.hmu.Unlock()
			if d.imessage == "" {
				d = depState{relayErr: "health check not finished: " + ctx.Err().Error(), imessage: "down"}
			}
			return d
		}
	}
	done := make(chan struct{})
	s.hWait = done
	gen := s.hGen
	s.usedStale = false
	s.hmu.Unlock()

	// Detached from the caller: a probe that hangs up early must not leave a
	// half-finished, wrong answer in the cache for everyone else.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeTimeout)
	d := s.probe(pctx)
	cancel()

	s.hmu.Lock()
	s.hDeps, s.hAt = d, s.opt.Now()
	// A send that failed while the checks ran makes this round suspect: serve
	// it to the callers already waiting, but check again on the next call.
	s.hValid = gen == s.hGen
	s.hWait = nil
	s.hmu.Unlock()
	close(done)
	return d
}

// probe asks every dependency once, all at the same time.
func (s *Service) probe(ctx context.Context) depState {
	d := depState{imessage: "ok"}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := s.sender.Ping(ctx); err != nil {
			d.relayErr = err.Error()
		}
	}()
	if s.pager == nil {
		d.imessage = "unconfigured"
	} else {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.pager.Ping(ctx); err != nil {
				d.imessage = "down"
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.quotaDown = s.quota.Ping(ctx) != nil
		d.used = s.quota.Used(ctx)
	}()
	wg.Wait()
	return d
}

// relaySeen records what a real send just learned about the relay. When it
// contradicts the cached check (mail failed while /health says ok, or mail
// went out while it says down), the cache is dropped so the next Health call
// asks again instead of repeating a stale answer for the rest of the TTL.
func (s *Service) relaySeen(ok bool) {
	s.hmu.Lock()
	defer s.hmu.Unlock()
	if s.hWait == nil && (!s.hValid || (s.hDeps.relayErr == "") == ok) {
		return
	}
	s.hValid = false
	s.hGen++
}

// IsValidation reports whether err came from request validation.
func IsValidation(err error) bool {
	var ve *mail.ValidationError
	return errors.As(err, &ve)
}
