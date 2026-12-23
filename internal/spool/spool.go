// Package spool is the on-disk queue for mail the relay could not take:
// relay down, or daily budget exhausted. One JSON file per message so a
// restart loses nothing and an operator can inspect/delete with plain tools.
package spool

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Reason records why a message was queued rather than sent.
type Reason string

const (
	ReasonRelayDown Reason = "relay_down"
	ReasonBudget    Reason = "daily_budget"
)

// ClaimTTL is how long a claim on an entry is honoured. A claim older than
// this belongs to a process that died between claiming and finishing, and the
// entry goes back in the queue. It must stay well above the longest a single
// send can take (the SMTP sender gives up after 60s), or a slow but live send
// would be handed to a second worker.
const ClaimTTL = 15 * time.Minute

// claimMark separates the queue file name from the claim time (unix nanos) in
// the name of a claimed file: <created>-<id>.json.claim.<claimed>.
const claimMark = ".json.claim."

type Entry struct {
	ID        string    `json:"id"`
	Actor     string    `json:"actor,omitempty"` // who asked for the send; empty in files from before 2026-12-22
	From      string    `json:"from"`
	Rcpts     []string  `json:"rcpts"`
	Subject   string    `json:"subject"`
	Preview   string    `json:"preview"` // first lines of the text body, for pages/listing
	Raw       []byte    `json:"raw"`
	Reason    Reason    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
	Attempts  int       `json:"attempts"`
	LastError string    `json:"last_error,omitempty"`
	LastTry   time.Time `json:"last_try,omitempty"`

	// claim is the path of the claim file while this process holds the entry
	// (set by Claim); busy marks an entry listed from another worker's claim.
	claim string
	busy  bool
}

// Busy reports whether the entry was listed while a worker (this process or
// another one sharing the directory) held a claim on it.
func (e *Entry) Busy() bool { return e.busy }

// Spool is safe for several processes sharing one directory: every state
// change is a rename or a remove, and whoever wins the rename owns the entry.
// The mutex only keeps one process's own calls tidy.
type Spool struct {
	dir string
	mu  sync.Mutex
	now func() time.Time // wall clock for claim times; swapped in tests
}

func Open(dir string) (*Spool, error) {
	for _, d := range []string{dir, filepath.Join(dir, "dead")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, fmt.Errorf("spool dir %s: %w", d, err)
		}
	}
	return &Spool{dir: dir, now: time.Now}, nil
}

// Dir is the directory the spool lives in.
func (s *Spool) Dir() string { return s.dir }

// SetClock replaces the wall clock used to stamp and age claims (tests).
func (s *Spool) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

func (s *Spool) path(e *Entry) string {
	return filepath.Join(s.dir, fmt.Sprintf("%d-%s.json", e.CreatedAt.UnixNano(), e.ID))
}

// Put writes (or rewrites) an entry atomically. An entry this process has
// claimed goes back in the queue and the claim is dropped.
func (s *Spool) Put(e *Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.write(s.path(e), e); err != nil {
		if e.claim != "" {
			// The rewrite failed (disk full, say). Hand the entry back as it
			// was on disk rather than leave it parked until the claim expires.
			if rerr := os.Rename(e.claim, s.path(e)); rerr == nil {
				e.claim = ""
			}
		}
		return err
	}
	if e.claim == "" {
		return nil
	}
	err := os.Remove(e.claim)
	e.claim = ""
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Spool) write(path string, e *Entry) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Claim takes an entry out of the queue for sending by renaming its file.
// Rename is atomic, so of any number of workers (goroutines or processes on
// the same directory) exactly one gets true; the rest get false and must
// leave the entry alone. The winner ends the claim with Delete (sent), Put
// (failed, try again later) or Release (not attempted).
func (s *Spool) Claim(e *Entry) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.busy || e.claim != "" {
		return false, nil
	}
	p := s.path(e)
	claim := fmt.Sprintf("%s%s%d", strings.TrimSuffix(p, ".json"), claimMark, s.now().UnixNano())
	if err := os.Rename(p, claim); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil // another worker claimed, sent or parked it first
		}
		return false, err
	}
	e.claim = claim
	return true, nil
}

// Release ends a claim without changing the entry: it goes back in the queue
// exactly as it was (used when the send was not attempted after all).
func (s *Spool) Release(e *Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.claim == "" {
		return nil
	}
	if err := os.Rename(e.claim, s.path(e)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	e.claim = ""
	return nil
}

// expire puts back entries whose claim outlived ClaimTTL: the worker that
// took them crashed before it could delete or requeue them.
func (s *Spool) expire() {
	claims, _ := filepath.Glob(filepath.Join(s.dir, "*"+claimMark+"*"))
	for _, c := range claims {
		i := strings.LastIndex(c, claimMark)
		at, err := strconv.ParseInt(c[i+len(claimMark):], 10, 64)
		if err != nil || s.now().Sub(time.Unix(0, at)) <= ClaimTTL {
			continue
		}
		// Losing this rename to another process is fine: it did the same thing.
		_ = os.Rename(c, c[:i]+".json")
	}
}

// List returns queued entries oldest first, including the ones a worker is
// sending right now (Busy), after returning abandoned claims to the queue.
func (s *Spool) List() ([]*Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	names, err := filepath.Glob(filepath.Join(s.dir, "*.json"))
	if err != nil {
		return nil, err
	}
	claims, err := filepath.Glob(filepath.Join(s.dir, "*"+claimMark+"*"))
	if err != nil {
		return nil, err
	}
	names = append(names, claims...)
	sort.Strings(names) // filenames start with a nanosecond timestamp
	var out []*Entry
	seen := map[string]bool{}
	for _, n := range names {
		busy := strings.Contains(filepath.Base(n), claimMark)
		b, err := os.ReadFile(n)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		var e Entry
		if err := json.Unmarshal(b, &e); err != nil {
			if busy {
				continue // the claim holder deals with its own file
			}
			// A corrupt file must not wedge the whole queue; park it.
			_ = os.Rename(n, filepath.Join(s.dir, "dead", filepath.Base(n)+".corrupt"))
			continue
		}
		// A failed send is requeued before its claim is removed, so for a
		// moment both files exist; the queue file sorts first and wins.
		if seen[e.ID] {
			continue
		}
		seen[e.ID] = true
		e.busy = busy
		out = append(out, &e)
	}
	return out, nil
}

func (s *Spool) Count() int {
	es, _ := s.List()
	return len(es)
}

// Delete removes an entry for good: the claim file if this process claimed
// it, and the queue file (which is where an expired claim is put back).
func (s *Spool) Delete(e *Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.claim != "" {
		if err := os.Remove(e.claim); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		e.claim = ""
	}
	if err := os.Remove(s.path(e)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Dead moves an entry out of the retry set (gave up) but keeps the bytes.
func (s *Spool) Dead(e *Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.path(e)
	return os.Rename(p, filepath.Join(s.dir, "dead", filepath.Base(p)))
}

// Preview trims a text body to a short, single-paragraph summary.
func Preview(text string, max int) string {
	t := strings.TrimSpace(text)
	if len(t) > max {
		t = t[:max] + "…"
	}
	return t
}
