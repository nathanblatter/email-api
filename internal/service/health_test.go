package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// A probe inside the interval must not reach the relay, SES or the iMessage
// API again: at one probe every 15 s that was thousands of outside calls a day.
func TestHealthReusesDependencyChecksWithinTTL(t *testing.T) {
	svc, snd, pg, ck := setup(t, 100)
	for i := 0; i < 50; i++ {
		if h := svc.Health(context.Background()); h.Status != "ok" || h.Relay != "ok" || h.IMessage != "ok" || h.Quota != "memory" {
			t.Fatalf("call %d: %+v", i, h)
		}
		ck.t = ck.t.Add(500 * time.Millisecond) // 25 s in all: still inside the 30 s TTL
	}
	if snd.pinged() != 1 || pg.pinged() != 1 {
		t.Fatalf("50 calls inside the TTL pinged the relay %d times and the pager %d times, want 1 each", snd.pinged(), pg.pinged())
	}
	ck.t = ck.t.Add(5 * time.Second) // 30 s since the check
	svc.Health(context.Background())
	if snd.pinged() != 2 || pg.pinged() != 2 {
		t.Fatalf("after the TTL: relay pings %d, pager pings %d, want 2 each", snd.pinged(), pg.pinged())
	}
}

// The cost of the cache: an outage nothing has sent mail into is reported one
// TTL late at worst, never later.
func TestHealthReportsFailingDependencyOnceTTLPasses(t *testing.T) {
	svc, snd, pg, ck := setup(t, 100)
	if h := svc.Health(context.Background()); h.Status != "ok" {
		t.Fatalf("%+v", h)
	}
	snd.setFail(errors.New("dial tcp: connection refused"))
	pg.mu.Lock()
	pg.down = errors.New("imessage api health 502")
	pg.mu.Unlock()

	ck.t = ck.t.Add(29 * time.Second)
	if h := svc.Health(context.Background()); h.Status != "ok" || snd.pinged() != 1 {
		t.Fatalf("inside the TTL the cached answer stands without a new check: %+v pings=%d", h, snd.pinged())
	}
	ck.t = ck.t.Add(time.Second)
	h := svc.Health(context.Background())
	if h.Status != "degraded" || h.Relay != "down" || h.RelayError != "dial tcp: connection refused" || h.IMessage != "down" {
		t.Fatalf("30 s after the last check the outage must show: %+v", h)
	}

	// And the way back: recovery shows after one TTL too.
	snd.setFail(nil)
	ck.t = ck.t.Add(30 * time.Second)
	if h = svc.Health(context.Background()); h.Status != "ok" || h.Relay != "ok" || h.RelayError != "" {
		t.Fatalf("recovered relay still reported down: %+v", h)
	}
}

// When mail itself hits the outage, /health must not keep saying "ok" for the
// rest of the TTL: the failed send drops the cached check.
func TestHealthDropsCacheWhenASendContradictsIt(t *testing.T) {
	svc, snd, _, _ := setup(t, 100)
	if h := svc.Health(context.Background()); h.Relay != "ok" {
		t.Fatalf("%+v", h)
	}
	snd.setFail(errors.New("relay down"))
	if r, _ := svc.Send(context.Background(), msg("a@x.com")); r.Status != "queued" {
		t.Fatalf("%+v", r)
	}
	h := svc.Health(context.Background()) // same instant: no TTL has passed
	if h.Relay != "down" || h.Status != "degraded" || h.Queued != 1 {
		t.Fatalf("health after a failed send: %+v", h)
	}
	pings := snd.pinged()
	// More failures while it is known to be down do not cause more checks.
	svc.Send(context.Background(), msg("b@x.com"))
	svc.Health(context.Background())
	if snd.pinged() != pings {
		t.Fatalf("a failure that agrees with the cache re-pinged the relay (%d -> %d)", pings, snd.pinged())
	}
	// The retry pass delivers: "down" is now the stale answer.
	snd.setFail(nil)
	if d, _, _ := svc.RetryOnce(context.Background()); d != 2 {
		t.Fatalf("delivered %d", d)
	}
	if h = svc.Health(context.Background()); h.Relay != "ok" || h.Status != "ok" || h.Queued != 0 {
		t.Fatalf("health after the relay came back: %+v", h)
	}
}

// Counts are not part of the cached checks: sent_today and queued follow
// every send, with no new call to the relay or the pager.
func TestHealthCountsStayLiveWithinTTL(t *testing.T) {
	svc, snd, pg, _ := setup(t, 100)
	if h := svc.Health(context.Background()); h.SentToday != 0 {
		t.Fatalf("%+v", h)
	}
	svc.Send(context.Background(), msg("a@x.com", "b@x.com"))
	if h := svc.Health(context.Background()); h.SentToday != 2 || h.DailyBudget != 100 {
		t.Fatalf("%+v", h)
	}
	svc.Send(context.Background(), msg("c@x.com"))
	if h := svc.Health(context.Background()); h.SentToday != 3 {
		t.Fatalf("%+v", h)
	}
	if snd.pinged() != 1 || pg.pinged() != 1 {
		t.Fatalf("relay pings %d, pager pings %d, want 1 each", snd.pinged(), pg.pinged())
	}
}

// Many probes arriving together share one round of checks.
func TestHealthConcurrentCallersShareOneCheck(t *testing.T) {
	svc, snd, _, _ := setup(t, 100)
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	snd.pingHook = func(context.Context) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	}
	var wg sync.WaitGroup
	results := make([]Health, 20)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = svc.Health(context.Background())
		}()
	}
	<-started
	time.Sleep(50 * time.Millisecond) // let the rest queue up behind the running check
	close(release)
	wg.Wait()
	if snd.pinged() != 1 {
		t.Fatalf("20 concurrent calls made %d relay checks, want 1", snd.pinged())
	}
	for i, h := range results {
		if h.Status != "ok" || h.Relay != "ok" {
			t.Fatalf("caller %d: %+v", i, h)
		}
	}
}

// A probe that hangs up early (the container healthcheck's 5 s timeout, a
// closed browser tab) must not leave "relay down: context canceled" in the
// cache for everyone else.
func TestHealthCheckOutlivesItsCaller(t *testing.T) {
	svc, snd, _, _ := setup(t, 100)
	var sawCancelled bool
	snd.pingHook = func(ctx context.Context) { sawCancelled = ctx.Err() != nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if h := svc.Health(ctx); h.Relay != "ok" || h.Status != "ok" {
		t.Fatalf("%+v", h)
	}
	if sawCancelled {
		t.Fatal("the dependency check ran on the caller's cancelled context")
	}
	if h := svc.Health(context.Background()); h.Relay != "ok" || snd.pinged() != 1 {
		t.Fatalf("%+v pings=%d", h, snd.pinged())
	}
}
