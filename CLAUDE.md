# email-api

VISION: the one way anything of Nathan's sends or receives email — a dumb-simple keyed
HTTP/MCP call that is always accepted, always lands or always tells Nathan why not, and an
inbox that is a table + bucket he owns rather than a third-party mailbox. Templates,
marketing features and tracking are out of scope.

## Stack
- Go (stdlib + `modelcontextprotocol/go-sdk` + `go-redis`), single binary, alpine image.
- Layout: `cmd/email-api` (wiring) · `internal/mail` (validation + MIME + SMTP) ·
  `internal/service` (delivery policy: send → spool → page → retry) · `internal/spool`
  (one JSON file per queued message) · `internal/quota` (daily budget in Redis, memory fallback) ·
  `internal/idempotency` (send keys in Postgres) · `internal/ledger` (who sent what, in Postgres) · `internal/fallback` (iMessage pager) · `internal/api` (HTTP) · `internal/mcpserver` (MCP tools) ·
  `internal/bridge` (SQS outbox consumer + SES inbound consumer). Compose services: `app` (Caddy edge) ·
  `api` · `bridge` · `inbound` · `tunnel`.
- Relay: `postfix` service in `~/docker-services` (→ Brevo). Reached over the external
  `docker-services_default` network. Postfix's `sender_canonical` map keeps `@nathanblatter.com`
  senders and rewrites everything else to noreply@ (`~/docker-services/postfix-sender-canonical`).
- Fallback: imessage-api on the host (`http://100.79.61.79:8899`).
- Inbox: `worker/` (Cloudflare Email Worker, deployed by CI) → `POST /inbound` on the public listener
  → `internal/inbox` (MIME parser, Postgres store + MinIO bucket `email-inbox`, iMessage preview).
  Keyed `/inbox*` routes and `list_inbox`/`read_email`/… MCP tools. Suspicious = failed SPF and DKIM, or
  `inbox.Sanitize` flagged prompt-injection (hidden HTML text, invisible Unicode, instruction-shaped phrasing);
  MCP reads are text-only inside an `untrusted` envelope. Add new injection patterns to `injectionPatterns`
  with a good/bad sample in `sanitize_test.go`.
- Large attachments: `internal/files` uploads to the shared MinIO bucket `email-files` (lifecycle-expired)
  and `api.Files` serves `/f/{token}/{name}` on the public listener `:4501`; the compose `tunnel`
  service publishes it as `file.nathanblatter.com`. The keyed API on `:4500` stays Tailscale-only.
- SQS bridge: `internal/bridge` (`email-api sqs-bridge`, compose service `bridge`) is the only consumer
  of the auth-service stack's `MailQueue`. auth-service is a Lambda that cannot reach the Tailscale-only
  keyed port, so it drops `{"to","subject","text","from"?}` on SQS and the bridge replays each as
  `POST /send` on `http://app:4500` with the `auth-service` key — every send still has an `actor=`,
  nothing public changes. 2xx/4xx → delete (4xx is logged as an error: retrying cannot fix a bad
  message); 5xx/429/network → keep (SQS redelivers, DLQ after 5 receives). Env: `SQS_QUEUE_URL`
  (empty = idle, never exits), `AWS_REGION`, `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY` (SDK chain),
  `BRIDGE_API_URL`, `BRIDGE_API_KEY`. Never logs the key or message text. The SQS message id goes along
  as the `Idempotency-Key` header (never a body field: an older api answers 400 to an unknown field, and
  the bridge drops mail on a 400), so a redelivery does not send a second email.

- byuisresearch.com (second domain, 2026-10-22): everything on AWS, DNS stays in Route 53 (zone
  `Z07173382LY2R2TMZRD27`, also hosts ai./hh./menu./kateri. — never touch those records). Sending:
  `mail.RoutedSender` routes From domains in `SES_DOMAINS` to `mail.SESSender` (SES API, raw MIME, SES
  signs DKIM; MAIL FROM `mail.byuisresearch.com` for aligned SPF); everything else still goes to postfix.
  Receiving: SES receipt rule set `email-api` → S3 `email-api-inbound-byuisresearch-<acct>` (30-day
  expiry) + SNS → SQS `email-api-inbound-byuisresearch` (DLQ after 5) → compose service `inbound`
  (`email-api ses-inbound`, `bridge.Inbound`) → `POST /inbound` on `http://app:4501` with the shared
  secret, prepending an `Authentication-Results` header built from SES's verdicts. Pull-based: an
  outage parks mail in SQS (14 days). IAM user `email-api` is scoped to exactly those three things.
  Env: `SES_DOMAINS`, `SES_REGION`, `SES_AWS_ACCESS_KEY_ID`/`SECRET`, `INBOUND_SQS_QUEUE_URL`.
  Production access in us-east-1 was granted (checked 2026-11-01: 50,000/day, rate 14; us-west-1/2 stay in
  sandbox but are unused). Gotcha: SES v2 SendEmail with a configuration set needs ses:SendEmail +
  ses:SendRawEmail allowed on BOTH the identity ARN and the configuration-set ARN
  (`configuration-set/email-api-byuisresearch`); a policy that names only the identity makes every send
  spool with AccessDeniedException (seen 2026-11-01).

## Keys
Named API keys live hashed in the inbox db (`api_keys`); `EMAIL_API_KEY` stays valid as actor `env`.
Mint per consumer with `docker compose exec api email-api keygen <name>` in `~/deploy/email-api`;
`email-api keys` lists, `email-api revoke <name>` kills the key. Every send logs `actor=` and writes a ledger row.

## Phone connector (Squawk)
`https://email.nathanblatter.com/mcp` is an RFC 9728 protected resource whose authorization
server is Squawk (`internal/connector`). Claude registers itself at Squawk, Nathan approves the
connector in the Squawk console with his passkey, and the resulting ES256 tokens (aud = this
service's Squawk id, scope `write`, sub `owner`: any other subject gets 403 `owner_only`) are
verified against Squawk's JWKS; connector sends carry
`actor=claude-connector`. Env: `EMAIL_PUBLIC_URL`, `EMAIL_AUTH_ISSUER` (default Squawk),
`EMAIL_AUTH_SERVICE_ID` (required). The old in-app OAuth server and its `oauth_*` tables are gone
(dropped at startup).

## Apple Mail (IMAP + SMTP submission)
`internal/imapd` (compose service `mailgw`, `email-api mail-gateway`) lets Apple Mail use the owned
inbox as nathan@nathanblatter.com. Added 2026-10-25 (flightdeck email-api-22).
- Path: Mail -> `mail.nathanblatter.com` (Cloudflare A record, grey cloud, -> Hetzner 178.104.198.127)
  -> HAProxy on Hetzner (`/etc/haproxy/haproxy.cfg`, TCP mode, `send-proxy-v2`, ufw 993/465)
  -> tailnet -> `100.79.61.79:1993` (IMAPS) / `:1465` (SMTPS) -> `mailgw`. TLS terminates in mailgw
  (certmagic, Let's Encrypt DNS-01 via `CLOUDFLARE_API_TOKEN`, stored in the `mailcerts` volume), so
  Hetzner never sees plaintext. The PROXY header is REQUIRED on those ports.
- Mailboxes: INBOX = `inbox_messages` rows whose `envelope_to` contains `MAIL_ADDRESS`, UIDs from
  `inbox_messages.imap_uid` (sequence `inbox_messages_imap_uid_seq`, UIDVALIDITY 1), extra flags in
  `imap_flags`, \Seen = `read`. Sent/Drafts/Trash/Archive/Junk + folders Mail creates live in
  `imap_folders` / `imap_messages` (raw BYTEA). Held in memory, written through to Postgres; a 10 s
  sync loop picks up new deliveries and web-inbox reads/deletes. Expunging from INBOX (incl. Mail's
  move to Trash) deletes the inbox row, same as the web inbox delete. Single instance only.
- Auth: per-device credentials in `mail_devices` (`internal/maildev`, SHA-256 hashed, `md_` prefix),
  minted ONLY by `https://email.nathanblatter.com/mail`: owner signs in via Squawk OAuth (public PKCE
  client `EMAIL_MAIL_CLIENT_ID`, resource `/mcp`, token must have sub=owner, approved with the owner
  passkey in the Squawk console), gets a .mobileconfig with the credential; revoke on the same page.
  10 failed logins per IP per 15 min -> blocked. Username must be MAIL_ADDRESS.
- Sending: SMTP AUTH PLAIN, MAIL FROM and the From header must be MAIL_ADDRESS; the raw message goes
  to keyed `POST /send/raw` (actor `mail-gateway`, key `MAIL_GATEWAY_API_KEY`) which strips Bcc and
  applies the From policy, budget, spool and pager. Mail itself APPENDs the copy to Sent.
- Local test: run `email-api mail-gateway` with `MAIL_TLS_CERT`/`MAIL_TLS_KEY` (self-signed),
  `MAIL_PROXY_PROTOCOL=false` and a throwaway DATABASE_URL; drive it with python imaplib/smtplib.

## Verify
`gofmt -l . && go mod tidy -diff && go vet ./... && go test ./...` — the Dockerfile runs the same, so
the image is the gate.
The mail gateway and device-credential tests that need Postgres (`internal/imapd/integration_test.go`,
`internal/maildev`) are skipped unless `EMAIL_TEST_DATABASE_URL` names a Postgres server you may create
databases on: a throwaway container, e.g. `docker run -d --rm --name email-api-testdb -e POSTGRES_PASSWORD=postgres -p 127.0.0.1:55432:5432 postgres:17.12-alpine`, then
`EMAIL_TEST_DATABASE_URL=postgres://postgres:postgres@127.0.0.1:55432/postgres go test ./...` and `docker rm -f email-api-testdb`
(not 5432: on the Mini that is the shared Postgres).
Each test creates its own `email_api_test_<random>` database and drops it; object storage is an
in-memory stand-in (`internal/testenv`). The Dockerfile gate has no database, so there they skip;
the `test` job in `.github/workflows/deploy.yml` runs them (email-api-25): a GitHub-hosted runner with
a throwaway `postgres:17.12-alpine` service container (production's major version), on every pull
request and before every deploy (`deploy` has `needs: test`). Under GitHub Actions a missing
`EMAIL_TEST_DATABASE_URL` fails these tests instead of skipping them. Never point the variable at the
shared Postgres or any live database. No golangci-lint yet: it reports 49 issues (email-api-43).

## Deploy
Push to `main` → `.github/workflows/deploy.yml` on the self-hosted runner → `~/deploy/email-api`:
build, then `--scale api=2 --no-recreate`, wait for the new container's health, retire the old
(zero downtime behind the Caddy edge `app`, which owns port 4500 and the tunnel targets). An
unhealthy new container is removed and the old one keeps serving.
Every `docker compose up` in the workflow that names a service with dependencies carries
`--no-deps` or `--no-recreate`: a plain
`up -d <service>` also recreates that service's dependencies when their image or config changed,
which put the new api build live before the health gate (email-api-41). Keep it that way.
The edge is never recreated by a routine deploy. A changed `Caddyfile` is hot-reloaded by piping
the checkout's file into `caddy reload --config -` (stdin): the container's single-file mount goes
missing inside the container whenever git replaces the file, so the mounted path is only good at
container start (email-api-42). The blob id of the last Caddyfile the edge accepted is kept in
`.git/caddy-applied`; when it matches, the deploy prints one line and does not reload. A reload that
was needed and failed stops the run, with an error annotation, before the api rollover (Caddy keeps
its previous config). Do not move or rename `Caddyfile` without a `recreate_edge` run in the same
change: the running container cannot restart once its mounted file is gone from the host. Changes to
the `app` service itself (image, ports, mounts) still need the workflow run by hand with
`recreate_edge` (brief port blip).
Never hand-deploy. Runtime secrets live in `~/deploy/email-api/.env` (see `.env.example`); the
workflow also deploys `worker/` with wrangler using `CLOUDFLARE_API_TOKEN` from that file, but only
when `worker/` or `EMAIL_INBOUND_SECRET` differs from what the last successful worker deploy recorded
(`.git/worker-deployed` in the deploy checkout: the `worker/` tree hash and a fingerprint of the
secret). To force it, run the workflow by hand with `deploy_worker` ticked. `worker/node_modules` is
removed after every deploy.

## Gotchas
- Brevo counts recipients, not messages; so does the budget. Default budget 250 leaves room for
  personal-site's own contact-form sends, which do NOT go through this service (yet).
- `/health` returns 200 even when degraded; read `status`. It is the deep check: its relay / SES /
  iMessage API / Redis checks are cached for 30 s (`service.Options.HealthTTL`) and shared by
  concurrent callers, while `queued`, `sent_today`, `spool_error` and `ledger_error` are live. A send that contradicts
  the cached relay state drops the cache, so an outage mail has hit shows on the next read; one that
  nothing has sent into shows within 30 s. The container healthcheck uses `GET /healthz` instead
  (liveness only, no outside call): never point a frequent probe at `/health`.
- `/mcp` bodies are capped like the send routes, on the keyed port and the public connector, by
  `internal/bodylimit` (`EMAIL_MAX_UPLOAD_MB` x 4/3 + 1 MB): a larger declared Content-Length gets 413
  before anything is read; a chunked body is cut off at the cap.
- Idempotency keys (email-api-45; caller's view in README "Retrying safely"): `service/keyed.go` claims
  (actor, key) in `send_keys` before the relay call and records the result right after the relay or spool
  has the message. The table never holds bodies, subjects, recipients or raw keys, only hashes. Three times
  must stay in order: `keyedTimeout` (90 s) + the SMTP sender's 60 s < `idempotency.Lease` (3 min) < the
  5 minutes in which SQS uses up 5 deliveries. The mail gateway sends no key yet.
- Shutdown (email-api-50; `cmd/email-api/serve.go`): the api process finishes what it has begun before it
  exits. Three times must stay in order: `mail.DialTimeout` + `mail.SendTimeout` (70 s, plus about 35 s of
  paging and bookkeeping) < `drainLimit` (110 s) < `stop_grace_period` in `docker-compose.yml` (120 s);
  `serve_test.go` checks it. Idle MCP event streams are ended at once (`endStreams`): any new long-lived
  response needs the same, or every deploy waits out the limit.
- Ledger (email-api-48; what it holds and how to query it in README "Who sent what"): the privacy policy is
  `internal/ledger/policy.go` and nothing else decides it. Do not log free text into a row: relay and validation
  errors quote recipients and file names, so `last_error` is built from a fixed list (add new phrases there).
  Write the row after the relay, the spool and the idempotency key are settled. `ledger_error` makes `/health`
  `degraded`, which is display only: the healthcheck and the deploy gate read `/healthz`.
- Spool files are safe to delete by hand; `dead/` holds gave-up messages for forensics.
- A spool file named `*.json.claim.<unix nanos>` is being sent right now by one of the api
  processes (claimed by rename so two retry passes cannot both send it). Leave live ones alone;
  one older than `spool.ClaimTTL` (15 min) is from a crashed process and is requeued on the next pass.
