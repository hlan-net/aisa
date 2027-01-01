package admin

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hlan-net/aisa/internal/metrics"
	"github.com/hlan-net/aisa/internal/vault"
)

const (
	holderToken = "hvs.holder-token-0123456789"
	readerToken = "hvs.reader-token-0123456789"
	aisaToken   = "hvs.aisa-own-token-0123456789"
	providerKey = "sk-provider-key-abcdef0123456789"
)

// vaultServer is a Vault with three tokens: the holder's, which may list and write the provider
// credentials, a reader's, which Vault accepts and whose policy allows neither, and aisa's own,
// which may not touch the providers either.
type vaultServer struct {
	mu      sync.Mutex
	secrets map[string]map[string]any // path below secret/data/ → data
	version map[string]int
	// tokens are the tokens of the requests it has seen, in order.
	tokens []string
}

func (v *vaultServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	token := r.Header.Get("X-Vault-Token")
	v.tokens = append(v.tokens, token)
	deny := func() {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
	}
	if token != holderToken && token != readerToken && token != aisaToken {
		deny()
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	switch {
	case path == "auth/token/lookup-self":
		_, _ = w.Write([]byte(`{"data":{"display_name":"oidc-holder","policies":["default","aisa-holder"],"ttl":2700}}`))
	case token != holderToken:
		deny()
	case r.Method == "LIST" && path == "secret/metadata/aisa/providers":
		keys := []string{}
		for k := range v.secrets {
			keys = append(keys, strings.TrimPrefix(k, "aisa/providers/"))
		}
		if len(keys) == 0 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[]}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"keys": append(keys, "folder/")}})
	case r.Method == http.MethodPost && strings.HasPrefix(path, "secret/data/aisa/providers/"):
		var in struct {
			Data map[string]any `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		key := strings.TrimPrefix(path, "secret/data/")
		v.secrets[key] = in.Data
		v.version[key]++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"version": v.version[key]}})
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":["no handler for route"]}`))
	}
}

// providersHandler returns an admin handler whose Vault is a vaultServer, reached through the
// real client with aisa's own token, and everything the handler logs.
func providersHandler(t *testing.T) (*Handler, *vaultServer, *bytes.Buffer) {
	t.Helper()
	vs := &vaultServer{secrets: map[string]map[string]any{}, version: map[string]int{}}
	srv := httptest.NewServer(vs)
	t.Cleanup(srv.Close)
	vc, err := vault.New(vault.Options{Addr: srv.URL, Auth: vault.TokenAuth{Token: aisaToken}})
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := New(newMockConsul(), vc, metrics.New("test"), log, Options{
		UserVault: func(token string) UserVault { return vc.WithToken(token) },
	})
	return h, vs, logs
}

// elevatedRequest is a request as an ingress that terminated TLS passes it on, with token when
// it is not empty.
func elevatedRequest(method, target, token, body string) *http.Request {
	req := newJSONRequest(method, target, body)
	req.Header.Set("X-Forwarded-Proto", "https")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	return req
}

func serveReq(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("answer %q: %v", w.Body.String(), err)
	}
	return out.Code
}

func TestProviderCredentialWrittenWithTheUsersToken(t *testing.T) {
	h, vs, _ := providersHandler(t)

	w := serveReq(h, elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", holderToken, `{"api_key":"`+providerKey+`"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	if got := vs.secrets["aisa/providers/gemini"]["api_key"]; got != providerKey {
		t.Errorf("api_key in Vault = %v", got)
	}
	if strings.Contains(w.Body.String(), providerKey) {
		t.Errorf("the answer has the credential's value: %s", w.Body.String())
	}
	var out struct {
		Name    string `json:"name"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Name != "gemini" || out.Version != 1 {
		t.Errorf("answer = %s (%v)", w.Body.String(), err)
	}
	for _, tok := range vs.tokens {
		if tok != holderToken {
			t.Errorf("Vault saw the token %q: only the user's may be used", tok)
		}
	}

	// A second write is a new version, and the list has the name and no value.
	w = serveReq(h, elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", holderToken, `{"api_key":"`+providerKey+`-2"}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"version":2`) {
		t.Errorf("second write: status = %d, body %s", w.Code, w.Body.String())
	}
	w = serveReq(h, elevatedRequest(http.MethodGet, "/admin/api/providers", holderToken, ""))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `[{"name":"gemini"}]` {
		t.Errorf("list: status = %d, body %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", w.Header().Get("Cache-Control"))
	}
}

func TestProvidersListIsEmptyWhenVaultHasNone(t *testing.T) {
	h, _, _ := providersHandler(t)
	w := serveReq(h, elevatedRequest(http.MethodGet, "/admin/api/providers", holderToken, ""))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `[]` {
		t.Errorf("status = %d, body %s", w.Code, w.Body.String())
	}
}

func TestElevatedRequestsNeedAToken(t *testing.T) {
	h, vs, _ := providersHandler(t)
	for _, req := range []*http.Request{
		elevatedRequest(http.MethodGet, "/admin/api/vault/self", "", ""),
		elevatedRequest(http.MethodGet, "/admin/api/providers", "", ""),
		elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", "", `{"api_key":"`+providerKey+`"}`),
	} {
		w := serveReq(h, req)
		if w.Code != http.StatusUnauthorized || errorCode(t, w) != "vault_token_required" {
			t.Errorf("%s %s: status = %d, body %s", req.Method, req.URL.Path, w.Code, w.Body.String())
		}
	}
	if len(vs.tokens) != 0 || len(vs.secrets) != 0 {
		t.Errorf("Vault was called %d times and has %d secrets: without a token nothing may reach it, least of all with aisa's own",
			len(vs.tokens), len(vs.secrets))
	}
}

func TestATokenThatVaultRefusesWritesNothing(t *testing.T) {
	h, vs, _ := providersHandler(t)
	for name, token := range map[string]string{
		"a token Vault does not know":             "hvs.revoked",
		"a token whose policy does not allow it":  readerToken,
		"aisa's own token, sent as if the user's": aisaToken,
	} {
		w := serveReq(h, elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", token, `{"api_key":"`+providerKey+`"}`))
		if w.Code != http.StatusForbidden || errorCode(t, w) != "vault_forbidden" {
			t.Errorf("%s: write: status = %d, body %s", name, w.Code, w.Body.String())
		}
		w = serveReq(h, elevatedRequest(http.MethodGet, "/admin/api/providers", token, ""))
		if w.Code != http.StatusForbidden || errorCode(t, w) != "vault_forbidden" {
			t.Errorf("%s: list: status = %d, body %s", name, w.Code, w.Body.String())
		}
	}
	if len(vs.secrets) != 0 {
		t.Errorf("Vault has %v: a refused write must write nothing", vs.secrets)
	}
	w := serveReq(h, elevatedRequest(http.MethodGet, "/admin/api/vault/self", "hvs.revoked", ""))
	if w.Code != http.StatusForbidden || errorCode(t, w) != "vault_forbidden" {
		t.Errorf("self with an unknown token: status = %d, body %s", w.Code, w.Body.String())
	}
}

func TestVaultSelfShowsWhoseTokenItIs(t *testing.T) {
	h, _, _ := providersHandler(t)
	w := serveReq(h, elevatedRequest(http.MethodGet, "/admin/api/vault/self", readerToken, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	var self VaultSelf
	if err := json.Unmarshal(w.Body.Bytes(), &self); err != nil {
		t.Fatal(err)
	}
	if self.DisplayName != "oidc-holder" || len(self.Policies) != 2 || self.TTL != 2700 {
		t.Errorf("self = %+v", self)
	}
}

func TestElevatedRequestsNeedTLS(t *testing.T) {
	h, vs, _ := providersHandler(t)
	body := `{"api_key":"` + providerKey + `"}`
	put := func(edit func(*http.Request)) *httptest.ResponseRecorder {
		req := newJSONRequest(http.MethodPut, "/admin/api/providers/gemini", body)
		req.Header.Set("X-Vault-Token", holderToken)
		edit(req)
		return serveReq(h, req)
	}

	// httptest's requests come from 192.0.2.1, which is not this machine.
	for name, edit := range map[string]func(*http.Request){
		"plain HTTP from another address": func(*http.Request) {},
		"forwarded as http":               func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "http") },
		"an address that is not one":      func(r *http.Request) { r.RemoteAddr = "localhost:1234" },
	} {
		w := put(edit)
		if w.Code != http.StatusForbidden || errorCode(t, w) != "tls_required" {
			t.Errorf("%s: status = %d, body %s", name, w.Code, w.Body.String())
		}
	}
	if len(vs.tokens) != 0 {
		t.Errorf("Vault was called %d times for requests refused for their transport", len(vs.tokens))
	}
	for _, target := range []string{"/admin/api/vault/self", "/admin/api/providers"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("X-Vault-Token", holderToken)
		if w := serveReq(h, req); w.Code != http.StatusForbidden || errorCode(t, w) != "tls_required" {
			t.Errorf("GET %s: status = %d, body %s", target, w.Code, w.Body.String())
		}
	}

	for name, edit := range map[string]func(*http.Request){
		"TLS that aisa terminated": func(r *http.Request) { r.TLS = &tls.ConnectionState{} },
		"loopback, IPv4":           func(r *http.Request) { r.RemoteAddr = "127.0.0.1:40000" },
		"loopback, IPv6":           func(r *http.Request) { r.RemoteAddr = "[::1]:40000" },
		"forwarded as https":       func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https") },
		"forwarded by two proxies": func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "HTTPS, http") },
	} {
		if w := put(edit); w.Code != http.StatusOK {
			t.Errorf("%s: status = %d, body %s", name, w.Code, w.Body.String())
		}
	}
}

func TestProviderCredentialRequestsThatAreRefused(t *testing.T) {
	h, vs, _ := providersHandler(t)
	long := strings.Repeat("k", maxProviderKey+1)
	for name, c := range map[string]struct{ target, body string }{
		"a name with a slash":           {"/admin/api/providers/a%2Fb", `{"api_key":"k"}`},
		"a name that starts with a dot": {"/admin/api/providers/.hidden", `{"api_key":"k"}`},
		"a name with a space":           {"/admin/api/providers/my%20key", `{"api_key":"k"}`},
		"no api_key":                    {"/admin/api/providers/gemini", `{}`},
		"an empty api_key":              {"/admin/api/providers/gemini", `{"api_key":""}`},
		"an api_key of another type":    {"/admin/api/providers/gemini", `{"api_key":12345678}`},
		"a body that is not JSON":       {"/admin/api/providers/gemini", providerKey},
		"a trailing newline":            {"/admin/api/providers/gemini", `{"api_key":"` + providerKey + `\n"}`},
		"a control character":           {"/admin/api/providers/gemini", `{"api_key":"sk-\u0000abc"}`},
		"a C1 control character":        {"/admin/api/providers/gemini", `{"api_key":"sk-\u0085abc"}`},
		"too long":                      {"/admin/api/providers/gemini", `{"api_key":"` + long + `"}`},
	} {
		w := serveReq(h, elevatedRequest(http.MethodPut, c.target, holderToken, c.body))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, body %s", name, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), providerKey) {
			t.Errorf("%s: the answer repeats the credential: %s", name, w.Body.String())
		}
	}
	if len(vs.secrets) != 0 {
		t.Errorf("Vault has %v, want nothing written", vs.secrets)
	}

	// Cross-site, and not JSON: as the other writes of the admin API.
	req := elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", holderToken, `{"api_key":"k"}`)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if w := serveReq(h, req); w.Code != http.StatusForbidden {
		t.Errorf("cross-site: status = %d", w.Code)
	}
	req = elevatedRequest(http.MethodGet, "/admin/api/providers", holderToken, "")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if w := serveReq(h, req); w.Code != http.StatusForbidden {
		t.Errorf("cross-site list: status = %d", w.Code)
	}
	req = elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", holderToken, `{"api_key":"k"}`)
	req.Header.Set("Content-Type", "text/plain")
	if w := serveReq(h, req); w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain: status = %d", w.Code)
	}
}

// Neither the token nor the credential may reach a log line or an answer, whatever the outcome.
func TestTheTokenAndTheCredentialAreNeverLoggedOrReturned(t *testing.T) {
	h, _, logs := providersHandler(t)
	body := `{"api_key":"` + providerKey + `"}`
	var answers strings.Builder
	for _, req := range []*http.Request{
		elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", holderToken, body),
		elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", readerToken, body),
		elevatedRequest(http.MethodPut, "/admin/api/providers/bad%20name", holderToken, body),
		elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", holderToken, body+"x"),
		elevatedRequest(http.MethodPut, "/admin/api/providers/gemini", holderToken, `{"api_key":" `+providerKey+`"}`),
		elevatedRequest(http.MethodGet, "/admin/api/providers", holderToken, ""),
		elevatedRequest(http.MethodGet, "/admin/api/providers", readerToken, ""),
		elevatedRequest(http.MethodGet, "/admin/api/vault/self", holderToken, ""),
		newJSONRequest(http.MethodPut, "/admin/api/providers/gemini", body),
	} {
		if req.Header.Get("X-Vault-Token") == "" {
			req.Header.Set("X-Vault-Token", holderToken) // the last one: refused for its transport
		}
		w := serveReq(h, req)
		answers.WriteString(w.Body.String())
		for k, vals := range w.Header() {
			answers.WriteString(k + strings.Join(vals, ""))
		}
	}
	if logs.Len() == 0 {
		t.Fatal("nothing was logged, so this test shows nothing")
	}
	for what, secret := range map[string]string{"the holder's token": holderToken, "the reader's token": readerToken, "the credential": providerKey} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("%s is in the log:\n%s", what, logs.String())
		}
		if strings.Contains(answers.String(), secret) {
			t.Errorf("%s is in an answer:\n%s", what, answers.String())
		}
	}
}

func TestVaultUnreachableIsNotARefusal(t *testing.T) {
	vc, err := vault.New(vault.Options{Addr: "http://127.0.0.1:1", Auth: vault.TokenAuth{Token: aisaToken}})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	h := New(newMockConsul(), vc, metrics.New("test"), log, Options{
		UserVault: func(token string) UserVault { return vc.WithToken(token) },
	})
	w := serveReq(h, elevatedRequest(http.MethodGet, "/admin/api/providers", holderToken, ""))
	if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), holderToken) {
		t.Errorf("status = %d, body %s", w.Code, w.Body.String())
	}
}

func TestElevatedRequestsWithoutAVault(t *testing.T) {
	h, _, _ := setupTestHandler()
	w := serveReq(h, elevatedRequest(http.MethodGet, "/admin/api/providers", holderToken, ""))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}
