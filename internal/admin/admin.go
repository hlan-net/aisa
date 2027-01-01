// Package admin provides an HTTP administration API and Web UI for aisa, allowing the
// holder to inspect and manage consumers, quota profiles, budgets, backends, and models in
// Consul and Vault.
package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/hlan-net/aisa/docs"
	"github.com/hlan-net/aisa/internal/admin/ui"
	"github.com/hlan-net/aisa/internal/consul"
	"github.com/hlan-net/aisa/internal/metrics"
	"github.com/hlan-net/aisa/internal/server"
)

// ConsulClient is the subset of Consul operations needed by the admin interface.
type ConsulClient interface {
	List(ctx context.Context, prefix string, index uint64, wait time.Duration) ([]consul.Pair, uint64, error)
	Put(ctx context.Context, key string, value []byte) error
	PutCAS(ctx context.Context, key string, value []byte, cas uint64) error
	Delete(ctx context.Context, key string, recurse bool) error
	Health(ctx context.Context, service string) ([]consul.Instance, error)
}

// VaultClient is the subset of Vault operations needed by the admin interface.
type VaultClient interface {
	List(ctx context.Context, mount, path string) ([]string, error)
	Read(ctx context.Context, mount, path string) (map[string]any, error)
	ReadVersion(ctx context.Context, mount, path string) (map[string]any, int, error)
	Write(ctx context.Context, mount, path string, data map[string]any, cas int) error
	Delete(ctx context.Context, mount, path string) error
	Probe(ctx context.Context) error
}

// Options configure the admin handler.
type Options struct {
	ConsulPrefix string // Prefix in Consul KV, defaults to "aisa"
	VaultMount   string // KV v2 mount in Vault, defaults to "secret"
	VaultPrefix  string // Prefix in Vault KV v2 mount, defaults to "aisa"
	// Service is the backends' service name in the Consul catalog, "aisa-backend" when empty.
	Service string
	// Budgets reports the consumers' use of their monthly budgets; nil when aisa counts none.
	Budgets UsageReporter
	// GroupBudgets reports the groups' use of their monthly budgets; nil when aisa counts none.
	GroupBudgets UsageReporter
	// MetricsAddr is the address /metrics is served on when that is not the address of the
	// admin interface; empty when /metrics is served beside it.
	MetricsAddr string
	// UserVault returns Vault as the given token sees it, for the writes that aisa's own identity
	// may not make (providers.go); nil when aisa has no Vault.
	UserVault func(token string) UserVault
}

// Handler serves both the admin JSON API and the embedded web dashboard.
type Handler struct {
	consul  ConsulClient
	vault   VaultClient
	metrics *metrics.Metrics
	opts    Options
	log     *slog.Logger
	checks  []server.Check
	docs    *docIndex
	mux     *http.ServeMux
}

// New returns an admin Handler configured with Consul, Vault, metrics, and readiness checks.
func New(c ConsulClient, v VaultClient, m *metrics.Metrics, log *slog.Logger, opts Options, checks ...server.Check) *Handler {
	if opts.ConsulPrefix == "" {
		opts.ConsulPrefix = "aisa"
	}
	opts.ConsulPrefix = strings.Trim(opts.ConsulPrefix, "/")
	if opts.VaultMount == "" {
		opts.VaultMount = "secret"
	}
	if opts.VaultPrefix == "" {
		opts.VaultPrefix = "aisa"
	}
	opts.VaultPrefix = strings.Trim(opts.VaultPrefix, "/")
	if opts.Service == "" {
		opts.Service = "aisa-backend"
	}

	h := &Handler{
		consul:  c,
		vault:   v,
		metrics: m,
		opts:    opts,
		log:     log,
		checks:  checks,
		mux:     http.NewServeMux(),
	}
	idx, err := newDocIndex(docs.FS)
	if err != nil {
		log.Error("documentation is not available in the admin interface", "error", err)
	} else {
		h.docs = idx
	}
	h.routes()
	return h
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) routes() {
	// API routes
	h.mux.HandleFunc("GET /admin/api/overview", h.overview)
	h.mux.HandleFunc("GET /admin/api/consumers", h.listConsumers)
	h.mux.HandleFunc("POST /admin/api/consumers", protectJSON(h.createConsumer))
	h.mux.HandleFunc("DELETE /admin/api/consumers/{name}", protectJSON(h.deleteConsumer))
	h.mux.HandleFunc("POST /admin/api/consumers/{name}/rotate-key", protectJSON(h.rotateConsumerKey))
	h.mux.HandleFunc("PUT /admin/api/consumers/{name}/group", protectJSON(h.setGroup))
	h.mux.HandleFunc("GET /admin/api/quotas", h.listQuotas)
	h.mux.HandleFunc("POST /admin/api/quotas", protectJSON(h.createQuota))
	h.mux.HandleFunc("DELETE /admin/api/quotas/{name}", protectJSON(h.deleteQuota))
	h.mux.HandleFunc("GET /admin/api/budgets", h.listBudgets)
	h.mux.HandleFunc("GET /admin/api/budgets/{name}", h.getBudget)
	h.mux.HandleFunc("PUT /admin/api/budgets/{name}", protectJSON(h.putBudget))
	h.mux.HandleFunc("DELETE /admin/api/budgets/{name}", protectJSON(h.deleteBudget))
	h.mux.HandleFunc("GET /admin/api/group-budgets", h.listGroupBudgets)
	h.mux.HandleFunc("GET /admin/api/group-budgets/{group}", h.getGroupBudget)
	h.mux.HandleFunc("PUT /admin/api/group-budgets/{group}", protectJSON(h.putGroupBudget))
	h.mux.HandleFunc("DELETE /admin/api/group-budgets/{group}", protectJSON(h.deleteGroupBudget))
	h.mux.HandleFunc("GET /admin/api/vault/self", h.elevated(h.vaultSelf))
	h.mux.HandleFunc("GET /admin/api/providers", h.elevated(h.listProviders))
	h.mux.HandleFunc("PUT /admin/api/providers/{key}", h.elevated(h.putProvider))
	h.mux.HandleFunc("GET /admin/api/backends", h.listBackends)
	h.mux.HandleFunc("GET /admin/api/models", h.listModels)
	h.mux.HandleFunc("GET /admin/api/docs", h.listDocs)
	h.mux.HandleFunc("GET /admin/api/docs/{path...}", h.getDoc)

	// Web UI routes (embedded files)
	fileServer := http.FileServer(http.FS(ui.FS))
	h.mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusMovedPermanently)
	})
	h.mux.Handle("GET /admin/", http.StripPrefix("/admin", fileServer))
}

// protectJSON checks Content-Type and rejects cross-site requests on mutating endpoints.
func protectJSON(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeError(w, http.StatusForbidden, "cross-site requests are forbidden")
			return
		}
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			ct := r.Header.Get("Content-Type")
			if !strings.HasPrefix(strings.ToLower(ct), "application/json") {
				writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
				return
			}
		}
		next(w, r)
	}
}

// maxBody bounds the JSON bodies the admin API reads: a consumer, a quota profile or a budget is
// a few fields.
const maxBody = 64 << 10

// decodeBody reads the request's JSON body into v, and no more than maxBody of it. The whole
// body is read before it is parsed, as putBudget reads a budget, so a body above maxBody is
// refused even when a JSON value ends before the limit, and a body with anything but white
// space after its value is refused as well.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	return json.Unmarshal(body, v)
}

// writeJSON writes status and encodes v as JSON to w.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes an error message as JSON.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
