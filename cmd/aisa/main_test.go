package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/hlan-net/aisa/internal/budgets"
	"github.com/hlan-net/aisa/internal/config"
	"github.com/hlan-net/aisa/internal/consumers"
	"github.com/hlan-net/aisa/internal/kube"
	"github.com/hlan-net/aisa/internal/ledger"
	"github.com/hlan-net/aisa/internal/metrics"
	"github.com/hlan-net/aisa/internal/pricing"
	"github.com/hlan-net/aisa/internal/quotas"
	"github.com/hlan-net/aisa/internal/server"
)

func TestRunRejectsBadInput(t *testing.T) {
	t.Setenv("VAULT_ADDR", "http://127.0.0.1:1")
	t.Setenv("AISA_ADDR", "no-port")
	if err := run(nil); err == nil {
		t.Error("want an error for an invalid AISA_ADDR")
	}
	t.Setenv("AISA_ADDR", "")
	t.Setenv("VAULT_ADDR", "")
	if err := run(nil); err == nil {
		t.Error("want an error without VAULT_ADDR")
	}
	if err := run([]string{"-no-such-flag"}); err == nil {
		t.Error("want an error for an unknown flag")
	}
}

func TestRunVersion(t *testing.T) {
	if err := run([]string{"-version"}); err != nil {
		t.Errorf("-version: %v", err)
	}
}

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("probed %s, want /healthz", r.URL.Path)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()

	// The probe goes to the address of AISA_ADDR, not to a fixed port.
	t.Setenv("AISA_ADDR", strings.TrimPrefix(srv.URL, "http://"))
	if err := run([]string{"-healthcheck"}); err != nil {
		t.Errorf("a healthy server: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := run([]string{"-healthcheck"}); err == nil {
		t.Error("want an error for status 503")
	}
	srv.Close()
	if err := run([]string{"-healthcheck"}); err == nil {
		t.Error("want an error for a server that is gone")
	}
}

func TestHealthURL(t *testing.T) {
	for addr, want := range map[string]string{
		":8080":          "http://127.0.0.1:8080/healthz",
		":9000":          "http://127.0.0.1:9000/healthz",
		"0.0.0.0:9000":   "http://127.0.0.1:9000/healthz",
		"[::]:9000":      "http://127.0.0.1:9000/healthz",
		"127.0.0.1:9000": "http://127.0.0.1:9000/healthz",
		"10.1.2.3:9000":  "http://10.1.2.3:9000/healthz",
		"[::1]:9000":     "http://[::1]:9000/healthz",
		"localhost:9000": "http://localhost:9000/healthz",
	} {
		if got := healthURL(addr); got != want {
			t.Errorf("healthURL(%q) = %q, want %q", addr, got, want)
		}
	}
}

func TestObserveLoad(t *testing.T) {
	m := metrics.New("test")
	now := time.Unix(1_700_000_000, 0)
	observeLoad(m, consumers.Stats{Consumers: 3, Keys: 4, Unreadable: 1}, now)
	observeLoad(m, consumers.Stats{Err: errors.New("vault down"), Consumers: 3, Keys: 4, Unreadable: 1}, now.Add(time.Minute))

	for name, tc := range map[string]struct{ got, want float64 }{
		"aisa_consumers":                          {testutil.ToFloat64(m.Consumers), 3},
		"aisa_consumer_keys":                      {testutil.ToFloat64(m.ConsumerKeys), 4},
		"aisa_consumers_unreadable":               {testutil.ToFloat64(m.ConsumersUnreadable), 1},
		"aisa_consumer_loads_total{result=ok}":    {testutil.ToFloat64(m.ConsumerLoads.WithLabelValues(metrics.LoadOK)), 1},
		"aisa_consumer_loads_total{result=error}": {testutil.ToFloat64(m.ConsumerLoads.WithLabelValues(metrics.LoadError)), 1},
		"aisa_consumers_loaded_timestamp_seconds": {testutil.ToFloat64(m.ConsumersLoaded), 1_700_000_000},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", name, tc.got, tc.want)
		}
	}
}

func TestObservePrices(t *testing.T) {
	m := metrics.New("test")
	observePrices(m, pricing.LoadStats{Valid: 2, Invalid: 1})
	observePrices(m, pricing.LoadStats{Err: errors.New("consul down"), Valid: 9, Invalid: 9})

	for name, tc := range map[string]struct{ got, want float64 }{
		"aisa_model_prices":                        {testutil.ToFloat64(m.ModelPrices), 2},
		"aisa_model_prices_invalid":                {testutil.ToFloat64(m.ModelPricesInvalid), 1},
		"aisa_model_price_loads_total{result=ok}":  {testutil.ToFloat64(m.ModelPriceLoads.WithLabelValues(metrics.LoadOK)), 1},
		"aisa_model_price_loads_total{result=err}": {testutil.ToFloat64(m.ModelPriceLoads.WithLabelValues(metrics.LoadError)), 1},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", name, tc.got, tc.want)
		}
	}
}

// The other loads are observed as the prices are: a load that worked sets the gauges and counts
// as ok, one that failed counts as an error and leaves the gauges as they were.
func TestObserveLoads(t *testing.T) {
	m := metrics.New("test")
	down := errors.New("consul down")

	observeBudgets(m, budgets.LoadStats{Valid: 3, Invalid: 1})
	observeBudgets(m, budgets.LoadStats{Err: down, Valid: 9, Invalid: 9})
	observeDeclarations(m, consumers.DeclarationStats{Valid: 4, Invalid: 2})
	observeDeclarations(m, consumers.DeclarationStats{Err: down, Valid: 9, Invalid: 9})
	observeProfiles(m, quotas.LoadStats{Valid: 5, Invalid: 1})
	observeProfiles(m, quotas.LoadStats{Err: down, Valid: 9, Invalid: 9})

	for name, tc := range map[string]struct{ got, want float64 }{
		"aisa_budgets":                       {testutil.ToFloat64(m.Budgets), 3},
		"aisa_budgets_invalid":               {testutil.ToFloat64(m.BudgetsInvalid), 1},
		"budget loads ok":                    {testutil.ToFloat64(m.BudgetLoads.WithLabelValues(metrics.LoadOK)), 1},
		"budget loads error":                 {testutil.ToFloat64(m.BudgetLoads.WithLabelValues(metrics.LoadError)), 1},
		"aisa_consumer_declarations":         {testutil.ToFloat64(m.ConsumerDeclarations), 4},
		"aisa_consumer_declarations_invalid": {testutil.ToFloat64(m.ConsumerDeclarationsInvalid), 2},
		"consumer declaration loads ok":      {testutil.ToFloat64(m.ConsumerDeclarationLoads.WithLabelValues(metrics.LoadOK)), 1},
		"consumer declaration loads error":   {testutil.ToFloat64(m.ConsumerDeclarationLoads.WithLabelValues(metrics.LoadError)), 1},
		"aisa_quota_profiles":                {testutil.ToFloat64(m.QuotaProfiles), 5},
		"aisa_quota_profiles_invalid":        {testutil.ToFloat64(m.QuotaProfilesInvalid), 1},
		"quota profile loads ok":             {testutil.ToFloat64(m.QuotaProfileLoads.WithLabelValues(metrics.LoadOK)), 1},
		"quota profile loads error":          {testutil.ToFloat64(m.QuotaProfileLoads.WithLabelValues(metrics.LoadError)), 1},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", name, tc.got, tc.want)
		}
	}
}

// The routes answer a usage request that is not a POST with 405 and do not count it as a
// rejected usage request: a log sink always POSTs, so it is no usage being lost.
func TestRoutesUsageWrongMethod(t *testing.T) {
	m := metrics.New("test")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(log, m.Handler(), time.Second)
	routes(srv, http.NotFoundHandler(), http.NotFoundHandler(), ledger.New(m, ledger.NewDedup(10, time.Minute), nil, log, ledger.Options{}), http.NotFoundHandler(), nil)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/usage", nil))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") == "" {
		t.Errorf("GET /v1/usage: %d, Allow %q; want 405 with Allow", rec.Code, rec.Header().Get("Allow"))
	}
	for _, reason := range metrics.UsageRequestReasons {
		if got := testutil.ToFloat64(m.UsageRequestsRejected.WithLabelValues(reason)); got != 0 {
			t.Errorf("aisa_usage_requests_rejected_total{reason=%q} = %v, want 0", reason, got)
		}
	}
}

// A consumer reads its limits with GET /v1/limits, from the handler routes is given for them.
func TestRoutesLimits(t *testing.T) {
	m := metrics.New("test")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := server.New(log, m.Handler(), time.Second)
	limits := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("limits-ok")) })
	routes(srv, http.NotFoundHandler(), limits, http.NotFoundHandler(), http.NotFoundHandler(), nil)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/limits", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "limits-ok" {
		t.Errorf("GET /v1/limits: %d %q, want 200 from the limits handler", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/limits", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /v1/limits: %d, want 405", rec.Code)
	}
}

func TestRoutesAdmin(t *testing.T) {
	m := metrics.New("test")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Without admin handler:
	srvNoAdmin := server.New(log, m.Handler(), time.Second)
	routes(srvNoAdmin, http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), nil)
	rec := httptest.NewRecorder()
	srvNoAdmin.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /admin without admin handler: %d, want 404", rec.Code)
	}

	// With admin handler:
	srvWithAdmin := server.New(log, m.Handler(), time.Second)
	adminStub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("admin-ok"))
	})
	routes(srvWithAdmin, http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), http.NotFoundHandler(), adminStub)

	rec = httptest.NewRecorder()
	srvWithAdmin.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "admin-ok" {
		t.Errorf("GET /admin with admin handler: %d %q, want 200 admin-ok", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	srvWithAdmin.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "admin-ok" {
		t.Errorf("GET /admin/api/overview with admin handler: %d %q, want 200 admin-ok", rec.Code, rec.Body.String())
	}
}

// The admin page links to /metrics only when aisa serves it beside the page, so the admin
// interface has to learn of a metrics address from the same variable the listener does.
func TestAdminOptionsMetricsAddr(t *testing.T) {
	for name, want := range map[string]string{"beside the API": "", "on an address of its own": ":9090"} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{
				"VAULT_ADDR":        "http://127.0.0.1:8200",
				"CONSUL_HTTP_ADDR":  "http://127.0.0.1:8500",
				"AISA_METRICS_ADDR": want,
			}
			cfg, err := config.FromEnv(func(k string) string { return env[k] })
			if err != nil {
				t.Fatalf("config: %v", err)
			}
			opts := adminOptions(cfg, nil, nil)
			if opts.MetricsAddr != want {
				t.Errorf("MetricsAddr = %q, want %q", opts.MetricsAddr, want)
			}
			if opts.ConsulPrefix != cfg.Consul.Prefix || opts.VaultMount != cfg.Vault.KVMount || opts.VaultPrefix != cfg.Vault.Prefix {
				t.Errorf("options do not follow the configuration: %+v", opts)
			}
		})
	}
}

func TestRunWithKubernetesOutsideACluster(t *testing.T) {
	t.Setenv("VAULT_ADDR", "http://127.0.0.1:1")
	t.Setenv("VAULT_TOKEN", "dev")
	t.Setenv("CONSUL_HTTP_ADDR", "127.0.0.1:1")
	t.Setenv("AISA_KUBERNETES", "true")
	t.Setenv("AISA_PROXY_URL", "http://aisa-apisix.aisa.svc.cluster.local/v1")
	t.Setenv("POD_NAMESPACE", "aisa")
	t.Setenv("POD_NAME", "aisa-0")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	if err := run(nil); err == nil || !strings.Contains(err.Error(), "kubernetes") {
		t.Errorf("err = %v, want one about the Kubernetes API", err)
	}
}

func TestKubeObserver(t *testing.T) {
	m := metrics.New("test")
	o := newKubeObserver(m)
	if n := testutil.CollectAndCount(m.ConsumerKeysIssued); n != 4 {
		t.Errorf("issued reasons at start = %d, want 4", n)
	}
	o.issued(kube.IssueRotation)
	o.secrets(map[string]int{kube.StateOK: 3, kube.StateNotOwned: 1})
	o.models(kube.ModelStats{Models: 4, Available: 3, Conflicts: 1, InvalidDescriptions: 2})
	o.leader(true)
	o.passed(metrics.KubeSecrets)(nil)
	o.passed(metrics.KubeModels)(errors.New("consul is down"))
	for name, c := range map[string]struct{ got, want float64 }{
		"issued rotation":      {testutil.ToFloat64(m.ConsumerKeysIssued.WithLabelValues(kube.IssueRotation)), 1},
		"secrets ok":           {testutil.ToFloat64(m.ConsumerSecrets.WithLabelValues(kube.StateOK)), 3},
		"secrets not owned":    {testutil.ToFloat64(m.ConsumerSecrets.WithLabelValues(kube.StateNotOwned)), 1},
		"models":               {testutil.ToFloat64(m.Models), 4},
		"models available":     {testutil.ToFloat64(m.ModelsAvailable), 3},
		"model conflicts":      {testutil.ToFloat64(m.ModelConflicts), 1},
		"descriptions invalid": {testutil.ToFloat64(m.ModelDescriptionsInvalid), 2},
		"leader":               {testutil.ToFloat64(m.KubeLeader), 1},
		"secrets passes ok":    {testutil.ToFloat64(m.KubePasses.WithLabelValues(metrics.KubeSecrets, metrics.LoadOK)), 1},
		"models passes error":  {testutil.ToFloat64(m.KubePasses.WithLabelValues(metrics.KubeModels, metrics.LoadError)), 1},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", name, c.got, c.want)
		}
	}
	o.leader(false)
	if testutil.ToFloat64(m.KubeLeader) != 0 || testutil.ToFloat64(m.ModelConflicts) != 0 ||
		testutil.CollectAndCount(m.ConsumerSecrets) != 0 {
		t.Error("a replica that lost the Lease still exports its passes' state")
	}
}
