# Manual Collections ingestion verification

Verified locally on 17 December 2026. Source remains in the independent local
repository; no commits, publication, pushing, tags or deployment were performed.
The parent already had unfinished platform integration work, which was retained.

## Checks

- Build and vet passed. Full and race suites passed with PostgreSQL 17 in a
  dedicated temporary container on loopback and Chromium via Brave. No operational
  database, real account or public source was used. Tests create disposable schemas.
- Runtime and Air images built locally under ingestion validation tags.
- Pairing tests cover one-time claims, unchanged source binding, pending activation,
  explicit local disconnect and the fact that generic 401 cannot prove revocation.
  The private client has no environment proxy or redirects and bounds headers,
  response bytes, time and field-error machine codes.
- Delivery tests cover exact persisted bytes, response loss after receiver commit,
  retry across stores without another source request, concurrent claims, request-ID
  replay, every/changed/matched eligibility independent of inbox policy, draft and
  failed-source exclusion, queue-full outcomes, history deletion and definition
  suspension. Terminal payloads are cleared. Retained/leased deliveries have
  distinct UI states; field errors retain only bounded target IDs/generic codes.
- The parent's separate `tests/watchtower-collections` module passed under the race
  detector using real cross-origin navigation between signed loopback services and
  alternating independent database pools. It paired price/currency/UTC mappings,
  rejected an expired assertion, ran with a fresh assertion, committed an append
  while dropping its response, and retried without another fetch or duplicate row.
  Retry metadata is aged; tests do not wait a physical day.
- That browser test checked fragment cleanup, no credential in markup, cancellation,
  draft protection, missing/refreshed handoff recovery and CSP. Approval, monitor
  and Connections screens were captured in English/Hungarian, light/dark, at 320,
  390, 768 and 1440 pixels. Geometry checked control heights, frame overflow and
  account-icon alignment. Representative screenshots were visually inspected;
  the consent checkbox was moved before its text and field spacing corrected.
  Screenshots are local artifacts under `/tmp/watchtower-collections-screenshots`.
- Parent localization, startup/auth fixtures and ingestion interpolation checks
  passed. Default/storage-demo/broker-none Compose and custom LOCAL_PORT were
  checked. Swarm remained disabled by default; enabled/disabled custom DOMAIN
  interpolation and offline stack schema checks passed. Infra helper tests passed.

## Limits and release gates

Full Gateway SSO/callback/sign-out and generated Caddy routing against an operational
stack were not exercised. Production DNS/TLS, replica rollout, network confidentiality,
load and real backup/restore remain operational acceptance. The private mux boundary
and credential-free denial were tested directly with production handlers. Plain HTTP
is an explicitly accepted trusted-network limitation, not authenticated transport
or producer-process attestation. Source transport restrictions remain unchanged.

Publish/register the independent repositories and images before any parent pin or
rollout. Production enablement is separate and opt-in. Scheduling, autonomous retries,
receiver-side account eligibility and independent queue retention remain deferred.
Read the README and parent release handoff for staged enablement, manual revocation
and restore with ingestion off. Do not remove user data to roll back.
