package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// TokenClient makes calls to Vault with a token that the caller gives, such as the one a person
// supplies in the admin interface for a write that aisa's own identity may not make. It never
// uses aisa's own token, and it neither caches, renews nor replaces the token it was given: a
// 403 from Vault is returned as it is and causes no login.
type TokenClient struct {
	c     *Client
	token string
}

// ErrNoToken is returned by a TokenClient that was given an empty token: a request without a
// token would be made as nobody, which is never what the caller meant.
var ErrNoToken = errors.New("no vault token given")

// WithToken returns a client that makes its calls to the same Vault with token and with nothing
// else. The Client it comes from is not changed.
func (c *Client) WithToken(token string) *TokenClient {
	return &TokenClient{c: c, token: token}
}

func (t *TokenClient) do(ctx context.Context, method, path string, body []byte, out any) error {
	if t.token == "" {
		return ErrNoToken
	}
	return t.c.do(ctx, method, path, t.token, body, out)
}

// List is Client.List with the given token.
func (t *TokenClient) List(ctx context.Context, mount, path string) ([]string, error) {
	return list(ctx, t.do, mount, path)
}

// Write is Client.Write with the given token. It returns the number of the version written, 0
// when Vault's answer does not say.
func (t *TokenClient) Write(ctx context.Context, mount, path string, data map[string]any, cas int) (int, error) {
	return write(ctx, t.do, mount, path, data, cas)
}

// TokenInfo is what Vault says about a token: whose it is, what it may do and how long it lasts.
type TokenInfo struct {
	DisplayName string
	Policies    []string
	// TTL is the time the token has left; 0 for a token that does not expire.
	TTL time.Duration
}

// LookupSelf asks Vault about the given token (auth/token/lookup-self, which Vault's default
// policy allows every token). A token that Vault does not accept is a StatusError with 403.
func (t *TokenClient) LookupSelf(ctx context.Context) (TokenInfo, error) {
	var out struct {
		Data *struct {
			DisplayName string      `json:"display_name"`
			Policies    []string    `json:"policies"`
			TTL         json.Number `json:"ttl"`
		} `json:"data"`
	}
	if err := t.do(ctx, http.MethodGet, lookupSelf, nil, &out); err != nil {
		return TokenInfo{}, err
	}
	if out.Data == nil {
		return TokenInfo{}, fmt.Errorf("vault GET %s: %w", lookupSelf, errNoEnvelope)
	}
	info := TokenInfo{DisplayName: out.Data.DisplayName, Policies: out.Data.Policies}
	if out.Data.TTL != "" {
		secs, err := out.Data.TTL.Int64()
		if err != nil {
			return TokenInfo{}, fmt.Errorf("vault GET %s: ttl %q is not a number of seconds", lookupSelf, out.Data.TTL)
		}
		info.TTL = time.Duration(secs) * time.Second
	}
	return info, nil
}

// IsForbidden reports whether err is Vault's 403: a token it does not accept, or one whose
// policies do not allow the path.
func IsForbidden(err error) bool { return isForbidden(err) }
