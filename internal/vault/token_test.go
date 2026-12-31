package vault

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// kubernetesClient returns a client that logs in as aisa's own identity.
func kubernetesClient(t *testing.T, addr string) *Client {
	t.Helper()
	jwt := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(jwt, []byte("sa-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Options{Addr: addr, Auth: KubernetesAuth{Mount: "kubernetes", Role: "aisa", TokenPath: jwt}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestWithTokenUsesOnlyTheGivenToken(t *testing.T) {
	f, srv := newFakeVault(t)
	f.valid["holder"] = true
	c := kubernetesClient(t, srv.URL)
	ctx := context.Background()

	version, err := c.WithToken("holder").Write(ctx, "secret", "aisa/providers/cloud", map[string]any{"api_key": "k"}, -1)
	if err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Errorf("version = %d, want the one Vault answered", version)
	}
	keys, err := c.WithToken("holder").List(ctx, "secret", "aisa/providers")
	if err != nil || len(keys) != 1 || keys[0] != "cloud" {
		t.Errorf("List = %v, %v", keys, err)
	}
	if f.logins != 0 {
		t.Errorf("logins = %d: a call with a given token must not log in as aisa", f.logins)
	}
	if f.secrets["secret/aisa/providers/cloud"]["api_key"] != "k" {
		t.Errorf("secret = %v", f.secrets["secret/aisa/providers/cloud"])
	}
}

func TestWithTokenThatVaultRefusesDoesNotFallBackToAisasToken(t *testing.T) {
	f, srv := newFakeVault(t)
	c := kubernetesClient(t, srv.URL)
	ctx := context.Background()
	// aisa has a token of its own, which Vault accepts.
	if err := c.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	logins, lookups := f.logins, f.lookups

	_, err := c.WithToken("revoked").Write(ctx, "secret", "aisa/providers/cloud", map[string]any{"api_key": "k"}, -1)
	if !IsForbidden(err) {
		t.Fatalf("err = %v, want Vault's 403", err)
	}
	if _, ok := f.secrets["secret/aisa/providers/cloud"]; ok {
		t.Error("the secret was written: the call fell back to aisa's own token")
	}
	if f.logins != logins || f.lookups != lookups {
		t.Errorf("logins %d → %d, lookups %d → %d: a refused token must cause no login and no question about aisa's token",
			logins, f.logins, lookups, f.lookups)
	}
}

func TestWithTokenDeniedByPolicy(t *testing.T) {
	f, srv := newFakeVault(t)
	f.valid["reader"] = true
	f.denied = map[string]bool{"secret/data/aisa/providers/cloud": true}
	c := kubernetesClient(t, srv.URL)

	_, err := c.WithToken("reader").Write(context.Background(), "secret", "aisa/providers/cloud", map[string]any{"api_key": "k"}, -1)
	if !IsForbidden(err) {
		t.Fatalf("err = %v, want Vault's 403", err)
	}
	if f.logins != 0 || f.lookups != 0 {
		t.Errorf("logins = %d, lookups = %d, want none", f.logins, f.lookups)
	}
}

func TestWithEmptyTokenMakesNoRequest(t *testing.T) {
	f, srv := newFakeVault(t)
	c := kubernetesClient(t, srv.URL)
	ctx := context.Background()
	tc := c.WithToken("")
	if _, err := tc.List(ctx, "secret", "aisa/providers"); !errors.Is(err, ErrNoToken) {
		t.Errorf("List: err = %v, want ErrNoToken", err)
	}
	if _, err := tc.Write(ctx, "secret", "aisa/providers/cloud", map[string]any{"api_key": "k"}, -1); !errors.Is(err, ErrNoToken) {
		t.Errorf("Write: err = %v, want ErrNoToken", err)
	}
	if _, err := tc.LookupSelf(ctx); !errors.Is(err, ErrNoToken) {
		t.Errorf("LookupSelf: err = %v, want ErrNoToken", err)
	}
	if f.logins != 0 {
		t.Errorf("logins = %d, want 0", f.logins)
	}
}

func TestLookupSelf(t *testing.T) {
	f, srv := newFakeVault(t)
	f.valid["holder"] = true
	f.self = `{"display_name":"oidc-holder","policies":["default","aisa-holder"],"ttl":2700}`
	c := kubernetesClient(t, srv.URL)

	info, err := c.WithToken("holder").LookupSelf(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.DisplayName != "oidc-holder" || len(info.Policies) != 2 || info.Policies[1] != "aisa-holder" || info.TTL != 45*time.Minute {
		t.Errorf("info = %+v", info)
	}
	if _, err := c.WithToken("revoked").LookupSelf(context.Background()); !IsForbidden(err) {
		t.Errorf("err = %v, want Vault's 403", err)
	}
	if f.logins != 0 {
		t.Errorf("logins = %d, want 0", f.logins)
	}
}

func TestWithTokenListWithoutVaultsFieldsIsAnError(t *testing.T) {
	f, srv := newFakeVault(t)
	f.valid["holder"] = true
	f.ok = `{"hello":"proxy"}`
	c := kubernetesClient(t, srv.URL)
	if _, err := c.WithToken("holder").List(context.Background(), "secret", "aisa/providers"); !errors.Is(err, errNoEnvelope) {
		t.Errorf("err = %v, want errNoEnvelope", err)
	}
}
