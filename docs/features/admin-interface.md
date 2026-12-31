# Admin Interface & Management API

## Concept

aisa provides an embedded Web UI and REST Administration API at `/admin` to inspect and manage consumers, quota profiles, the monthly budgets of the consumers and of their groups, provider credentials, backends, and models without requiring direct manipulation of Consul KV and Vault KV v2 storage paths.

The administration interface follows aisa's core design principles:
- **Consul and Vault remain the sources of truth**: the admin interface reads from and writes to Consul KV and Vault KV v2. It stores nothing in local process memory or separate databases.
- **Zero external dependencies**: the Web UI is self-contained and compiled directly into the single Go binary using `embed.FS`. It requires no external Node/npm build steps, no external CDN assets, and runs airgapped on both `linux/amd64` and `linux/arm64`.
- **Secrets never leak**: consumer API keys are generated as cryptographically secure random tokens (`aisa-<hex>`). Vault stores only the SHA-256 hash. The plaintext key is displayed exactly once upon creation or rotation and cannot be retrieved afterwards.

---

## Architecture and Endpoints

When enabled (via `AISA_ADMIN_ENABLED=true`, disabled by default), aisa serves the Web UI and JSON API on the primary listener address (`AISA_ADDR`):

```
Browser / Client ──▶ GET /admin ────────▶ 301 Redirect to /admin/
Browser / Client ──▶ GET /admin/ ───────▶ Embedded HTML Dashboard (Single-Page App)
Browser / Client ──▶ GET /admin/assets/*▶ Embedded CSS and Vanilla JavaScript
API Client       ──▶ /admin/api/* ──────▶ REST Administration JSON API
```

### Configuration

| Environment Variable | Description | Default |
|----------------------|-------------|---------|
| `AISA_ADMIN_ENABLED` | Enable the admin dashboard and API under `/admin` | `false` |
| `AISA_ADDR` | Primary listening address | `:8080` |
| `AISA_VAULT_KV_MOUNT` | KV v2 mount in Vault for consumer key hashes | `secret` |
| `AISA_VAULT_PREFIX` | Secret path prefix in Vault | `aisa` |
| `CONSUL_HTTP_ADDR` | Consul agent address | required |
| `AISA_CONSUL_PREFIX` | Key prefix in Consul KV | `aisa` |

---

## Features

### 1. Dashboard Overview
Displays real-time system readiness checks (Vault connectivity, Consul declarations, Redis quota store, and loaded consumers), as well as live gauges for declared consumers, keys present, quota profiles, active backends, and registered models.

The link to aisa's raw metrics (`/metrics`) is offered only when aisa serves them on the address of the admin interface, which is the case when `AISA_METRICS_ADDR` is unset. With a metrics address of its own, as in every chart install (port 9090, Service `<release>-metrics`), the page names that address instead: whatever exposes the admin interface cannot be assumed to reach the metrics port.

### 2. Consumer Management
- **List consumers**: Displays declared consumers in Consul KV (`aisa/consumers/<name>`), their assigned quota profile, group, default model, Kubernetes namespace and Secret binding, Vault key hash status, and synchronization state (`ready`, `missing_key`, `undeclared`, `invalid`).
- **Create consumer**: Declares a consumer in Consul KV with optional quota profile, group (`group`, whose budget the consumer counts toward), default model (`default_model`, written to the consumer's Secret), Kubernetes target Secret, and either automated key generation or custom key specification (minimum 16 characters). Key issuance is supported for standalone consumers; consumers bound to a Kubernetes Secret have their keys managed by Kubernetes reconciliation. Checks existence with check-and-set (CAS) and returns 409 Conflict if the consumer already exists.
- **Change a consumer's group**: The consumer's Group button puts it in a group, moves it to another or, left empty, takes it out of its group. Only the declaration's `group` changes; its other fields are kept as they are. What the consumer used this month stays counted in the group it was in; from the change on, its use counts toward the new group.
- **Rotate key**: Generates a new API key for standalone consumers, replaces the key hash in Vault with check-and-set concurrency protection, and reveals the plaintext key once. Refuses rotation for Kubernetes-managed consumers (handled via Secret reconciliation).
- **Delete consumer**: Removes the declaration from Consul KV and permanently deletes the key metadata and versions from Vault KV v2.

### 3. Quota Profiles
- **List quota profiles**: Inspects rate-limiting profiles configured in Consul KV (`aisa/quotas/<name>`), with their default model.
- **Create quota profile**: Creates hourly token limits (`tokens_per_hour`), with an optional default model (`default_model`) for the consumers that name none, using check-and-set (returns 409 Conflict if already exists), with preset buttons (100k, 500k, 1M, 5M).
- **Delete quota profile**: Deletes profiles no longer in use.

### 4. Budgets
- **Show budgets**: The consumers table shows each consumer's monthly budget (`aisa/budgets/<name>` in Consul KV, [`quotas-and-budgets.md`](./quotas-and-budgets.md#budgets-v030)): this month's tokens of the budget, and a badge once the soft limit is reached or the budget is exhausted (`Downgraded` with `on_exhausted: downgrade`). A stored budget that aisa cannot read is shown as `Invalid`, with the reason; aisa denies that consumer's requests to priced models with 503 until it is fixed.
- **Set, change or remove a budget**: The consumer's Budget button opens the budget with the month's use, what remains and the soft limit in tokens, and edits `monthly_tokens`, `soft_ratio`, `on_exhausted` and `downgrade_to`. A budget is validated as aisa validates it when it reads the budgets, so one that aisa would refuse cannot be saved. Only a declared consumer can be given a budget. The change applies to the next decisions within seconds, as a change in Consul does.
- The month's use is the one the decision counts (the counter in Redis, or the copy in `aisa/state/` when Redis cannot be read). Without Redis aisa counts no budgets, and the budgets are shown without their use.
- **Group budgets**: The Groups tab lists every group that has a budget (`aisa/budgets/groups/<group>`) or that a consumer names, with its monthly budget, this month's use, what remains, the soft limit and its consumers; a group that consumers name without a budget is listed with none. Its Budget button opens the same dialog as a consumer's, and `+ Group Budget` gives a budget to a group by name, also before any consumer is in it. A group's budget is validated as a consumer's is, and a group name as aisa validates it in a declaration ([`CONSUL.md`](../concepts/CONSUL.md#consumers-consul-kv)). Whoever reaches `/admin` can change every group: there is no permission per group yet.
- The provider budgets (`aisa/budgets/providers/<key>`) are not shown or managed here yet.

### 5. Backends & Models Catalog
- **Backends**: Discovers instances of `aisa-backend` registered in the Consul service catalog, listing their IP/port, priority, fail policy, check status, and supported models.
- **Models**: Summarizes available models mapped across discovered backends and indicates overall model health (healthy if at least one backend providing the model passes checks).

### 6. Documentation
- Shows aisa's documentation, the Markdown under `docs/` of the release the binary was built from, rendered to HTML. The files are embedded in the binary (`docs/docs.go`), so the view works airgapped and always matches the running version.
- aisa renders each document once at start-up (GFM: tables, strikethrough, task lists, autolinks); raw HTML in the Markdown is omitted, not rendered. Headings get the same anchors as on GitHub.
- A link to another document opens it in the view (`/admin/?doc=concepts/VAULT.md#consumer-credentials`, which can also be bookmarked); a link to any other file of the repository, such as `ROADMAP.md`, opens it on GitHub.

### 7. Provider Credentials
- **What it is**: the key of a provider account, in Vault at `secret/aisa/providers/<key>` with the field `api_key` ([`VAULT.md`](../concepts/VAULT.md#provider-keys)), named by a backend's `key`. The Provider Credentials tab lists the names and writes a key: a new credential, or a new version of an existing one (`Replace Key`). The proxy renders the new key into its config the next time it reads the secret.
- **Written with your own Vault token**: aisa's own identity may neither read nor write a provider credential, and gets no such right: the service that answers the consumers holds no provider's key. The tab asks for a Vault token that you fetched yourself from the Vault you trust, for example with `vault login`, shows whose it is (its display name, policies and remaining time, from Vault), and sends it with each request of the tab in the header `X-Vault-Token`. aisa passes it to Vault for the calls of that request and keeps it no longer: Vault's policies decide whether the write is allowed, and Vault's audit log names you, not aisa.
- **Where the token is kept**: in the browser tab's `sessionStorage`, so that a reload does not ask again. It ends with the tab, is never put in `localStorage`, and `Forget Token` removes it at once. A token that Vault no longer accepts is dropped and asked for again.
- **A value goes in and does not come out**: the key is not shown, returned or logged after it is entered. No endpoint reads a credential's value, and the list has names only.
- **What the token needs**: Vault's default policy (for the lookup of whose token it is), and on the KV v2 mount:
  ```hcl
  path "secret/data/aisa/providers/*"   { capabilities = ["create", "update"] }
  path "secret/metadata/aisa/providers" { capabilities = ["list"] }
  ```
  Without `list` the tab says so and can still write a credential by name.
- A write replaces the secret's data with `api_key` alone: a field that someone added beside it is not in the new version (KV v2 keeps the earlier versions). A credential that Vault issues ([`VAULT.md`](../concepts/VAULT.md#credentials-that-vault-issues)) is not under this path and is not listed. Deleting a credential, its metadata and expiry, and the backend, price and provider budget that go with it are not in the interface yet.

---

## REST API Reference

All API endpoints return standard JSON responses with appropriate HTTP status codes.

### Overview
`GET /admin/api/overview`
Returns system status, readiness probe states, and entity counts, and `metrics_addr`: the listen address of `/metrics` when it is apart from the admin interface's (`AISA_METRICS_ADDR`), or an empty string when `/metrics` is served on the same address. When Consul or Vault could not be read for a count, `unread` names what is missing (`consumers`, `quotas`, `backends`); those counts are zero because they are not known, and the page shows `?` for them.

### Consumers
- `GET /admin/api/consumers`
  Returns an array of consumers with their declaration and key status. An item has `group` when the consumer names one ([`CONSUL.md`](../concepts/CONSUL.md#consumers-consul-kv)). A declaration whose `group` is not a valid name has the status `invalid`.
- `POST /admin/api/consumers`
  Creates a consumer declaration in Consul and stores its key hash in Vault.
  Payload:
  ```json
  {
    "name": "chat-app",
    "quota_profile": "interactive",
    "namespace": "frontend",
    "secret": "aisa-token",
    "default_model": "qwen3",
    "group": "retail-prod",
    "generate_key": true
  }
  ```
  `group` is optional; a name aisa would refuse in a declaration is answered 400 (`invalid group name`).
  Response (201 Created):
  ```json
  {
    "name": "chat-app",
    "quota_profile": "interactive",
    "has_key": true,
    "status": "ready",
    "plaintext_key": "aisa-...",
    "message": "Consumer created. Save this API key now; it cannot be shown again."
  }
  ```
- `POST /admin/api/consumers/{name}/rotate-key`
  Rotates the key for the given standalone consumer by replacing the key hash in Vault with check-and-set concurrency protection. Returns the newly generated plaintext key. Refuses rotation for Kubernetes-managed consumers.
- `PUT /admin/api/consumers/{name}/group`
  Sets the consumer's group, body `{"group": "retail-prod"}`; an empty `group` takes the consumer out of its group. Answers `{"name": "chat-app", "group": "retail-prod"}`; 400 for a group name aisa would refuse, 404 for a consumer that is not declared, and 409 for a declaration that is not a JSON object, which is left as it is. The declaration's other fields are kept as they are.
- `DELETE /admin/api/consumers/{name}`
  Deletes the consumer declaration from Consul and removes its key from Vault.

### Quotas
- `GET /admin/api/quotas`
  Lists all quota profiles and their tokens per hour limit.
- `POST /admin/api/quotas`
  Creates a quota profile in Consul KV (checks existence with check-and-set and returns 409 Conflict if already declared).
  Payload:
  ```json
  {
    "name": "interactive",
    "tokens_per_hour": 1000000,
    "default_model": "qwen3"
  }
  ```
- `DELETE /admin/api/quotas/{name}`
  Deletes a quota profile from Consul KV.

`default_model` is optional in both payloads and is returned by the lists when set ([`CONSUL.md`](../concepts/CONSUL.md#consumers-consul-kv)).

### Budgets
- `GET /admin/api/budgets`
  Lists the consumers' budgets, sorted by consumer; the provider and group budgets below `aisa/budgets/providers/` and `aisa/budgets/groups/` are not in it.
- `GET /admin/api/budgets/{consumer}`
  Returns one consumer's budget; 404 when it has none.
  ```json
  {
    "consumer": "batch-jobs",
    "status": "ready",
    "monthly_tokens": 5000000,
    "soft_ratio": 0.8,
    "on_exhausted": "downgrade",
    "downgrade_to": "qwen3",
    "soft_limit": 4000000,
    "usage": {"period": "2026-10", "used": 4200000, "remaining": 800000, "soft": true, "exhausted": false}
  }
  ```
  `usage` is absent when aisa counts no budgets (no Redis) and for a budget that cannot be read, which has `"status": "invalid"` and the reason in `error`. `exhausted` means the month's tokens are used up, so requests to priced models are rejected or downgraded; requests to free models are not bounded by the budget.
- `PUT /admin/api/budgets/{consumer}`
  Sets a declared consumer's budget (404 for a consumer that is not declared; 400 for `providers` and `groups`, the folders of the other budgets, which cannot be a consumer's budget). The body is the budget's value in Consul KV ([`CONSUL.md`](../concepts/CONSUL.md)), such as `{"monthly_tokens": 5000000, "on_exhausted": "downgrade", "downgrade_to": "qwen3"}`; a budget aisa would refuse is answered 400 with the reason aisa would log (`invalid budget: on_exhausted is downgrade, but downgrade_to names no model`). It is stored with every field named, defaults filled in, and the response is the budget as `GET` returns it.
- `DELETE /admin/api/budgets/{consumer}`
  Removes a consumer's budget; 404 when it has none.

### Group budgets
- `GET /admin/api/group-budgets`
  Lists the groups, sorted by name: every group that has a budget in `aisa/budgets/groups/<group>` and every group that a consumer's declaration names, with its consumers (a declaration that aisa refuses puts its consumer in no group). `budget` is absent for a group without one, and is otherwise a budget as `GET /admin/api/budgets/{consumer}` returns it, without `consumer`, with the group's use this month:
  ```json
  [
    {"group": "research", "consumers": ["notebook"]},
    {
      "group": "retail-prod",
      "consumers": ["batch-jobs", "chat-ui"],
      "budget": {
        "status": "ready",
        "monthly_tokens": 20000000,
        "soft_ratio": 0.8,
        "on_exhausted": "reject",
        "soft_limit": 16000000,
        "usage": {"period": "2026-12", "used": 1700, "remaining": 19998300, "soft": false, "exhausted": false}
      }
    }
  ]
  ```
- `GET /admin/api/group-budgets/{group}`
  Returns one group as the list does; 404 when the group has no budget.
- `PUT /admin/api/group-budgets/{group}`
  Sets a group's budget, with the body and the rules of `PUT /admin/api/budgets/{consumer}`: a budget aisa would refuse is answered 400 and not written. A group needs no consumers to have a budget. 400 for a group name aisa would refuse.
- `DELETE /admin/api/group-budgets/{group}`
  Removes a group's budget; 404 when it has none. The group's consumers stay in it.

### Provider credentials
These three requests are made with the user's own Vault token, in the header `X-Vault-Token`. aisa uses it for the Vault calls of the request and does not store or log it. None of them returns a credential's value. They are answered with `Cache-Control: no-store`, and an error has a `code` beside `error`:

| Status | `code` | When |
|---|---|---|
| 403 | `tls_required` | The request did not arrive over TLS, as far as aisa can tell ([Security Considerations](#security-considerations)). Checked first, before the token is looked at |
| 401 | `vault_token_required` | No `X-Vault-Token` |
| 403 | `vault_forbidden` | Vault refused the call: the token is not valid, or its policies do not allow the path. Nothing is written |
| 502 | | Vault did not answer, or answered something else |

- `GET /admin/api/vault/self`
  Whose token it is, from Vault's `auth/token/lookup-self`: `{"display_name": "oidc-holder", "policies": ["default", "aisa-holder"], "ttl": 2700}`. `ttl` is the seconds the token has left, 0 for one that does not expire.
- `GET /admin/api/providers`
  The names of the credentials under `secret/aisa/providers/`, sorted: `[{"name": "gemini"}, {"name": "openai"}]`; an empty list when there are none.
- `PUT /admin/api/providers/{key}`
  Writes the credential as a new version of `secret/aisa/providers/<key>`, body `{"api_key": "…"}`. Answers `{"name": "gemini", "version": 3}`, the version Vault wrote. 400 for a `{key}` that is not a valid name (the rules of a consumer's name), and for an `api_key` that is missing, empty, longer than 8 KiB, or has white space at its ends or a control character in it.

There is no request that deletes a credential or reads its value.

### Backends & Models
- `GET /admin/api/backends`
  Lists instances of `aisa-backend` discovered from the Consul service catalog.
- `GET /admin/api/models`
  Lists unique models aggregate across healthy backends.

### Documentation
- `GET /admin/api/docs`
  Lists the embedded documents: `[{"path": "concepts/ARCHITECTURE.md", "section": "concepts", "title": "Concept: Architecture"}, ...]`.
- `GET /admin/api/docs/{path}`
  Returns one document rendered to HTML: `{"path": ..., "section": ..., "title": ..., "html": "<h1 id=...>..."}`; 404 for a path that is not an embedded document.

---

## Ingress & Authentication in Kubernetes

aisa's Helm chart (`deploy/helm/aisa`) provides an optional Ingress resource (`admin.ingress.enabled`) for exposing the Admin UI.

To keep aisa lean and avoid managing session tokens or user passwords in application code, standard ingress authentication proxies (such as `oauth2-proxy`, Traefik `ForwardAuth` middleware, Pomerium, or Cloudflare Access) can be placed in front of the Admin Ingress, authenticating users against HashiCorp Vault (acting as an OIDC Provider) or an enterprise IdP:

```yaml
admin:
  enabled: true
  ingress:
    enabled: true
    className: traefik
    annotations:
      # Traefik middleware / oauth2-proxy forward-auth
      traefik.ingress.kubernetes.io/router.middlewares: default-oauth2-proxy@kubernetescrd
    hosts:
      - host: aisa-admin.example.com
        paths:
          - path: /admin
            pathType: Prefix
    extraFrom:
      # Allow ingress controller traffic through NetworkPolicy to port 8080
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: kube-system
```

---

## Security Considerations

- **No Built-in Authentication**: The `/admin` Web UI and `/admin/api` management endpoints perform no internal authentication. In-cluster, the API port is reachable by the proxy and by any pod if NetworkPolicies are disabled. Ingress authentication annotations protect only the Ingress path, not internal ClusterIP calls. When exposing `/admin` externally, always configure authentication annotations on the Ingress (such as Traefik forward-auth, OIDC, or oauth2-proxy). For this reason, the admin interface is disabled by default (`AISA_ADMIN_ENABLED=false` and `admin.enabled=false`).
- **Requests with a Vault token need TLS**: the requests for provider credentials carry the user's own Vault token, so aisa refuses them with 403 `tls_required` unless one of these holds: aisa itself received the request over TLS; the peer is the machine aisa runs on, which is what a `kubectl port-forward` or a tunnel to the pod looks like; or the request has `X-Forwarded-Proto: https`, which an ingress that terminates TLS sets. aisa takes that header as it is. Anyone who reaches aisa's port directly can set it too, so the check stops a mistake, such as an ingress without TLS or a script inside the cluster, and does not stop someone who means to send a token in the clear. Between the ingress and aisa the request is plain HTTP inside the cluster, as every request to aisa is. The admin interface is still without a login of its own: exposed through an ingress, it belongs behind authentication, and whatever stands in front must pass `X-Vault-Token` on.
- **A Vault token asks for trust in aisa**: the token you give can do in Vault whatever its policies allow, and for the length of a request aisa holds it. aisa uses it for the listed calls only and never writes it to a log, an error or a response, but a token with only the rights above, and a short lifetime, limits what that trust covers.
- **CSRF & Request Validation**: Mutating API endpoints (`POST`, `PUT`, `DELETE`) require `Content-Type: application/json` and reject cross-site browser requests (`Sec-Fetch-Site: cross-site`), preventing CSRF attacks when deployed behind cookie-authenticated forward-auth proxies.
- **Name Restrictions**: Declared consumer names and quota profile names must start with an alphanumeric character and are strictly limited to `[A-Za-z0-9][A-Za-z0-9._-]*` (1 to 253 characters, excluding `.` and `..`) and cannot be `unknown`.
- **Vault and Consul ACLs**: aisa interacts with Consul and Vault using its configured service tokens. In production Kubernetes clusters, aisa authenticates via Kubernetes ServiceAccount auth to Vault and obtains Consul ACL tokens via Vault Agent. Consumer key deletion permanently purges metadata and versions via `DELETE secret/metadata/aisa/consumers/<name>`, requiring the `delete` capability on metadata.
- **Key Safety**: Plaintext keys are generated in-memory using crypto-secure randomness (`crypto/rand`) and hashed with SHA-256 before writing to Vault. Plaintext keys are never logged and never stored in Consul or Vault. Standalone key rotation updates `key_sha256` using check-and-set concurrency protection.
