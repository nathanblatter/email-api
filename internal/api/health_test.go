package api

import (
	"io"
	"net/http"
	"testing"
)

// The container healthcheck hits /healthz every 15 s. It must answer from
// this process alone: no relay, SES, iMessage or Redis call, ever.
func TestLivenessTouchesNoDependency(t *testing.T) {
	srv, snd := newServer(t)
	for i := 0; i < 20; i++ {
		res, err := http.Get(srv.URL + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || string(b) != "ok" {
			t.Fatalf("GET /healthz: %d %q", res.StatusCode, b)
		}
	}
	if n := snd.pings.Load(); n != 0 {
		t.Fatalf("liveness made %d dependency checks, want 0", n)
	}
}

// /health keeps every field its readers use (web inbox: status, sent_today,
// daily_budget, queued; email_health and people: the rest), still answers 200
// when degraded, and repeated reads inside the interval share one check.
func TestDeepHealthKeepsItsShapeAndCachesChecks(t *testing.T) {
	srv, snd := newServer(t)
	var out map[string]any
	for i := 0; i < 20; i++ {
		var code int
		if code, out = do(t, srv, "GET", "/health", "", "", nil); code != 200 {
			t.Fatalf("GET /health: %d %v", code, out)
		}
	}
	for _, k := range []string{"status", "relay", "imessage", "quota", "files", "queued", "sent_today", "daily_budget"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("/health lost the %q field: %v", k, out)
		}
	}
	if out["status"] != "ok" || out["relay"] != "ok" || out["imessage"] != "unconfigured" || out["daily_budget"] != float64(100) {
		t.Fatalf("%v", out)
	}
	if n := snd.pings.Load(); n != 1 {
		t.Fatalf("20 reads of /health made %d relay checks, want 1", n)
	}
}
