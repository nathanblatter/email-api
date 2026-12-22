package bodylimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBytes(t *testing.T) {
	for _, c := range []struct{ upload, want int64 }{
		{1024 << 20, 1024<<20*4/3 + 1<<20}, // the default EMAIL_MAX_UPLOAD_MB
		{1 << 20, 1<<20*4/3 + 1<<20},
		{0, 1 << 20},
		{-5, 1 << 20},
	} {
		if got := Bytes(c.upload); got != c.want {
			t.Fatalf("Bytes(%d) = %d, want %d", c.upload, got, c.want)
		}
	}
}

// Requests without a body (the MCP GET stream, DELETE) pass straight through.
func TestHandlerLeavesBodylessRequestsAlone(t *testing.T) {
	var seen int
	h := Handler(0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen++; w.WriteHeader(204) }))
	for _, m := range []string{"GET", "DELETE"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(m, "/mcp", nil))
		if rec.Code != 204 {
			t.Fatalf("%s: %d", m, rec.Code)
		}
	}
	if seen != 2 {
		t.Fatalf("handler ran %d times", seen)
	}
}
