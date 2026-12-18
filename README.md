# Watchtower

Watchtower checks public JSON feeds on demand and can run saved schedules when enabled. Open **Monitors → Create monitor**,
enter a name and a public HTTPS URL, then use **Test draft**. Start with an empty
path for a small response. Pick an object key or zero-based array index from
the result and test again. For larger responses, enter the path directly.
The selected value must fit in 64 KiB. Download JSON preserves the exact value.

**Run now** checks the saved definition. The default rule sends one inbox item
when the value changes after the first successful observation. A threshold
or equality rule can send an item on every match, including the first.
Compare only and Extract only leave the inbox untouched. Test results are
ephemeral. History shows final selected values, versions, step times and sizes.
Opt in to retain partial selected previews. Clear history keeps the baseline.
Reset baseline clears it. Editing steps starts a new baseline. Pause cancels
the effect of pending runs, though a request already sent may finish remotely.

## Running

Use Go 1.27.4 and PostgreSQL. The parent Compose stack provides an authenticated
Gateway, broker discovery and Air. Run `make local-up` there and open
`http://watchtower.localhost:8080` with the configured local port. Direct
startup uses `go run ./cmd/watchtower`. Configure the following environment
variables or their corresponding lowercase, hyphenated flags.

| Setting | Purpose |
| --- | --- |
| ORIGIN | Exact browser origin without a trailing slash |
| LANDING_ORIGIN | Cloud home link |
| ACCESS_GATEWAY_URL | Internal signing key discovery origin |
| SERVICE_PORT | Listener, default 8080, flag `--port` |
| POSTGRES_URI, POSTGRES_PASSWORD_FILE | Direct PostgreSQL URL and optional password file |
| POSTGRES_URI_FROM, BROKER_TOKEN_FILE, BROKER_CA_FILE | Scoped broker discovery when no direct URI is set |
| LOG_LEVEL | DEBUG, INFO, WARN or ERROR |
| TELEGRAM_ENABLED | Enable Telegram settings, polling and delivery, defaults to false |
| TELEGRAM_KEY_FILE | Separate 32-byte hex encryption key shared by both replicas, required for Telegram |
| SCHEDULING_ENABLED | Enable the schedule worker and frequency editor, defaults to false |
| ELIGIBILITY_ORIGIN | Fixed private HTTP Gateway eligibility origin, required for scheduling or Telegram |
| ELIGIBILITY_TOKEN_FILE | Shared Gateway eligibility token file, required for scheduling or Telegram |

Goose runs migrations under a PostgreSQL session lock. Back up the entire
database as private data. Probes use a private host on the service port.
Readiness checks PostgreSQL and Gateway signing keys. New monitors default to Manual.

## Processing contract

Manual checks require a verified signed request. Scheduled checks require
private Gateway eligibility before fetching and before saving the result.
Mutations require the exact browser Origin and JSON bodies. GET /monitors and GET /notifications
support HTMX fragments. POST /monitors/test previews a new draft.
POST /monitors creates a monitor. PATCH and DELETE /monitors/{id} require
the current revision. Under that path, POST /test tests draft steps and
POST /runs takes a revision and a UUID request ID. It returns a synchronous
result with a Location header. Retrying the UUID returns the retained run.
GET /runs and /runs/{run} also support Accept application/json. Mutations
pause, resume, clear-history and reset-baseline take revisions. Deletion,
clearing and resetting require explicit confirmation. POST /notifications/{id}/read
marks an item read.

In **Inbox**, filter by monitor, read status and age in whole days (blank or
zero includes all ages). Jump to any page of ten results. **Delete all matches**
asks for confirmation and covers every page, including unread items if selected.
With no filters it clears the entire displayed inbox. DELETE /notifications
requires JSON with Confirm set to true and 1–1,000 notification IDs. Only the
signed owner's selected IDs are removed. New arrivals, monitors, run history,
baselines and Collections retries are independent of this cleanup. Deleting an inbox item cancels its pending Telegram delivery.

The v1 registry supports fetch → parse → select, optional single-field projection,
optional compare, a condition and a final notification. Conditions support
changed, above, below and typed equality. JSON numbers use exact decimals
with signed 64-bit integer parts, up to 18 fractional places, exponents
between −36 and 36 and at most 64 input characters. Object order is ignored.
Array order and string types matter. Missing paths fail. JSON null is a value.
The decoder rejects duplicate keys, NUL characters, excessive nesting and more
than 20,000 values. No user-defined scripts or expression interpreter run.

Network requests use HTTPS GET on port 443, one attempt, 10 seconds, 32 KiB
headers and 1 MiB body. All resolved addresses must be public. The transport
dials a checked IP with TLS for the original host. It ignores environment
proxies and follows no redirects. Only supported JSON Accept headers are
allowed. Use literal public URLs only. Query-name checks cannot recognize
arbitrary secrets embedded in paths or values. Configure separate network
egress controls before production use.

Each replica has two execution slots with at most one scheduled check. A
PostgreSQL lease serializes each owner across replicas. Rolling source limits
apply to manual runs, draft tests and scheduled checks across replicas. The
owner has a one-second cooldown. The observation deadline is
30 seconds. Monitor locks protect claim and completion, with no transaction
held over the fetch. Generation, version and lease checks guard atomic
completion. The bounded step list lives in the run's JSONB result. Inbox
items keep the monitor and run IDs so links can expire independently.
An interrupted manual observation expires as failed after 40 seconds on the
next cleanup pass. A fresh request ID is needed to run it again.

Each owner can keep 20 monitors. History defaults to 7 days, supports 1–30 days
and keeps at most 100 runs per monitor and 32 MiB of stored result data per
owner. Previews are capped at 2 KiB. Inbox items expire after 30 days or
1,000 items per owner. The minute cleanup pass removes expired records and
unused older definitions in batches. The active baseline survives history
expiry. Deleting the monitor removes all related records.

## Verification

Run `go build ./...`, `go vet ./...`, `go test ./...` and `go test -race ./...`.
Set TEST_DATABASE_URL to a disposable loopback PostgreSQL URL and
CHROMIUM_EXECUTABLE_PATH to a Chromium binary for integration coverage.
Tests create isolated schemas and use injected responses and loopback fixtures.
Set WATCHTOWER_SCREENSHOTS to an existing directory to capture browser views.
Build Dockerfile and Dockerfile.dev for runtime and Air respectively.

## Collections connection

A saved monitor can append one selected value per eligible **Run now** to an
existing collection owned by the same signed UUID. Choose every success, changed
(requires Compare) or matched (requires a condition), then approve stable target
field mappings in Collections. Inbox policy remains independent. Draft tests,
failed/cancelled/superseded observations and replayed request IDs never create a
new event. Connected monitors use Manual frequency. Disconnect before
scheduling, or choose Manual before pairing.

Set both `COLLECTIONS_ORIGIN`/`--collections-origin` (the public browser origin)
and `COLLECTIONS_INGEST_ORIGIN`/`--collections-ingest-origin` (the operator-fixed
private origin), or leave both unset. The private client is separate from the
public-source fetcher: no environment proxy, redirects, forwarded browser
identity or user-configurable destination. Source HTTPS restrictions are unchanged.
Parent Compose supplies `http://collections.localhost:${LOCAL_PORT}` and
`http://collections:8082`; Swarm remains opt-in until both images are published.

Pairing uses full-page browser navigation and fresh signed requests in both apps.
Fragments are erased immediately and posted to the same origin; refreshing or
losing a login handoff requires restarting from the monitor. A ten-minute pending
row holds independent random state/verifier and the unchanged monitor revision,
version, name and trigger. Redemption claims once across replicas. No Gateway
assertion is forwarded, persisted or extended. The resulting per-connection secret
is recoverable only in Watchtower's private database and never enters ordinary
monitor/run DTOs, logs, metrics or browser storage. Collections stores its digest.

Migration 2 adds pairings, connections and delivery rows; migration 3 retains bounded field-error codes. Local persistence
precedes remote activation; ambiguous activation offers **Finish connection** on
a later signed request. A lost exchange response consumes its code and needs a
fresh pairing; the unused grant expires. Monitor definition/name edits suspend
delivery and require mapping review. Reconnection never reroutes queued events.

Observation completion atomically saves the baseline, inbox and an eligible
serialized event using the database finish time and raw pipeline Output. It binds
the connection revision/grant recorded at run claim. The owner queue holds at
most 8 MiB; capacity failure records `queue_full` while the observation remains
successful. Payloads expire with retained run history, clear-history and retention
cleanup. Terminal outcomes clear their payload. Disconnect/replacement discards
pending retries, and the interface explains that irreversible loss.

After commit the signed run handler claims one delivery with a fifteen-second
lease and a three-second HTTP budget. It skips work when the handler has too
little time left. **Retry delivery** requires a new signed owner request and
current revision, uses identical bytes/event ID, and performs no feed fetch,
baseline update or notification. A lost response/process death remains retryable
after lease expiry. Delivery status is separate from observation success.
Collections' receipts survive 24-hour ordinary receipt cleanup and record deletion,
so replay never recreates a deleted record.

Monitor pause prevents new claims; an in-flight call may commit. Disconnect first
blocks local claims, then requests private revocation. Outage leaves revocation
pending with a Collections management link. A later generic 401 cannot prove
revocation: check Collections and explicitly confirm local removal. A connected
monitor cannot be deleted before completed disconnect or that explicit removal.
Logout preserves connections. Collection delivery and retry require a signed request.
A disabled account cannot start a signed manual run/retry, but its bearer channel
cannot independently check Gateway status. Use Collections revocation when immediate
receiver-side disablement is needed.

Private HTTP requires trusted hosts, discovery, proxy and network path. An observer
can copy the durable bearer secret until revoked; an active intermediary can
change measurements or acknowledgements. Docker membership alone authenticates
nothing, and deduplication only protects retries. This is a custom S256 flow,
not OAuth compliance. Verified private TLS is the transport upgrade path.

Protect full database backups as secrets. Roll out disabled compatible binaries
and migrations first, enable Collections before Watchtower, and confirm registry
consistency across replicas. Disable sending before the receiver. Revoke and
reconnect after compromise. After restore keep ingestion off, invalidate restored
Collections grants/codes, discard stale Watchtower pairings, secrets and queued
payloads, and reconnect before resuming. Do not drop user records for rollback.
See the parent `docs/plans/watchtower-collections.md`.

## Custom inbox text

Enter up to 500 characters under **Compare and notify**. For example,
`{monitor} released {value}` displays the monitor name and selected JSON
(strings without quotes, truncated after 256 characters). Substitution is
literal and single-pass. Blank text uses the reader's localized default.
The rendered message stays in the inbox even after clearing run history.
Editing this step resets comparison and requires review of any connected
Collections mapping. Apply migration 6 and update all replicas before using
custom messages so older workers cannot omit the text.

## Telegram

After migration 8 and private Gateway setup, enable Telegram on both replicas.
Migration 8 restores per-bot polling offsets and the test message index for
installations that ran the early version of migration 7.
Administrators open the **Bot settings** tab (`/admin/telegram`) to register
a dedicated bot or rotate its token. Watchtower stores the token encrypted
in PostgreSQL and applies changes immediately across replicas. Keep the
token out of deployment files.

Choose **Connect Telegram** beside the Inbox title. Open the private chat,
press Start and enter the six-digit code in Watchtower. Open **Telegram
connected** to send a test message or disconnect. Enable **Send to Telegram**
for each saved monitor. Name and pipeline edits clear consent. You can also
disconnect by sending /stop to the bot.

The inbox keeps the original message. Telegram retries can produce duplicates
after a timeout. Each user can have up to 100 pending notifications, which
expire after 24 hours. Deleting an inbox item cancels its pending delivery.

Disable Telegram on both replicas before rollback or restore. After a restore,
clear `telegram_jobs`, `telegram_pending`, `telegram_links` and `telegram_status`
in one transaction before restarting workers. Reverify the bot and ask users
to reconnect and opt in again.
