# Testing n8n, Make and AI bots

A WhatsApp bot built in n8n, Make or your own AI agent usually works like this:

```
customer message ─► Meta webhook ─► your workflow / AI bot ─► Graph API reply
```

It works for one test message. The questions that matter come with volume:

- A marketing campaign goes out to 20,000 people. Every message produces `sent`, `delivered`
  and `read` webhooks, and hundreds of replies come back within minutes. Does your workflow
  keep up, or does it queue, time out or drop events?
- Your AI bot calls an LLM for every reply. What happens when 200 people write at once? Do you
  hit the LLM provider's rate limit, your own budget, or Meta's 80 messages per second per number?
- Meta sends the same webhook twice. Does the bot answer twice?
- Meta is slow or returns `130429`. Does the reply get retried, lost or sent twice?

The fake server lets you answer these without a campaign, a real number or real customers.

## What the fake server does here

- **Inbound load:** `POST /_control/webhooks/blast` with `"kind": "message"` sends Meta-shaped
  customer messages to your webhook URL, as many as you want, at the concurrency you choose.
  `"kind": "status"` sends delivery statuses; `"mixed"` sends both, like a real campaign.
- **Outbound replies:** point your workflow's reply call at the fake instead of
  `graph.facebook.com`. It accepts the reply, returns a `wamid`, and applies the throughput limit,
  errors and latency you configure.
- **Report:** `/_control/stats` shows how many replies your bot sent, how fast, and which errors it
  hit. The blast response shows your webhook's status codes and p50/p95/p99 latency.

## Before you start

> **Cost and fair use.** n8n Cloud counts workflow executions and Make counts operations against
> your plan. A 10,000-webhook blast is 10,000 executions. Run big tests against a
> **self-hosted** n8n (Docker) or a separate test scenario, start with a small `count`, and
> check the provider's terms before load-testing their hosted service. Your LLM provider bills
> every call your bot makes, so use a cheap model or a stub for large runs.

## n8n

### 1. Receive webhooks with a Webhook node

n8n's **WhatsApp Trigger** node registers itself with Meta, so it cannot receive from the fake.
For testing, start the workflow with a plain **Webhook** node instead:

- HTTP method: `POST`
- Path: e.g. `whatsapp-test`
- Respond: **Immediately** (Meta expects a fast `200`; do the slow work after responding)

The payload is the same shape Meta sends: the message is at
`body.entry[0].changes[0].value.messages[0]`, statuses at `...value.statuses[0]`. If your real
workflow uses the WhatsApp Trigger, copy it and swap only the trigger.

### 2. Send replies with an HTTP Request node

n8n's **WhatsApp Business Cloud** node always calls `graph.facebook.com`. To reply through the
fake, use an **HTTP Request** node:

- Method: `POST`
- URL: `{{ $env.GRAPH_BASE_URL }}/v21.0/<PHONE_NUMBER_ID>/messages`
  (set `GRAPH_BASE_URL` to the fake for tests and `https://graph.facebook.com` for production)
- Header: `Authorization: Bearer <any token>` (or your real token in production)
- JSON body:

  ```json
  {
    "messaging_product": "whatsapp",
    "to": "{{ $json.body.entry[0].changes[0].value.messages[0].from }}",
    "type": "text",
    "text": { "body": "{{ $json.reply }}" }
  }
  ```

Using HTTP Request in production too keeps test and production workflows identical.

### 3. Run the test

```bash
# n8n self-hosted on your machine
docker run -d --name n8n -p 5678:5678 docker.n8n.io/n8nio/n8n

# fake server, sending webhooks to n8n
docker run -d --name meta-fake -p 9090:9090 \
  -e FAKE_META_WEBHOOK_URL=http://host.docker.internal:5678/webhook/whatsapp-test \
  ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server

# 500 customer messages, 20 at a time
curl -s -X POST localhost:9090/_control/webhooks/blast -d '{
  "count": 500, "concurrency": 20, "kind": "message",
  "phone_number_id": "1234567890", "duplicate_pct": 2
}' | jq

# what did the bot send back?
curl -s localhost:9090/_control/stats | jq .global
```

Activate the workflow first (the production webhook URL is `/webhook/…`; the test URL
`/webhook-test/…` only accepts one call at a time).

## Make

1. **Receive:** start the scenario with **Webhooks → Custom webhook** instead of the WhatsApp
   Business Cloud "Watch Events" trigger, and copy its URL into `FAKE_META_WEBHOOK_URL`.
2. **Reply:** use **HTTP → Make a request** instead of the WhatsApp module, with the same URL,
   header and JSON body as the n8n example above.
3. **Expose the fake** if Make must call it for replies: Make runs in the cloud, so it cannot
   reach `localhost`. Use a tunnel or a host from [hosting.md](hosting.md).
4. Start with a small blast. Every webhook is at least one Make operation.

## Your own AI bot or webhook service

Nothing special: set your webhook URL and app secret on the fake, and your Graph base URL to the
fake.

```bash
docker run -p 9090:9090 \
  -e FAKE_META_WEBHOOK_URL=https://your-bot.example.com/webhooks/whatsapp \
  -e FAKE_META_APP_SECRET=test-app-secret \
  -e FAKE_META_REQUIRE_AUTH=true \
  ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server
```

Then blast with `"invalid_signature_pct": 1` to confirm your bot rejects unsigned requests.

## Experiments worth running

| Experiment | How | Healthy result |
|---|---|---|
| Campaign reply spike | Blast 2,000 `message` webhooks at concurrency 50 | Webhook p95 stays low; every message gets one reply in stats |
| Duplicate webhooks | Blast with `duplicate_pct: 5` | Replies in stats ≈ unique messages, not total webhooks |
| Meta throttling | `POST /_control/config` `{"throughput_per_second": 10}` | Bot backs off; no replies lost |
| Meta errors | `{"error_rates_pct": {"503": 10}}` | Failed replies are retried once, not dropped or doubled |
| Slow Meta | `{"latency": {"fixed_ms": 3000}}` | Workflow does not time out or pile up executions |
| Status flood | Blast 10,000 `status` webhooks | Statuses stored once each; workflow stays responsive |
| Forged requests | Blast with `invalid_signature_pct: 5` | Exactly those requests are rejected |

Reset between runs with `POST /_control/reset`.
