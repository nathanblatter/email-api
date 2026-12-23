// Package ledger is the durable record of who sent what and who touched the
// inbox: one row per outgoing message, one per delete or read-state change.
// It outlives the container logs, which every deploy deletes. What a row may
// say is decided in policy.go.
//
// Recording never fails the operation it describes: a write that does not
// succeed is logged and shows up in Trouble (and so on /health).
package ledger

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
)

const schema = `
CREATE TABLE IF NOT EXISTS outbound_ledger (
  id          TEXT PRIMARY KEY,                 -- message id: <id@domain> in the mail, id in the API answer
  actor       TEXT NOT NULL,                    -- name of the API key
  from_addr   TEXT NOT NULL,
  recipients  TEXT[] NOT NULL,                  -- addresses, or hash@domain
  subject     TEXT,                             -- NULL = withheld
  subject_len INTEGER NOT NULL,
  status      TEXT NOT NULL,                    -- sent | queued | rejected | dead
  reason      TEXT NOT NULL DEFAULT '',         -- why it was queued: relay_down | daily_budget
  attempts    INTEGER NOT NULL DEFAULT 0,       -- times the relay was tried
  last_error  TEXT NOT NULL DEFAULT '',         -- known parts only
  resent      BOOLEAN NOT NULL DEFAULT false,   -- an earlier attempt was cut off; there may be two copies
  created_at  TIMESTAMPTZ NOT NULL,
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS outbound_ledger_created_idx ON outbound_ledger (created_at);
CREATE TABLE IF NOT EXISTS inbox_actions (
  id         BIGSERIAL PRIMARY KEY,
  at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  actor      TEXT NOT NULL,
  action     TEXT NOT NULL,                     -- delete | read | unread
  message_id TEXT NOT NULL                      -- inbox_messages.id
);
CREATE INDEX IF NOT EXISTS inbox_actions_at_idx ON inbox_actions (at);`

// Outgoing message states.
const (
	Sent     = "sent"
	Queued   = "queued"
	Rejected = "rejected"
	Dead     = "dead"
)

const (
	writeTimeout = time.Second
	// failingTimeout replaces writeTimeout for a while after a failure, so a
	// hung database costs a batch or a retry pass next to nothing.
	failingTimeout = 100 * time.Millisecond
	failingFor     = 10 * time.Second
	// troubleFor is how long Trouble reports a failed write. The gap it left
	// is permanent, so the next good write does not clear it.
	troubleFor = 24 * time.Hour
)

// Message is one outgoing message as the caller knows it; Record applies the
// policy.
type Message struct {
	ID         string
	Actor      string // "" when unknown (a spool file from before the ledger)
	From       string
	Recipients []string // bare addresses, to + cc + bcc
	Unparsed   []string // recipient entries that are not addresses
	// Withhold forces the redacted form although all Recipients are ours: the
	// message is also addressed to somebody who is not among them.
	Withhold  bool
	Subject   string
	Status    string
	Reason    string
	Attempts  int
	Err       string
	CreatedAt time.Time
}

// Ledger writes to Postgres. A nil *Ledger (no database configured) records
// nothing.
type Ledger struct {
	pool *pgxpool.Pool
	log  *slog.Logger

	mu       sync.Mutex
	failures int // since the last quiet troubleFor
	lastFail time.Time
	failing  bool // the latest write failed
}

func Open(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) (*Ledger, error) {
	if _, err := pool.Exec(ctx, schema); err != nil {
		return nil, fmt.Errorf("ledger schema: %w", err)
	}
	return &Ledger{pool: pool, log: log}, nil
}

// Record writes the message's current state, creating its row if there is
// none. What identifies the message is fixed by the first write. A "queued"
// that arrives late does not undo a final state: with two containers on one
// spool, the other one may already have delivered it.
func (l *Ledger) Record(m Message) {
	if l == nil {
		return
	}
	recipients, subject := redact(m)
	l.write("outbound", m.ID, m.Actor, `
		INSERT INTO outbound_ledger AS l
		  (id, actor, from_addr, recipients, subject, subject_len, status, reason, attempts, last_error, created_at)
		VALUES ($1, COALESCE(NULLIF($2, ''), 'unknown'), $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO UPDATE SET
		  status = EXCLUDED.status, attempts = EXCLUDED.attempts,
		  reason = CASE WHEN EXCLUDED.status = 'queued' THEN EXCLUDED.reason ELSE l.reason END,
		  last_error = EXCLUDED.last_error, updated_at = now()
		WHERE EXCLUDED.status <> 'queued' OR l.status = 'queued'`,
		m.ID, clean(m.Actor), clean(m.From), recipients, subject, utf8.RuneCountInString(m.Subject),
		m.Status, m.Reason, m.Attempts, errorSummary(m.Err), m.CreatedAt)
}

// MarkResent notes that the message was sent after an earlier attempt with an
// unknown outcome.
func (l *Ledger) MarkResent(id, actor string) {
	if l == nil {
		return
	}
	l.write("resent", id, actor, `UPDATE outbound_ledger SET resent = true, updated_at = now() WHERE id = $1`, id)
}

// InboxAction records that actor deleted a received message or changed its
// read state.
func (l *Ledger) InboxAction(actor, action, messageID string) {
	if l == nil {
		return
	}
	l.write("inbox "+action, messageID, actor, `INSERT INTO inbox_actions (actor, action, message_id) VALUES ($1, $2, $3)`,
		clean(actor), action, clean(messageID))
}

func (l *Ledger) write(what, id, actor, sql string, args ...any) {
	l.mu.Lock()
	timeout := writeTimeout
	if l.failing && time.Since(l.lastFail) < failingFor {
		timeout = failingTimeout
	}
	l.mu.Unlock()

	// Not the caller's context: a caller that hung up was still served.
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, err := l.pool.Exec(ctx, sql, args...)

	l.mu.Lock()
	defer l.mu.Unlock()
	l.failing = err != nil
	if err == nil {
		return
	}
	if time.Since(l.lastFail) > troubleFor {
		l.failures = 0
	}
	l.failures++
	l.lastFail = time.Now()
	l.log.Error("ledger write failed", "what", what, "id", id, "actor", actor, "err", err)
}

// Trouble describes recent failed writes, or is empty. It is shown on the
// open /health route, so it carries no error text.
func (l *Ledger) Trouble() string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failures == 0 || time.Since(l.lastFail) > troubleFor {
		return ""
	}
	return fmt.Sprintf("%d ledger write(s) failed, last at %s; see the api log", l.failures, l.lastFail.UTC().Format(time.RFC3339))
}

// Purge deletes rows older than Retention and returns how many.
func (l *Ledger) Purge(ctx context.Context) (int64, error) {
	a, err := l.pool.Exec(ctx, `DELETE FROM outbound_ledger WHERE created_at <= now() - make_interval(secs => $1)`, Retention.Seconds())
	if err != nil {
		return 0, err
	}
	b, err := l.pool.Exec(ctx, `DELETE FROM inbox_actions WHERE at <= now() - make_interval(secs => $1)`, Retention.Seconds())
	return a.RowsAffected() + b.RowsAffected(), err
}
