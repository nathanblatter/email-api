package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/inbox"
	"github.com/nathanblatter/email-api/internal/ledger"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/mcpserver"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/service"
	"github.com/nathanblatter/email-api/internal/spool"
	"github.com/nathanblatter/email-api/internal/testenv"
)

// Every way in ends in a row that names the API key: /send (which the SQS
// bridge uses), batch, /send/raw (which the Apple Mail gateway uses), the MCP
// tools, and the inbox routes and tools that change something.
func TestLedgerNamesTheKeyOnEveryRoute(t *testing.T) {
	ctx := context.Background()
	pool := testenv.Pool(t, testenv.CreateDatabase(t))
	keys, err := auth.OpenPG(ctx, pool, "envkey")
	if err != nil {
		t.Fatal(err)
	}
	led, err := ledger.Open(ctx, pool, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := spool.Open(t.TempDir())
	svc := service.New(&fakeSender{}, nil, sp, quota.New(100, ""), nil, slog.Default(), service.Options{
		Policy: mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}}, Ledger: led})
	in := &inbox.Service{Store: inbox.NewMemory(), Secret: "hook", Ledger: led}
	srv := httptest.NewServer(New(svc, keys, 1<<20, slog.Default(), mcpserver.NewHandler(svc, in, "test"), in))
	t.Cleanup(srv.Close) // after the MCP sessions, which hold a stream open
	key := func(name string) string {
		k, err := keys.Create(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	call := func(want int, method, path, key, body string) {
		t.Helper()
		if code, out := do(t, srv, method, path, key, "application/json", strings.NewReader(body)); code != want {
			t.Fatalf("%s %s: %d %v", method, path, code, out)
		}
	}
	list := func(sql string) string {
		t.Helper()
		var s string
		if err := pool.QueryRow(ctx, sql).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	session := func(key string) *mcpsdk.ClientSession {
		s, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx,
			&mcpsdk.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: keyTransport{key}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	tool := func(s *mcpsdk.ClientSession, name string, args map[string]any, ok bool) {
		t.Helper()
		if res, err := s.CallTool(ctx, &mcpsdk.CallToolParams{Name: name, Arguments: args}); err != nil || res.IsError == ok {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
	}

	one := `{"to":"a@x.com","subject":"s","text":"t"}`
	call(200, "POST", "/send", key("bridge"), one)
	call(200, "POST", "/send/batch", key("batch"), `{"messages":[`+one+`,{"to":"nope","subject":"s","text":"t"}]}`)
	call(200, "POST", "/send/raw", key("gateway"), `{"from":"nathan@nathanblatter.com","recipients":["a@x.com"],"raw":"RnJvbTogbmF0aGFuQG5hdGhhbmJsYXR0ZXIuY29tDQpTdWJqZWN0OiBzDQoNCmJvZHkNCg=="}`)
	mcp := session(key("agent"))
	tool(mcp, "send_email", map[string]any{"to": []string{"a@x.com"}, "subject": "s", "text": "t"}, true)
	if got, want := list(`SELECT string_agg(actor || ':' || status, ' ' ORDER BY actor, status DESC) FROM outbound_ledger`),
		"agent:sent batch:sent batch:rejected bridge:sent gateway:sent"; got != want {
		t.Fatalf("outbound: %s\nwant      %s", got, want)
	}

	var ids []string
	for i := 0; i < 2; i++ {
		m, err := in.Receive(ctx, []byte(rawMail), "jane@example.com", "hello@nathanblatter.com")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	web := key("web")
	call(200, "POST", "/inbox/"+ids[0]+"/read", web, "")
	call(200, "POST", "/inbox/"+ids[0]+"/read?read=false", web, "")
	call(404, "DELETE", "/inbox/"+ids[0]+"?to=other@nathanblatter.com", web, "")
	call(200, "DELETE", "/inbox/"+ids[0], web, "")
	call(404, "DELETE", "/inbox/"+ids[0], web, "")
	tool(mcp, "mark_email_read", map[string]any{"id": ids[1]}, true)
	tool(mcp, "delete_email", map[string]any{"id": ids[1]}, true)
	tool(mcp, "delete_email", map[string]any{"id": ids[1]}, false)
	if got, want := list(`SELECT string_agg(actor || ':' || action || ':' || message_id, ' ' ORDER BY id) FROM inbox_actions WHERE at > now() - interval '1 minute'`),
		"web:read:"+ids[0]+" web:unread:"+ids[0]+" web:delete:"+ids[0]+" agent:read:"+ids[1]+" agent:delete:"+ids[1]; got != want {
		t.Fatalf("inbox actions: %s\nwant           %s", got, want)
	}
	if all := list(`SELECT string_agg(a::text, ' ') FROM inbox_actions a`); strings.Contains(all, "jane") || strings.Contains(all, "Hello") {
		t.Fatalf("inbox actions say too much: %s", all)
	}

	// A lost ledger shows on /health, which still answers 200, and leaves the
	// container's liveness check and the inbox alone.
	if _, err := pool.Exec(ctx, `DROP TABLE inbox_actions`); err != nil {
		t.Fatal(err)
	}
	m, err := in.Receive(ctx, []byte(rawMail), "jane@example.com", "hello@nathanblatter.com")
	if err != nil {
		t.Fatal(err)
	}
	call(200, "DELETE", "/inbox/"+m.ID, web, "")
	if code, out := do(t, srv, "GET", "/health", "", "", nil); code != 200 || out["status"] != "degraded" || out["ledger_error"] == nil {
		t.Fatalf("/health: %d %v", code, out)
	}
	call(200, "GET", "/healthz", "", "")
}
