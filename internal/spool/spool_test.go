package spool

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func entry(id string) *Entry {
	return &Entry{ID: id, From: "a@nathanblatter.com", Rcpts: []string{"b@x.com"}, Subject: "s",
		Raw: []byte("raw"), Reason: ReasonRelayDown, CreatedAt: time.Unix(1700000000, 0)}
}

// open returns a second handle on the same directory: what the other api
// container is during a deploy.
func open(t *testing.T, dir string) *Spool {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClaimHasOneWinnerAcrossHandles(t *testing.T) {
	dir := t.TempDir()
	if err := open(t, dir).Put(entry("one")); err != nil {
		t.Fatal(err)
	}
	const workers = 16
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		sp := open(t, dir) // no shared mutex: only the rename arbitrates
		es, err := sp.List()
		if err != nil || len(es) != 1 {
			t.Fatalf("list: %v %v", es, err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := sp.Claim(es[0])
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d workers claimed the same entry, want exactly 1", wins.Load())
	}
}

func TestClaimedEntryIsListedBusyAndLeftAlone(t *testing.T) {
	dir := t.TempDir()
	a, b := open(t, dir), open(t, dir)
	e := entry("one")
	if err := a.Put(e); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.Claim(e); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	es, err := b.List()
	if err != nil || len(es) != 1 || !es[0].Busy() {
		t.Fatalf("a claimed entry must still be listed, as busy: %+v %v", es, err)
	}
	if ok, _ := b.Claim(es[0]); ok {
		t.Fatal("second handle claimed an entry that is being sent")
	}
	if err := a.Delete(e); err != nil {
		t.Fatal(err)
	}
	if n := b.Count(); n != 0 {
		t.Fatalf("deleted entry still listed: %d", n)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 1 { // dead/
		t.Fatalf("files left behind: %v", left)
	}
}

// A worker that dies between claiming and sending must not strand the mail:
// once the claim is older than ClaimTTL the entry is back in the queue.
func TestAbandonedClaimReturnsToQueue(t *testing.T) {
	dir := t.TempDir()
	crashed, survivor := open(t, dir), open(t, dir)
	now := time.Unix(1800000000, 0)
	crashed.now = func() time.Time { return now }
	survivor.now = func() time.Time { return now }

	e := entry("one")
	if err := crashed.Put(e); err != nil {
		t.Fatal(err)
	}
	if ok, err := crashed.Claim(e); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// ... and the process is gone. Within the TTL nobody else may take it.
	now = now.Add(ClaimTTL - time.Second)
	es, _ := survivor.List()
	if len(es) != 1 || !es[0].Busy() {
		t.Fatalf("live claim: %+v", es)
	}
	now = now.Add(2 * time.Second)
	es, _ = survivor.List()
	if len(es) != 1 || es[0].Busy() {
		t.Fatalf("expired claim should be back in the queue: %+v", es)
	}
	if ok, err := survivor.Claim(es[0]); !ok || err != nil {
		t.Fatalf("reclaim: %v %v", ok, err)
	}
	if string(es[0].Raw) != "raw" {
		t.Fatalf("entry changed: %+v", es[0])
	}
}

func TestPutAndReleaseEndTheClaim(t *testing.T) {
	dir := t.TempDir()
	sp := open(t, dir)
	e := entry("one")
	if err := sp.Put(e); err != nil {
		t.Fatal(err)
	}
	for _, requeue := range []func(*Entry) error{sp.Put, sp.Release} {
		es, _ := sp.List()
		if len(es) != 1 || es[0].Busy() {
			t.Fatalf("%+v", es)
		}
		if ok, _ := sp.Claim(es[0]); !ok {
			t.Fatal("claim")
		}
		es[0].Attempts++
		if err := requeue(es[0]); err != nil {
			t.Fatal(err)
		}
	}
	es, _ := sp.List()
	if len(es) != 1 || es[0].Busy() || es[0].Attempts != 1 { // Put kept its change, Release did not write
		t.Fatalf("%+v", es[0])
	}
	if claims, _ := filepath.Glob(filepath.Join(dir, "*"+claimMark+"*")); len(claims) != 0 {
		t.Fatalf("claim files left: %v", claims)
	}
}

// If the rewrite after a failed send cannot be written, the entry still goes
// back in the queue (as it was) and the caller hears about it.
func TestPutFailureKeepsTheEntryQueued(t *testing.T) {
	dir := t.TempDir()
	sp := open(t, dir)
	e := entry("one")
	if err := sp.Put(e); err != nil {
		t.Fatal(err)
	}
	if ok, _ := sp.Claim(e); !ok {
		t.Fatal("claim")
	}
	// A directory where the temp file goes makes the write fail, root or not.
	if err := os.Mkdir(sp.path(e)+".tmp", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := sp.Put(e); err == nil {
		t.Fatal("Put should report the failed write")
	}
	es, err := sp.List()
	if err != nil || len(es) != 1 || es[0].Busy() {
		t.Fatalf("entry should be queued again: %+v %v", es, err)
	}
}
