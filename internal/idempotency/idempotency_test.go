package idempotency

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/nathanblatter/email-api/internal/testenv"
)

func TestCheckKey(t *testing.T) {
	for _, ok := range []string{"a", "order 42/receipt", strings.Repeat("k", MaxKeyLen), "  trimmed  "} {
		if got, err := CheckKey(ok); err != nil || got != strings.TrimSpace(ok) {
			t.Errorf("CheckKey(%q) = %q, %v", ok, got, err)
		}
	}
	for _, bad := range []string{"", "   ", strings.Repeat("k", MaxKeyLen+1), "a\nb", "caf\u00e9", "a\x00b"} {
		if _, err := CheckKey(bad); err == nil {
			t.Errorf("CheckKey(%q) was accepted", bad)
		}
	}
}

func TestStore(t *testing.T) {
	ctx := context.Background()
	pool := testenv.Pool(t, testenv.CreateDatabase(t))
	st, err := Open(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, pool); err != nil {
		t.Fatalf("a second container opening the same schema: %v", err)
	}
	age := func(column, by string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE send_keys SET `+column+` = now() - $1::interval`, by); err != nil {
			t.Fatal(err)
		}
	}
	begin := func(c Claim, want State, wantID string) Outcome {
		t.Helper()
		got, o, err := st.Begin(ctx, c)
		if err != nil || got != want || o.MessageID != wantID {
			t.Fatalf("Begin(%+v) = %v %+v %v, want state %v id %s", c, got, o, err, want, wantID)
		}
		return o
	}

	// Of many simultaneous claims exactly one wins, at first use and again
	// when an abandoned claim is taken over.
	race := func(want State) {
		t.Helper()
		var wg sync.WaitGroup
		var mu sync.Mutex
		won := 0
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s, _, err := st.Begin(ctx, Claim{"a", "race", "fp", "race-id"})
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					t.Error(err)
				} else if s == want {
					won++
				} else if s != InFlight {
					t.Errorf("state %v", s)
				}
			}()
		}
		wg.Wait()
		if won != 1 {
			t.Fatalf("%d callers got state %v, want 1", won, want)
		}
	}
	race(Claimed)
	age("claimed_at", "4 minutes")
	race(Interrupted)

	c := Claim{"a", "k", "fp", "id1"}
	begin(c, Claimed, "id1")
	c2 := c
	c2.MessageID = "id2"
	begin(c2, InFlight, "id1")
	// Finish and Release only touch the claim they belong to.
	if err := st.Finish(ctx, c2, Outcome{Status: "sent"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Release(ctx, c2); err != nil {
		t.Fatal(err)
	}
	begin(c2, InFlight, "id1")
	if err := st.Finish(ctx, c, Outcome{Status: "queued", Reason: "r", Fallback: "f", RetryAfter: "x"}); err != nil {
		t.Fatal(err)
	}
	if o := begin(c2, Done, "id1"); o.Status != "queued" || o.Reason != "r" || o.Fallback != "f" || o.RetryAfter != "x" {
		t.Fatalf("%+v", o)
	}
	// A finished key cannot be released.
	if err := st.Release(ctx, c); err != nil {
		t.Fatal(err)
	}
	begin(c2, Done, "id1")
	other := c2
	other.Fingerprint = "fp2"
	begin(other, Conflict, "id1")

	// 24 hours after first use the key is new again, for any message.
	age("created_at", "23 hours 59 minutes")
	begin(other, Conflict, "id1")
	if n, err := st.Purge(ctx); n != 0 || err != nil {
		t.Fatalf("purged %d live keys, %v", n, err)
	}
	age("created_at", "24 hours 1 minute")
	begin(other, Claimed, "id2")
	if n, err := st.Purge(ctx); n != 1 || err != nil { // "race"
		t.Fatalf("purged %d, %v", n, err)
	}
	begin(c, Conflict, "id2")
}
