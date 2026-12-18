# Telegram notifications for Watchtower

Proposal for one dedicated Razzie Cloud bot per installation. The inbox remains
authoritative. Connecting a chat and opting a monitor into delivery are separate
choices. Existing monitors start with Telegram off.

## Administrator setup

An administrator creates a bot with BotFather and pastes its token into
Watchtower settings. Require a verified Gateway administrator assertion,
same-origin JSON POST and a configuration revision. Validate with
[getMe](https://core.telegram.org/bots/api#getme) before replacing anything.
Show only the verified bot username, health and last change time. Once enabled,
all signed-in users see **Connect Telegram** in Inbox settings.

Keep the singleton bot ID, username, revision and encrypted token in PostgreSQL.
Mount a separate encryption key on both replicas via an operator secret.
Keep tokens out of responses, telemetry, browser storage and logs, including
HTTP error URLs. Use a dedicated HTTPS client fixed to api.telegram.org with
timeouts and redirects and environment proxies disabled. Require the private
Gateway eligibility service even when scheduling is off.

## Register a private chat

1. A signed user chooses **Connect Telegram**. Store a digest of a random
   32-byte base64url nonce with the owner UUID, bot revision and ten-minute
   expiry. Replace any previous pending attempt. Open a
   [Telegram start link](https://core.telegram.org/bots/features#deep-linking)
   with that nonce as the start parameter. Offer a copyable command on mobile.
2. The user presses **Start** in the bot's private chat. A bare start explains
   how to begin from Watchtower. Ignore groups, forwarded commands and bots.
   Atomically consume the pending nonce once and associate the numeric sender
   and chat IDs with the pending attempt. Send a short random confirmation code
   only to this chat. Store its digest and limit confirmation to five attempts.
3. The original signed owner enters that code in Watchtower before expiry.
   Lock the attempt and verify owner, expiry and bot revision. Enforce unique
   owner and unique Telegram account per bot. Never transfer an existing link.
   A leaked link alone cannot authorize delivery. Delete pending secrets.
4. Offer **Send test message**, then a Telegram switch beside each inbox rule.
   Explain that monitor names and rendered text, including selected values,
   leave Razzie Cloud and Telegram copies can survive local deletion. Capture
   the user's language for default text. Require renewed consent on message
   edits. Disconnect in settings or send /stop from the linked private chat
   to remove the binding, opt-ins and queued work. Already sent or in-flight
   messages may remain.

## Processing and failure handling

Use [getUpdates](https://core.telegram.org/bots/api#getupdates) with one
PostgreSQL advisory lock holder on a dedicated connection. No public webhook
is needed. Reject bot configurations with existing webhooks. Persist the next
offset with each processed batch and deduplicate update IDs per bot. Queue
registration replies transactionally with short expiry and encrypted codes.
Never hold a transaction across HTTP. A second replica takes over on lock loss.

Insert one outbox row per inbox item and binding generation in the observation
completion transaction for opted-in matches. Reference the saved message.
Drafts, retries of the same run and historical items produce no extra work.
Cap pending notifications at 100 per user and expire after 24 hours. Display
overflow and delivery failures separately from observation status. Cascade
inbox deletion to unsent work. Claim with short leases and SKIP LOCKED.
Before each send recheck Gateway eligibility, active binding, monitor consent,
pause state and bot revision. Defer on eligibility outage and discard on denial.

Use [sendMessage](https://core.telegram.org/bots/api#sendmessage) with bounded
plain text and link previews off. Never include source URLs or assertions.
Rate limit globally and per chat. Respect retry_after on 429 and use bounded
backoff with jitter for transient failures. An ambiguous timeout can duplicate
a message. Disable blocked chats on 403 and suspend the integration on invalid
credentials. Record only coarse outcomes and queue age.

## Rollout and acceptance

Ship schema and disabled workers first. Verify both replicas have secrets and
eligibility access before activation. Rotating a token for the same bot cancels
pending registrations and old jobs. Changing bot identity or removing configuration
requires explicit confirmation and clears bindings and consent. After a restore
keep workers disabled until stale registrations and jobs are discarded and
users reconnect. Disable workers before rollback.

Test with a fake Bot API and two replicas. Cover unauthorized settings access,
token redaction, expired and replayed links, wrong-owner codes, concurrent
binding, poller failover, account disablement, deletion during retries, rate
limits, blocked bots and rotation. Verify English and Hungarian enrollment,
consent and disconnect flows, then smoke-test with a dedicated staging bot.
