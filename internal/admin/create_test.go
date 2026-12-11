package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hlan-net/aisa/internal/metrics"
	"github.com/hlan-net/aisa/internal/vault"
)

// deletedVault is a Vault whose every secret is at a version that is deleted: a read finds
// nothing and names that version, and a write must be on it.
type deletedVault struct {
	*mockVault
	version int
	wrote   map[string]any
}

func (v *deletedVault) ReadVersion(context.Context, string, string) (map[string]any, int, error) {
	return nil, v.version, vault.ErrNotFound
}

func (v *deletedVault) Write(_ context.Context, _, _ string, data map[string]any, cas int) error {
	if cas != v.version {
		return vault.ErrConflict
	}
	v.wrote = data
	return nil
}

// A consumer whose secret in Vault is deleted, not destroyed, still has a current version, and
// the new key is written on that version, not as a secret that does not exist yet.
func TestRotateKeyOfDeletedSecret(t *testing.T) {
	mc := newMockConsul()
	mc.pairs["aisa/consumers/chat-ui"] = []byte(`{"quota_profile":"standard"}`)
	mv := &deletedVault{mockVault: newMockVault(), version: 3}
	h := New(mc, mv, metrics.New("test"), slog.New(slog.NewJSONHandler(io.Discard, nil)), Options{})

	w := httptest.NewRecorder()
	h.ServeHTTP(w, newJSONRequest(http.MethodPost, "/admin/api/consumers/chat-ui/rotate-key", "{}"))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", w.Code, w.Body)
	}
	if hash, _ := mv.wrote["key_sha256"].(string); len(hash) != 64 {
		t.Errorf("written secret = %v, want a key_sha256", mv.wrote)
	}
}

// A declaration that aisa refuses, and answers 503 for, is not listed as ready.
func TestConsumerStatusIsAisasReading(t *testing.T) {
	h, mc, mv := setupTestHandler()
	for name, value := range map[string]string{
		"ok":        `{"quota_profile": " standard "}`,
		"half":      `{"namespace": "news"}`,
		"null":      `null`,
		"array":     `[]`,
		"not-json":  `{`,
		"unknown":   `{}`,
		"no-key-ok": `{}`,
	} {
		mc.pairs["aisa/consumers/"+name] = []byte(value)
		if name != "no-key-ok" {
			mv.secrets["secret/aisa/consumers/"+name] = map[string]any{"key_sha256": strings.Repeat("a", 64)}
		}
	}
	items, err := h.fetchConsumers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"ok": "ready", "half": "invalid", "null": "invalid", "array": "invalid",
		"not-json": "invalid", "unknown": "invalid", "no-key-ok": "missing_key",
	}
	for _, it := range items {
		if it.Status != want[it.Name] {
			t.Errorf("status of %q = %q, want %q", it.Name, it.Status, want[it.Name])
		}
		switch it.Name {
		case "ok":
			if it.QuotaProfile != "standard" {
				t.Errorf("quota profile of ok = %q, want it as aisa reads it", it.QuotaProfile)
			}
		case "half":
			if it.Namespace != "news" {
				t.Errorf("namespace of half = %q, want what can be read of it", it.Namespace)
			}
		}
	}
	if len(items) != len(want) {
		t.Errorf("%d consumers listed, want %d", len(items), len(want))
	}
}

// A quota profile that aisa refuses is not listed as ready with a limit of 0.
func TestQuotaStatusIsAisasReading(t *testing.T) {
	h, mc, _ := setupTestHandler()
	mc.pairs["aisa/quotas/ok"] = []byte(`{"tokens_per_hour": 1000, "default_model": " qwen3 "}`)
	mc.pairs["aisa/quotas/no-limit"] = []byte(`{}`)
	mc.pairs["aisa/quotas/negative"] = []byte(`{"tokens_per_hour": -1}`)
	items, err := h.fetchQuotas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"ok": "ready", "no-limit": "invalid", "negative": "invalid"}
	if len(items) != len(want) {
		t.Fatalf("%d profiles listed, want %d", len(items), len(want))
	}
	for _, it := range items {
		if it.Status != want[it.Name] {
			t.Errorf("status of %q = %q, want %q", it.Name, it.Status, want[it.Name])
		}
		if it.Name == "ok" && (it.TokensPerHour != 1000 || it.DefaultModel != "qwen3") {
			t.Errorf("ok = %+v", it)
		}
	}
}

func TestCreateBodiesAreBounded(t *testing.T) {
	h, mc, _ := setupTestHandler()
	huge := `{"name":"big","quota_profile":"` + strings.Repeat("x", maxBody) + `"}`
	for _, target := range []string{"/admin/api/consumers", "/admin/api/quotas"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, newJSONRequest(http.MethodPost, target, huge))
		if w.Code != http.StatusBadRequest {
			t.Errorf("POST %s with a body above the limit: status %d, want 400", target, w.Code)
		}
	}
	if len(mc.pairs) != 0 {
		t.Errorf("an oversized body wrote to Consul: %v", mc.pairs)
	}
}

// The limit holds for the whole body, not for its first JSON value: a valid request followed by
// more than maxBody of white space is refused as one of the same size inside a value is, by the
// create handlers and by the budgets' PUT alike. Anything but white space after the value is
// refused too, so a request is one JSON value; trailing white space below the limit is not.
func TestCreateBodiesAreOneBoundedValue(t *testing.T) {
	padding := strings.Repeat(" ", maxBody)
	cases := []struct {
		name, method, target, body string
		want                       int
	}{
		{"consumer padded past the limit", http.MethodPost, "/admin/api/consumers",
			`{"name":"big","quota_profile":"batch","generate_key":true}` + padding, http.StatusBadRequest},
		{"quota padded past the limit", http.MethodPost, "/admin/api/quotas",
			`{"name":"big","tokens_per_hour":1000}` + padding, http.StatusBadRequest},
		{"budget padded past the limit", http.MethodPut, "/admin/api/budgets/chat-ui",
			`{"monthly_tokens":1000}` + padding, http.StatusBadRequest},
		{"consumer with a second value", http.MethodPost, "/admin/api/consumers",
			`{"name":"two","quota_profile":"batch","generate_key":true} {"name":"three"}`, http.StatusBadRequest},
		{"quota with trailing data", http.MethodPost, "/admin/api/quotas",
			`{"name":"two","tokens_per_hour":1000}x`, http.StatusBadRequest},
		{"consumer with a trailing newline", http.MethodPost, "/admin/api/consumers",
			`{"name":"nl","quota_profile":"batch","generate_key":true}` + "\n", http.StatusCreated},
		{"quota with trailing white space", http.MethodPost, "/admin/api/quotas",
			`{"name":"nl","tokens_per_hour":1000}` + " \r\n\t", http.StatusCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, mc, _ := setupTestHandler()
			w := httptest.NewRecorder()
			h.ServeHTTP(w, newJSONRequest(tc.method, tc.target, tc.body))
			if w.Code != tc.want {
				t.Fatalf("%s %s: status %d, want %d: %s", tc.method, tc.target, w.Code, tc.want, w.Body)
			}
			if tc.want == http.StatusBadRequest && len(mc.pairs) != 0 {
				t.Errorf("a refused body wrote to Consul: %v", mc.pairs)
			}
		})
	}
}

// What is validated, stored and answered is the request without the white space around its
// values: a namespace of spaces is no namespace, not an empty one in the declaration.
func TestCreateConsumerTrimsValues(t *testing.T) {
	h, mc, _ := setupTestHandler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, newJSONRequest(http.MethodPost, "/admin/api/consumers",
		`{"name":" chat-ui ","quota_profile":" standard ","namespace":" ","secret":"  ","default_model":" qwen3 "}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d, want 201: %s", w.Code, w.Body)
	}
	var resp CreateConsumerResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Name != "chat-ui" || resp.QuotaProfile != "standard" || resp.Namespace != "" || resp.Secret != "" || resp.DefaultModel != "qwen3" {
		t.Errorf("answer is not trimmed: %+v", resp.ConsumerItem)
	}
	var decl map[string]string
	if err := json.Unmarshal(mc.pairs["aisa/consumers/chat-ui"], &decl); err != nil {
		t.Fatalf("declaration: %v", err)
	}
	want := map[string]string{"quota_profile": "standard", "default_model": "qwen3"}
	if fmt.Sprint(decl) != fmt.Sprint(want) {
		t.Errorf("declaration = %v, want %v", decl, want)
	}
}

// A count the overview could not read is named as unread: its zero does not say there are none.
func TestOverviewNamesWhatItCouldNotRead(t *testing.T) {
	h, mc, mv := setupTestHandler()
	mc.pairs["aisa/quotas/standard"] = []byte(`{"tokens_per_hour":1000}`)
	mv.listErr = fmt.Errorf("vault: 503")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", w.Code, w.Body)
	}
	var resp OverviewResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if fmt.Sprint(resp.Unread) != "[consumers]" {
		t.Errorf("unread = %v, want [consumers]", resp.Unread)
	}
	if resp.Counts.Quotas != 1 {
		t.Errorf("quotas = %d, want 1: what can be read is still counted", resp.Counts.Quotas)
	}

	mv.listErr = nil
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil))
	if strings.Contains(w.Body.String(), "unread") {
		t.Errorf("overview names something unread when all was read: %s", w.Body)
	}
}

// unreadableVault is a Vault whose secrets are listed and cannot be read.
type unreadableVault struct {
	*mockVault
}

func (v *unreadableVault) Read(context.Context, string, string) (map[string]any, error) {
	return nil, fmt.Errorf("vault: 503")
}

// A custom key is not stored when the other consumers' keys cannot be read to compare it with:
// the check fails, it does not pass.
func TestCustomKeyCheckFailsClosed(t *testing.T) {
	mc := newMockConsul()
	mv := &unreadableVault{mockVault: newMockVault()}
	mv.secrets["secret/aisa/consumers/tool-a"] = map[string]any{"key_sha256": "x"}
	h := New(mc, mv, metrics.New("test"), slog.New(slog.NewJSONHandler(io.Discard, nil)), Options{})

	w := httptest.NewRecorder()
	h.ServeHTTP(w, newJSONRequest(http.MethodPost, "/admin/api/consumers",
		`{"name":"tool-b","custom_key":"secret-api-key-12345"}`))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500: %s", w.Code, w.Body)
	}
	if _, ok := mc.pairs["aisa/consumers/tool-b"]; ok {
		t.Error("the consumer was declared although its key could not be checked")
	}
	if _, ok := mv.secrets["secret/aisa/consumers/tool-b"]; ok {
		t.Error("the key was stored although it could not be checked")
	}
}
