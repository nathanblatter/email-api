# email-api

HTTP + MCP gateway for sending email from `@nathanblatter.com` and `@byuisresearch.com`
addresses (the first via the house postfix→Brevo relay, the second via Amazon SES; DNS for
byuisresearch.com lives in Route 53 and SES receives for it too — see CLAUDE.md). The
sibling of [imessage-api](../imessage-api): same `X-API-Key` auth, same
Tailscale-only bind, same tiny surface.

Mail goes out through the house postfix relay in `docker-services` (→ Brevo).
If the relay is down the message is spooled to disk, retried for 48h, and the
content is paged to Nathan's phone through imessage-api so nothing waits in
silence. A daily send budget (Brevo free tier is 300/day) is tracked in Redis;
over budget, mail is spooled until the next UTC day instead of bouncing.

## Endpoints

| Method | Path            | Auth | Description |
|--------|-----------------|------|-------------|
| GET    | `/health`       | no   | relay / iMessage / quota status, sent today, queued count. The relay, SES, iMessage and Redis checks are shared for 30 s; counts are live |
| GET    | `/healthz`      | no   | liveness (`ok`) for the container healthcheck; touches no dependency |
| POST   | `/send`         | yes  | send one email (JSON or multipart form) |
| POST   | `/send/batch`   | yes  | send many; per-message results |
| GET    | `/queue`        | yes  | list spooled messages |
| POST   | `/queue/retry`  | yes  | run a retry pass now |
| *      | `/mcp`          | yes  | MCP (streamable HTTP): `send_email`, `send_batch_email`, `email_health`, `list_queued_emails`, `retry_queued_emails` |

Auth: `X-API-Key: …` (or `Authorization: Bearer …`). Base URL on the tailnet: `http://100.79.61.79:4500`.

**Keys per consumer.** Besides `EMAIL_API_KEY` (actor `env`, kept for bootstrap), mint one named key per
consumer so logs, OAuth tokens and the audit trail say who acted:

```bash
docker compose exec api email-api keygen natebot   # prints the secret once
docker compose exec api email-api keys             # list (never secrets)
docker compose exec api email-api revoke natebot   # its OAuth tokens stop resolving too
```

Keys are stored hashed in the inbox database. The OAuth login page accepts any active key; tokens inherit
its name.

### POST /send (JSON)

```json
{
  "from": "Nathan Blatter <nathan@nathanblatter.com>",
  "to": ["someone@example.com", "Other <other@example.com>"],
  "cc": "cc@example.com",
  "bcc": ["hidden@example.com"],
  "reply_to": "nathan@nathanblatter.com",
  "subject": "Hello",
  "text": "Plain-text body",
  "html": "<p>HTML body <img src=\"cid:logo\"></p>",
  "attachments": [
    {"filename": "report.pdf", "content": "<base64>", "content_type": "application/pdf"},
    {"filename": "logo.png", "content": "<base64>", "content_id": "logo"}
  ],
  "headers": {"X-Priority": "1", "In-Reply-To": "<msg@example.com>"}
}
```

- `from` defaults to `Nathan Blatter <noreply@nathanblatter.com>` and must be under an allowed domain.
- `to` / `cc` / `bcc` accept a string (comma-separated) or an array. At least one recipient is required.
- `text` and/or `html`; both → `multipart/alternative`.
- `content_id` makes an attachment inline (`multipart/related`), referenced from HTML as `cid:<id>`.
- `headers` adds extra headers (threading, priority, List-Unsubscribe…). Core headers can't be overridden.
- Max message size (after MIME encoding): `EMAIL_MAX_MESSAGE_MB`, default 10 (Brevo's limit).
- **Large files become download links.** Any attachment with `as_link: true`, and (largest first)
  whatever is needed to bring the message under the limit, is uploaded to MinIO and replaced by an
  expiring link (`EMAIL_FILES_TTL`, default 30 days) appended to the text and HTML bodies and
  returned in the response as `links`. Links are served from `https://file.nathanblatter.com/f/<token>/<name>`
  by a separate public listener (`:4501`, behind a Cloudflare tunnel) that knows only that route.
  Single files up to `EMAIL_MAX_UPLOAD_MB` (default 1024). Inline (`content_id`) images are never linked.

Responses:

| Code | Body | Meaning |
|------|------|---------|
| 200  | `{"status":"sent","id":…,"recipients":[…]}` | handed to the relay |
| 202  | `{"status":"queued","reason":"relay_down"\|"daily_budget","fallback":"imessage"\|"none",…}` | spooled; retried automatically |
| 400  | `{"status":"rejected","error":…}` | bad input |
| 401  | `{"error":"unauthorized"}` | |

### POST /send (multipart, for files from curl)

```bash
curl -H "X-API-Key: $KEY" http://100.79.61.79:4500/send \
  -F from="nathan@nathanblatter.com" -F to="a@example.com" -F to="b@example.com" \
  -F subject="Q3 report" -F text="See attached." \
  -F file=@report.pdf -F file=@chart.png
```

Every file field becomes an attachment; the content type is inferred from the filename.
Add `-F as_link=report.pdf` (or `-F as_link=all`) to force download links.

### POST /send/batch

```json
{"messages": [ {…same shape as /send…}, {…} ]}
```

Returns `{"status":"sent"|"partial"|"queued"|"rejected","sent":n,"queued":n,"rejected":n,"results":[…]}`.
One invalid message does not stop the rest.

### MCP

Register in `~/.claude.json`:

```json
"email": {"type": "http", "url": "http://100.79.61.79:4500/mcp", "headers": {"X-API-Key": "…"}}
```

## Inbox (receiving)

Cloudflare Email Routing catches every address on nathanblatter.com and runs the Email Worker in
`worker/`, which POSTs the raw message to `https://file.nathanblatter.com/inbound` (public listener,
shared secret `EMAIL_INBOUND_SECRET`). email-api parses it, stores the message in Postgres
(`DATABASE_URL`, database created on first start) and the attachments plus the raw `.eml` in the
MinIO bucket `email-inbox`, then texts the phone a preview (`EMAIL_INBOX_NOTIFY`). Mail that passes
neither SPF nor DKIM is kept but flagged `suspicious` and hidden from default listings.

| Method | Path | Description |
|--------|------|-------------|
| GET    | `/inbox?limit=&unread=true&q=&to=&suspicious=true\|all&before=` | newest first; `unread` count included; `to=` keeps only mail delivered to exactly that address (a per-address mailbox on the catch-all domains) |
| GET    | `/inbox/{id}?to=` | full message: bodies, headers, threading ids, attachments; with `to=`, 404 unless delivered to that address |
| GET    | `/inbox/{id}/attachments/{aid}` | attachment bytes |
| POST   | `/inbox/{id}/read?read=false&to=` | mark read / unread; `to=` scopes it the same way |
| DELETE | `/inbox/{id}` | delete message + stored files |

MCP: `list_inbox`, `read_email`, `get_email_attachment` (≤5 MB inlined), `mark_email_read`, `delete_email`.

**Prompt-injection defence (sanitize stage).** Every received message goes through `inbox.Sanitize` before
storage: NFKC normalisation and removal of invisible characters (zero-width, bidi overrides, tag characters,
soft hyphens); HTML comments and elements hidden by style or attribute (`display:none`, zero font size,
white-on-white, off-screen, `hidden`, `aria-hidden`) are stripped and their text kept separately as
`hidden_text`; the subject, bodies and hidden text are scanned for instruction-shaped content (ignore-your-
instructions, "you are an AI", tool-call requests, secret exfiltration, prompt markup, …). Matches set
`injection_suspected` with `injection_reasons`, mark the message `suspicious` (hidden from default listings,
no phone page) and the UI shows a warning. MCP reads return a `{"untrusted": true, "notice": …, "data": …}`
envelope with text only; HTML needs `include_html: true`. None of this makes untrusted text safe for a model;
it narrows the channel and labels it. Keep send/delete as separate, confirmed steps when agents read mail.
To reply, call `send_email` with `headers: {"In-Reply-To": "<message_id>", "References": "<message_id>"}`.

If email-api or the tunnel is down the Worker throws, Cloudflare tempfails the sender, and the
sending server retries later, so nothing is lost. The Worker is deployed by CI from the host's
`CLOUDFLARE_API_TOKEN`; the catch-all rule was set once via the Cloudflare API.

## Failure modes

| Situation | Behaviour |
|-----------|-----------|
| Relay refuses / unreachable | 202 queued, spooled under `/data/spool`, retried every minute for 48h, phone paged (throttled to one page per 10 min with a count of the rest), recovery page when the spool drains |
| Daily budget spent | 202 queued with `retry_after` = next UTC midnight, phone paged once |
| Redis unreachable | budget counted in-process; `/health` reports `quota: redis-unreachable` |
| iMessage API down | outage is only logged; `/health` reports `imessage: down` |
| Message older than `EMAIL_SPOOL_MAX_AGE` | moved to `/data/spool/dead/`, phone paged |
| Two retry passes at once (two `api` containers during a deploy, or a manual retry) | each queued file is claimed by rename (`<file>.json.claim.<time>`) before it is sent, so only one pass sends it; a claim left by a crashed process goes back in the queue after 15 min |
| Spool file cannot be deleted or rewritten | logged as an error, `/health` reports `spool_error` and `degraded`; a message that was sent but not deleted is held back for the life of the process and the phone is paged |
| MinIO unreachable at start | mail still sends; oversized attachments are rejected with a clear error until restart |
| Postgres/MinIO unreachable at start (inbox configured) | process exits so the restart policy retries; meanwhile the Worker tempfails senders, who retry |

## Config

See `.env.example`. Secrets come from `.env`; everything else defaults in `docker-compose.yml`.

## Develop

```bash
go test ./...            # unit + MCP transport tests, no network
# + mail gateway / device credential tests, against a disposable Postgres only
# (port 55432: 5432 on the Mini is the shared Postgres):
docker run -d --rm --name email-api-testdb -e POSTGRES_PASSWORD=postgres -p 127.0.0.1:55432:5432 postgres:17.12-alpine
EMAIL_TEST_DATABASE_URL=postgres://postgres:postgres@127.0.0.1:55432/postgres go test ./...
docker rm -f email-api-testdb
go run ./cmd/email-api   # needs EMAIL_API_KEY; SMTP_HOST=127.0.0.1 to use the host-published postfix
```

## Deploy

Push to `main`. First the `test` job runs gofmt, `go mod tidy -diff`, vet and the full
test suite on a GitHub-hosted runner, with a throwaway Postgres service container for the
database-backed tests (pull requests run only this job). Once it passes, the self-hosted
runner on the Mac Mini pulls into `~/deploy/email-api`,
builds the image (the Dockerfile runs gofmt + vet + tests before compiling, so a red
suite can't produce an image), then does a zero-downtime rollover: a Caddy edge (`app`)
owns the port and the tunnel targets, the new `api` container starts beside the old
one, and the old one is retired only after the new one is healthy. If the new one
never becomes healthy it is removed and the old keeps serving.
