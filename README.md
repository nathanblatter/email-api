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
| 503  | `{"status":"in_progress",…}` + `Retry-After` | only with an idempotency key: the first request has no result yet, repeat with the same key |

### Retrying safely: idempotency keys

**Always send a key, and reuse it when you retry.** Make up one unique name per email (a UUID, or
something like `invoice-1042-reminder-1`) and pass it as the `Idempotency-Key` header or the
`idempotency_key` body/form field on `POST /send` and `/send/raw`, as `idempotency_key` on each message of
`/send/batch` (a batch takes no header), or as `idempotency_key` in the MCP tools. After a timeout, a dropped
connection or an unclear answer, repeat the same request with the same key: you get the first result and
no second email goes out. Without a key every request sends, as before.

```bash
curl -H "X-API-Key: $KEY" -H "Idempotency-Key: q3-report-2026-10-01" http://100.79.61.79:4500/send \
  -F to="a@example.com" -F subject="Q3 report" -F text="See attached." -F file=@report.pdf
```

Keys belong to the API key's actor, are 1 to 255 printable ASCII characters, and are remembered for 24 hours
from first use. The database table (`send_keys`) holds hashes of the key and the message, the message id and the status:
no body, subject or recipient. A keyed send runs to its end even if the caller hangs up.

| A repeat with the same key when… | Answer |
|---|---|
| the first was sent or queued | the first result (same `id` and `status`, `idempotency: "replayed"`), nothing sent. `links` and a queued result's `error` are not kept, so they are left out |
| the first is still being sent | waits up to 25 s for its result, then 503 `in_progress`; repeat again |
| the first was cut off (crash, deploy) and nobody knows whether the relay took it | 503 `in_progress` until 3 minutes after the first began, then sent again under the same Message-ID with `idempotency: "resent"`: a duplicate is possible, losing the mail is not. If the first had already been spooled: `queued`, not sent again |
| the first was rejected (400) or failed (500) | treated as new, so a corrected message goes out |
| the message is different | 400, nothing sent; the error names the earlier message's id and status |
| Postgres is unavailable | sent without protection, `idempotency: "unavailable"` |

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
{"messages": [ {…same shape as /send, each with its own "idempotency_key"…}, {…} ]}
```

Returns `{"status":"sent"|"partial"|"queued"|"rejected","sent":n,"queued":n,"rejected":n,"results":[…]}`.
One invalid message does not stop the rest. To retry a batch that timed out, send it again with the same keys:
only the messages that did not go out are sent. Repeats that are still undecided are counted in `in_progress`.

### MCP

Register in `~/.claude.json`:

```json
"email": {"type": "http", "url": "http://100.79.61.79:4500/mcp", "headers": {"X-API-Key": "…"}}
```

Agents: pass `idempotency_key` on every `send_email` and on every message of `send_batch_email`, and reuse the
same key with the same content when you call again (see "Retrying safely").

## Who sent what: the ledger

Container logs are deleted by every deploy; two tables in the inbox database are not. `outbound_ledger` has one
row per message: `id`, `actor` (the API key's name), `from_addr`, `recipients`, `subject`, `subject_len`, `status`,
`reason`, `attempts`, `last_error`, `resent`, `created_at`, `updated_at`. The status is `sent` (the relay took it),
`queued` (in the spool), `rejected` (refused, nothing sent) or `dead` (given up on), and follows a queued
message until it is delivered or given up on. `inbox_actions` has who deleted a received message or marked it
read or unread over HTTP or MCP, and when.

What is stored about people is decided in one file, `internal/ledger/policy.go`:

- Never bodies, attachments or attachment names.
- Recipients and subject are readable only if every recipient (to, cc, bcc) is at nathanblatter.com. Otherwise every
  recipient is `<hash>@<domain>` and the subject is `NULL` with its length in `subject_len`. Something that is not
  an address is `<hash>@unparsed`.
- `last_error` keeps only known phrases and reply codes (`smtp rcpt: 550 5.1.1`), because relays quote recipients
  in their answers. The full text of a relay error is in the container log (first failure) and in the message's
  spool file while it is queued or in `dead/`.
- Rows are deleted after 90 days.

The hash is the first 16 hex digits of the SHA-256 of the trimmed, lower-case address:
`printf %s 'someone@example.com' | shasum -a 256 | cut -c1-16`. It has no salt, so that anyone who knows an address can
look it up; it does not protect an address that can be guessed.

"Which key sent mail to X in the last week, and did it go out?" (any read-only role on the inbox database):

```sql
WITH q AS (SELECT lower('someone@example.com') AS a)
SELECT created_at, actor, id, status, reason, attempts, last_error, resent, subject, subject_len
FROM outbound_ledger, q
WHERE created_at > now() - interval '7 days'
  AND recipients && ARRAY[a, left(encode(sha256(convert_to(a, 'UTF8')), 'hex'), 16) || '@' || split_part(a, '@', 2)]
ORDER BY created_at;

SELECT at, actor, action, message_id FROM inbox_actions WHERE at > now() - interval '7 days' ORDER BY at;
```

How to read it:

- A repeat answered from its idempotency key adds no row. `resent` marks a message sent again after a cut-off
  attempt: there may be two copies.
- `rejected` rows are messages the service refused (bad address, wrong From domain, reused key …), one per request. A
  request with unreadable JSON or a wrong API key names no message and leaves no row.
- `actor = unknown`: the message was spooled before the ledger existed.
- A message still `queued` after 48 hours is one whose spool file was removed by hand, or delivered by an api version
  from before the ledger.
- An unkeyed send cut off by a crash leaves no row, although the relay may have taken it.
- Apple Mail's sends are recorded under the gateway's key, not per device; deletes and read marks made in Apple Mail
  are not recorded.

Recording never fails a send, and a database that hangs holds one up for a second at most. A row that could not
be written is logged as an error and shows for 24 hours as `ledger_error` on `/health`, with status `degraded`.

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
| Caller retries after a timeout, dropped connection or restart | with an idempotency key: one email, see "Retrying safely"; without one: a second email |
| `api` container stopped (every deploy) | new connections go to the other container; requests and the queued delivery in progress are finished first, for up to 110 s, and the rest of the queue is left for the next process. Only work longer than that (a long batch, a very large upload) is cut off |
| Ledger row cannot be written | mail is unaffected; logged as an error, `/health` reports `ledger_error` and `degraded` for 24 h |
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
one, and the old one is retired only after the new one is healthy, once it has finished the
sends it had begun (up to 110 s). If the new one
never becomes healthy it is removed and the old keeps serving.
