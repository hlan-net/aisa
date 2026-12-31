package admin

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/hlan-net/aisa/internal/consumers"
	"github.com/hlan-net/aisa/internal/vault"
)

// A provider credential is the one thing in the admin interface that aisa's own identity may
// not write: its Vault policy covers the consumers only, so that the service which answers the
// consumers holds no provider's key. These requests are therefore made with a Vault token that
// the person using the interface supplies (#133). aisa uses the token for the Vault calls of the
// request that carries it; it does not store it, and neither the token nor a credential's value
// goes into a log line, an error message or a response.

// headerVaultToken carries the user's own Vault token, under the name Vault itself uses.
const headerVaultToken = "X-Vault-Token"

const pathProviders = "/providers"

// maxProviderKey bounds a provider credential's value; the keys and tokens of today's providers
// are a few hundred bytes at most.
const maxProviderKey = 8 << 10

// The codes of the errors an elevated request can be refused with, in the answer's "code".
const (
	codeTLSRequired        = "tls_required"
	codeVaultTokenRequired = "vault_token_required"
	codeVaultForbidden     = "vault_forbidden"
)

// UserVault is Vault as one user's token sees it; vault.TokenClient implements it.
type UserVault interface {
	List(ctx context.Context, mount, path string) ([]string, error)
	Write(ctx context.Context, mount, path string, data map[string]any, cas int) (int, error)
	LookupSelf(ctx context.Context) (vault.TokenInfo, error)
}

// ProviderItem is a provider credential in Vault: its name, the `key` a backend names it by.
// The value is never part of it.
type ProviderItem struct {
	Name string `json:"name"`
}

// VaultSelf is what Vault says about the token a request carried.
type VaultSelf struct {
	DisplayName string   `json:"display_name"`
	Policies    []string `json:"policies"`
	// TTL is the seconds the token has left; 0 for a token that does not expire.
	TTL int64 `json:"ttl"`
}

// writeCoded writes an error with a code that the page and a script can act on.
func writeCoded(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// elevated guards a request made with the user's own Vault token: it is refused unless it
// arrived over TLS as far as aisa can tell, and unless it carries a token. next gets Vault as
// that token sees it.
func (h *Handler) elevated(next func(w http.ResponseWriter, r *http.Request, uv UserVault)) http.HandlerFunc {
	return protectJSON(func(w http.ResponseWriter, r *http.Request) {
		// Neither a list of names nor a token's policies belongs in a cache.
		w.Header().Set("Cache-Control", "no-store")
		if !arrivedSecurely(r) {
			writeCoded(w, http.StatusForbidden, codeTLSRequired,
				"a request with a Vault token must arrive over TLS: through an ingress that terminates TLS, or from this machine (a port-forward)")
			return
		}
		token := r.Header.Get(headerVaultToken)
		if token == "" {
			writeCoded(w, http.StatusUnauthorized, codeVaultTokenRequired,
				"this needs your own Vault token, in the header "+headerVaultToken)
			return
		}
		if h.opts.UserVault == nil {
			writeError(w, http.StatusServiceUnavailable, "aisa has no Vault to make the call to")
			return
		}
		next(w, r, h.opts.UserVault(token))
	})
}

// arrivedSecurely reports whether a request did not cross a network in the clear, as far as aisa
// can tell: aisa itself terminated TLS, or the peer is this machine (a port-forward, a tunnel),
// or whatever passed the request on says it received it over TLS. X-Forwarded-Proto is trusted
// as it is: an ingress sets it, and so can anyone who reaches aisa's port directly, so this
// stops a mistake, not an attacker (docs/features/admin-interface.md, Security Considerations).
func arrivedSecurely(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// The left-most value is the scheme the client used towards the first proxy.
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	if strings.EqualFold(strings.TrimSpace(proto), "https") {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// vaultFailed answers a call to Vault that failed, and logs what failed without the token:
// Vault's errors name the path and Vault's own words, never a request's header or body.
func (h *Handler) vaultFailed(w http.ResponseWriter, what string, err error) {
	if vault.IsForbidden(err) {
		h.log.Warn(what+" refused by Vault", "error", err)
		writeCoded(w, http.StatusForbidden, codeVaultForbidden,
			"Vault refused it: the token is not valid, or its policies do not allow this")
		return
	}
	h.log.Error(what+" failed", "error", err)
	writeError(w, http.StatusBadGateway, what+" failed: "+err.Error())
}

func (h *Handler) vaultSelf(w http.ResponseWriter, r *http.Request, uv UserVault) {
	info, err := uv.LookupSelf(r.Context())
	if err != nil {
		h.vaultFailed(w, "vault token lookup", err)
		return
	}
	policies := info.Policies
	if policies == nil {
		policies = []string{}
	}
	writeJSON(w, http.StatusOK, VaultSelf{
		DisplayName: info.DisplayName,
		Policies:    policies,
		TTL:         int64(info.TTL / time.Second),
	})
}

func (h *Handler) listProviders(w http.ResponseWriter, r *http.Request, uv UserVault) {
	keys, err := uv.List(r.Context(), h.opts.VaultMount, h.opts.VaultPrefix+pathProviders)
	if err != nil && !errors.Is(err, vault.ErrNotFound) {
		h.vaultFailed(w, "vault list provider credentials", err)
		return
	}
	items := make([]ProviderItem, 0, len(keys))
	for _, k := range keys {
		// A folder is not a credential that a backend's `key` can name.
		if strings.HasSuffix(k, "/") {
			continue
		}
		items = append(items, ProviderItem{Name: k})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	writeJSON(w, http.StatusOK, items)
}

// putProvider writes a provider credential as a new version of secret/aisa/providers/<key>,
// with the one field the proxy's renderer reads, api_key. The answer names the credential and
// the version written, never the value.
func (h *Handler) putProvider(w http.ResponseWriter, r *http.Request, uv UserVault) {
	name := r.PathValue("key")
	if !consumers.ValidName(name) {
		writeError(w, http.StatusBadRequest, "invalid provider credential name: use letters, digits, '.', '_' and '-', starting with a letter or a digit")
		return
	}
	var req struct {
		APIKey *string `json:"api_key"`
	}
	// The body holds the credential, so a body that cannot be read is answered without what the
	// decoder says about it.
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, `invalid body: want {"api_key": "…"}`)
		return
	}
	if req.APIKey == nil || *req.APIKey == "" {
		writeError(w, http.StatusBadRequest, "api_key is required")
		return
	}
	if msg := checkProviderKey(*req.APIKey); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	path := h.opts.VaultPrefix + pathProviders + "/" + name
	version, err := uv.Write(r.Context(), h.opts.VaultMount, path, map[string]any{"api_key": *req.APIKey}, -1)
	if err != nil {
		h.vaultFailed(w, "vault write provider credential", err)
		return
	}
	h.log.Info("provider credential written with the user's Vault token", "provider", name, "version", version)
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "version": version})
}

// checkProviderKey returns why a value cannot be a provider credential, or "". A credential is
// sent in an HTTP header, so white space at its ends or a control character in it is a slip of
// the clipboard, and would otherwise be a key that the provider refuses.
func checkProviderKey(key string) string {
	if len(key) > maxProviderKey {
		return "api_key is too long"
	}
	if strings.TrimSpace(key) != key {
		return "api_key has white space at its start or end"
	}
	for _, c := range key {
		if unicode.IsControl(c) {
			return "api_key has a control character in it"
		}
	}
	return ""
}
