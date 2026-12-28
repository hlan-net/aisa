# Concept: Consul integration

Consul holds four things for aisa: **who the consumers are**, **where the model backends are**, **what models cost** and **what each consumer may spend**. aisa reads them directly. Gateways get backends only through rendered config ([`PROXY_CONTRACT.md`](./PROXY_CONTRACT.md#3-config-rendering-gateway-configuration)).

Related: [`ARCHITECTURE.md`](./ARCHITECTURE.md), [`VAULT.md`](./VAULT.md), [`../features/quotas-and-budgets.md`](../features/quotas-and-budgets.md).

The rule is that **Consul holds everything that is not a secret**, and Vault the secrets ([`ARCHITECTURE.md`](./ARCHITECTURE.md#where-things-are-written-and-what-aisa-makes-of-them)). From the two, aisa creates the Kubernetes objects that consumers see; Consul is where the holder, or aisa's admin interface for the holder, writes.

## Backends: Consul catalog

Model backends are registered as Consul services. Many of them run outside Kubernetes (a workstation with a GPU, a Mac mini, a vLLM box), so the Terraform module registers them statically:

```hcl
resource "consul_service" "ollama_1" {
  name       = "aisa-backend"
  service_id = "ollama-1"   # unique in the catalog: the backend's name in usage events
  node = consul_node.gpu_box.name
  port = 11434
  tags = ["ollama", "local"]
  meta = {
    provider = "openai-compatible"
    models   = "qwen3,phi4-reasoning,qwen2.5-coder"
    priority = "1"
    fail_policy = "open"  # served without a decision while aisa is unreachable; "closed" by default
    # key    = "openai"   for a backend that needs an API key: the secret's name in Vault
    # scheme = "https"    http or https; https by default for a backend with a key, else http
    # timeout = "600"     seconds the gateway waits for the backend's next byte; 300 by default
    # path  = "/v1beta/openai"  the base path of the backend's OpenAI-compatible API; /v1 by default
  }
  check {
    name     = "ollama"
    check_id = "service:ollama-1"
    http     = "http://gpu-box.internal:11434/api/version"
    interval = "30s"
    timeout  = "5s"
    status   = "passing"  # the catalog's default is critical, and nothing may ever change it: see below
  }
}
```

- All backends use one service name (`aisa-backend`), and **service meta** describes each one. The proxy's template turns them into gateway routes (for APISIX, `ai-proxy-multi` instances grouped by model).
- Cloud providers are registered the same way (an external node such as `api.openai.com`), so every backend is discoverable in one place.
- Each backend has a **service ID that is unique in the whole catalog**, not only on its node: it is the backend's name in the rendered config and in usage events, where aisa looks up its provider and prices. The Terraform provider defaults the ID to the service name, which all backends share, so the module must set `service_id`.
- The meta `scheme` says how the gateway reaches a backend, `http` or `https`. It defaults to `https` for a backend with a key, so a provider key is not sent in the clear by accident, and to `http` for the others.
- The meta `fail_policy` says whether the backend may serve requests while aisa is unreachable: `open` backends serve them without a decision, `closed` backends (the default) do not. A request is answered with 503 only when its model has no `open` backend. It belongs to the backend and not to the consumer, because without aisa the gateway cannot tell who the consumer is. An `open` backend serves any credential in that time, including an unknown one, and its usage is charged to no quota or budget, so set it only where unmetered use costs nothing that matters, typically local models ([`PROXY_CONTRACT.md`](./PROXY_CONTRACT.md#proxy-rules-for-the-decision)).
- The meta `timeout` is how long, in seconds, the gateway waits for the backend's next byte: before the first token, between tokens, or for a whole non-streamed answer. It defaults to 300, and the proxy caps it at what its gateway accepts ([`PROXY_CONTRACT.md`](./PROXY_CONTRACT.md#3-config-rendering-gateway-configuration)). Slow local models need it raised. A value that is not whole seconds leaves the backend out of the rendered config, with a comment that names it.
- The meta `path` is the base path of the backend's OpenAI-compatible API, what an OpenAI SDK's base URL has after the host: the gateway calls `{path}/chat/completions` and `{path}/embeddings` on it. It defaults to `/v1`, so a backend without it is called on the client's own path, and is rendered exactly as before the meta existed. Providers that chose another path need it: Google's Gemini API (`/v1beta/openai`), Vertex AI (`/v1/projects/<project>/locations/<location>/endpoints/openapi`), Groq (`/openai/v1`), OpenRouter (`/api/v1`). It is data, not a special case: aisa knows no provider by name. A `path` that is not a prefix (one or more segments, each after a `/`, of letters, digits and `. _ ~ @ : + -`, none of them `.` or `..`, no trailing `/`) leaves the backend out of the rendered config, with a comment that names it, and out of the models on offer ([#91](https://github.com/hlan-net/aisa/issues/91)). `GET /v1/models` does not use it: the gateway answers that itself.
- A backend that needs an API key names it with the meta `key`: the secret `secret/aisa/providers/<key>` in Vault ([`VAULT.md`](./VAULT.md#provider-keys)).
- A backend whose credential Vault issues rather than stores, such as Vertex AI's OAuth2 token from the GCP secrets engine, names where it is read with the meta `key_path` (a Vault path such as `gcp/roleset/vertex/token`) and `key_field` (the field of the answer that holds it, such as `token`), next to `key`, which still names the provider account: its budget is `aisa/budgets/providers/<key>`, and it makes the scheme `https` by default ([`VAULT.md`](./VAULT.md#credentials-that-vault-issues), [#92](https://github.com/hlan-net/aisa/issues/92)). A `key_path` without `key` or `key_field`, one that is not a relative path of letters, digits and `_ . -` segments, or a credential without the field leaves the backend out of the rendered config, with a comment that names it.
- **Who runs the check.** A catalog registration carries a check's definition, but only a Consul agent that owns the service executes it: an agent on the backend's node, or [consul-esm](https://github.com/hashicorp/consul-esm) for nodes registered through the catalog, as the Terraform provider does. Without either, the check's status is whatever the registration wrote, and its `interval` and `timeout` do nothing. The Terraform provider registers through `/v1/catalog/register`, where an omitted status is `critical`, so without the `status` above the backend is never rendered and its models are never on offer. A check that nothing has run has an empty output (`/v1/health/checks/aisa-backend`), which tells it from one that ran ([#69](https://github.com/hlan-net/aisa/issues/69)).
- Where something executes the check, a failed health check drops the backend from the rendered config, so a machine that is asleep or down leaves rotation automatically. Until then, requests sent to it fail. That window is the check's interval and timeout, plus the template's quiet period and the gateway's reload: with a 2 s interval it was about 3 s (spike S9). Requests already sent to the backend can wait until the gateway's timeout. With a static status, nothing drops a backend that is down: every request sent to it fails, after the gateway's timeout when the machine does not refuse the connection, so choose the meta `timeout` with this in mind, or run consul-esm.

### A paid provider: the Gemini API

Google's Gemini API has an OpenAI-compatible endpoint at `https://generativelanguage.googleapis.com/v1beta/openai/` ([docs](https://ai.google.dev/gemini-api/docs/openai)), which takes an API key as `Authorization: Bearer`. Registered with a hard monthly ceiling that falls back to a local model:

```hcl
resource "consul_node" "gemini" {
  name    = "gemini-api"
  address = "generativelanguage.googleapis.com"
}

resource "consul_service" "gemini" {
  name       = "aisa-backend"
  service_id = "gemini-1"
  node       = consul_node.gemini.name
  port       = 443
  meta = {
    provider    = "openai-compatible"
    models      = "gemini-2.5-flash"
    key         = "gemini"           # secret/aisa/providers/gemini, api_key = the API key
    path        = "/v1beta/openai"   # called on /v1beta/openai/chat/completions
    fail_policy = "closed"           # no request without a decision: it costs money
  }
  check {
    check_id = "service:gemini-1"
    name     = "gemini"
    tcp      = "generativelanguage.googleapis.com:443"   # run only by an agent or consul-esm
    interval = "60s"
    timeout  = "5s"
    status   = "passing"
  }
}
```

```
secret/aisa/providers/gemini            api_key=<the API key>
aisa/pricing/gemini-2.5-flash           {"input_per_1k": 0.0003, "output_per_1k": 0.0025, "currency": "USD"}
aisa/budgets/providers/gemini           {"monthly_tokens": 20000000, "on_exhausted": "downgrade", "downgrade_to": "qwen3"}
```

A registration of this shape, with `gemini-2.5-flash-lite` as its model and a price of its own, was run against the Gemini API on 2026-11-23 ([`proxies/apisix/providers_test.sh`](../../proxies/apisix/providers_test.sh), [#144](https://github.com/hlan-net/aisa/issues/144)): completions, streamed and not, arrive with their usage, and the ledger has exactly the provider's tokens. Google answers a key that is not one with 400 and not 401, so a client then gets 400 `invalid_request_error` and not 502: when every request to a Gemini model is answered 400, look at the key first ([#145](https://github.com/hlan-net/aisa/issues/145)).

The scheme is `https`, the default for a backend with a key. The provider budget bounds every token that goes through the key, whichever consumer sends it; when the month's tokens are used, requests for `gemini-2.5-flash` are sent to `qwen3`, a local model, with `X-Aisa-Model` ([`quotas-and-budgets.md`](../features/quotas-and-budgets.md#budgets-v030)). The price (USD 0.30 and 2.50 per million tokens when this was written; check the provider's) makes the model priced, so the consumers' own budgets apply to it as well, and its cost shows in `aisa_cost_total`.

### A paid provider with a credential Vault issues: Vertex AI

Vertex AI takes no API key: its credential is an OAuth2 access token of a service account, valid for about an hour. Vault's GCP secrets engine issues it, so aisa never holds the service account ([`VAULT.md`](./VAULT.md#credentials-that-vault-issues)):

```hcl
resource "consul_node" "vertex" {
  name    = "vertex-ai"
  address = "aiplatform.googleapis.com"   # the global endpoint; or <region>-aiplatform.googleapis.com
}

resource "consul_service" "vertex" {
  name       = "aisa-backend"
  service_id = "vertex-1"
  node       = consul_node.vertex.name
  port       = 443
  meta = {
    provider    = "openai-compatible"
    models      = "google/gemini-2.5-flash"
    key         = "vertex"                    # the account: aisa/budgets/providers/vertex
    key_path    = "gcp/roleset/vertex/token"  # Vault issues a token at each read
    key_field   = "token"
    path        = "/v1/projects/my-project/locations/global/endpoints/openapi"
    fail_policy = "closed"
  }
  # check as for the Gemini API above
}
```

The proxy's chart must read the token again well before it expires: `apisix.consulTemplate.vaultDefaultLeaseDuration`, for example `15m` ([`VAULT.md`](./VAULT.md#credentials-that-vault-issues)). The provider budget and the price are set as for the Gemini API, with the key `vertex` and the model `google/gemini-2.5-flash`.

## Consumers: Consul KV

```
aisa/consumers/<name>   {"quota_profile": "batch", "namespace": "news", "secret": "aisa", "default_model": "qwen3", "group": "retail-prod"}
```

A consumer is declared here by the holder, and Vault holds only the hashes of its keys ([`VAULT.md`](./VAULT.md#consumer-credentials)). The declaration is a JSON object; every field is optional, and fields aisa does not know are ignored:

- `quota_profile` names the consumer's token quota, `aisa/quotas/<profile>` below. Without it the consumer is denied (403 `no_quota`), unless `AISA_DEFAULT_QUOTA_PROFILE` names a default ([`quotas-and-budgets.md`](../features/quotas-and-budgets.md#token-quotas-v020)).
- `namespace` and `secret`, together, say where the consumer's application runs and the Secret aisa writes its key into ([`KUBERNETES_OBJECTS.md`](./KUBERNETES_OBJECTS.md#the-consumers-secret)); one without the other is invalid. aisa issues the key, so its hash in Vault is aisa's to write; a consumer without them gets its key by hand.
- `default_model` is an optional model name written into the consumer's Secret as `OPENAI_MODEL`, `LLM_MODEL` and `AISA_MODEL`; when omitted, the consumer's quota profile may supply one. A `default_model` (on a consumer or profile) that matches no known model or alias in Consul is still written, logged, and counted in `aisa_default_models_unknown{source}` (`consumer` or `profile`); a profile's is counted only when some consumer takes its model from that profile.
- `group` names the group the consumer belongs to, such as a business area or an environment (`retail-prod`, `retail-test`); one group per consumer, and absent or empty means none. A group needs no declaration of its own: it exists when a consumer names it. Its name follows the rules of a consumer's name (ASCII letters, digits, `.`, `_` and `-`, starting with a letter or a digit, at most 253 characters, not `unknown`), so that it is a key in Consul KV and a label value; a declaration with an invalid `group` is invalid as a whole. The group is the holder's grouping: it is not written to the consumer's Secret nor sent to the application in any header. A consumer that changes group is in the new one from the next read of the declarations. What a group bounds is in group budgets ([#140](https://github.com/hlan-net/aisa/issues/140)).
- A key whose consumer is not declared does not authenticate, however valid its hash in Vault: the declaration is what makes a consumer exist. A declaration that is not valid JSON, that breaks a rule above, or that is named `unknown`, is logged, counted in `aisa_consumer_declarations_invalid`, and its consumer's keys are answered 503 until it is fixed, so a typo does not lift a quota.
- aisa follows the prefix with blocking queries, so a consumer declared or changed in Consul applies within seconds; its key, added in Vault, is picked up on the next reload or the first request with it ([`VAULT.md`](./VAULT.md#consumer-credentials)).

## Model descriptions: Consul KV

```
aisa/models/<model>   {"features": ["TextGeneration"], "contextLength": 32768, "capabilities": ["tools"], "dataClasses": ["public", "restricted"], "aliases": ["llama3.2:3b"]}
```

What a model can do, for its `Model` object ([`KUBERNETES_OBJECTS.md`](./KUBERNETES_OBJECTS.md#model)); `<model>` is the exact name in the backends' `models`. Every field is optional: `features` from `TextGeneration`, `TextEmbedding`, `Reranking` and `SpeechToText` (`TextGeneration` when absent), `contextLength` in tokens, `capabilities` from `tools`, `vision` and `json_mode`, `dataClasses` from `public`, `non-public`, `restricted`, `confidential` and `secret` (`public` when absent), and `aliases`. A model without a description, or with one that cannot be read, gets `features: [TextGeneration]` and `dataClasses: [public]`; the latter is logged and counted in `aisa_model_descriptions_invalid`.

`dataClasses` are the classes of data that the holder allows the model to be used for through this install ([#183](https://github.com/hlan-net/aisa/issues/183)). It is the holder's own policy for the service, written here by the holder: not a fact about the model's provider, not an accreditation, and aisa derives it from nothing. The holder answers for it holding for every backend the model is offered from. The vocabulary is fixed: `public`, `non-public` (to be kept secret, without a security classification), and `restricted`, `confidential` and `secret` for classified information, lowest first. It is a list, not a level: a model has exactly the classes listed, so one meant for everything up to `restricted` lists `public`, `non-public` and `restricted`. A description without `dataClasses`, or with an empty list, gives the model `public` alone, and so does no description. The classes are shown in the `Model` object and its labels ([`KUBERNETES_OBJECTS.md`](./KUBERNETES_OBJECTS.md#model)); the decision does not read them.

`aliases` are other names the model is asked for under ([#89](https://github.com/hlan-net/aisa/issues/89)), typically the tags under which Ollama serves the same weights: `llama3.2:latest` and `llama3.2:3b` for a model offered as `llama3.2`. Applications that come from Ollama carry such names in their settings. The decision resolves an alias to its model and names the model in `X-Aisa-Model`, so after the decision everything speaks the model's name: the backend, usage events, quotas, budgets, prices, the `Model` object and `GET /v1/models`; only the usage event's `requested_model` keeps the alias. Which tag is the same weights is the holder's knowledge, so aisa never strips a tag by itself: `llama3.2:1b` is not `llama3.2`. An alias is 1 to 256 bytes without surrounding white space. A description whose alias is a model's name (in the catalog, or with a description of its own) or that claims an alias another description claims too is invalid: logged, counted in `aisa_model_descriptions_invalid`, and none of its aliases is resolved. When aisa is unreachable and the proxy fails open, an alias is not resolved: it gets the proxy's 503 as any name without a route.

A name that is neither a model nor an alias is answered by the decision with 404 `model_not_found`. A model is a name in a backend's `models`, passing or not, or one with a description here: a model the holder described before any backend serves it is a model, and gets the proxy's 503 `no_backend` until one does. aisa reads the catalog every 30 s for this and follows `aisa/models/` as it changes; until it has read both once, it lets every name through, and `/readyz` reports `models` as not ready.

## Prices and budgets: Consul KV

```
aisa/pricing/<model>              {"input_per_1k": 0.0, "output_per_1k": 0.0, "currency": "EUR"}   for display only
aisa/budgets/<consumer>           {"monthly_tokens": 5000000, "soft_ratio": 0.8, "on_exhausted": "downgrade", "downgrade_to": "qwen3"}
aisa/budgets/providers/<key>      the same, for everything that goes through a provider key (the ceiling above the consumers)
aisa/budgets/groups/<group>       the same, for the consumers that name the group together
aisa/quotas/<profile>             {"tokens_per_hour": 200000, "default_model": "qwen3"}
aisa/state/<consumer>/<YYYY-MM>   persisted monthly tokens (written by aisa)
```

- A model price (`aisa/pricing/<model>`) is a JSON object with `input_per_1k` and `output_per_1k` (non-negative numbers) and `currency` (a non-empty string such as `"EUR"`); other fields are ignored. A price entry that is not valid JSON or lacks these fields is logged and counted in `aisa_model_prices_invalid`, and its model has no `aisa_cost_total` series until it is fixed. `/readyz` reports `model_prices` until the first read.
- A quota profile is a JSON object with `tokens_per_hour`, a non-negative integer, and an optional string `default_model`; other fields are ignored. A profile without `tokens_per_hour`, or one that is not valid JSON, is logged and counted in `aisa_quota_profiles_invalid`, and its consumers are denied with 503 until it is fixed; a profile that a consumer or the default names and that is not there is counted in `aisa_quota_profiles_missing`, with the same answer ([`../features/quotas-and-budgets.md`](../features/quotas-and-budgets.md#token-quotas-v020)).
- A budget (`aisa/budgets/<consumer>`) is a JSON object with `monthly_tokens`, a non-negative integer; optionally `soft_ratio` (above 0, at most 1; 0.8 by default), `on_exhausted` (`reject`, the default, or `downgrade`) and `downgrade_to` (a model, required with `downgrade`); other fields are ignored. A budget that is not valid JSON or breaks a rule is logged and counted in `aisa_budgets_invalid`, and its consumer is denied with 503 on priced models until it is fixed. Budgets are in tokens; prices only turn tokens into currency for reports ([`../features/quotas-and-budgets.md`](../features/quotas-and-budgets.md#budgets-v030)).
- A provider budget (`aisa/budgets/providers/<key>`) has the same fields and rules; `<key>` is the service meta `key` of the backends it bounds, the name of their secret under `secret/aisa/providers/`. It is not a consumer: a consumer named `providers` cannot have a budget.
- A group budget (`aisa/budgets/groups/<group>`) has the same fields and rules, read by the same function; `<group>` is the `group` that consumers name in their declarations ([Consumers](#consumers-consul-kv)), and it bounds their tokens on priced models together, after each consumer's own budget and before the provider's. A group without a budget bounds nothing; a broken one is counted in `aisa_group_budgets_invalid`, and the group's consumers are denied with 503 on priced models until it is fixed. `groups` is reserved beside `providers`: a value at `aisa/budgets/groups` or `aisa/budgets/providers`, a consumer's budget by its path, is refused and counted in `aisa_budgets_invalid`.
- `aisa/state/<consumer>/<YYYY-MM>`, `aisa/state/groups/<group>/<YYYY-MM>` and `aisa/state/providers/<key>/<YYYY-MM>` are written by aisa, once a minute, with `{"tokens": N}`: the month's tokens, a copy of the counter in Redis. They are read at start and whenever Redis cannot be, and must not be edited by hand while aisa runs.
- Local models cost 0 by default. An energy-based price per token can be set from measured power use.
- **Single source of truth:** consumers, prices, budgets and quota profiles are Terraform variables. Terraform writes them to Consul KV, and aisa watches the prefixes (blocking queries) and picks up changes without a restart.

  A consumer's group and a group's budget in the Terraform module ([`terraform/README.md`](../../terraform/README.md), [#156](https://github.com/hlan-net/aisa/issues/156)); the module refuses a group name or a budget that aisa would refuse:

  ```hcl
  consumers = {
    news = { quota_profile = "batch", group = "retail-prod" }
  }

  # aisa/budgets/groups/retail-prod: {"monthly_tokens":5000000,"on_exhausted":"reject","soft_ratio":0.8}
  group_budgets = {
    "retail-prod" = { monthly_tokens = 5000000 }
  }
  ```
- Hot counters live in Redis. Consul KV only gets the persisted monthly totals once a minute, because Consul's Raft log is not meant for a write per request.

## ACLs

Terraform-managed Consul policies. The tokens come from Vault's Consul secrets engine (`consul/creds/<role>`), so no static Consul token is deployed. aisa reads its token from the file `CONSUL_HTTP_TOKEN_FILE` for every request, so the Vault Agent can render and renew it there; `CONSUL_HTTP_TOKEN` is for development:

| Role | Rules |
|---|---|
| `aisa` | `key_prefix "aisa/" { policy = "write" }`, `service "aisa-backend" { policy = "read" }`, `node_prefix "" { policy = "read" }`: aisa reads the backends' health for the `Model` objects, the provider budgets and the model names of the decision, and Consul leaves out the instances on nodes the token may not read |
| `aisa-render` | `service "aisa-backend" { policy = "read" }`, `node_prefix "" { policy = "read" }` |

**How often the tokens rotate is the holder's choice.** A token from `consul/creds/<role>` lives as long as its lease: the role's `ttl` and `max_ttl`, both bounded by the `max_lease_ttl` of the `consul/` mount. The Vault Agent renews the lease until its `max_ttl`, then reads a new token and writes it to the file; Vault deletes the old token in Consul when the old lease ends. With a mount bounded to 1 h, the proxy's token was replaced about every 44 minutes. The Kubernetes auth role's token does not set this: a periodic login token changed nothing ([#90](https://github.com/hlan-net/aisa/issues/90)).

Each rotation is a short window in which a query still in flight with the old token, or one with the new token before every Consul server knows it, is answered 403 (ACL not found). aisa reads the file for every request and retries, so it does not notice. consul-template reads its token file only when it starts, so the APISIX proxy reloads it when the file changes (`consul-token-watch.sh`) and retries Consul without a limit (`consul-template.hcl`); a 403 that lasts shows in its log, and the gateway keeps serving the last config it promoted. A longer lease means fewer windows; a shorter one, less time for a token that leaked.
