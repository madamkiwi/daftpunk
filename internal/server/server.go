// Package server is Daftpunk's single HTTP surface: the REST API (generated from
// api/openapi.yaml), the Model Context Protocol endpoint at /mcp, health and readiness probes,
// Prometheus metrics, and the built web application.
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/madamkiwi/daftpunk/internal/api"
	"github.com/madamkiwi/daftpunk/internal/startup"
)

type Server struct {
	app *startup.App
}

func New(app *startup.App) *Server { return &Server{app: app} }

// Handler builds the full route tree wrapped in the request checks.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	restMux := http.NewServeMux()
	api.HandlerWithOptions(&handlers{app: s.app}, api.StdHTTPServerOptions{
		BaseURL:    "/api/v1",
		BaseRouter: restMux,
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			writeError(w, http.StatusBadRequest, err.Error())
		},
	})
	mux.Handle("/api/v1/", withOperator(startup.OperatorID, restMux))

	// The tool endpoint authenticates separately and never inherits the operator identity: the
	// server's API key, then a worker credential bound to one phase attempt.
	mux.Handle("/mcp", requireMCPKey(s.app.Cfg.MCPAPIKey, s.app.Tools))

	// Signed inbound hooks for webhook gates and external callbacks. Each request is signed with
	// a secret that works for one phase attempt only.
	mux.Handle("POST /hooks/attempts/{attemptId}", s.app.Hooks)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.registry(), promhttp.HandlerOpts{}))

	if st, err := os.Stat(s.app.Cfg.WebDir); err == nil && st.IsDir() {
		files := http.FileServer(http.Dir(s.app.Cfg.WebDir))
		mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The page itself is always revalidated, so a new build is picked up on the next load.
			// Built assets have content hashes in their names and can be cached.
			if r.URL.Path == "/" || r.URL.Path == "/index.html" {
				w.Header().Set("Cache-Control", "no-cache")
			}
			files.ServeHTTP(w, r)
		}))
	}

	return requestChecks(mux)
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	out := map[string]any{"database": "ok", "redis": "ok", "gh": s.app.Gh, "claude": s.app.Claude}
	code := http.StatusOK
	if err := s.app.Pool.Ping(ctx); err != nil {
		out["database"], code = err.Error(), http.StatusServiceUnavailable
	}
	if err := s.app.Redis.Ping(ctx).Err(); err != nil {
		out["redis"], code = err.Error(), http.StatusServiceUnavailable
	}
	writeJSON(w, code, out)
}

func (s *Server) registry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	reg.MustRegister(&daftpunkCollector{app: s.app})
	return reg
}

var (
	descRunning     = prometheus.NewDesc("daftpunk_harness_running", "Harness processes holding a slot.", nil, nil)
	descLimit       = prometheus.NewDesc("daftpunk_harness_limit", "Configured harness concurrency limit.", nil, nil)
	descUtilization = prometheus.NewDesc("daftpunk_plan_utilization", "Last reported plan window utilization, 0 to 1.", []string{"window"}, nil)
	descOverage     = prometheus.NewDesc("daftpunk_overage_active", "1 while Claude Code reports the account is using overage.", nil, nil)
	descGateOpen    = prometheus.NewDesc("daftpunk_usage_gate_open", "1 while new runs may start under the plan limit and overage guard.", nil, nil)
)

// daftpunkCollector reads live values at scrape time, so metrics never drift from state.
type daftpunkCollector struct{ app *startup.App }

func (c *daftpunkCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descRunning, descLimit, descUtilization, descOverage, descGateOpen} {
		ch <- d
	}
}

func (c *daftpunkCollector) Collect(ch chan<- prometheus.Metric) {
	inUse, max := c.app.Limiter.Stats()
	ch <- prometheus.MustNewConstMetric(descRunning, prometheus.GaugeValue, float64(inUse))
	ch <- prometheus.MustNewConstMetric(descLimit, prometheus.GaugeValue, float64(max))
	st := c.app.Gate.State()
	for _, w := range st.Windows {
		ch <- prometheus.MustNewConstMetric(descUtilization, prometheus.GaugeValue, w.Utilization, w.Name)
	}
	ch <- prometheus.MustNewConstMetric(descOverage, prometheus.GaugeValue, b2f(st.UsingOverage))
	ch <- prometheus.MustNewConstMetric(descGateOpen, prometheus.GaugeValue, b2f(st.Open))
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string, problems ...string) {
	body := map[string]any{"error": msg}
	if len(problems) > 0 {
		body["problems"] = problems
	}
	writeJSON(w, code, body)
}
