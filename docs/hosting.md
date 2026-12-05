# Hosting the fake server

The server is one container that listens on one port (`PORT` is honoured) and keeps all state in
memory. Anything that can run a Docker image as a long-running process can host it.

**Where should it run?**

| Your app or automation runs… | Run the fake… |
|---|---|
| On your laptop | Locally with Docker. Nothing to host. |
| In Docker Compose / Kubernetes | As a sibling service, addressed by service name |
| In CI | As a CI service container |
| On a hosted platform (n8n Cloud, Make, a cloud VM) | On a public URL: a tunnel from your laptop, or one of the hosts below |

The fake only needs to be public when something on the internet must call it, for example an
n8n Cloud workflow sending replies through it. To send webhooks *to* a public URL (n8n Cloud,
Make), the fake itself can stay on your laptop.

> **Before you expose it:** the control API (`/_control/*`) has no authentication. On a public
> URL anyone can change faults, reset state or start a webhook blast at your webhook URL. Turn
> on `FAKE_META_REQUIRE_AUTH=true`, keep the URL to yourself, and delete the deployment when the
> test is over. For anything longer-lived, keep the control API off the public port with
> `FAKE_META_CONTROL_ON_GRAPH=false` and `FAKE_META_CONTROL_ADDR`.

Free tiers change often. The notes below were checked in December 2026; confirm on the
provider's pricing page before you rely on one.

## Can it run on Vercel, Netlify or Cloudflare Workers?

No. Those platforms run short-lived serverless functions, not containers:

- State (stats, templates, rate-limit windows) would be lost between invocations.
- Delayed status webhooks (`sent` 200 ms → `read` 4 s later) need a process that stays alive
  after the response.
- A webhook blast runs for seconds to minutes, longer than a function is allowed to.

Use a container host instead.

## Option 1: your laptop + a free tunnel (recommended for quick tests)

Free, no account needed for a Cloudflare quick tunnel, and nothing to clean up.

```bash
docker run --rm -p 9090:9090 -e FAKE_META_REQUIRE_AUTH=true \
  ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server

# in another terminal
cloudflared tunnel --url http://localhost:9090
# → https://<random-words>.trycloudflare.com
```

Use the `trycloudflare.com` URL as the Graph base URL in the hosted tool. `ngrok http 9090`
works the same way.

## Option 2: Render (free web service)

Render's free web services run Docker images and spin down after 15 minutes without traffic.
The first request after that takes a moment while it starts again, and in-memory state is
reset. That is fine for a test session: call `/healthz` to wake it, run the test, read
`/_control/stats`.

1. **New → Web Service → Existing image**.
2. Image URL: `ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server:0.1.0`.
3. Instance type: **Free**.
4. Environment: `FAKE_META_REQUIRE_AUTH=true`, plus any `FAKE_META_*` settings you need.
   Render sets `PORT`; the server uses it automatically.
5. Health check path: `/healthz`.

Your Graph base URL is `https://<service>.onrender.com`.

## Option 3: Google Cloud Run

Cloud Run has a monthly free allowance and runs the image directly.

```bash
gcloud run deploy meta-fake \
  --image ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server:0.1.0 \
  --allow-unauthenticated --max-instances 1 \
  --no-cpu-throttling \
  --set-env-vars FAKE_META_REQUIRE_AUTH=true
```

- `--max-instances 1`: state is in memory, so every request must reach the same instance.
- `--no-cpu-throttling`: needed for status callbacks and blasts, which run after the response is
  sent. It is billed differently from request-only CPU; check your usage stays inside the free
  allowance.
- Cloud Run may pull from GHCR directly; if your project blocks external registries, copy the
  image to Artifact Registry first.

## Option 4: Hugging Face Spaces (Docker)

Free CPU Spaces run Docker images and sleep after a period of inactivity.

1. Create a Space, SDK **Docker**, hardware **CPU basic**.
2. Add a `Dockerfile`:

   ```dockerfile
   FROM ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server:0.1.0
   ENV PORT=7860 FAKE_META_REQUIRE_AUTH=true
   ```

3. In the Space's `README.md` front matter set `app_port: 7860`.

Your Graph base URL is `https://<user>-<space>.hf.space`. Public Spaces are visible to anyone,
so make the Space private or delete it after testing.

## Option 5: a small VM or any Docker host

Fly.io, Railway, a VPS or a spare server all work the same way: run the image, expose one port,
put HTTPS in front of it (Caddy or the platform's proxy). These are usually low-cost rather than
free.

```bash
docker run -d --restart unless-stopped -p 9090:9090 \
  -e FAKE_META_REQUIRE_AUTH=true \
  -e FAKE_META_CONTROL_ON_GRAPH=false -e FAKE_META_CONTROL_ADDR=127.0.0.1:9091 \
  ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server:0.1.0
```

## Checklist for any host

- Run **one** instance. More than one splits the state and the statistics.
- Set `FAKE_META_REQUIRE_AUTH=true` on a public URL.
- Use HTTPS in front of it if the caller insists on it (most hosted tools do).
- Call `POST /_control/reset` at the start of each test.
- Delete public deployments when you are done.
