package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestStub(t *testing.T) *httptest.Server {
	t.Helper()
	cfg := Config{
		Keys:       map[string]string{"key-chat": "chat-ui", "key-chat-old": "chat-ui", "key-batch": "batch-jobs", "key-blocked": "blocked"},
		Rewrites:   map[string]map[string]string{"batch-jobs": {"cloud-large": "qwen3"}},
		Deny:       []string{"blocked"},
		Deprecated: map[string]string{"key-chat-old": "2026-12-01T08:00:00Z", "key-blocked": "2026-12-01T08:00:00Z"},
		Capacity:   3,
		Now:        func() time.Time { return time.Unix(1_700_000_000, 0) },
	}
	srv := httptest.NewServer(newServer(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))).handler())
	t.Cleanup(srv.Close)
	return srv
}

func do(t *testing.T, srv *httptest.Server, method, path, body string, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func records(t *testing.T, srv *httptest.Server, kind string) []Record {
	t.Helper()
	resp := do(t, srv, http.MethodGet, "/debug/requests?kind="+kind, "", nil)
	var out []Record
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name         string
		method       string
		body         string
		header       map[string]string
		wantStatus   int
		wantConsumer string
		wantModel    string
		wantSource   string
	}{
		{"model from body", http.MethodPost, `{"model":"qwen3","messages":[]}`,
			map[string]string{"Authorization": "Bearer key-chat"}, 200, "chat-ui", "qwen3", "body"},
		{"header wins over body", http.MethodPost, `{"model":"qwen3"}`,
			map[string]string{"Authorization": "Bearer key-chat", "X-Aisa-Requested-Model": "llama3.2"}, 200, "chat-ui", "llama3.2", "header"},
		{"GET with header", http.MethodGet, ``,
			map[string]string{"Authorization": "Bearer key-chat", "X-Aisa-Requested-Model": "qwen3"}, 200, "chat-ui", "qwen3", "header"},
		{"downgrade rewrite", http.MethodPost, `{"model":"cloud-large"}`,
			map[string]string{"Authorization": "Bearer key-batch"}, 200, "batch-jobs", "qwen3", "body"},
		{"rewrite is per consumer", http.MethodPost, `{"model":"cloud-large"}`,
			map[string]string{"Authorization": "Bearer key-chat"}, 200, "chat-ui", "cloud-large", "body"},
		{"unknown key", http.MethodPost, `{"model":"qwen3"}`,
			map[string]string{"Authorization": "Bearer nope"}, 401, "", "", ""},
		{"no credential", http.MethodPost, `{"model":"qwen3"}`, nil, 401, "", "", ""},
		{"denied consumer", http.MethodPost, `{"model":"qwen3"}`,
			map[string]string{"Authorization": "Bearer key-blocked"}, 429, "", "", "body"},
		{"no model", http.MethodPost, `not json`,
			map[string]string{"Authorization": "Bearer key-chat"}, 400, "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestStub(t)
			resp := do(t, srv, tt.method, "/v1/decide", tt.body, tt.header)
			if resp.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if got := resp.Header.Get("X-Aisa-Consumer"); got != tt.wantConsumer {
				t.Errorf("X-Aisa-Consumer = %q, want %q", got, tt.wantConsumer)
			}
			if got := resp.Header.Get("X-Aisa-Model"); got != tt.wantModel {
				t.Errorf("X-Aisa-Model = %q, want %q", got, tt.wantModel)
			}
			wantBudget := ""
			wantQuotaRemaining := ""
			wantQuotaReset := ""
			if tt.wantStatus == http.StatusOK {
				wantBudget = "1000000" // tokens
				wantQuotaRemaining = "200000"
				wantQuotaReset = "3600"
			}
			if got := resp.Header.Get("X-Aisa-Budget-Remaining"); got != wantBudget {
				t.Errorf("X-Aisa-Budget-Remaining = %q, want %q", got, wantBudget)
			}
			if got := resp.Header.Get("X-Aisa-Quota-Remaining"); got != wantQuotaRemaining {
				t.Errorf("X-Aisa-Quota-Remaining = %q, want %q", got, wantQuotaRemaining)
			}
			if got := resp.Header.Get("X-Aisa-Quota-Reset"); got != wantQuotaReset {
				t.Errorf("X-Aisa-Quota-Reset = %q, want %q", got, wantQuotaReset)
			}
			if tt.wantStatus != http.StatusOK {
				var e struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&e); err != nil || e.Error.Message == "" {
					t.Errorf("want an OpenAI-style error body, err=%v", err)
				}
			}
			recs := records(t, srv, "decide")
			if len(recs) != 1 {
				t.Fatalf("recorded %d decide requests, want 1", len(recs))
			}
			if recs[0].Status != tt.wantStatus || recs[0].ModelSource != tt.wantSource {
				t.Errorf("record = %+v", recs[0])
			}
			if a := recs[0].Headers["Authorization"]; strings.Contains(a, "key-") {
				t.Errorf("Authorization not redacted: %q", a)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	srv := newTestStub(t)

	resp := do(t, srv, http.MethodPost, "/v1/usage", `{"request_id":"a","prompt_tokens":1}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("single event: status = %d", resp.StatusCode)
	}
	resp = do(t, srv, http.MethodPost, "/v1/usage", `[{"request_id":"b"},{"request_id":"c"}]`, nil)
	var out map[string]int
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out["accepted"] != 2 {
		t.Fatalf("batch: accepted = %v, err = %v", out, err)
	}
	resp = do(t, srv, http.MethodPost, "/v1/usage", `nope`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid body: status = %d", resp.StatusCode)
	}

	recs := records(t, srv, "usage")
	if len(recs) != 3 {
		t.Fatalf("recorded %d usage requests, want 3", len(recs))
	}
	if recs[0].Events != 1 || recs[1].Events != 2 || recs[2].RawBody != "<4 bytes, not JSON>" {
		t.Errorf("records = %+v", recs)
	}
}

func TestLimits(t *testing.T) {
	srv := newTestStub(t)
	for _, tc := range []struct {
		key        string
		wantStatus int
		wantBody   string
	}{
		{"key-chat", 200, `{"budget":{"monthly_tokens":1000000,"on_exhausted":"reject","period":"2023-11","remaining":1000000,"spent":0},` +
			`"consumer":"chat-ui","quota":{"remaining":200000,"reset_seconds":3600,"tokens_per_hour":200000}}`},
		{"key-blocked", 200, `{"budget":{"monthly_tokens":1000000,"on_exhausted":"reject","period":"2023-11","remaining":0,"spent":1000000},` +
			`"consumer":"blocked","quota":{"remaining":0,"reset_seconds":3600,"tokens_per_hour":200000}}`},
		{"nope", 401, `{"error":{"code":"invalid_api_key","message":"unknown or invalid consumer key","type":"invalid_request_error"}}`},
	} {
		resp := do(t, srv, http.MethodGet, "/v1/limits", "", map[string]string{"Authorization": "Bearer " + tc.key})
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != tc.wantStatus || strings.TrimSpace(string(body)) != tc.wantBody {
			t.Errorf("%s: %d %s, want %d %s", tc.key, resp.StatusCode, body, tc.wantStatus, tc.wantBody)
		}
		if cc := resp.Header.Get("Cache-Control"); tc.wantStatus == http.StatusOK && cc != "no-store" {
			t.Errorf("%s: Cache-Control %q, want no-store", tc.key, cc)
		}
	}
	if recs := records(t, srv, "limits"); len(recs) != 3 || recs[0].Consumer != "chat-ui" || recs[2].Status != 401 {
		t.Errorf("records = %+v", recs)
	}
}

func TestRecordCapacityAndClear(t *testing.T) {
	srv := newTestStub(t)
	for _, id := range []string{"1", "2", "3", "4"} {
		do(t, srv, http.MethodPost, "/v1/usage", `{"request_id":"`+id+`"}`, nil)
	}
	recs := records(t, srv, "")
	if len(recs) != 3 {
		t.Fatalf("kept %d records, want capacity 3", len(recs))
	}
	if string(recs[0].Body) != `{"request_id":"2"}` {
		t.Errorf("oldest kept = %s, want request 2", recs[0].Body)
	}

	resp := do(t, srv, http.MethodDelete, "/debug/requests", "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("clear: status = %d", resp.StatusCode)
	}
	if n := len(records(t, srv, "")); n != 0 {
		t.Errorf("%d records after clear", n)
	}
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv("STUB_KEYS", "k1=chat-ui, k2=batch-jobs")
	t.Setenv("STUB_REWRITES", "batch-jobs:cloud-large=qwen3")
	t.Setenv("STUB_DENY", "blocked")
	t.Setenv("STUB_DEPRECATED", "k1=2026-12-01T08:00:00Z")
	cfg, err := configFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Keys["k2"] != "batch-jobs" || cfg.Rewrites["batch-jobs"]["cloud-large"] != "qwen3" || cfg.Deny[0] != "blocked" ||
		cfg.Deprecated["k1"] != "2026-12-01T08:00:00Z" {
		t.Errorf("cfg = %+v", cfg)
	}

	t.Setenv("STUB_REWRITES", "batch-jobs=qwen3")
	if _, err := configFromEnv(); err == nil {
		t.Error("want an error for a malformed rewrite")
	}
}

func TestConfigFromEnvCapacity(t *testing.T) {
	t.Setenv("STUB_CAPACITY", "5000")
	cfg, err := configFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Capacity != 5000 {
		t.Errorf("Capacity = %d, want 5000", cfg.Capacity)
	}

	for _, v := range []string{"0", "-1", "many"} {
		t.Setenv("STUB_CAPACITY", v)
		if _, err := configFromEnv(); err == nil {
			t.Errorf("STUB_CAPACITY=%s: want an error", v)
		}
	}
}

func TestUsageRejectsNonObjects(t *testing.T) {
	srv := newTestStub(t)
	for _, body := range []string{`null`, `true`, `"event"`, `[{"a":1}, 2]`, `[]` + "x"} {
		resp := do(t, srv, http.MethodPost, "/v1/usage", body, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, resp.StatusCode)
		}
	}
	resp := do(t, srv, http.MethodPost, "/v1/usage", `[]`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("empty batch: status = %d, want 200", resp.StatusCode)
	}
}

func TestUsageRedactsCredentials(t *testing.T) {
	srv := newTestStub(t)
	body := `{"request":{"headers":{"Authorization":"Bearer key-chat","host":"gw"}},"cookie":"c","n":12345678901234567890}`
	do(t, srv, http.MethodPost, "/v1/usage", body, nil)

	recs := records(t, srv, "usage")
	if len(recs) != 1 {
		t.Fatalf("recorded %d usage requests, want 1", len(recs))
	}
	got := string(recs[0].Body)
	for _, secret := range []string{"key-chat", `"c"`} {
		if strings.Contains(got, secret) {
			t.Errorf("stored body contains %s: %s", secret, got)
		}
	}
	for _, kept := range []string{`"host":"gw"`, `12345678901234567890`} {
		if !strings.Contains(got, kept) {
			t.Errorf("stored body lost %s: %s", kept, got)
		}
	}
}

func TestHeadersRedacted(t *testing.T) {
	srv := newTestStub(t)
	do(t, srv, http.MethodPost, "/v1/usage", `{"a":1}`, map[string]string{
		"Authorization":       "Bearer key-chat",
		"Proxy-Authorization": "Basic secret-proxy",
		"Cookie":              "session=secret-cookie",
		"X-Api-Key":           "secret-api-key",
		"Api-Key":             "secret-api-key-2",
		"X-Request-Id":        "req-1",
	})
	do(t, srv, http.MethodPost, "/v1/usage", `not json key-chat`, nil)

	recs := records(t, srv, "usage")
	b, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"key-chat", "secret-proxy", "secret-cookie", "secret-api-key"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("records contain %q: %s", secret, b)
		}
	}
	if got := recs[0].Headers["X-Request-Id"]; got != "req-1" {
		t.Errorf("X-Request-Id = %q, want it kept", got)
	}
	if got := recs[0].Headers["Authorization"]; !strings.HasPrefix(got, "Bearer <redacted") {
		t.Errorf("Authorization = %q, want the scheme kept", got)
	}
}

func TestDecideDeprecatedKey(t *testing.T) {
	srv := newTestStub(t)
	for key, want := range map[string]string{
		"key-chat-old": "2026-12-01T08:00:00Z",
		"key-chat":     "",
		// A denied request carries none, whatever its key.
		"key-blocked": "",
	} {
		resp := do(t, srv, http.MethodPost, "/v1/decide", `{"model":"qwen3"}`, map[string]string{"Authorization": "Bearer " + key})
		if got := resp.Header.Get("X-Aisa-Key-Deprecated"); got != want {
			t.Errorf("%s: X-Aisa-Key-Deprecated = %q, want %q", key, got, want)
		}
	}
}
