# APISIX proxy for aisa

[Apache APISIX](https://apisix.apache.org/) (3.18+) as the proxy of aisa: the first and the reference one.

The proxy operates APISIX in **standalone mode** (without etcd) using a two-hop route architecture and a [consul-template](https://github.com/hashicorp/consul-template) sidecar.

---

## Architecture & Contracts

The proxy implements the three contracts of [`PROXY_CONTRACT.md`](../../docs/concepts/PROXY_CONTRACT.md):

```
Client ──▶ [Port 9080: client route: POST /v1/chat/completions, POST /v1/embeddings]
                 │
                 ├── (1) forward-auth ──▶ aisa /v1/decide
                 │
                 └── (2-hop) ──▶ [Port 9081: internal listener]
                                       │
                                       ├── model-<name> ──────────▶ Backend (e.g. Ollama, OpenAI)
                                       ├── fail-open-<name> ──────▶ Fail-open Backend
                                       ├── embed-model-<name>, embed-fail-open-<name>: the same for /v1/embeddings
                                       ├── aisa-unreachable (503)
                                       └── no-backend (503)
            [Port 9080: models route] ──▶ GET /v1/models, answered by the gateway from the rendered models
                                       │
                                       └── (2) http-logger ───────▶ aisa /v1/usage
```

### 1. Decision API (`POST /v1/decide`)

* The client-facing route (`server_port: 9080`) executes a `serverless-pre-function`:
  * **Strips client-supplied `X-Aisa-*` headers** (Rule 1) so clients cannot spoof consumer identities or models.
  * Extracts the model from the JSON request body and sets `X-Aisa-Requested-Model` (Rule 2).
  * Injects `X-Aisa-Request-Id: $request_id` to correlate decision and usage events. `$request_id` is nginx's own id of the request, which APISIX also exposes as `$apisix_request_id`; the two are the same value as long as the `request-id` plugin is not enabled, which this config never does. The client gets the same id in `X-Aisa-Request-Id` on every response of the client route.
* `forward-auth` queries aisa `/v1/decide` with the client's `Authorization` and `X-Aisa-Requested-Model`.
* On decision allow, forward-auth sets `X-Aisa-Consumer` and `X-Aisa-Model`, and forwards to the internal listener (`127.0.0.1:9081`).
* Denials (400, 401, 403, 413, 429, 503) pass directly to the client with `Retry-After` when set (Rule 4).

### 2. Usage Events (`POST /v1/usage`)

* Both the client route (for denied/unroutable requests) and internal model routes attach `http-logger` sending to aisa `/v1/usage`.
* **Every request is reported once.** A request that forward-auth lets through (aisa allowed it, or could not be reached) is reported by the internal route that serves it; the client route reports only a request that ends there because aisa denied it. A `serverless-post-function` sets the variable `aisa_forwarded` when forward-auth lets a request through, and the client route's `http-logger` filters on it. Its `_meta.priority` of 1000 runs it between forward-auth (2002) and `http-logger` (410), because APISIX evaluates and keeps the filter when `http-logger`'s access handler runs. `upstream_addr` cannot be used: it is still empty then. [`runtime_test.sh`](./runtime_test.sh) checks each case against a running APISIX.
* **Explicit format only ([#5](https://github.com/hlan-net/aisa/issues/5)):** The proxy explicitly lists only the Contract 2 fields (`request_id`, `consumer`, `model`, `prompt_tokens`, `completion_tokens`, `status`, `latency_ms`, `ttft_ms`, `stream`). Client request headers (`Authorization`) are never included in the log sink payload.
* **Account isolation ([`PROXY_CONTRACT.md`](../../docs/concepts/PROXY_CONTRACT.md#account-isolation), [#35](https://github.com/hlan-net/aisa/issues/35)):** the model route removes every request header but `Content-Type`, `Accept` and the framing before `ai-proxy-multi`, which forwards the headers of the request it gets: no provider sees the client's `Authorization`, `OpenAI-Organization`, cookies or aisa's `X-Aisa-*`. APISIX and its plugins read at most 100 request headers, so the client-facing route refuses a request with more (431) before anything else reads them. The model route keeps the `X-Aisa-*` values its usage event reports in variables first. A global rule, `account-isolation`, filters what a model route answers: only `Content-Type`, `Cache-Control`, `Retry-After` and the framing of the provider's headers (`ai-proxy-multi` itself passes only `Content-Type`, so a provider's 429 has no `Retry-After`), and a provider's error replaced by the gateway's (401 and 403 become 502), APISIX's log getting its status and the gateway's classification, nothing of its text or codes.

### 3. Config Rendering & Guarded Promotion ([#18](https://github.com/hlan-net/aisa/issues/18))

* `consul-template` renders `apisix.yaml.ctmpl` from the Consul catalog (`service "aisa-backend"`) and Vault provider secrets (`secret/data/aisa/providers/*`).
* **Guarded Promotion (`guard.sh`):**
  1. `consul-template` renders into a staging file (`/rendered/apisix.yaml.staged`).
  2. The guard script validates that:
     * The file is non-empty and terminates with the `#END` marker (verifying complete write).
     * The `routes:` block is present and contains required routes (`id: client`, `id: no-backend`).
     * Route IDs are unique.
  3. If validation succeeds, `guard.sh` keeps a copy of the current file and atomically moves (`mv -f`) its snapshot of the staged file to `/rendered/apisix.yaml`. The guard checks and promotes a snapshot (`apisix.yaml.staged.guard`) and leaves the staged file itself in place: it is consul-template's destination, and consul-template tells an unchanged render from a changed one by comparing it with that file. Were it moved away, every render would count as a change, and every poll of a KV v2 secret, which has no lease (`default_lease_duration`, 10 s), would run the guard and reload APISIX ([#163](https://github.com/hlan-net/aisa/issues/163)). A render that is the file APISIX already runs is not promoted again, for when the staged file was lost.
  4. **APISIX validates the routes against its own schemas** when it loads the file, and leaves out a route that fails, with the error in its log only. So the guard then asks APISIX's Control API (`127.0.0.1:9090`, reachable only inside the pod) for every route of the new file, and waits up to `GUARD_VERIFY_TIMEOUT` (10 s) until each is loaded from the new file: the Control API reports the modification time of the file a route came from as its `modifiedIndex`. If a route is missing, the guard puts the previous file back and fails, naming the routes. Until then, for at most that time, APISIX serves the new file without them. The time is a deadline for the whole check, each call of the Control API included, so a slow Control API cannot keep the guard past consul-template's `command_timeout` (60 s in `consul-template.hcl`; the guard's budget is 20 s for its lock, 10 s for APISIX and a few seconds more).
  5. If validation fails, `guard.sh` aborts and APISIX continues serving the last known good configuration without dropping routes or returning 404 on the client endpoint. consul-template exits when its command fails; Kubernetes restarts the container and it renders again, with a growing delay. That is the retry of a rejected file: a render APISIX did not load in full also takes the staged file away, so that consul-template writes it again and runs the guard on it.
  6. **An empty catalog waits** (`PROXY_CONTRACT.md`, Checking the rendered config): a file without model routes replaces one that has them only after `GUARD_EMPTY_GRACE` seconds (300; the chart's `consulTemplate.emptyCatalogGrace`). The catalog can come back empty although the backends are fine, when the render token may not read the service or Consul lost its data. During the hold the current file stays, marked by `apisix.yaml.empty-since`, and the guard exits 0: a hold is not a failure. The guard holds a lock (`apisix.yaml.lock`, a directory with the owner's PID) while it runs, so the loop and consul-template never run it at once; a guard removes only its own lock, and a lock whose owner is gone is taken over. A recheck, too, works on a snapshot of the staged file, because consul-template may replace that file at any moment, and checks only the render that is held, which the mark names by its hash: a newer render is left for consul-template's own command, which waits on the lock. consul-template runs the guard again only when the rendered file changes, so the consul-template container runs it every 30 s while the mark exists (`chart/templates/deployment.yaml`, with `GUARD_RECHECK` set, quietly); the loop restarts with the container, so a hold survives a restart. A render with model routes during the hold ends it at once. When the period ends, the file is promoted and every model gets the gateway's 503 until a backend is back. A file without model routes replacing one without them is promoted at once. Not held: the first render.
  7. **Every render is reported** to aisa's `POST /v1/render` (`PROXY_CONTRACT.md`, Reporting a render) when `AISA_RENDER_URI` is set, which the chart does: `promoted`, `rejected` or `held`, with the reason and the backends and models of the file, so a rejected render or an empty catalog shows in `aisa_config_renders_total` and the alerts of `usage-metrics.md`, not only in this pod's log. The guard waits for aisa 3 s at most, for the whole queue, and reporting never fails a render. Reports aisa did not take wait in `apisix.yaml.reports/`, one file each with an id, at most 100, and the consul-template container sends them again in order every 30 s (`guard.sh --resend`, under the same lock), so the first render, which comes before aisa is up, is reported too; aisa counts a report sent twice once. The queue stops at the first report aisa does not take, to keep the order, and BusyBox's wget does not tell a `400` from aisa being away: a report aisa would reject would hold the queue until 100 newer ones push it out. The guard builds every report field by field, so none should be rejected.
  * Not checked against APISIX: the first render, by the init container before APISIX starts, and a render while the Control API does not answer (APISIX restarting); then only the checks of step 2 apply, with a warning in the log.
* **Metadata validation:** Backends with missing `models`, an unsupported `provider` or a `timeout` that is not whole seconds (digits only, at most 18 of them; the cap of 600 s applies above it) are left out of the routes, each with a comment in the rendered YAML that names it. The other backends and the client-facing route render as usual.

---

## Fail-Open and Fail-Closed Routing ([#4](https://github.com/hlan-net/aisa/issues/4))

When aisa is unreachable (connection error or timeout):

1. `forward-auth` has `allow_degradation: true`, permitting the request to continue to the internal listener.
2. Because forward-auth degraded, `X-Aisa-Model` and `X-Aisa-Consumer` are **not** set; only `X-Aisa-Requested-Model` exists.
3. For models with `fail_policy = "open"` backends (e.g. local Ollama), a dedicated fail-open route matches `X-Aisa-Requested-Model` and proxies only to open instances. Usage is logged with an empty consumer, which aisa accounts under `unknown`.
4. For models without fail-open backends (paid cloud providers), no fail-open route exists; the request falls through to `aisa-unreachable`, which answers `503 Service Unavailable` with the error type `aisa_unreachable`.
5. Client-supplied `X-Aisa-Model` headers are stripped in the pre-step, preventing unauthenticated access to paid models during outages.
6. The usage event of such a request is sent by the internal route only. The client route reports a request only when it ends there (aisa denied it), so a degraded request is not reported twice under the same `request_id`.

---

## Upstream Timeouts & Streaming ([#14](https://github.com/hlan-net/aisa/issues/14))

* Backends may specify `timeout` in seconds in their Consul service metadata.
* `apisix.yaml.ctmpl` renders `timeout` (in milliseconds) on `ai-proxy-multi`:
  * Default: `300` s (300 000 ms) when omitted.
  * Maximum: `600` s (600 000 ms), the schema maximum of APISIX's `ai-proxy-multi` plugin.
* The internal listener hop sets `timeout: {connect: 5, send: 600, read: 600}` so slow generation is not cut off by nginx's default 60 s read timeout.
* **10-minute ceiling:** APISIX's `ai-proxy-multi` enforces a maximum timeout of 600 s. Clients requesting generations that may exceed 10 minutes must stream (`stream: true`); in streaming mode, the timeout bounds the wait between tokens rather than the total duration of the stream.
* **The timeout is also the wait for a connection** ([#52](https://github.com/hlan-net/aisa/issues/52), spike S11): `ai-proxy-multi` has no separate connect timeout, so a request sent to a backend whose host is gone waits the whole timeout (300 s by default) before it fails with 504, and nothing on the gateway shortens a request that is already waiting. New requests stop going to such a backend when its Consul health check fails and the config is rendered again: its check interval and timeout, plus a few seconds. The model route sets `fallback_strategy: [http_5xx]` with `retry_on_failure_within_ms: 5000`: a failure within 5 s (a refused connection, a quick 5xx) is sent to another instance of the model when there is one, a slower failure is answered as it is. With one instance, the common case, nothing is retried. When every instance of a model has failed in a row, the client gets 502 instead of the last backend's status. Active health checks on the instances (`checks`) were measured too: they stop new requests to a gone instance after a few seconds, but only with two or more instances, and are not rendered. A separate connect timeout has to come from the plugin: a change that lets `timeout` be `{connect, send, read}` is measured and waits to be submitted upstream (S11 in `docs/process/SPIKES.md`); the template keeps one timeout until an APISIX release carries it.

---

## Deployment

The proxy is deployed with its own chart, [`chart/`](./chart/), not with the official APISIX chart: the official chart has no place for the sidecar that renders the config (spike S5). aisa's chart ([`deploy/helm/aisa`](../../deploy/helm/aisa/)) installs it as the dependency `apisix`, so one `helm install` brings aisa and its proxy, and `helm uninstall` removes both:

```bash
helm install aisa oci://ghcr.io/hlan-net/charts/aisa --version <x.y.z> -n aisa --create-namespace \
  --set global.vault.addr=https://vault.vault.svc:8200 --set global.consul.addr=consul-server.consul.svc:8500
```

The chart's ConfigMaps hold the files of this directory (`config.yaml`, `apisix.yaml.ctmpl`, `consul-template.hcl`, `guard.sh`, `consul-template-run.sh`, `consul-token-watch.sh`), linked into `chart/files/`, so a cluster runs what the tests run, and a changed file rolls the pod. The Vault Agent's configuration is rendered from the chart's values. The Service, `<release>-apisix`, is what applications call.

One pod, three containers:

| Container | Role |
|---|---|
| `vault-agent` | Logs in to Vault with the pod's service account (Kubernetes auth, role `aisa-render`) and keeps two tokens in a directory in memory: the Vault token and a Consul ACL token from `consul/creds/aisa-render`. Starts first, as a sidecar init container (Kubernetes 1.29+). |
| `consul-template` | Renders `apisix.yaml` with those tokens. An init container renders once before APISIX starts, because APISIX does not start without the file. consul-template reads the Consul token only when it starts, so `consul-token-watch.sh` reloads it (SIGHUP) when the Vault Agent writes a new one, and it retries a query Consul answers 403 without a limit ([#90](https://github.com/hlan-net/aisa/issues/90), [`CONSUL.md`](../../docs/concepts/CONSUL.md#acls)). `consul-template-run.sh` starts the container: its shell stays PID 1 and runs consul-template as a child, so that the processes orphaned to PID 1, which consul-template does not reap, do not pile up as zombies ([#98](https://github.com/hlan-net/aisa/issues/98)); it runs `guard.sh --resend` every 30 s and the token watch with consul-template's PID, and turns the SIGTERM that stops the container into consul-template's SIGINT. The container's `command` holds no shell script, because Kubernetes reduces `$$` in it to `$` ([#97](https://github.com/hlan-net/aisa/issues/97)). |
| `apisix` | Reads the rendered file from a second directory in memory. It has no token and no access to Vault or Consul. |

Settings for an environment are values of the chart ([`chart/values.yaml`](./chart/values.yaml); under `apisix:` when installed through aisa's chart):

* **Addresses**: `global.vault.addr` and `global.consul.addr`, shared with aisa's chart. aisa's address is its Service in the same release, named by `global.aisa.fullnameOverride` when that is set; `aisa.url` overrides it.
* **Vault names**: `vaultAgent.auth.mount`, `vaultAgent.auth.role` and `vaultAgent.consulToken.path`; they must match the Terraform module.
* **A Consul without ACLs**: `vaultAgent.consulToken.enabled: false`.
* **Prometheus Operator**: `serviceMonitor.enabled: true`.

### Tests

Run against the dev stack (`docker compose -f dev/compose.yaml up -d --build --wait`); CI runs all of them:

* [`run_test.sh`](./run_test.sh): `consul-template-run.sh` in the consul-template image: no zombies after a command that orphans processes as `guard.sh` does, the token watch running with consul-template's PID and reloading it, SIGTERM stopping consul-template, and its exit status the container's; in Docker.
* [`token_rotation_test.sh`](./token_rotation_test.sh): consul-template keeps rendering the catalog across rotations of its Consul token, each a new token in the file and the old one deleted in Consul, with the shipped `consul` block and `consul-token-watch.sh`; its own Consul with ACLs, in Docker.
* [`guard_test.sh`](./guard_test.sh): what `guard.sh` promotes, what it rejects and what it holds, with a fake Control API.
* [`render_test.sh`](./render_test.sh): renders the template with consul-template against the dev Consul and Vault and checks the routes, also for model names that need an escaped or shortened route ID, and the timeouts: the default, the cap, and a backend left out for an invalid one.
* [`runtime_test.sh`](./runtime_test.sh): runs APISIX on the rendered config with the stub aisa, and checks that a request aisa allows, denies, or cannot be asked about is reported to the usage sink exactly once, by the right route. It also runs `guard.sh` next to that APISIX: a file with a route APISIX's schema rejects is put back, and a valid one is kept, and both are reported to the stub's `/v1/render`.

One test is not run by CI, because it needs real keys and costs money:

* [`providers_test.sh`](./providers_test.sh): validates paid providers behind aisa ([#144](https://github.com/hlan-net/aisa/issues/144)): the Gemini API, the OpenAI API and the Claude API, each as an `openai-compatible` backend, with APISIX on the rendered config and the dev stack's real aisa. For each provider that has a key in `.local/<provider>-api-key` (`gemini`, `openai`, `claude`; the file holds the key and nothing else) it checks a chat completion, streamed and not; that the tokens in aisa's ledger are exactly the ones the provider reported; that no header and no error text of the provider's reaches the client; what a wrong key gives; and that a used-up provider budget downgrades to the local model or answers 429. A provider without a key is skipped, and without any key the script exits 0. A run sends at most six billed requests per provider, each with `max_tokens: 16`. The key goes to the dev stack's Vault for the run and is deleted at the end.

  ```bash
  docker compose -f dev/compose.yaml up -d --build --wait
  ./proxies/apisix/providers_test.sh            # every provider that has a key
  ./proxies/apisix/providers_test.sh gemini     # only this one
  GEMINI_MODEL=gemini-3.1-flash-lite ./proxies/apisix/providers_test.sh gemini
  ```

The chart is installed in a kind cluster by [`deploy/helm/test/install_test.sh`](../../deploy/helm/test/install_test.sh) (CI, amd64 and arm64): the Vault Agent's login with Kubernetes auth, the Consul token from Vault and a provider key rendered from Vault are checked there.

### Metrics

The rendered config enables APISIX's `prometheus` plugin for every route with a global rule; without it the metrics port answers but reports no requests. The metrics port (9091, path `/apisix/prometheus/metrics`) has a ClusterIP Service of its own, `<release>-apisix-metrics`, so a `service.type` that publishes the client-facing Service does not publish the metrics. For the Prometheus Operator, set `serviceMonitor.enabled: true`. These metrics (`apisix_llm_*`, `apisix_http_status`) are the cross-check of aisa's ledger, never its source.

### Resource footprint ([#16](https://github.com/hlan-net/aisa/issues/16))

Measured on arm64 (spikes S7 on a Raspberry Pi 5 and S5 on a Raspberry Pi 4); the confirmation on a Raspberry Pi 4 with the real aisa is still open.

* **One worker:** `nginx_config.worker_processes: 1` in `config.yaml`. APISIX otherwise starts a worker per core of the node.
* **APISIX:** about 85 MiB idle and 115 MiB under 100 concurrent streams; requests `100m` / `96Mi`, memory limit `256Mi`.
* **consul-template:** requests `10m` / `32Mi`, memory limit `64Mi`.
* **Vault Agent:** requests `10m` / `64Mi`, memory limit `128Mi`. These are a starting point and not measured.
* **Memory volumes:** `8Mi` for the rendered config, `1Mi` for the tokens.
