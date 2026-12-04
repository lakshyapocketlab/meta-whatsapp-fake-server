// Command meta-whatsapp-fake-server is a standalone HTTP server that imitates the subset of the
// Meta Graph API used by WhatsApp Cloud API integrations. Point an application's Graph base URL
// (normally https://graph.facebook.com) at it to load-test or integration-test without sending
// real messages, hitting Meta's limits or paying for conversations, and inject faults (latency,
// throttling, specific Meta error codes) on demand.
//
// # Running it
//
//	go run . -graph-addr :9090
//	# or
//	docker run -p 9090:9090 ghcr.io/lakshyapocketlab/meta-whatsapp-fake-server
//
// Then set the application's Graph base URL to http://localhost:9090.
//
// # Surfaces
//
// Graph surface (-graph-addr, default :9090, env FAKE_META_GRAPH_ADDR, or PORT): the Graph
// endpoints in graph.go. POST /{v}/{phone_number_id}/messages is the one that matters for load
// testing; onboarding, template and media endpoints return canned but plausible responses.
//
// Control surface: always served on the graph port too, and additionally on -control-addr
// (env FAKE_META_CONTROL_ADDR) when set, so it can be kept off a publicly exposed port:
//
//	GET  /healthz
//	GET  /_control/stats
//	POST /_control/reset
//	GET  /_control/config
//	POST /_control/config             (partial JSON merge — see FaultConfig)
//	POST /_control/webhooks/blast     (fire a batch of webhook callbacks at the app under test)
//
// # Fault injection
//
// Configurable at startup via flags/env and at runtime via POST /_control/config (see
// FaultConfig in faults.go): fixed+jitter latency (global and per phone_number_id), a
// sliding-1-second-window per-phone_number_id throughput cap (returns Meta's 130429 once
// exceeded), percentage-based injection of specific Meta error codes (130429, 131048, 131056,
// 131026, 190, 100, plus HTTP 500/503/hang/connection-reset), and an optional daily
// unique-recipient tier cap.
//
// # Webhooks
//
// With -webhook-url and -app-secret set, the server POSTs webhook callbacks signed with
// X-Hub-Signature-256 (HMAC-SHA256 of the body keyed by the app secret, as Meta does) at the
// application under test — either automatically after a successful send (-status-callbacks,
// emitting sent→delivered→read for that wamid with configurable delays) or on demand via
// POST /_control/webhooks/blast. See webhook.go.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// flags holds every meta-whatsapp-fake-server setting, each overridable by a flag or its env fallback (flag
// wins when both are given; env suits container deployments, flags quick local overrides).
type flags struct {
	graphAddr   string
	controlAddr string

	latencyMS  int
	jitterMS   int
	throughput int

	dailyCapEnabled bool
	dailyCap        int

	// errorRatesJSON is a JSON object of error-kind -> percentage (0-100), e.g.
	// {"130429":1.5,"190":0.1}. Kept as one flag rather than one flag per kind (there are ten)
	// -- see faults.go's errorKindOrder for the accepted keys.
	errorRatesJSON string

	webhookURL string
	appSecret  string

	// requireAuth rejects Graph calls without an "Authorization: Bearer <token>" header with
	// Meta's code 190, to catch clients that forget to send a token. Any token value passes.
	requireAuth bool

	// controlOnGraph serves /_control/* on -graph-addr too. Turn it off (with -control-addr
	// set) to keep the unauthenticated control API off the port apps talk to.
	controlOnGraph bool

	statusCallbacks    bool
	statusSentDelayMS  int
	statusDelivDelayMS int
	statusReadDelayMS  int
}

// getenv returns the environment variable's value, or def when unset/empty.
func getenv(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func getenvInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func getenvBool(name string, def bool) bool {
	if v := os.Getenv(name); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

// portAddr returns ":$PORT" when the PORT env var is set (as most container platforms do),
// else def.
func portAddr(def string) string {
	if p := os.Getenv("PORT"); p != "" {
		return ":" + p
	}
	return def
}

// newRootHandler serves the control routes and the Graph surface on one listener. The control
// paths are literal, so they never collide with the "/{version}/..." Graph patterns.
//
// With controlOnGraph false, only /healthz is served from the control routes; the rest must
// then be reached on -control-addr.
func newRootHandler(s *State, requireAuth, controlOnGraph bool) http.Handler {
	control := newControlMux(s)
	graph := newGraphMux(s)
	if requireAuth {
		graph = requireBearer(graph)
	}
	mux := http.NewServeMux()
	mux.Handle("/healthz", control)
	if controlOnGraph {
		mux.Handle("/_control/", control)
	} else {
		mux.Handle("/_control/", http.NotFoundHandler()) // not a Graph node either
	}
	mux.Handle("/", graph)
	return limitBodies(mux)
}

// requireBearer answers Meta's "invalid OAuth access token" error (code 190) for requests
// without a bearer token.
func requireBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if len(auth) <= len("Bearer ") || !strings.EqualFold(auth[:len("Bearer ")], "Bearer ") {
			writeMetaError(w, http.StatusUnauthorized, 190, 0, "Invalid OAuth access token - Cannot parse access token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func parseFlags() flags {
	var f flags
	flag.StringVar(&f.graphAddr, "graph-addr", getenv("FAKE_META_GRAPH_ADDR", portAddr(":9090")), "listen address for the Graph-shaped API surface")
	flag.StringVar(&f.controlAddr, "control-addr", getenv("FAKE_META_CONTROL_ADDR", ""), "optional extra listen address for the control/stats API (it is always served on -graph-addr as well)")

	flag.IntVar(&f.latencyMS, "latency-ms", getenvInt("FAKE_META_LATENCY_MS", 0), "fixed simulated latency in milliseconds, applied to every Graph call unless overridden per phone number via the control API")
	flag.IntVar(&f.jitterMS, "jitter-ms", getenvInt("FAKE_META_JITTER_MS", 0), "additional uniform-random jitter in milliseconds (0..jitter-ms), added on top of latency-ms")
	flag.IntVar(&f.throughput, "throughput-per-second", getenvInt("FAKE_META_THROUGHPUT_PER_SECOND", 80), "max messages/second per phone_number_id (sliding 1s window) before returning Meta's 130429; 0 = unlimited")

	flag.BoolVar(&f.dailyCapEnabled, "daily-cap-enabled", getenvBool("FAKE_META_DAILY_CAP_ENABLED", false), "enforce a daily unique-recipient cap per phone_number_id (Meta's messaging tier)")
	flag.IntVar(&f.dailyCap, "daily-cap", getenvInt("FAKE_META_DAILY_CAP", 250), "unique recipients allowed per phone_number_id per UTC day when -daily-cap-enabled")

	flag.StringVar(&f.errorRatesJSON, "error-rates-json", getenv("FAKE_META_ERROR_RATES_JSON", ""), `JSON object of error-kind -> percent 0-100, e.g. {"130429":1.5,"190":0.1}; keys: 130429,131048,131056,131026,190,100,500,503,hang,reset`)

	flag.StringVar(&f.webhookURL, "webhook-url", getenv("FAKE_META_WEBHOOK_URL", ""), "webhook URL of the application under test, e.g. http://localhost:8080/webhooks/whatsapp")
	flag.StringVar(&f.appSecret, "app-secret", getenv("FAKE_META_APP_SECRET", ""), "Meta app secret configured in the application under test; signs X-Hub-Signature-256 on every webhook")

	flag.BoolVar(&f.statusCallbacks, "status-callbacks", getenvBool("FAKE_META_STATUS_CALLBACKS", false), "automatically emit sent->delivered->read status webhooks after each successful send")
	flag.IntVar(&f.statusSentDelayMS, "status-sent-delay-ms", getenvInt("FAKE_META_STATUS_SENT_DELAY_MS", 200), "delay before the 'sent' status callback")
	flag.IntVar(&f.statusDelivDelayMS, "status-delivered-delay-ms", getenvInt("FAKE_META_STATUS_DELIVERED_DELAY_MS", 1500), "delay before the 'delivered' status callback")
	flag.IntVar(&f.statusReadDelayMS, "status-read-delay-ms", getenvInt("FAKE_META_STATUS_READ_DELAY_MS", 4000), "delay before the 'read' status callback")

	flag.BoolVar(&f.requireAuth, "require-auth", getenvBool("FAKE_META_REQUIRE_AUTH", false), "reject Graph calls without an Authorization: Bearer header (Meta error 190)")

	flag.BoolVar(&f.controlOnGraph, "control-on-graph", getenvBool("FAKE_META_CONTROL_ON_GRAPH", true), "also serve /_control/* on -graph-addr; set false (with -control-addr) to keep the control API off that port")

	flag.Parse()
	return f
}

func main() {
	f := parseFlags()
	if !f.controlOnGraph && f.controlAddr == "" {
		log.Printf("meta-whatsapp-fake-server: -control-on-graph=false without -control-addr: the control API is unreachable")
	}

	initialFault := FaultConfig{
		Latency:             LatencyConfig{FixedMS: f.latencyMS, JitterMS: f.jitterMS},
		ThroughputPerSecond: f.throughput,
		DailyCapEnabled:     f.dailyCapEnabled,
		DailyCap:            f.dailyCap,
	}
	if f.errorRatesJSON != "" {
		rates, err := parseErrorRatesJSON(f.errorRatesJSON)
		if err != nil {
			log.Fatalf("meta-whatsapp-fake-server: invalid -error-rates-json: %v", err)
		}
		initialFault.ErrorRatesPct = rates
	}

	state := NewState(initialFault)

	var emitter *WebhookEmitter
	if f.webhookURL != "" {
		emitter = NewWebhookEmitter(f.webhookURL, f.appSecret, StatusCallbackConfig{
			Enabled:        f.statusCallbacks,
			SentDelay:      time.Duration(f.statusSentDelayMS) * time.Millisecond,
			DeliveredDelay: time.Duration(f.statusDelivDelayMS) * time.Millisecond,
			ReadDelay:      time.Duration(f.statusReadDelayMS) * time.Millisecond,
		})
		state.webhook = emitter
		log.Printf("meta-whatsapp-fake-server: webhook emitter configured for %s (status-callbacks=%v)", f.webhookURL, f.statusCallbacks)
	} else {
		log.Printf("meta-whatsapp-fake-server: -webhook-url not set; status callbacks and /_control/webhooks/blast are disabled")
	}

	// ReadHeaderTimeout guards against a slowloris-style client that opens a connection and
	// trickles headers in forever. It intentionally does NOT set an overall ReadTimeout or
	// WriteTimeout: the "hang" fault (see graph.go's injectFaultResponse) deliberately holds a
	// request open past any short timeout, and a real load test's own client-side timeout is
	// what's meant to end that connection, not the server.
	const readHeaderTimeout = 10 * time.Second
	const idleTimeout = 120 * time.Second
	graphServer := &http.Server{Addr: f.graphAddr, Handler: newRootHandler(state, f.requireAuth, f.controlOnGraph), ReadHeaderTimeout: readHeaderTimeout, IdleTimeout: idleTimeout}
	servers := []*http.Server{graphServer}
	if f.controlAddr != "" {
		servers = append(servers, &http.Server{Addr: f.controlAddr, Handler: limitBodies(newControlMux(state)), ReadHeaderTimeout: readHeaderTimeout, IdleTimeout: idleTimeout})
	}

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		go func(srv *http.Server) {
			log.Printf("meta-whatsapp-fake-server: listening on %s", srv.Addr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s: %w", srv.Addr, err)
			}
		}(srv)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		log.Printf("meta-whatsapp-fake-server: %v", err)
	case sig := <-sigCh:
		log.Printf("meta-whatsapp-fake-server: received %s, shutting down", sig)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(ctx)
	}
}
