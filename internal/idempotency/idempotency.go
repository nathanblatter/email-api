// Package idempotency remembers which sends a caller has already asked for,
// so a repeat after a timeout, a dropped connection or a restart gets the
// first answer instead of a second email. A row is claimed before the relay
// is called and completed after it. Rows live in Postgres because two api
// containers run side by side during a deploy.
//
// The table holds no message content: the caller's key and the message are
// kept as SHA-256 hashes only (callers do put addresses in keys).
package idempotency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// TTL is how long a key is remembered, counted from its first use.
	TTL = 24 * time.Hour
	// Lease is how long a claim without a result counts as still being sent.
	// After it the process that held the claim is taken for dead. It must stay
	// above the longest a keyed send can take (service.keyedTimeout plus the
	// SMTP sender's 60 s), and well below the 5 minutes in which SQS uses up
	// its 5 deliveries, or a crashed send would end in the dead-letter queue
	// before a redelivery is allowed to finish it.
	Lease = 3 * time.Minute
	// MaxKeyLen is the longest key accepted, in bytes.
	MaxKeyLen = 255
)

const schema = `
CREATE TABLE IF NOT EXISTS send_keys (
  actor       TEXT NOT NULL,
  key_hash    TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  message_id  TEXT NOT NULL,
  status      TEXT NOT NULL,  -- sending | sent | queued
  reason      TEXT NOT NULL DEFAULT '',
  fallback    TEXT NOT NULL DEFAULT '',
  retry_after TEXT NOT NULL DEFAULT '',
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  claimed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (actor, key_hash)
);
CREATE INDEX IF NOT EXISTS send_keys_created_idx ON send_keys (created_at);`

const sending = "sending"

// CheckKey trims a key and reports why it cannot be used.
func CheckKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > MaxKeyLen {
		return "", fmt.Errorf("idempotency key must be 1 to %d characters", MaxKeyLen)
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] > 0x7e {
			return "", errors.New("idempotency key must be printable ASCII")
		}
	}
	return key, nil
}

// Claim identifies one keyed message.
type Claim struct {
	Actor       string
	Key         string
	Fingerprint string
	MessageID   string // the id this attempt will send under
}

func (c Claim) keyHash() string {
	sum := sha256.Sum256([]byte(c.Key))
	return hex.EncodeToString(sum[:])
}

// Outcome is the part of a send's result that is remembered.
type Outcome struct {
	MessageID  string
	Status     string // sent | queued
	Reason     string
	Fallback   string
	RetryAfter string
}

// State is what Begin found.
type State int

const (
	// Claimed: first use (or the old one expired). The caller sends.
	Claimed State = iota
	// Interrupted: an earlier attempt at this message was claimed and never
	// finished, and its lease is over. Whether the relay took it is unknown.
	// The claim now belongs to this caller; Outcome.MessageID is the id the
	// earlier attempt used.
	Interrupted
	// InFlight: another attempt holds the claim right now.
	InFlight
	// Done: Outcome is the recorded result.
	Done
	// Conflict: the key was used for a different message. Outcome describes
	// that one (Status "sending" when it has no result).
	Conflict
)

type Store struct{ pool *pgxpool.Pool }

func Open(ctx context.Context, pool *pgxpool.Pool) (*Store, error) {
	if _, err := pool.Exec(ctx, schema); err != nil {
		return nil, fmt.Errorf("send_keys schema: %w", err)
	}
	return &Store{pool: pool}, nil
}

// Begin claims the key or says what is known about it. Each statement is
// atomic, so of any number of simultaneous callers one gets the claim. All
// ages are measured by the database clock, which every container shares.
func (s *Store) Begin(ctx context.Context, c Claim) (State, Outcome, error) {
	var o Outcome
	err := s.pool.QueryRow(ctx, `
		INSERT INTO send_keys AS k (actor, key_hash, fingerprint, message_id, status) VALUES ($1, $2, $3, $4, 'sending')
		ON CONFLICT (actor, key_hash) DO UPDATE SET
		  fingerprint = EXCLUDED.fingerprint, message_id = EXCLUDED.message_id, status = EXCLUDED.status,
		  reason = '', fallback = '', retry_after = '', created_at = now(), claimed_at = now()
		WHERE k.created_at <= now() - make_interval(secs => $5)
		RETURNING message_id`,
		c.Actor, c.keyHash(), c.Fingerprint, c.MessageID, TTL.Seconds()).Scan(&o.MessageID)
	if err == nil {
		return Claimed, o, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, o, err
	}

	err = s.pool.QueryRow(ctx, `
		UPDATE send_keys SET claimed_at = now()
		WHERE actor = $1 AND key_hash = $2 AND fingerprint = $3 AND status = 'sending'
		  AND claimed_at <= now() - make_interval(secs => $4)
		RETURNING message_id`,
		c.Actor, c.keyHash(), c.Fingerprint, Lease.Seconds()).Scan(&o.MessageID)
	if err == nil {
		return Interrupted, o, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, o, err
	}

	var fp string
	err = s.pool.QueryRow(ctx, `
		SELECT fingerprint, message_id, status, reason, fallback, retry_after
		FROM send_keys WHERE actor = $1 AND key_hash = $2`,
		c.Actor, c.keyHash()).Scan(&fp, &o.MessageID, &o.Status, &o.Reason, &o.Fallback, &o.RetryAfter)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Released between the statements; asking again will claim it.
		return InFlight, o, nil
	case err != nil:
		return 0, o, err
	case fp != c.Fingerprint:
		return Conflict, o, nil
	case o.Status == sending:
		return InFlight, o, nil
	}
	return Done, o, nil
}

// Finish records the result. It also inserts the row when Begin could not
// (the database was away and is back), but never touches a row that belongs
// to another message id.
func (s *Store) Finish(ctx context.Context, c Claim, o Outcome) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO send_keys AS k (actor, key_hash, fingerprint, message_id, status, reason, fallback, retry_after)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (actor, key_hash) DO UPDATE SET
		  status = EXCLUDED.status, reason = EXCLUDED.reason, fallback = EXCLUDED.fallback, retry_after = EXCLUDED.retry_after
		WHERE k.message_id = EXCLUDED.message_id`,
		c.Actor, c.keyHash(), c.Fingerprint, c.MessageID, o.Status, o.Reason, o.Fallback, o.RetryAfter)
	return err
}

// Release forgets a claim whose message was not accepted, so that a corrected
// message can use the key.
func (s *Store) Release(ctx context.Context, c Claim) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM send_keys WHERE actor = $1 AND key_hash = $2 AND message_id = $3 AND status = 'sending'`,
		c.Actor, c.keyHash(), c.MessageID)
	return err
}

// Purge deletes expired keys and returns how many.
func (s *Store) Purge(ctx context.Context) (int64, error) {
	t, err := s.pool.Exec(ctx, `DELETE FROM send_keys WHERE created_at <= now() - make_interval(secs => $1)`, TTL.Seconds())
	return t.RowsAffected(), err
}

// RunPurge purges now and then every interval until ctx ends.
func (s *Store) RunPurge(ctx context.Context, interval time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if n, err := s.Purge(pctx); err != nil && ctx.Err() == nil {
			log.Error("idempotency key cleanup failed", "err", err)
		} else if n > 0 {
			log.Info("expired idempotency keys removed", "count", n)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
