# Concept: Proxy contract

aisa is split into a **core** that knows no specific gateway and a **proxy**, an existing AI gateway that carries the traffic ([`ARCHITECTURE.md`](./ARCHITECTURE.md#what-aisa-is)). This document is the contract between the two. APISIX is the first proxy and the reference implementation, not a dependency of the core; what makes a gateway work as aisa's proxy lives in `proxies/<name>/`. The same core should work in front of or beside LiteLLM, Envoy AI Gateway / Agent Router, API7 AISIX, Kong or a plain reverse proxy.

Related: [`ARCHITECTURE.md`](./ARCHITECTURE.md), [`VAULT.md`](./VAULT.md), [`CONSUL.md`](./CONSUL.md), [`../process/SPIKES.md`](../process/SPIKES.md).

The core owns everything aisa adds: identities, budgets, pricing, backends and normalized usage metrics. The gateway only proxies traffic and translates between providers.

```
            ┌──────────────── aisa core (Go) ───────────────┐
 Vault ────▶│ identities · provider keys                     │
 Consul ───▶│ backends · prices · budgets                    │──▶ /metrics (aisa_*)
            │ decision API · usage ledger · config renderer  │
            └────▲──────────────────▲────────────────┬───────┘
      1. decide  │   2. usage events │    3. config   │
            ┌────┴──────────────────┴────────────────▼───────┐
 clients ──▶│ proxy: an AI gateway (APISIX first)            │──▶ model backends
            └────────────────────────────────────────────────┘
```

A gateway integrates through three contracts. The fourth is the output aisa itself produces.

## 1. Decision API (before the request)

This follows the forward-auth / external authorization pattern that most gateways already support: APISIX `forward-auth`, Envoy `ext_authz`, Traefik `ForwardAuth`, Kong, and LiteLLM custom auth.

```
POST /v1/decide            (GET is accepted too, for gateways that cannot send a body)
  in:  Authorization         the client's credential, unchanged
       X-Request-Id          the gateway's id for the request, repeated in its usage event
       X-Aisa-Requested-Model  the model from the request body, set by the proxy
       (or the JSON request body, when the header is absent)
       X-Forwarded-Uri / -Method / -Host   the original request, where the gateway sends them
  out: 200 + headers   X-Aisa-Consumer: batch-jobs
                       X-Aisa-Model: qwen3              (possibly rewritten: an alias resolved, or a budget downgrade)
                       X-Aisa-Budget-Remaining: 1200000  (tokens; only when the consumer has a budget or its group has one:
                                                         the smaller of what remains of the two)
                         The unit was a currency amount until 2026-10. No release of aisa has sent
                         the header, only the dev stub, so v1 is corrected instead of versioned.
                       X-Aisa-Quota-Remaining: 200000   (tokens left in the sliding window; only when quotas are enabled and Redis answered)
                       X-Aisa-Quota-Reset: 42           (whole seconds until the oldest usage in the window expires, 0 when empty; only when quotas are enabled and Redis answered)
                       X-Aisa-Key-Deprecated: 2026-12-01T08:00:00Z
                                                        (only when the key has been replaced by a newer one: when it stops
                                                         working, its superseded_sha256 mark plus AISA_KEY_ROTATION_GRACE,
                                                         RFC 3339 in UTC; never on the current key or on a denial)
       400 no model in the header or the body, or a model name longer than 256 bytes
       401 unknown or invalid credential
       403 the consumer has no quota profile and aisa has no default (no_quota)
       404 the model is neither a model nor an alias of one (model_not_found)
       413 no model in the header, and the body is larger than 16 MiB
       429 quota exhausted (rate_limit_exceeded), with Retry-After in seconds; or the monthly
           budget exhausted on a priced model (budget_exhausted, type insufficient_quota), or
           the budget of the consumer's group (group_budget_exhausted), or the budget of a
           provider account that serves the model (provider_budget_exhausted),
           without Retry-After: the month decides
       503 aisa cannot verify credentials: its consumers could not be read from Vault recently
           enough; or it cannot know the consumer's token quota or budget: its quota profile or
           budget is missing or broken in Consul (fail closed)
       (errors carry an OpenAI-style JSON error body, which the proxy passes to the client)
```

- aisa authenticates the client (consumer key or JWT, both backed by Vault), so the gateway needs no per-consumer configuration.
- The decision needs the **model name**, which is in the request body. Gateways that forward the body (Envoy `with_request_body`, APISIX `forward-auth` with `POST`) can send it directly. The preferred form is the `X-Aisa-Requested-Model` header, set by a small pre-step that copies `model` from the body, so aisa never receives the prompt (spike S8). The header takes precedence over the body.
- **`X-Aisa-Key-Deprecated` is when the key stops working at the earliest.** The old key may keep working for a short while after it: until aisa's next pass over the consumers' Secrets has removed its hash from Vault (`AISA_KUBE_RESYNC`, 30 s by default), and its next reload of the consumers after that (`AISA_CONSUMER_REFRESH`, 60 s by default). A client must not rely on the exact second. Where aisa writes no Kubernetes objects, the holder removes the old hash, and that decides when the key stops working ([`VAULT.md`](./VAULT.md#first-version-consumer-keys)).
- **Fail policy** is a property of the backend, set in its Consul service meta `fail_policy` ([`CONSUL.md`](./CONSUL.md#backends-consul-catalog)): `closed` (the default) or `open`. When aisa is unreachable, the gateway cannot tell who the consumer is, so the consumer plays no part: a request is served only by the requested model's backends whose policy is `open`, and answered with 503 when the model has none. Typically local models are `open` and paid providers `closed`.

### Proxy rules for the decision

Spike S8 showed that these must hold for the decision to be safe and for downgrade to work:

1. **Strip client-supplied `X-Aisa-*` headers** before the decision. Some forward-auth implementations clear them only on a successful answer, so a client could otherwise choose the model itself when aisa is unreachable and the proxy fails open.
2. **Set `X-Aisa-Requested-Model` from the body**, overwriting any client value, or forward the body.
3. **Route by `X-Aisa-Model` and forward the request with that model**, not the one the client asked for. A downgrade changes both the backend and the model name in the forwarded body.
4. **Pass every answer aisa returns to the client unchanged**: 400, 401, 403, 404, 413, 429 and 503, with `Retry-After` when aisa sets it. A 503 from aisa is a decision (fail closed: it cannot verify credentials or quotas), not an outage, and must never lead to fail-open routing. aisa is *unreachable* only when the gateway gets no answer from it: the connection fails or the request times out. Then the gateway answers 503 itself when the requested model has no backend with `fail_policy = "open"`.
5. **When aisa is unreachable, route by `X-Aisa-Requested-Model`** (rule 2), and only to the model's backends with `fail_policy = "open"`. Never route by `X-Aisa-Model` then: no decision set it. There is no downgrade and no alias is resolved (an alias is a name without a route, [`CONSUL.md`](./CONSUL.md#model-descriptions-consul-kv)), and any credential is accepted, including an unknown one. The usage events of these requests have an empty `consumer`; aisa counts them under the consumer `unknown` and charges no quota or budget.
6. **Copy `X-Aisa-Budget-Remaining`, `X-Aisa-Quota-Remaining`, `X-Aisa-Quota-Reset` and `X-Aisa-Key-Deprecated` from the decision to the client's response**, and only from the decision: the client's own `X-Aisa-*` headers are removed by rule 1, so the headers a client sees are what aisa said. When aisa sent none (no budget, quotas disabled, Redis fail-open, or the current key), the response carries none. The proxy also sets **`X-Aisa-Request-Id`** on every client response to the request ID it generated and sent in `X-Request-Id`, so application traces can be correlated with aisa access logs and metrics. None of these headers ever reach a provider ([account isolation](#account-isolation)).

### A consumer's own limits

A consumer can read what is left of its quota and budget without asking for inference ([#151](https://github.com/hlan-net/aisa/issues/151)): a batch job that plans its work, or an application that shows its user what remains. The client calls the proxy, and aisa answers:

```
client:  GET /v1/aisa/limits        on the proxy, with Authorization: Bearer <consumer key>
proxy:   GET /v1/limits             on aisa
  in:  Authorization         the client's credential, unchanged, and nothing else of the client's
       X-Request-Id          the gateway's id for the request
  out: 200 application/json
       {
         "consumer": "batch-jobs",
         "quota":  {"tokens_per_hour": 200000, "remaining": 187500, "reset_seconds": 1320},
         "budget": {"monthly_tokens": 5000000, "spent": 1200000, "remaining": 3800000,
                    "period": "2026-11", "on_exhausted": "downgrade"}
       }
       401 unknown or invalid credential
       403 the consumer has no quota profile and aisa has no default (no_quota), as the decision
       503 aisa cannot verify credentials, or cannot read the consumer's quota profile or budget
       (errors carry the OpenAI-style JSON error body of the decision)
```

- The numbers are the ones the decision's headers carry at that moment: `quota.remaining` is `X-Aisa-Quota-Remaining`, `quota.reset_seconds` is `X-Aisa-Quota-Reset`, `budget.remaining` is `X-Aisa-Budget-Remaining` for a consumer in no group with a budget; for one in such a group the header is the smaller of `budget.remaining` and what remains of the group's, so it can be lower. `spent` is what the consumer has used of the budget in `period`, the calendar month in aisa's time zone. A used-up quota or budget is still answered with 200 and `remaining: 0`.
- `quota.reset_seconds`, like `X-Aisa-Quota-Reset`, is when the window starts to free up: the oldest usage leaves it, not necessarily enough of it. With `remaining: 0` a request may still be refused after it; when to retry is what the `Retry-After` of a 429 says.
- `quota` is `null` when quotas are off or Redis did not answer, the cases in which the decision sends no quota headers. `budget` is `null` when the consumer has no budget. Nothing of a group's or a provider account's budget is in the answer: those are the holder's.
- The `aisa` segment keeps the client's path out of the way of anything an OpenAI-compatible API may define.
- **The request costs nothing.** It is no decision: it uses no tokens, is counted against no quota and is not in `aisa_decisions_total`. The proxy reports no usage event for it. aisa counts it in `aisa_limits_requests_total{consumer,result}` so that misuse is visible.
- **The proxy adds no decision of its own.** It passes the request on with the client's `Authorization` and nothing else of the client's, and returns aisa's status and body. When aisa is unreachable (no answer: the connection fails or the request times out) it answers 503 with the error type `aisa_unreachable`, as for a model without a fail-open backend. The APISIX proxy finds aisa at `AISA_LIMITS_URI`, `http://aisa:8080/v1/limits` by default, which the chart sets beside `AISA_DECIDE_URI`.

## 2. Usage events (after the request)

The gateway reports each finished request through an access log sink to `POST /v1/usage`. aisa accepts one normalized schema, over HTTP (primary) or OTLP logs:

```json
{
  "ts": "2026-09-28T12:00:00Z",
  "request_id": "…",
  "consumer": "batch-jobs",
  "model": "qwen3",
  "requested_model": "cloud-large",
  "backend": "ollama-1",
  "provider": "openai-compatible",
  "prompt_tokens": 812,
  "completion_tokens": 240,
  "status": 200,
  "latency_ms": 9120,
  "ttft_ms": 1450,
  "stream": true
}
```

The endpoint accepts a single event JSON object or a JSON array of up to 10 000 events. The request body is bounded to 16 MiB (`413 Payload Too Large` if exceeded).

Each proxy maps its own log format to this schema: the APISIX `http-logger` with a custom `log_format` (spike S6), LiteLLM callbacks, or Envoy access logs. aisa computes cost from the prices and updates the budget counters, so **cost and budgets never depend on gateway-specific metrics**.

Both contracts carry a `request_id` so a decision and its usage event can be matched: the proxy sends the same value to `/v1/decide` as `X-Request-Id`. aisa also uses it to deduplicate retried log deliveries.

| Field | Meaning |
|---|---|
| `ts` | when the gateway logged the request (its end), ISO 8601 |
| `request_id` | **required** non-empty string (max 256 bytes) matching the decision; used for deduplication |
| `consumer` | `X-Aisa-Consumer` from the decision; empty when aisa denied the request or was not asked |
| `model`, `requested_model` | the model the backend served (`X-Aisa-Model`) and the one the client asked for; they differ after a downgrade (max 256 bytes) |
| `backend` | the backend instance's name as registered in Consul, so aisa can look up its provider and prices (max 256 bytes). `provider` is optional for the same reason |
| `status` | **required** upstream or gateway HTTP status code (100–599) |
| `prompt_tokens`, `completion_tokens` | non-negative token counts |
| `latency_ms` | time spent at the backend, including the whole stream; non-negative; empty when no backend was called |
| `ttft_ms` | time to the first token (for non-streamed responses, to the complete response); non-negative |

What aisa accepts, as found in spike S6:

- **Numbers and booleans may arrive as strings.** A gateway log format substitutes variables as text in some cases (APISIX logs `"0"` and `"true"`), so aisa parses numeric and boolean strings. Missing values may be empty or `null`.
- **Every request produces an event, including ones aisa denied** (401, 429) and backend errors. They count as requests; only events with token counts change quotas and budgets.
- **Usage events carry only these fields, never request headers or bodies**, so no credential reaches the usage sink ([#5](https://github.com/hlan-net/aisa/issues/5)). The proxy sets the log sink's format explicitly and never relies on the gateway's default: the default of APISIX's `http-logger` includes the client's request headers, `Authorization` among them. aisa ignores fields it does not know and never logs a raw event body at info or warn level, so a misconfigured sink does not copy a credential into aisa's logs.
- **A successful response without token counts means the gateway did not see the usage**, not that none was used. The counts are then missing or zero, as numbers or as strings. This happens when a backend does not stream usage or the client disconnects before the end of a stream (spike S2). Proxies must ask for streamed usage (`stream_options.include_usage` for OpenAI-compatible backends). aisa counts the remaining cases, a 2xx status with neither prompt nor completion tokens, in `aisa_usage_missing_total` and charges the consumer's quota an estimate: the recent average of the consumer's exact requests of that model, or of the model across consumers while the consumer has none, or else `AISA_LEDGER_ESTIMATE_DEFAULT_TOKENS` (0 by default: nothing). The estimate is in `aisa_tokens_estimated_total` and not in `aisa_tokens_total`, so the exact figures stay exact ([#12](https://github.com/hlan-net/aisa/issues/12)).
- **Partial batch acceptance:** Invalid events in a batch are individually skipped and counted under `rejected`. An event is invalid when it fails validation (e.g. missing `request_id`, status out of range 100–599, negative tokens), when a field value cannot be parsed (e.g. `"prompt_tokens": "abc"` or `1.9`, `"latency_ms": "NaN"`, `"stream": "yes"`), or when an array element is not an object. Valid events in the same batch are ingested and counted under `accepted`. Duplicates (by `request_id` within the deduplication TTL) are acknowledged and counted as `accepted` so log sinks do not endlessly retry them. The endpoint answers `200 OK` with `{"accepted": n, "rejected": m}`.
- **Whole-request rejection:** the endpoint answers `400 Bad Request` only when the body is not well-formed JSON of the expected shape (a single object, or an array with its brackets and commas intact and nothing after it), has more than 10 000 events, or cannot be read; and `413` when it is larger than 16 MiB. None of its events are read, and the rejection is counted in `aisa_usage_requests_rejected_total`. A method other than `POST` is answered `405` and not counted: a log sink always posts, so such a request is no usage being lost.
- **Logging:** rejected events are logged at `warn` level once per request, with their number and the first error, never with a field's value.

## 3. Config rendering (gateway configuration)

Backends (Consul catalog), provider keys (Vault) and model routing live in aisa's sources of truth. They are rendered into the gateway's native config by **consul-template**, which reads both Consul and Vault (KV v2 included) and can reload the gateway after a change. Each proxy ships one template:

| Proxy | Template output | Reload |
|---|---|---|
| APISIX | `apisix.yaml` (standalone mode): the client-facing route (pre-step, forward-auth), the model list route, one internal route per model with its `ai-proxy-multi` instances, http-logger | APISIX reloads standalone config on file change |
| LiteLLM (planned second proxy) | `config.yaml` `model_list` | restart or config API |
| Envoy AI Gateway / Agent Router (possible) | `AIServiceBackend` / `AIGatewayRoute` resources | apply to the cluster |

What a template does, as found in spike S9:

- **Only healthy backends are rendered**, grouped by the models in their service meta. A model without a healthy backend gets an answer from the gateway itself: 503 with an error body, not a missing route.
- **The gateway serves the model list itself.** `GET /v1/models` answers with the rendered models in the OpenAI shape, so SDKs and chat UIs that list models before they call one work. It asks for no decision and needs no credential: the list holds nothing secret, and it reports no usage. It lists the models that can be called now, those with a healthy backend: the `Model` objects ([`KUBERNETES_OBJECTS.md`](./KUBERNETES_OBJECTS.md#model)) are the whole catalog and keep a model without a backend as `available: false`, which the OpenAI shape has no field for, so the list is their available subset. It is static per render: a model whose last healthy backend goes disappears with the next render. A model name is rendered as a JSON string and cannot change the body's shape; a gateway that resolves variables in a static body (APISIX's `$name`) gets such characters escaped.
- **A backend names its provider key** with the service meta `key`: the name of the secret under `secret/aisa/providers/`, or, with `key_path` and `key_field`, of the account whose credential Vault issues at that path ([`VAULT.md`](./VAULT.md#credentials-that-vault-issues)). A backend without it gets no key, and **no backend gets the client's `Authorization`**, nor any other header of the client's ([account isolation](#account-isolation)).
- **A second hop keeps the request's id.** The internal route of APISIX is a new request with an id of its own, so the client-facing route passes the id it sent to the decision along, and the usage event carries that one.
- **A request aisa denied is reported by the client-facing route**, because it never reaches the internal one. Its logger runs only for requests without `X-Aisa-Consumer`, so an allowed request still has one event.
- **A backend is called below the base path of its API**: the meta `path` ([`CONSUL.md`](./CONSUL.md#backends-consul-catalog)), `/v1` when absent, then the contract's path after `/v1`: `{path}/chat/completions`, `{path}/embeddings`. Without the meta that is the path the client called. The client's paths do not change; a backend with a `path` that is not a prefix is left out, like one with an invalid `timeout` ([#91](https://github.com/hlan-net/aisa/issues/91)).
- **A backend is named by its Consul service ID**, which must be unique in the catalog, and **reached over `https` when it has a key**, unless its meta `scheme` says `http` ([`CONSUL.md`](./CONSUL.md#backends-consul-catalog)).
- **Names from Consul are made valid before they become identifiers of the gateway.** A model is called `llama3.2:3b`, and a gateway may not take the colon in the id of a route; it then leaves the route out (spike S5).
- **Values from Consul and Vault are rendered as quoted strings**, so a name cannot change the structure of the config.
- **The rendered file is shared as a directory.** consul-template replaces the file by renaming a new one over it, which a mount of the single file does not show.
- **The template sets how often secrets are read again** (`default_lease_duration`); it is the time a rotated key takes to reach the gateway.
- **The upstream timeout is always set explicitly**, never left to the gateway's default: APISIX's `ai-proxy-multi` cuts off after 30 s, before a slow local model has finished a non-streamed answer (spike S2, [#14](https://github.com/hlan-net/aisa/issues/14)). It comes from the backend's meta `timeout` in seconds, 300 when absent, and is capped at the largest value the gateway accepts; the proxy's README states that cap (600 s for APISIX). An internal hop between routes gets a read timeout at least as long. Clients of backends that can take longer than the cap must stream: the timeout limits the wait for the next byte, not the whole response.

### Account isolation

The provider accounts are the holder's. Nothing about them reaches an application, and an application cannot steer how they are used (US-2, [#35](https://github.com/hlan-net/aisa/issues/35)). A provider sees the gateway and the request body, nothing of the application's or of aisa's:

1. **Request headers to a provider: an allowlist.** Only `Content-Type` and `Accept` of the client's request go on, with what the gateway itself sets to reach the provider (its key, `Host`, the framing). Everything else is dropped before the provider: the client's `Authorization`, `OpenAI-Organization` and `OpenAI-Project`, with which a client could choose the organisation or project billed under the holder's key, cookies, `User-Agent`, and aisa's own `X-Aisa-*`, which name the consumer. Every header counts: a gateway that reads only some of them (APISIX and its plugins read 100) refuses a request with more, 431, so that none can hide behind the others; that also holds for [proxy rule 1](#proxy-rules-for-the-decision).
2. **Response headers from a provider: an allowlist.** A client gets `Content-Type`, `Cache-Control`, `Retry-After` and the framing of the provider's answer, no other header of the provider's: `openai-organization`, `openai-processing-ms`, `x-request-id` and `x-ratelimit-*` name the account or show its limits. aisa's own headers (`Retry-After` on a decision) are not the provider's and pass ([proxy rule 4](#proxy-rules-for-the-decision)). A gateway that does not get a provider's `Retry-After` itself passes none: APISIX 3.19's `ai-proxy-multi` keeps only the provider's `Content-Type`, so a provider's 429 reaches the client without one.
3. **A provider's error body is replaced** by an OpenAI-style error of the gateway's own, so no text of the provider's, which can name the account or a key (`Incorrect API key provided: sk-…`), reaches a client. The status is kept, except that a provider's 401 and 403 become 502: the gateway's credentials failed, not the client's.

   | Provider | Client | `error.type` |
   |---|---|---|
   | 401, 403 | 502 | `provider_error` |
   | 429 | 429 | `provider_rate_limited` |
   | other 4xx | the same | `invalid_request_error` |
   | 5xx | the same | `provider_error` |
   | none: the gateway could not reach one (5xx of its own) | the same | `gateway_error` |

   A provider's answer is told from the gateway's own by where it came from (APISIX: the response source `upstream`). The gateway's 5xx are replaced too, because their text can name a backend or an address; its 4xx are about the client's request and pass. The gateway's log gets the provider's status, the client's and the gateway's classification for the holder, nothing of the provider's text or codes, which can carry a key (US-2, criterion 5). The usage event reports the status the client got.
4. **A backend with a key is reached only through a model route**: the internal listener is on `127.0.0.1`, and only the client-facing route, after the decision, sends requests to it. `fail_policy = "open"` on a backend with a key is the holder's explicit choice: requests without a decision then reach the paid account.

The gateway's own answers (no backend, aisa unreachable) and aisa's are not a provider's, and are passed as they are. In APISIX the model route removes the request headers before `ai-proxy-multi`, which forwards every header of the request it gets, and a global rule filters the response of a model route. `runtime_test.sh` checks each rule against APISIX with a mock backend that names its account in headers and error bodies.

Rendering replaces gateway-specific discovery and secret integrations. APISIX's Vault limitations (KV v1 only, static token) and the question of Consul discovery in `ai-proxy-multi` stop mattering, because the gateway never talks to Vault or Consul itself.

### Checking the rendered config

A value in Consul or Vault must not be able to change what the gateway serves beyond its own backend (spike S9, [#18](https://github.com/hlan-net/aisa/issues/18)). APISIX, for instance, drops an invalid route without failing the file, so one bad value can turn the client-facing route into a 404. A proxy therefore never hands the gateway a config it has not checked:

1. **The template checks the values it renders.** A backend with an unknown `provider`, no `models`, an invalid `timeout` or an invalid `path` is left out, with a comment in the rendered file that names it; the other backends and the client-facing route are rendered as usual.
2. **consul-template renders to a staging file**, and its `command` checks that file and only then moves it to the path the gateway reads. The check uses the gateway's own validation where it has one, otherwise a schema the proxy ships, and also requires the client-facing route. A file that fails the check is not promoted: the gateway keeps serving the last good config.
3. **An empty catalog is promoted only after a grace period** (5 minutes by default). Until then the last config stays. The catalog can come back empty although the backends are fine, for example when the render token may not read the service or Consul lost its data; after the grace period the empty config is promoted, and every model gets the gateway's 503. The same delay applies when every backend fails its health check at once: requests during it get the gateway's error for an unreachable backend instead of 503.

### Reporting a render

A rejected render or an empty catalog must show in aisa's metrics and alerts, not only in the proxy's log ([#18](https://github.com/hlan-net/aisa/issues/18)). After each render, the check above reports its outcome to `POST /v1/render`:

```json
{
  "id": "0000000012-9f3a1c40b2e7",
  "ts": "2026-10-12T12:00:00Z",
  "result": "promoted",
  "reason": "",
  "backends": 2,
  "models": 3
}
```

| Field | Meaning |
|---|---|
| `id` | names the report (max 256 bytes), so that one sent again counts once; optional, and without it every delivery counts |
| `ts` | when the render ended, ISO 8601; now when missing, unreadable or in the future |
| `result` | **required**: `promoted` (the gateway runs the file), `rejected` (the check failed and the previous file stays or is back) or `held` (a file without model routes waits for the grace period) |
| `reason` | why a render was rejected or held, for the log (max 1024 bytes) |
| `backends`, `models` | what the rendered file holds: the backends its routes name, and the models with a route; non-negative |

aisa answers `204 No Content`; `400` for a report it cannot use, and `413` for one above 64 KiB. It counts every report in `aisa_config_renders_total{result}`, a report with an id it has taken within 24 hours once, and, for a promoted one, sets `aisa_config_rendered_timestamp_seconds`, `aisa_config_backends` and `aisa_config_models` to describe the config the gateway runs; the three gauges are absent until the first promoted report since aisa started, because a restart forgets the config. The proxy waits for aisa's answer a few seconds at most (3 s in the APISIX proxy, for everything it has to send) and goes on without it; reporting never fails a render. Reports aisa did not take are kept, in order, and sent again until it answers, so the first render, which comes before aisa is up, is reported too. In the APISIX proxy, `guard.sh` queues the report in `apisix.yaml.reports/` (at most 100, the oldest giving way) and sends the queue when `AISA_RENDER_URI` is set, which the chart does, and the pod sends the queue again every 30 s.

## 4. Metrics (output of aisa)

aisa exports its own normalized metrics, so the dashboards and alerts work with any proxy:

| Metric | Labels |
|---|---|
| `aisa_requests_total` | consumer, model, backend, status |
| `aisa_tokens_total` | consumer, model, backend, direction (`prompt`/`completion`) |
| `aisa_cost_total` | consumer, model, currency |
| `aisa_group_tokens_total` | group, model, direction (`prompt`/`completion`): the tokens of a group's consumers, by the group a consumer is in when its usage arrives ([#154](https://github.com/hlan-net/aisa/issues/154)) |
| `aisa_group_cost_total` | group, currency: what that use came to |
| `aisa_budget_limit`, `aisa_budget_spent` | consumer, period |
| `aisa_group_budget_limit`, `aisa_group_budget_spent` | group, period: a group's budget and what its consumers have used of it, on priced models ([#153](https://github.com/hlan-net/aisa/issues/153)) |
| `aisa_latency_seconds`, `aisa_ttft_seconds` (histograms) | model, backend |
| `aisa_decisions_total` | consumer, result (`allow`/`deny_auth`/`invalid`/`no_quota`/`unavailable`/`deny_quota`/`deny_budget`/`deny_group_budget`/`deny_provider_budget`/`downgrade`); a rejected credential and a 503 before the credential is checked count under the consumer `unknown` |
| `aisa_limits_requests_total` | consumer, result (`ok`/`deny_auth`/`no_quota`/`unavailable`): a consumer's requests for [its own limits](#a-consumers-own-limits), which use no tokens; a rejected credential counts under the consumer `unknown` |
| `aisa_deprecated_key_requests_total` | consumer: allowed requests made with a key that has been replaced and stops working when its grace period ends, the requests that carried `X-Aisa-Key-Deprecated`; the holder sees which application has not picked up its new key |
| `aisa_decide_duration_seconds` (histogram) | result, as in `aisa_decisions_total`: the time aisa took to answer `/v1/decide`, without the network to and from the gateway |
| `aisa_decide_stage_duration_seconds` (histogram) | stage (`consumer`: finding the key's consumer, which waits for a reload from Vault only on an unknown key; `quota`: reading the token usage from Redis) |
| `aisa_usage_events_total` | result (`accepted`/`duplicate`/`rejected`) |
| `aisa_usage_requests_rejected_total` | reason (`malformed`/`too_large`/`unreadable`): usage requests rejected as a whole, whose events are in no other metric |
| `aisa_usage_missing_total` | consumer, model, backend: successful requests reported without token counts, which aisa charges by estimate |
| `aisa_tokens_estimated_total` | consumer, model, backend: the estimated tokens of those requests, charged to the consumer's quota when there is one (a fail-open request, under `unknown`, is estimated and charged to nobody); not in `aisa_tokens_total` |
| `aisa_config_renders_total` | result (`promoted`/`rejected`/`held`): the proxy's renders of the gateway config, as [reported](#reporting-a-render) |
| `aisa_config_rendered_timestamp_seconds`, `aisa_config_backends`, `aisa_config_models` | when the proxy last promoted a rendered config, and the backends and models in it |

Gateway-native metrics (e.g. `apisix_llm_*`) are still scraped, but they only serve as a cross-check and for gateway internals.

## Proxy checklist

A proxy is complete when it provides:
1. a way to call `/v1/decide` before proxying, including the model name, and to apply the returned headers following the [proxy rules](#proxy-rules-for-the-decision): route by `X-Aisa-Model`, and copy `X-Aisa-Budget-Remaining` to the client's response
2. a usage log sink with an explicit format that maps to the event schema, including streaming token counts, and carries no credentials
3. a consul-template template for the gateway config, with an explicit upstream timeout, the [check](#checking-the-rendered-config) before the gateway loads it, and the [report](#reporting-a-render) of each render
4. an example deployment and an integration test against a mock backend
5. the client-facing paths of the OpenAI-compatible API: `POST /v1/chat/completions` and `POST /v1/embeddings` through the decision, each sent to the backend on the same path below the base path of its API (the meta `path`, `/v1` by default), `GET /v1/models` from the rendered models, and `GET /v1/aisa/limits` from aisa ([a consumer's own limits](#a-consumers-own-limits)). An embedding's usage event has prompt tokens and no completion tokens. Provider-native APIs (such as `/v1/messages`) and `/v1/completions` are not part of the contract
6. [account isolation](#account-isolation): an allowlist of the request headers a provider gets and of the response headers a client gets, and a provider's error bodies replaced by the gateway's, covered by the integration test

## Versioning

The contract is versioned (`/v1/`) from the start and stays marked unstable until a second proxy implements it. Every change to it is documented here in the same PR; whether it gets a new version depends on what it breaks (decided 2026-10-08):

- **An addition stays in its version.** A change that every existing proxy and client keeps working with is added to `/v1/`: a new path a proxy serves (such as `GET /v1/models`), a new optional field or header, a new `aisa_*` metric, label or label value. A proxy that does not have the addition yet is incomplete, not broken.
- **A breaking change gets a new version at once.** Renaming or removing a path, field, header, metric or label (`/v1/models` → `/v1/model`), changing a field's meaning, type or unit, or making something optional required, moves the changed contract to `/v2/`.
