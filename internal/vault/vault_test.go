package vault

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeVault serves the endpoints the client uses. Tokens it issued are valid until revoked.
type fakeVault struct {
	mu      sync.Mutex
	logins  int
	valid   map[string]bool
	secrets map[string]map[string]any // "mount/path" → data
	// versions are the current version numbers of the secrets written; 1 for one put in secrets
	// directly.
	versions map[string]int
	lastJWT  string
	// denied are paths that the policy of every token forbids.
	denied map[string]bool
	// notFound, when set, is the body of a 404 that answers every request for data.
	notFound string
	// ok, when set, is the body of a 200 that answers every request for data.
	ok      string
	lookups int
	// self, when set, is the data of the answer to lookup-self.
	self string
}

func newFakeVault(t *testing.T) (*fakeVault, *httptest.Server) {
	t.Helper()
	f := &fakeVault{valid: map[string]bool{"root": true}, secrets: map[string]map[string]any{}, versions: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeVault) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1/")

	if path == "auth/kubernetes/login" && r.Method == http.MethodPost {
		f.login(w, r)
		return
	}
	if !f.valid[r.Header.Get("X-Vault-Token")] {
		writeStatus(w, http.StatusForbidden, `{"errors":["permission denied"]}`)
		return
	}
	switch {
	case path == "auth/token/lookup-self":
		f.lookups++
		if f.self != "" {
			_, _ = w.Write([]byte(`{"data":` + f.self + `}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{}}`))
	case f.denied[path]:
		writeStatus(w, http.StatusForbidden, `{"errors":["1 error occurred:\n\t* permission denied\n\n"]}`)
	case f.notFound != "":
		writeStatus(w, http.StatusNotFound, f.notFound)
	case f.ok != "":
		_, _ = w.Write([]byte(f.ok))
	case r.Method == "LIST" && strings.HasPrefix(path, "secret/metadata/"):
		f.list(w, strings.TrimPrefix(path, "secret/metadata/"))
	case r.Method == http.MethodGet && strings.HasPrefix(path, "secret/data/"):
		f.read(w, strings.TrimPrefix(path, "secret/data/"))
	case r.Method == http.MethodPost && strings.HasPrefix(path, "secret/data/"):
		f.write(w, r, "secret/"+strings.TrimPrefix(path, "secret/data/"))
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "secret/metadata/"):
		f.delete(w, strings.TrimPrefix(path, "secret/metadata/"))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeVault) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Role, JWT string }
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.Role != "aisa" || in.JWT != "sa-jwt" {
		writeStatus(w, http.StatusBadRequest, `{"errors":["permission denied"]}`)
		return
	}
	f.logins++
	f.lastJWT = in.JWT
	token := "k8s-token-" + string(rune('a'+f.logins))
	f.valid[token] = true
	_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": token, "lease_duration": 3600}})
}

func (f *fakeVault) list(w http.ResponseWriter, path string) {
	prefix := "secret/" + path + "/"
	var keys []string
	for k := range f.secrets {
		if name, ok := strings.CutPrefix(k, prefix); ok {
			keys = append(keys, name)
		}
	}
	if len(keys) == 0 {
		writeStatus(w, http.StatusNotFound, `{"errors":[]}`)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"keys": keys}})
}

func (f *fakeVault) read(w http.ResponseWriter, path string) {
	data, ok := f.secrets["secret/"+path]
	if !ok {
		writeStatus(w, http.StatusNotFound, `{"errors":[]}`)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
		"data": data, "metadata": map[string]any{"version": f.version("secret/" + path)}}})
}

func (f *fakeVault) version(key string) int {
	if _, ok := f.secrets[key]; !ok {
		return 0
	}
	return max(f.versions[key], 1)
}

// write answers as Vault does to a KV v2 write with check-and-set.
func (f *fakeVault) write(w http.ResponseWriter, r *http.Request, key string) {
	var in struct {
		Options struct{ CAS *int } `json:"options"`
		Data    map[string]any     `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Data == nil {
		writeStatus(w, http.StatusBadRequest, `{"errors":["no data provided"]}`)
		return
	}
	if in.Options.CAS != nil && *in.Options.CAS != f.version(key) {
		writeStatus(w, http.StatusBadRequest, `{"errors":["check-and-set parameter did not match the current version"]}`)
		return
	}
	f.versions[key] = f.version(key) + 1
	f.secrets[key] = in.Data
	_, _ = w.Write([]byte(`{"data":{"version":1}}`))
}

func (f *fakeVault) delete(w http.ResponseWriter, path string) {
	key := "secret/" + path
	if _, ok := f.secrets[key]; !ok {
		writeStatus(w, http.StatusNotFound, `{"errors":[]}`)
		return
	}
	delete(f.secrets, key)
	w.WriteHeader(http.StatusNoContent)
}

func writeStatus(w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func TestTokenAuthListAndRead(t *testing.T) {
	f, srv := newFakeVault(t)
	f.secrets["secret/aisa/consumers/chat-ui"] = map[string]any{"key_sha256": "abc"}
	c, err := New(Options{Addr: srv.URL, Auth: TokenAuth{Token: "root"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	keys, err := c.List(ctx, "secret", "aisa/consumers")
	if err != nil || len(keys) != 1 || keys[0] != "chat-ui" {
		t.Fatalf("List = %v, %v", keys, err)
	}
	data, err := c.Read(ctx, "secret", "aisa/consumers/chat-ui")
	if err != nil || data["key_sha256"] != "abc" {
		t.Fatalf("Read = %v, %v", data, err)
	}
	if _, err := c.Read(ctx, "secret", "aisa/consumers/nobody"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read of a missing secret: err = %v, want ErrNotFound", err)
	}
	if _, err := c.List(ctx, "secret", "aisa/empty"); !errors.Is(err, ErrNotFound) {
		t.Errorf("List of an empty path: err = %v, want ErrNotFound", err)
	}
	if err := c.Probe(ctx); err != nil {
		t.Errorf("Probe: %v", err)
	}
}

func TestWriteAndDelete(t *testing.T) {
	_, srv := newFakeVault(t)
	c, err := New(Options{Addr: srv.URL, Auth: TokenAuth{Token: "root"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Write
	err = c.Write(ctx, "secret", "aisa/consumers/new-app", map[string]any{"key_sha256": "hash123"}, -1)
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	data, err := c.Read(ctx, "secret", "aisa/consumers/new-app")
	if err != nil || data["key_sha256"] != "hash123" {
		t.Fatalf("Read after Write: data=%v, err=%v", data, err)
	}

	// Delete
	err = c.Delete(ctx, "secret", "aisa/consumers/new-app")
	if err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := c.Read(ctx, "secret", "aisa/consumers/new-app"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Read after Delete: expected ErrNotFound, got %v", err)
	}

	// Delete non-existent returns nil
	err = c.Delete(ctx, "secret", "aisa/consumers/non-existent")
	if err != nil {
		t.Fatalf("Delete non-existent failed: %v", err)
	}
}

func TestKubernetesAuthLogsInOnceAndAgainAfterRevocation(t *testing.T) {
	f, srv := newFakeVault(t)
	f.secrets["secret/aisa/consumers/a"] = map[string]any{"x": "1"}
	jwt := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(jwt, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{Addr: srv.URL, Auth: KubernetesAuth{Mount: "kubernetes", Role: "aisa", TokenPath: jwt}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	for range 3 {
		if _, err := c.Read(ctx, "secret", "aisa/consumers/a"); err != nil {
			t.Fatal(err)
		}
	}
	if f.logins != 1 {
		t.Errorf("logins = %d after three reads, want 1", f.logins)
	}
	if f.lastJWT != "sa-jwt" {
		t.Errorf("jwt = %q, want the file's content without the newline", f.lastJWT)
	}

	// Revoke all tokens: the next request gets 403, logs in again and succeeds.
	f.mu.Lock()
	f.valid = map[string]bool{}
	f.mu.Unlock()
	if _, err := c.Read(ctx, "secret", "aisa/consumers/a"); err != nil {
		t.Fatalf("read after revocation: %v", err)
	}
	if f.logins != 2 {
		t.Errorf("logins = %d, want 2", f.logins)
	}
}

func TestTokenRenewedBeforeItExpires(t *testing.T) {
	f, srv := newFakeVault(t)
	f.secrets["secret/aisa/consumers/a"] = map[string]any{"x": "1"}
	jwt := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(jwt, []byte("sa-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_000, 0)
	c, err := New(Options{Addr: srv.URL, Auth: KubernetesAuth{Mount: "kubernetes", Role: "aisa", TokenPath: jwt},
		Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.Read(ctx, "secret", "aisa/consumers/a"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(58 * time.Minute) // lease 60 min, renewed a minute before its end
	if _, err := c.Read(ctx, "secret", "aisa/consumers/a"); err != nil {
		t.Fatal(err)
	}
	if f.logins != 1 {
		t.Errorf("logins = %d at 58 min, want 1", f.logins)
	}
	now = now.Add(90 * time.Second)
	if _, err := c.Read(ctx, "secret", "aisa/consumers/a"); err != nil {
		t.Fatal(err)
	}
	if f.logins != 2 {
		t.Errorf("logins = %d at 59.5 min, want 2", f.logins)
	}
}

func TestLoginFailure(t *testing.T) {
	_, srv := newFakeVault(t)
	jwt := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(jwt, []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{Addr: srv.URL, Auth: KubernetesAuth{Mount: "kubernetes", Role: "aisa", TokenPath: jwt}})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Probe(context.Background())
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusBadRequest || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("err = %v, want the login's 400 with Vault's message", err)
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Options{Addr: "vault:8200", Auth: TokenAuth{Token: "x"}}); err == nil {
		t.Error("want an error for an address without a scheme")
	}
	if _, err := New(Options{Addr: "http://vault:8200"}); err == nil {
		t.Error("want an error without an auth method")
	}
	if _, err := New(Options{Addr: "https://vault:8200", Auth: TokenAuth{Token: "x"}, CACert: "/no/such/file"}); err == nil {
		t.Error("want an error for a missing CA file")
	}
}

func TestNotFoundIsOnlyWhatVaultSaysAboutItsData(t *testing.T) {
	f, srv := newFakeVault(t)
	c, err := New(Options{Addr: srv.URL, Auth: TokenAuth{Token: "root"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	for name, tc := range map[string]struct {
		body     string
		notFound bool
	}{
		"a path without data":         {`{"errors":[]}`, true},
		"a deleted version":           {`{"data":{"data":null,"metadata":{"deletion_time":"2026-01-01T00:00:00Z"}}}`, true},
		"a destroyed version":         {`{"data":{"data":null,"metadata":{"deletion_time":"","destroyed":true}}}`, true},
		"a mount that does not exist": {`{"errors":["no handler for route \"nomount/metadata/aisa/consumers/\". route entry not found."]}`, false},
		"a proxy in front of Vault":   {`<html><body>404 Not Found</body></html>`, false},
		"a proxy's empty object":      {`{}`, false},
		"a proxy's JSON null":         {`null`, false},
		"a proxy's JSON message":      {`{"message":"not found"}`, false},
		"errors that are null":        {`{"errors":null}`, false},
		"an empty answer":             {``, false},
	} {
		f.mu.Lock()
		f.notFound = tc.body
		f.mu.Unlock()
		if tc.body == "" {
			// The fake answers from its data when notFound is empty; a bare 404 comes from the default.
			_, err = c.List(ctx, "nomount", "aisa/consumers")
		} else {
			_, err = c.List(ctx, "secret", "aisa/consumers")
		}
		if got := errors.Is(err, ErrNotFound); got != tc.notFound {
			t.Errorf("%s: ErrNotFound = %v, want %v (err: %v)", name, got, tc.notFound, err)
		}
		var se *StatusError
		if !tc.notFound && (!errors.As(err, &se) || se.Code != http.StatusNotFound) {
			t.Errorf("%s: err = %v, want a StatusError with 404", name, err)
		}
	}
}

func TestASuccessWithoutVaultsFieldsIsAnError(t *testing.T) {
	f, srv := newFakeVault(t)
	c, err := New(Options{Addr: srv.URL, Auth: TokenAuth{Token: "root"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, body := range []string{`{}`, `null`, `{"data":null}`, `{"data":{}}`, `{"data":{"keys":null}}`} {
		f.mu.Lock()
		f.ok = body
		f.mu.Unlock()
		if keys, err := c.List(ctx, "secret", "aisa/consumers"); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("List %s: %v, %v, want an error other than ErrNotFound", body, keys, err)
		}
		if data, err := c.Read(ctx, "secret", "aisa/consumers/a"); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("Read %s: %v, %v, want an error other than ErrNotFound", body, data, err)
		}
	}

	f.mu.Lock()
	f.ok = `{"data":{"keys":[]}}`
	f.mu.Unlock()
	if keys, err := c.List(ctx, "secret", "aisa/consumers"); err != nil || len(keys) != 0 {
		t.Errorf("an empty list from Vault: %v, %v", keys, err)
	}
	f.mu.Lock()
	f.ok = `{"data":{"data":null,"metadata":{"deletion_time":"2026-01-01T00:00:00Z"}}}`
	f.mu.Unlock()
	if _, err := c.Read(ctx, "secret", "aisa/consumers/a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a deleted version answered with 200: %v, want ErrNotFound", err)
	}
}

func TestNamesAreEscaped(t *testing.T) {
	f, srv := newFakeVault(t)
	f.secrets["secret/aisa/consumers/a"] = map[string]any{"owner": "a"}
	names := []string{"a?b", "a#b", "50%", "with space", "a%3Fb"}
	for _, n := range names {
		f.secrets["secret/aisa/consumers/"+n] = map[string]any{"owner": n}
	}
	c, err := New(Options{Addr: srv.URL, Auth: TokenAuth{Token: "root"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		data, err := c.Read(context.Background(), "secret", "aisa/consumers/"+n)
		if err != nil {
			t.Errorf("%q: %v", n, err)
			continue
		}
		if data["owner"] != n {
			t.Errorf("%q: read the secret of %q", n, data["owner"])
		}
	}
}

func TestDeniedByPolicyDoesNotLogInAgain(t *testing.T) {
	f, srv := newFakeVault(t)
	f.denied = map[string]bool{"secret/metadata/aisa/consumers": true}
	jwt := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(jwt, []byte("sa-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{Addr: srv.URL, Auth: KubernetesAuth{Mount: "kubernetes", Role: "aisa", TokenPath: jwt}})
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		_, err := c.List(context.Background(), "secret", "aisa/consumers")
		var se *StatusError
		if !errors.As(err, &se) || se.Code != http.StatusForbidden {
			t.Fatalf("err = %v, want Vault's 403", err)
		}
	}
	if f.logins != 1 {
		t.Errorf("logins = %d after five denied requests, want 1: each login leaves a token in Vault", f.logins)
	}
}

func TestFixedTokenThatVaultRejects(t *testing.T) {
	f, srv := newFakeVault(t)
	c, err := New(Options{Addr: srv.URL, Auth: TokenAuth{Token: "revoked"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Read(context.Background(), "secret", "aisa/consumers/a")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusForbidden {
		t.Errorf("err = %v, want Vault's 403", err)
	}
	if f.logins != 0 {
		t.Errorf("logins = %d, want 0 with a fixed token", f.logins)
	}
}

func TestOnlyOneLoginWhenSeveralRequestsFindTheTokenRevoked(t *testing.T) {
	f, srv := newFakeVault(t)
	f.secrets["secret/aisa/consumers/a"] = map[string]any{"x": "1"}
	jwt := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(jwt, []byte("sa-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{Addr: srv.URL, Auth: KubernetesAuth{Mount: "kubernetes", Role: "aisa", TokenPath: jwt}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.Read(ctx, "secret", "aisa/consumers/a"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.valid = map[string]bool{}
	f.mu.Unlock()

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := c.Read(ctx, "secret", "aisa/consumers/a"); err != nil {
				t.Errorf("read after revocation: %v", err)
			}
		})
	}
	wg.Wait()
	if f.logins != 2 {
		t.Errorf("logins = %d, want 2: the first one and one after the revocation", f.logins)
	}
}

func TestWriteWithCheckAndSet(t *testing.T) {
	_, srv := newFakeVault(t)
	c, err := New(Options{Addr: srv.URL, Auth: TokenAuth{Token: "root"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const path = "aisa/consumers/batch-jobs"

	if _, v, err := c.ReadVersion(ctx, "secret", path); !errors.Is(err, ErrNotFound) || v != 0 {
		t.Fatalf("ReadVersion of a missing secret = %d, %v; want 0, ErrNotFound", v, err)
	}
	if err := c.Write(ctx, "secret", path, map[string]any{"key_sha256": "a"}, 0); err != nil {
		t.Fatalf("first write: %v", err)
	}
	// A second writer that also read "no secret" loses.
	if err := c.Write(ctx, "secret", path, map[string]any{"key_sha256": "b"}, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("write on a stale version: err = %v, want ErrConflict", err)
	}
	data, v, err := c.ReadVersion(ctx, "secret", path)
	if err != nil || v != 1 || data["key_sha256"] != "a" {
		t.Fatalf("ReadVersion = %v, %d, %v; want a at version 1", data, v, err)
	}
	if err := c.Write(ctx, "secret", path, map[string]any{"key_sha256": "a,b"}, v); err != nil {
		t.Fatalf("write on the version read: %v", err)
	}
	if data, v, _ := c.ReadVersion(ctx, "secret", path); v != 2 || data["key_sha256"] != "a,b" {
		t.Fatalf("after the second write: %v at %d", data, v)
	}
}

func TestNumbersInASecretAreWrittenBackAsTheyWere(t *testing.T) {
	var written string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			written = string(b)
			_, _ = w.Write([]byte(`{"data":{"version":2}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"data":{"key_sha256":"a","holder_id":9007199254740993},"metadata":{"version":1}}}`))
	}))
	t.Cleanup(srv.Close)
	c, err := New(Options{Addr: srv.URL, Auth: TokenAuth{Token: "root"}})
	if err != nil {
		t.Fatal(err)
	}
	data, v, err := c.ReadVersion(context.Background(), "secret", "aisa/consumers/batch-jobs")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Write(context.Background(), "secret", "aisa/consumers/batch-jobs", data, v); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(written, `"holder_id":9007199254740993`) {
		t.Errorf("written %s: an integer above 2^53 was changed", written)
	}
}

func TestADeletedVersionKeepsItsNumberForCheckAndSet(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		// Vault's KV v2 answers a read of a deleted current version with 404 and its metadata.
		"404 with metadata": {http.StatusNotFound, `{"data":{"data":null,"metadata":{"deletion_time":"2026-01-01T00:00:00Z","version":4}}}`},
		"200 with metadata": {http.StatusOK, `{"data":{"data":null,"metadata":{"destroyed":true,"version":4}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeStatus(w, tc.status, tc.body)
			}))
			defer srv.Close()
			c, _ := New(Options{Addr: srv.URL, Auth: TokenAuth{Token: "root"}})
			_, v, err := c.ReadVersion(context.Background(), "secret", "aisa/consumers/batch-jobs")
			if !errors.Is(err, ErrNotFound) || v != 4 {
				t.Errorf("ReadVersion = %d, %v; want 4, ErrNotFound", v, err)
			}
		})
	}
}
