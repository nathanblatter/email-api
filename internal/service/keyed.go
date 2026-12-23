package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/idempotency"
	"github.com/nathanblatter/email-api/internal/mail"
)

// Values of Result.Idempotency. Empty means no key was given, or the key was
// new and is now recorded.
const (
	// KeyReplayed: nothing was sent now; this is the first request's result.
	KeyReplayed = "replayed"
	// KeyResent: an earlier attempt was cut off before its result was known,
	// so this one sent the message again under the same Message-ID. The
	// recipient may have two copies.
	KeyResent = "resent"
	// KeyUnavailable: the key could not be checked or recorded (Postgres away
	// or not configured). The message was handled as if it had no key.
	KeyUnavailable = "unavailable"
)

// StatusInProgress answers a repeat whose first request has no result yet.
// It is neither accepted nor failed: ask again with the same key.
const StatusInProgress = "in_progress"

const (
	// keyedTimeout bounds a keyed send, which does not stop when its caller
	// hangs up. The SMTP sender may run 60 s past it; both together stay
	// under idempotency.Lease.
	keyedTimeout = 90 * time.Second
	// keyStoreTimeout bounds one call to the key store: a hung database must
	// not hold up mail.
	keyStoreTimeout = 3 * time.Second
	keyPoll         = 250 * time.Millisecond
	// defaultKeyWait is below the 60 s most callers (the SQS bridge too) wait.
	defaultKeyWait = 25 * time.Second
)

// keyedSend sends under the given message id and calls record as soon as the
// message is accepted (by the relay or the spool).
type keyedSend func(ctx context.Context, id string, record func(Result)) (Result, error)

// once runs send at most once per actor and key, and answers repeats from the
// recorded result. rcpts is the envelope of the repeat, which has the same
// content as the first request; recipients are not stored. refused is told when
// the message is turned down here, before send is called.
func (s *Service) once(ctx context.Context, key, fingerprint string, rcpts func() []string, refused func(error), send keyedSend) (Result, error) {
	reject := func(err error) (Result, error) {
		refused(err)
		return Result{Status: "rejected", Error: err.Error()}, err
	}
	key, err := idempotency.CheckKey(key)
	if err != nil {
		return reject(&mail.ValidationError{Msg: err.Error()})
	}
	id, err := rawID()
	if err != nil {
		return reject(err)
	}
	c := idempotency.Claim{Actor: auth.ActorFrom(ctx), Key: key, Fingerprint: fingerprint, MessageID: id}

	flag := ""
	state, prev, err := s.claim(ctx, c)
	switch {
	case err != nil:
		// Refusing would lose the mail of a caller that does not come back.
		s.log.Error("idempotency key not checked; sending without it", "actor", c.Actor, "err", err)
		flag = KeyUnavailable
	case state == idempotency.Conflict:
		what := fmt.Sprintf("that one was %s, id %s", prev.Status, prev.MessageID)
		if prev.Status != "sent" && prev.Status != "queued" {
			what = "that one has no result yet and may have been sent"
		}
		return reject(&mail.ValidationError{Msg: "idempotency key was already used for a different message (" + what + "); this message was not sent, use a new key for it"})
	case state == idempotency.InFlight:
		return Result{Status: StatusInProgress, Error: "an earlier request with this idempotency key has no result yet; repeat the same request with the same key to get it"}, nil
	case state == idempotency.Done:
		s.log.Info("repeated send answered from its idempotency key", "id", prev.MessageID, "actor", c.Actor, "status", prev.Status)
		return Result{ID: prev.MessageID, Status: prev.Status, Recipients: rcpts(), Reason: prev.Reason,
			Fallback: prev.Fallback, RetryAfter: prev.RetryAfter, Idempotency: KeyReplayed}, nil
	case state == idempotency.Interrupted:
		c.MessageID = prev.MessageID
		// It may have got as far as the spool, which will deliver it.
		if reason, ok := s.inSpool(c.MessageID); ok {
			res := Result{ID: c.MessageID, Status: "queued", Recipients: rcpts(), Reason: reason, Idempotency: KeyReplayed}
			s.finish(c, res, 3)
			return res, nil
		}
		s.log.Warn("earlier attempt has no result; sending again under the same Message-ID", "id", c.MessageID, "actor", c.Actor)
		flag = KeyResent
	}

	// The caller hanging up must not cut the send short: that is what turns a
	// client timeout into an unknown outcome.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keyedTimeout)
	defer cancel()
	tries := 3
	if flag == KeyUnavailable {
		tries = 1 // the store may be back; do not hold the answer up for it
	}
	recorded := false
	res, err := send(wctx, c.MessageID, func(r Result) { recorded = s.finish(c, r, tries) || recorded })
	if err != nil {
		// Not accepted by anyone: free the key for a corrected retry.
		s.storeCall("release", tries, func(ctx context.Context) error { return s.opt.Keys.Release(ctx, c) })
	} else if !recorded && flag == "" {
		flag = KeyUnavailable
	}
	if flag == KeyResent {
		s.opt.Ledger.MarkResent(c.MessageID, c.Actor)
	}
	res.Idempotency = flag
	return res, err
}

// claim asks the store for the key, waiting a while for another attempt that
// is still sending.
func (s *Service) claim(ctx context.Context, c idempotency.Claim) (idempotency.State, idempotency.Outcome, error) {
	if s.opt.Keys == nil {
		return 0, idempotency.Outcome{}, fmt.Errorf("no key store configured")
	}
	begin := func() (idempotency.State, idempotency.Outcome, error) {
		// Detached: a caller that is already gone is not a broken store.
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keyStoreTimeout)
		defer cancel()
		return s.opt.Keys.Begin(bctx, c)
	}
	state, prev, err := begin()
	deadline := time.Now().Add(s.opt.KeyWait)
	for err == nil && state == idempotency.InFlight && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return state, prev, nil
		case <-time.After(keyPoll):
		}
		next, o, nerr := begin()
		if nerr != nil {
			// The store went away, but another attempt is known to be sending:
			// sending too would be the duplicate this exists to prevent.
			return state, prev, nil
		}
		state, prev = next, o
	}
	return state, prev, err
}

func (s *Service) finish(c idempotency.Claim, r Result, tries int) bool {
	return s.storeCall("record", tries, func(ctx context.Context) error {
		return s.opt.Keys.Finish(ctx, c, idempotency.Outcome{Status: r.Status, Reason: r.Reason, Fallback: r.Fallback, RetryAfter: r.RetryAfter})
	})
}

// storeCall makes a write, trying again when it fails: a lost result makes a
// later repeat send the message again.
func (s *Service) storeCall(what string, tries int, fn func(context.Context) error) bool {
	if s.opt.Keys == nil {
		return false
	}
	var err error
	for i := 0; i < tries; i++ {
		if i > 0 {
			time.Sleep(keyPoll)
		}
		ctx, cancel := context.WithTimeout(context.Background(), keyStoreTimeout)
		err = fn(ctx)
		cancel()
		if err == nil {
			return true
		}
	}
	s.log.Error("idempotency key "+what+" failed", "err", err)
	return false
}

func (s *Service) inSpool(id string) (reason string, ok bool) {
	es, err := s.spool.List()
	if err != nil {
		s.log.Error("spool list failed", "err", err)
	}
	for _, e := range es {
		if e.ID == id {
			return string(e.Reason), true
		}
	}
	return "", false
}

// fingerprint hashes what the caller asked for, so a key reused for another
// message is noticed. Attachments are hashed one by one, without copying
// them, and in no particular order: a multipart form does not keep one.
func fingerprint(m *mail.Message) string {
	bare := *m
	bare.IdempotencyKey = ""
	bare.Attachments = nil
	atts := make([]string, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		content := sha256.Sum256(a.Content)
		a.Content = content[:]
		b, _ := json.Marshal(a)
		atts = append(atts, string(b))
	}
	sort.Strings(atts)
	b, _ := json.Marshal([]any{"message", bare, atts})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func rawFingerprint(from string, rcpts []string, raw []byte) string {
	h := sha256.New()
	b, _ := json.Marshal([]any{"raw", from, rcpts})
	h.Write(b)
	_, _ = io.WriteString(h, "\n")
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}
