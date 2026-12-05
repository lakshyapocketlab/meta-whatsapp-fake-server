# meta-whatsapp-fake-server

[![ci](https://github.com/lakshyapocketlab/meta-whatsapp-fake-server/actions/workflows/ci.yml/badge.svg)](https://github.com/lakshyapocketlab/meta-whatsapp-fake-server/actions/workflows/ci.yml)
[![codeql](https://github.com/lakshyapocketlab/meta-whatsapp-fake-server/actions/workflows/codeql.yml/badge.svg)](https://github.com/lakshyapocketlab/meta-whatsapp-fake-server/actions/workflows/codeql.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/lakshyapocketlab/meta-whatsapp-fake-server/badge)](https://scorecard.dev/viewer/?uri=github.com/lakshyapocketlab/meta-whatsapp-fake-server)

A fake **WhatsApp Cloud API** (Meta Graph API) server for load testing and integration testing.

Point your application at it instead of `https://graph.facebook.com`. It answers the way Meta
does, with latency, rate limits and Meta error codes you can configure, and it can send signed
`sent → delivered → read` status webhooks back to your app.

No real messages are sent, no Meta account is needed, and nothing is billed.

- Single static Go binary, standard library only
- Docker image for `linux/amd64` and `linux/arm64`
- Fault settings can be changed at runtime, without a restart, while a load test is running
- Per-number statistics: throughput timeline, error codes, latency percentiles, duplicate sends

📖 Why we built it and how we use it:
[Your WhatsApp integration works. Will it survive peak hour? Here's how to load-test it](https://lakshyapocketlab.com/load-testing-whatsapp-cloud-api/)

## Contents

- [Why use it](#why-use-it)
- [Quick start](#quick-start)
- [How it works](#how-it-works)
- [Connecting your application](#connecting-your-application)
- [Faked Graph endpoints](#faked-graph-endpoints)
- [Configuration](#configuration)
- [Fault injection](#fault-injection)
- [Status webhooks](#status-webhooks)
- [Control API](#control-api)
- [Reading the statistics](#reading-the-statistics)
- [Recipes](#recipes)
- [Running a load test](#running-a-load-test)
- [Testing n8n, Make and AI bots](docs/n8n-make-ai-bots.md)
- [Deploying](#deploying) · [Hosting guide](docs/hosting.md)
- [Troubleshooting](#troubleshooting)
- [FAQ](#faq)
- [Limitations](#limitations)
- [Development](#development)

## Why use it

The real Cloud API is a poor place to test at scale:

- Every message costs money and goes to a real phone.
- Test numbers are limited, and new numbers start on a low messaging tier.
- You cannot make Meta return a `130429` rate-limit error, a `503` or a hung connection on
  demand, so the retry, backoff and queueing code paths that matter most in production are the
  ones you never exercise.
- Webhook traffic arrives when Meta decides, so you cannot test your webhook receiver at 5,000
  requests per second.

This server gives you all of that on `localhost`, in CI or next to a staging environment.

| | Real Cloud API | This server |
|---|---|---|
| Cost per message | Billed | Free |
| Needs a Meta app, WABA and number | Yes | No |
| Works offline and in CI | No | Yes |
| Rate limit (`130429`) on demand | No | Yes, at a set rate or percentage |
| `5xx`, hangs and connection resets on demand | No | Yes |
| Change conditions mid-test | No | Yes, over HTTP |
| Webhook load on demand | No | Yes, up to 1,000,000 per blast |
| Per-number throughput and latency report | No | Yes |

## Quick start

```bash
docker run --rm -p 9090:9090 ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server
# or, from source (Go 1.27+)
go run .
```

Send a message:

```bash
curl -s localhost:9090/v21.0/1234567890/messages \
  -H 'Authorization: Bearer test' -H 'Content-Type: application/json' \
  -d '{"messaging_product":"whatsapp","to":"15550001111","type":"text","text":{"body":"hi"}}'
# {"messaging_product":"whatsapp","contacts":[{"input":"15550001111","wa_id":"15550001111"}],"messages":[{"id":"wamid.…"}]}
```

See what happened:

```bash
curl -s localhost:9090/_control/stats | jq .global
```

Image tags: `latest`, each release version (for example `0.1.0`) and `0.1`. Pin a version for
repeatable tests.

## How it works

```
 load generator ──► your app ──── Graph calls ────► fake server ──┐
                       ▲          (base URL swapped)    │         │ stats, config,
                       │                                │         │ reset, blast
                       └──── signed status webhooks ◄───┘         │
                                                       you ──► /_control/*
```

For each `POST /{version}/{phone_number_id}/messages` the server:

1. Checks `Authorization` (only when `-require-auth` is on) and validates the JSON body.
2. Waits for the configured latency (fixed + random jitter, optionally per number).
3. Applies the per-number throughput limit (`130429` when exceeded).
4. Applies the daily unique-recipient cap, if enabled (`131049` when exceeded).
5. Rolls the configured error percentages and injects one if it hits.
6. Otherwise returns Meta's success response with a new `wamid`, and, if status callbacks are
   on, schedules `sent`, `delivered` and `read` webhooks.

Every request, success or failure, is recorded in the statistics.

## Connecting your application

Change only the Graph base URL. Keep the API version, paths and request bodies as they are.

```diff
- https://graph.facebook.com/v21.0/<PHONE_NUMBER_ID>/messages
+ http://localhost:9090/v21.0/<PHONE_NUMBER_ID>/messages
```

Any API version segment and any access token are accepted. Most applications already keep the
base URL in one place; make it an environment variable if it is not:

```bash
# your app's environment
GRAPH_API_BASE_URL=http://localhost:9090      # production: https://graph.facebook.com
```

Examples of the one-line change in common clients:

```js
// Node.js (fetch / axios)
const GRAPH = process.env.GRAPH_API_BASE_URL ?? "https://graph.facebook.com";
await fetch(`${GRAPH}/v21.0/${phoneNumberId}/messages`, { method: "POST", headers, body });
```

```python
# Python (requests / httpx)
GRAPH = os.getenv("GRAPH_API_BASE_URL", "https://graph.facebook.com")
httpx.post(f"{GRAPH}/v21.0/{phone_number_id}/messages", headers=headers, json=payload)
```

```go
// Go
base := cmp.Or(os.Getenv("GRAPH_API_BASE_URL"), "https://graph.facebook.com")
req, _ := http.NewRequest("POST", base+"/v21.0/"+phoneNumberID+"/messages", body)
```

If your app runs in Docker next to the fake, use the service name, for example
`http://meta-fake:9090`. From a container to a fake on the host, use
`http://host.docker.internal:9090`.

## Faked Graph endpoints

| Method & path | Behaviour |
|---|---|
| `POST /{v}/{phone_number_id}/messages` | Meta's send response with a fresh `wamid.…`; validates the body; subject to fault injection |
| `POST /{v}/{phone_number_id}/media` | Returns a media id |
| `POST /{v}/{app_id}/uploads`, `POST /{v}/{upload_id}` | Resumable upload session and upload |
| `GET /{v}/{id}` | Phone number, WABA, template or media node, based on `fields` and known ids |
| `POST /{v}/{id}/register`, `/deregister`, `/subscribed_apps`, `/smb_app_data` | `{"success": true}` |
| `POST /{v}/{id}/request_code`, `/verify_code` | `{"success": true}` |
| `GET`, `POST`, `DELETE /{v}/{waba_id}/message_templates` | Kept in memory; new templates start as `PENDING` |
| `POST /{v}/{template_id}` | Template edit |
| `GET /{v}/oauth/access_token` | A fake token |
| anything else | Meta-style 404 error, counted in stats |

Errors use Meta's envelope, so your existing error parsing works unchanged:

```json
{"error":{"message":"(#130429) Rate limit hit: message throughput exceeded","type":"OAuthException","code":130429,"fbtrace_id":"A…"}}
```

`error_subcode` is added where Meta sends one.

## Configuration

Every setting is a flag with an environment-variable fallback. A flag wins over the variable.
Fault settings set at startup can be changed later through `POST /_control/config`.

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `-graph-addr` | `FAKE_META_GRAPH_ADDR` (or `PORT`) | `:9090` | Listen address for the Graph API and the control routes |
| `-control-addr` | `FAKE_META_CONTROL_ADDR` | empty | Optional second listener for the control routes only, e.g. on a private address |
| `-control-on-graph` | `FAKE_META_CONTROL_ON_GRAPH` | `true` | Also serve `/_control/*` on `-graph-addr`. Set `false` together with `-control-addr` to keep the control API off the port your app uses |
| `-latency-ms` | `FAKE_META_LATENCY_MS` | `0` | Fixed latency added to every Graph call |
| `-jitter-ms` | `FAKE_META_JITTER_MS` | `0` | Extra random latency, 0 up to this value |
| `-throughput-per-second` | `FAKE_META_THROUGHPUT_PER_SECOND` | `80` | Max messages per second per `phone_number_id` (sliding 1 s window); above it returns `130429`. `0` means unlimited |
| `-error-rates-json` | `FAKE_META_ERROR_RATES_JSON` | empty | Percentage (0–100) of sends that fail with each error kind, e.g. `{"130429":1.5,"500":0.5}` |
| `-daily-cap-enabled` | `FAKE_META_DAILY_CAP_ENABLED` | `false` | Enforce a daily limit on unique recipients per number (Meta's messaging tier) |
| `-daily-cap` | `FAKE_META_DAILY_CAP` | `250` | Unique recipients per number per UTC day when the cap is enabled (error `131049`) |
| `-require-auth` | `FAKE_META_REQUIRE_AUTH` | `false` | Reject Graph calls without `Authorization: Bearer …` (error `190`) |
| `-webhook-url` | `FAKE_META_WEBHOOK_URL` | empty | Your app's webhook URL. Empty disables webhooks |
| `-app-secret` | `FAKE_META_APP_SECRET` | empty | The app secret your app checks; signs `X-Hub-Signature-256` |
| `-status-callbacks` | `FAKE_META_STATUS_CALLBACKS` | `false` | After each successful send, POST `sent`, `delivered` and `read` statuses |
| `-status-sent-delay-ms` | `FAKE_META_STATUS_SENT_DELAY_MS` | `200` | Delay before `sent` |
| `-status-delivered-delay-ms` | `FAKE_META_STATUS_DELIVERED_DELAY_MS` | `1500` | Delay before `delivered` |
| `-status-read-delay-ms` | `FAKE_META_STATUS_READ_DELAY_MS` | `4000` | Delay before `read` |

Example with flags:

```bash
go run . -latency-ms 150 -jitter-ms 100 -throughput-per-second 80 \
  -error-rates-json '{"130429":1,"500":0.5}' \
  -webhook-url http://localhost:8080/webhooks/whatsapp -app-secret test-app-secret \
  -status-callbacks
```

> **Security:** the control API has no authentication. Anyone who can reach it can change
> faults, reset state or start a webhook blast. Keep the server on a private network, or use
> `-control-on-graph=false` with `-control-addr 127.0.0.1:9091`.

## Fault injection

### Latency

`latency.fixed_ms` is added to every Graph call, plus a random `0..jitter_ms`. Use
`per_number_latency` to make one number slow while the others stay fast, which is how you find
head-of-line blocking in a shared queue:

```json
{"latency": {"fixed_ms": 100, "jitter_ms": 50},
 "per_number_latency": {"1234567890": {"fixed_ms": 3000, "jitter_ms": 0}}}
```

### Throughput limit

Meta allows about 80 messages per second per business phone number by default. The server
counts sends per `phone_number_id` over a sliding one-second window and returns `130429` above
`throughput_per_second`. Set it to `0` to turn the limit off and measure your app's raw
ceiling.

### Daily unique-recipient cap

Meta limits how many unique users a number can start conversations with in 24 hours (the
messaging tier). With `daily_recipient_cap_enabled`, new recipients beyond
`daily_recipient_cap` in the current UTC day get `131049`. Repeat recipients still succeed.

### Random errors

`error_rates_pct` maps an error kind to the percentage of sends that should fail with it. The
percentages are independent and checked after the throughput and daily caps.

| Kind | HTTP | Meaning | What your app should usually do |
|---|---|---|---|
| `130429` | 400 | Throughput rate limit hit | Back off, retry later |
| `131048` | 400 | Spam rate limit hit | Slow down for that number |
| `131056` | 400 | Too many messages to the same recipient (pair rate limit) | Delay that recipient |
| `131026` | 400 | Message undeliverable | Do not retry; mark failed |
| `190` | 401 | Access token expired or invalid | Refresh the token or alert |
| `100` | 400 | Invalid parameter | Do not retry; fix the request |
| `500`, `503` | 500 / 503 | Server error (Meta envelope, `code` 2) | Retry with backoff |
| `hang` | — | Request is held open until the client gives up | Your client timeout must fire |
| `reset` | — | TCP connection is reset | Retry; check you do not double-send |

`hang` and `reset` are the ones most apps get wrong: a missing client timeout turns `hang` into
a stuck worker, and a blind retry after `reset` can send the same message twice. The
`duplicate_wamidless_retries` statistic shows the second problem directly.

## Status webhooks

Set `-webhook-url`, `-app-secret` and `-status-callbacks`. After every successful send the
server POSTs three Meta-shaped `statuses` webhooks to your app: `sent`, `delivered` and `read`,
each carrying the same `wamid` it returned. Delays are measured from the send, not chained.

Each request carries `X-Hub-Signature-256: sha256=<hex(HMAC-SHA256(body, app_secret))>`,
exactly like Meta, so your signature check runs as it does in production. Payloads use
`object: "whatsapp_business_account"` and put the phone number id in
`entry[].changes[].value.metadata.phone_number_id`.

## Control API

The control routes are served on the Graph port. They are also served on `-control-addr` when
you set it.

| Method & path | Purpose |
|---|---|
| `GET /healthz` | Liveness check |
| `GET /_control/stats` | Totals, per-number counts, errors by code, throughput timeline, latency percentiles, duplicate sends |
| `POST /_control/reset` | Clears counters, rate-limit windows and stored state |
| `GET /_control/config` | Current fault configuration |
| `POST /_control/config` | Partial update: only the fields you send change |
| `POST /_control/webhooks/blast` | Sends a batch of webhooks at your app (needs `-webhook-url`) |

### Changing conditions in the middle of a test

```bash
curl -X POST localhost:9090/_control/config -d '{
  "latency": {"fixed_ms": 300, "jitter_ms": 200},
  "per_number_latency": {"1234567890": {"fixed_ms": 2000, "jitter_ms": 0}},
  "throughput_per_second": 20,
  "error_rates_pct": {"130429": 5, "hang": 0.1},
  "daily_recipient_cap_enabled": true,
  "daily_recipient_cap": 1000
}'
```

Config fields: `latency` (`fixed_ms`, `jitter_ms`), `per_number_latency`,
`throughput_per_second`, `error_rates_pct`, `daily_recipient_cap_enabled`,
`daily_recipient_cap`. To clear all errors, send `{"error_rates_pct": {}}`.

### Webhook blast

Load-test your webhook receiver on its own, independent of sends:

```bash
curl -X POST localhost:9090/_control/webhooks/blast -d '{
  "count": 5000, "concurrency": 50, "kind": "mixed",
  "phone_number_id": "1234567890",
  "batch_size": 1, "invalid_signature_pct": 1, "duplicate_pct": 2
}'
```

| Field | Meaning |
|---|---|
| `count` | Number of webhook requests (max 1,000,000) |
| `concurrency` | Parallel senders (max 1,000) |
| `kind` | `status`, `message` (inbound user messages) or `mixed` |
| `phone_number_id` | Value put in `metadata.phone_number_id` |
| `wamids` | Optional list of real `wamid`s for status updates, e.g. ones your app stored |
| `batch_size` | Events per request, like Meta's batched deliveries (max 1,000) |
| `invalid_signature_pct` | Percentage sent with a wrong signature; your app should reject them |
| `duplicate_pct` | Percentage re-sent as exact duplicates; your app should be idempotent |

The response reports `sent`, `counts_by_http_status` (e.g. `{"200":4950,"401":50}`, plus
`transport_error` for failed connections) and `latency` percentiles of your receiver.

## Reading the statistics

`GET /_control/stats` returns a `global` block and one block per `phone_number_id`:

```json
{
  "global": {
    "total_requests": 120431,
    "successes": 118012,
    "errors_by_code": {"130429": 1802, "500": 601, "hang": 16},
    "max_observed_msgs_per_second": 81,
    "timeline_last_600s": [{"unix_sec": 1764950400, "count": 80}],
    "distinct_recipients": 50000,
    "distinct_recipients_by_day": {"2026-12-05": 50000},
    "duplicate_wamidless_retries": 12,
    "latency": {"p50_ms": 151.2, "p95_ms": 241.7, "p99_ms": 249.3}
  },
  "phone_numbers": {
    "1234567890": {"total_requests": 60210, "successes": 59001, "errors_by_code": {"130429": 900}}
  }
}
```

What to look for:

- **`max_observed_msgs_per_second` vs your limit.** Above the configured throughput means your
  app is not pacing per number; far below means it is leaving capacity unused.
- **`timeline_last_600s`.** A flat line at the limit is healthy pacing. A saw-tooth means bursts
  followed by backoff.
- **`errors_by_code["130429"]`.** With the limit on and no random `130429`, this should be near
  zero if your app paces itself.
- **`duplicate_wamidless_retries`.** The same `(number, recipient, body)` sent again within 60
  seconds. Non-zero after `reset` or `hang` faults usually means a user got a message twice.
- **Per-number blocks.** Uneven `successes` across numbers can mean one tenant is starving the
  others.

Reset between runs with `POST /_control/reset`.

## Recipes

**Smoke test in CI.** Run the image as a service, run your integration tests, then assert on
`/_control/stats`, for example that `successes` equals the number of messages your test sent.

**Prove your backoff works.** Set `throughput_per_second` to 20, push 200 messages per second
through your app, and check that `max_observed_msgs_per_second` settles near 20 and that every
message eventually succeeds.

**Find a missing timeout.** Set `{"error_rates_pct": {"hang": 2}}` and watch your worker count
or queue depth. If throughput drops to zero over time, a client is waiting forever.

**Test idempotency.** Set `{"error_rates_pct": {"reset": 2}}` and check
`duplicate_wamidless_retries`. Then blast webhooks with `duplicate_pct: 5` and confirm your
database has no duplicate status rows.

**Simulate a Meta incident mid-test.** Start healthy, then halfway through post
`{"error_rates_pct": {"503": 30}, "latency": {"fixed_ms": 2000}}`, then clear it. Measure how
long your queue takes to drain.

**Fairness across tenants.** Send from many `phone_number_id`s at once with one made slow via
`per_number_latency`. Check that the fast numbers keep their throughput.

## Running a load test

Use any load generator against **your app** (not the fake). A minimal [k6](https://k6.io)
script:

```js
// load.js — k6 run load.js
import http from "k6/http";
export const options = { scenarios: { send: {
  executor: "constant-arrival-rate", rate: 200, timeUnit: "1s",
  duration: "5m", preAllocatedVUs: 200 } } };
export default function () {
  http.post("http://localhost:8080/your/send/endpoint", JSON.stringify({
    to: `1555${Math.floor(Math.random() * 1e7)}`, text: "load test" }),
    { headers: { "Content-Type": "application/json" } });
}
```

A full run:

```bash
docker run -d --name meta-fake -p 9090:9090 \
  -e FAKE_META_LATENCY_MS=150 -e FAKE_META_JITTER_MS=150 \
  -e FAKE_META_ERROR_RATES_JSON='{"130429":1,"500":0.5}' \
  -e FAKE_META_WEBHOOK_URL=http://host.docker.internal:8080/webhooks/whatsapp \
  -e FAKE_META_APP_SECRET=test-app-secret -e FAKE_META_STATUS_CALLBACKS=true \
  ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server

curl -s -X POST localhost:9090/_control/reset
k6 run load.js
curl -s localhost:9090/_control/stats | jq .global
```

A Docker Compose example is in [`examples/docker-compose.yml`](examples/docker-compose.yml).

Testing a WhatsApp bot built in **n8n**, **Make** or your own AI agent? See
[docs/n8n-make-ai-bots.md](docs/n8n-make-ai-bots.md): campaign reply spikes, duplicate
webhooks and Meta throttling, step by step.

## Deploying

The image is a static binary on a distroless base that runs as a non-root user. It listens on
one port and honours `PORT`, so it runs unchanged on most container platforms (Kubernetes,
Fly.io, Railway, Render, Cloud Run and others). Run it as a sibling service and set your app's
Graph base URL to the fake's internal address.

State is kept in memory, so run a single replica per test.

Step-by-step guides for a laptop tunnel, Render, Cloud Run, Hugging Face Spaces and any Docker
host, and why serverless platforms like Vercel cannot run it, are in
[docs/hosting.md](docs/hosting.md).

To keep the control API away from anything public:

```bash
docker run -p 9090:9090 -p 127.0.0.1:9091:9091 \
  -e FAKE_META_CONTROL_ON_GRAPH=false -e FAKE_META_CONTROL_ADDR=:9091 \
  ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server
```

Built-in limits keep one misbehaving client from exhausting memory:

- Request bodies: 1 MiB, or 100 MiB for media uploads.
- Templates, media and upload sessions: the newest 10,000 of each are kept.
- Statistics: 10,000 phone numbers are tracked individually, and any beyond that share an
  `_overflow` entry. Each number tracks up to 1,000,000 distinct recipients.

`POST /_control/reset` frees everything.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| Your app still reaches Meta | The base URL is hard-coded somewhere else, e.g. media or template calls |
| `connection refused` from a container | Use the service name or `host.docker.internal`, not `localhost` |
| Every send returns `130429` | `throughput_per_second` is lower than your test rate; raise it or set `0` |
| Every send returns `190` | `-require-auth` is on and your app sends no `Authorization: Bearer` header |
| Webhooks get `401`/`403` from your app | `-app-secret` differs from the secret your app verifies with |
| No webhooks arrive | `-webhook-url` is empty, unreachable from the fake, or `-status-callbacks` is off |
| `/_control/stats` returns 404 | `-control-on-graph=false`; use the `-control-addr` port |
| Blast returns 400 | `count`, `concurrency` or `batch_size` is above its limit |

## FAQ

**Is this an official Meta tool?** No. It is not affiliated with Meta.

**Does it replace Meta's own load test?** No. Use it to test your system's behaviour under
load and faults, cheaply and repeatably. Use Meta's tools to confirm real delivery.

**Can I use it for the On-Premises API?** No. It imitates the Cloud API (Graph API) only.

**Does it check template names or variables?** No. Any template message that is valid JSON is
accepted.

**Can several apps share one instance?** Yes. Statistics are split by `phone_number_id`. Reset
clears everything, though, so give parallel test runs their own instance.

## Limitations

- It imitates the request and response shapes of the endpoints above. It does not validate
  template content against approved templates, and it does not imitate Meta's pricing or
  conversation windows.
- Data is lost on restart.

## Development

```bash
go vet ./...
go test -race ./...
docker build -t meta-whatsapp-fake-server .
```

Contributions are welcome. Please open an issue or a pull request.

## Security

Please report vulnerabilities privately through
[GitHub security advisories](https://github.com/lakshyapocketlab/meta-whatsapp-fake-server/security/advisories/new) rather than a public issue.
Releases are built by GitHub Actions; each image carries an SBOM and build provenance.

## License

[MIT](LICENSE). This project is not affiliated with, endorsed by or sponsored by Meta Platforms,
Inc. "WhatsApp" and "Meta" are trademarks of their respective owners.
