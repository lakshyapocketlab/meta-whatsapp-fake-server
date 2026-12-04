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

## Quick start

```bash
docker run --rm -p 9090:9090 ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server
# or, from source (Go 1.27+)
go run .
```

Then change only the Graph base URL in the application under test:

```diff
- https://graph.facebook.com/v21.0/<PHONE_NUMBER_ID>/messages
+ http://localhost:9090/v21.0/<PHONE_NUMBER_ID>/messages
```

Any API version segment and any access token are accepted.

```bash
curl -s localhost:9090/v21.0/1234567890/messages \
  -H 'Authorization: Bearer test' -H 'Content-Type: application/json' \
  -d '{"messaging_product":"whatsapp","to":"15550001111","type":"text","text":{"body":"hi"}}'
# {"messaging_product":"whatsapp","contacts":[{"input":"15550001111","wa_id":"15550001111"}],"messages":[{"id":"wamid.…"}]}
```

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

Errors use Meta's envelope: `{"error":{"message","type","code","fbtrace_id"}}` (plus `error_subcode` where Meta sends one).

## Configuration

Every setting is a flag with an environment-variable fallback. A flag wins over the variable.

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

> **Security:** the control API has no authentication. Anyone who can reach it can change
> faults, reset state or start a webhook blast. Keep the server on a private network, or use
> `-control-on-graph=false` with `-control-addr 127.0.0.1:9091`.

Error kinds for `error_rates_pct`:

| Kind | Meaning |
|---|---|
| `130429` | Throughput rate limit hit |
| `131048` | Spam rate limit hit |
| `131056` | Too many messages to the same recipient (pair rate limit) |
| `131026` | Message undeliverable |
| `190` | Access token expired or invalid |
| `100` | Invalid parameter |
| `500`, `503` | Bare HTTP 500 / 503 |
| `hang` | Request is held open until the client gives up |
| `reset` | TCP connection is reset |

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

Changing conditions in the middle of a test:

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

Webhook blast, e.g. to load-test your webhook receiver:

```bash
curl -X POST localhost:9090/_control/webhooks/blast -d '{
  "count": 5000, "concurrency": 50, "kind": "mixed",
  "phone_number_id": "1234567890",
  "batch_size": 1, "invalid_signature_pct": 1, "duplicate_pct": 2
}'
```

`kind` is `status`, `message` or `mixed`. The response reports how many were sent, HTTP status
counts and latency.

Limits on one blast: `count` up to 1,000,000, `concurrency` up to 1,000 and `batch_size` up to
1,000. Larger values get a 400.

## Example load test

```bash
docker run --rm -p 9090:9090 \
  -e FAKE_META_LATENCY_MS=150 -e FAKE_META_JITTER_MS=150 \
  -e FAKE_META_ERROR_RATES_JSON='{"130429":1,"500":0.5}' \
  -e FAKE_META_WEBHOOK_URL=http://host.docker.internal:8080/webhooks/whatsapp \
  -e FAKE_META_APP_SECRET=test-app-secret -e FAKE_META_STATUS_CALLBACKS=true \
  ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server

# …run your load generator against your app…

curl -s localhost:9090/_control/stats | jq
```

A Docker Compose example is in [`examples/docker-compose.yml`](examples/docker-compose.yml).

## Deploying

The image is a static binary on a distroless base that runs as a non-root user. It listens on
one port and honours `PORT`, so it runs unchanged on most container platforms (Kubernetes,
Fly.io, Railway, Render, Cloud Run and others). Run it as a sibling service and set your app's
Graph base URL to the fake's internal address.

State is kept in memory, so run a single replica per test.

Built-in limits keep one misbehaving client from exhausting memory:

- Request bodies: 1 MiB, or 100 MiB for media uploads.
- Templates, media and upload sessions: the newest 10,000 of each are kept.
- Statistics: 10,000 phone numbers are tracked individually, and any beyond that share an
  `_overflow` entry. Each number tracks up to 1,000,000 distinct recipients.

`POST /_control/reset` frees everything.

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
