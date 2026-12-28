# Client Application Integration Guide

This guide describes how to integrate client applications (a chat UI, a batch service, a CLI tool or any other service) with `aisa` in Kubernetes, while preserving the application's ability to run standalone and connect directly to AI providers.

---

## 1. Principles

1. **Dual-Mode Operation (No Vendor Lock-in):**
   - The application **must continue supporting direct inference** (e.g. direct API keys for OpenAI, Anthropic, or an explicit local Ollama endpoint).
   - In-cluster `aisa` support is an additive, transparent drop-in that presents an OpenAI-compatible API.
2. **Kubernetes-Native Credential Ingestion:**
   - In Kubernetes, `aisa` reconciles and manages a Kubernetes `Secret` directly inside the application's namespace.
   - The application consumes this Secret via `envFrom` or `valueFrom.secretKeyRef`.
3. **No Direct Vault or Consul Access:**
   - Client applications never access Vault or Consul. Identity, quotas, budgets, rate-limiting, and provider isolation are handled upstream by `aisa` and its proxy.

### What the endpoint offers

The proxy serves the OpenAI-compatible API, and these paths of it:

- `POST /v1/chat/completions`, streamed or not, through aisa's decision
- `POST /v1/embeddings`, through aisa's decision; its prompt tokens count towards the consumer's quota. Use a model whose `Model` object has the feature `TextEmbedding`: every model is routed on both paths, and a chat model asked for embeddings answers with its backend's error
- `GET /v1/models`, the models on offer, without a credential
- `GET /v1/aisa/limits`, what is left of the consumer's own quota and budget, with its key ([Reading your limits](#reading-your-limits)); it uses no tokens

Provider-native APIs, such as Anthropic's `/v1/messages`, are not offered: use an OpenAI-compatible client, or the OpenAI-compatible endpoint of the provider's SDK. The legacy `/v1/completions` is not offered either ([#34](https://github.com/hlan-net/aisa/issues/34)).

---

## 2. Environment Variables & Secret Contract

`aisa` manages a Kubernetes `Secret` containing standard OpenAI-compatible environment variables ([`KUBERNETES_OBJECTS.md`](../concepts/KUBERNETES_OBJECTS.md#the-consumers-secret)).

### Secret Contract

To ensure forward compatibility, client applications should treat the Secret contract as divided into **mandatory keys** and **optional extensions**:

| Key | Status | Description | Example Value |
|---|---|---|---|
| `OPENAI_BASE_URL` | **Mandatory** | The HTTP endpoint of the in-cluster AISA proxy | `http://aisa-apisix.aisa.svc.cluster.local/v1` |
| `OPENAI_API_KEY` | **Mandatory** | Plaintext API key issued and rotated by AISA | `aisa-1a2b3c...` |
| `AISA_BASE_URL` | *Recommended Alias* | Namespaced alias to prevent collision with direct OpenAI | `http://aisa-apisix.aisa.svc.cluster.local/v1` |
| `AISA_API_KEY` | *Recommended Alias* | Namespaced alias to prevent collision with direct OpenAI | `aisa-1a2b3c...` |
| `AISA_KEY_ROTATED_AT` | *Optional* | When the key in this Secret was issued, RFC 3339 in UTC; changes with every rotation | `2026-11-24T08:00:00Z` |
| `OPENAI_MODEL` / `AISA_MODEL` / `LLM_MODEL` | *Optional* | Default model assigned to this consumer or quota profile (`default_model` in Consul) | `qwen3:8b` |

> [!NOTE]
> Client applications must ignore unknown keys in the Secret so future AISA additions (such as telemetry tags or key rotation metadata) do not break existing deployments.

### Application Integration Patterns

Applications integrating with AISA typically follow one of two patterns:

#### Pattern A: Implicit Fallback Hierarchy (e.g. a batch service, `batch-jobs`)

When the application has a single global inference engine, use a strict configuration precedence:

```text
1. Explicit Direct Provider Keys (e.g. `ANTHROPIC_API_KEY`, direct vendor credentials)
2. In-cluster AISA Environment (OPENAI_BASE_URL + OPENAI_API_KEY from Secret)
3. Local Default Fallback (e.g. http://localhost:11434/v1 for local Ollama)
```

#### Pattern B: Multi-Provider / Explicit Provider Selection (e.g. a chat UI, `chat-ui`)

When the application lets users or tenants select between different providers (e.g. `ollama`, `openai`, `gemini`, `aisa`):

- Treat `aisa` as a distinct, first-class provider next to the others.
- Do not let AISA's environment variables silently redirect direct `openai` or `ollama` traffic.
- Resolve AISA credentials only when the user or task selects `provider: "aisa"`.

---

## 3. Kubernetes Deployment Patterns

Depending on whether your application uses global env vars (Pattern A) or multi-provider settings (Pattern B), choose either `envFrom` or `secretKeyRef`:

### Pattern 1: Simple Single-Provider (`envFrom`)

Bind the container to AISA's managed Secret using `optional: true` so the pod can deploy even before AISA completes its initial reconciliation pass:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: my-app
  namespace: my-namespace
spec:
  replicas: 1
  template:
    metadata:
      labels:
        app: my-app
    spec:
      containers:
        - name: app
          image: my-app:latest
          # Ingest AISA credentials when available
          envFrom:
            - secretRef:
                name: my-app-aisa-key
                optional: true
          env:
            - name: DEFAULT_MODEL
              value: "qwen3:8b"
```

> [!IMPORTANT]
> **First-start behavior with `optional: true`:**
> `envFrom` is evaluated only once when container processes are created. If the pod starts before AISA creates the Secret, the pod starts without the environment variables and will **not** receive them until the pod is restarted! Once AISA creates the Secret, restart the deployment (`kubectl rollout restart`).

### Pattern 2: Multi-Provider / No-Collision Mapping (`secretKeyRef`)

If your application also supports direct OpenAI credentials, using `envFrom` can be hazardous:
1. Kubernetes `env` variables **always override** `envFrom` variables of the same name (even if the `env` variable is empty `""`).
2. Standard OpenAI SDKs automatically pick up `OPENAI_BASE_URL` from `envFrom`, which might accidentally redirect direct OpenAI calls to the AISA proxy with the wrong key.

To prevent collisions, map the Secret keys explicitly to `AISA_*` variables using `secretKeyRef`:

```yaml
containers:
  - name: app
    env:
      # Direct OpenAI credentials remain unpolluted:
      - name: OPENAI_API_KEY
        value: "sk-proj-direct..."
      # AISA credentials cleanly mapped with optional: true
      - name: AISA_BASE_URL
        valueFrom:
          secretKeyRef:
            name: my-app-aisa-key
            key: OPENAI_BASE_URL
            optional: true
      - name: AISA_API_KEY
        valueFrom:
          secretKeyRef:
            name: my-app-aisa-key
            key: OPENAI_API_KEY
            optional: true
      - name: AISA_MODEL
        valueFrom:
          secretKeyRef:
            name: my-app-aisa-key
            key: OPENAI_MODEL
            optional: true
```

### Key Rotation, Grace Period & Volume Mounts

AISA automatically rotates consumer API keys on a configured schedule (default: 30 days).

1. **Grace Period:** When a new key is issued, the old key remains valid in Vault for a grace window (`AISA_KEY_ROTATION_GRACE`, 7 days by default). During this window, requests signed with either the old or new key are accepted.
2. **Pod Restarts (`envFrom` / `secretKeyRef`):** Because environment variables are only loaded at pod creation, running pods must restart within the 7-day grace window. Using an automatic Secret-watching controller such as [Stakater Reloader](https://github.com/stakater/Reloader) is recommended for production deployments:
   ```yaml
   metadata:
     annotations:
       secret.reloader.stakater.com/reload: "my-app-aisa-key"
   ```
3. **Zero-Restart Alternative — Volume Mount (`OPENAI_API_KEY_FILE`):**
   Mount the Secret as a volume. Kubelet automatically updates mounted files within minutes of rotation:
   ```yaml
   volumeMounts:
     - name: aisa-secret-vol
       mountPath: /etc/aisa
       readOnly: true
   volumes:
     - name: aisa-secret-vol
       secret:
         secretName: my-app-aisa-key
   ```
   Because the official `openai` Python SDK does not re-read files automatically, read the file dynamically on client instantiation or before requests:
   ```python
   import os
   from openai import OpenAI

   def get_aisa_client() -> OpenAI:
       key_file = os.getenv("AISA_API_KEY_FILE", "/etc/aisa/OPENAI_API_KEY")
       if os.path.exists(key_file):
           with open(key_file, "r", encoding="utf-8") as f:
               api_key = f.read().strip()
       else:
           api_key = os.getenv("AISA_API_KEY") or os.getenv("OPENAI_API_KEY")
       
       base_url = os.getenv("AISA_BASE_URL") or os.getenv("OPENAI_BASE_URL")
       return OpenAI(api_key=api_key, base_url=base_url)
   ```
4. **Knowing that the key was replaced (`X-Aisa-Key-Deprecated`):** A response to a request made with a replaced key carries `X-Aisa-Key-Deprecated` with the time the key stops working, RFC 3339 in UTC (`2026-12-01T08:00:00Z`). The request itself succeeded; after that time the same key gets 401. The old key may still work for a minute or two after that time, until AISA has removed it, so do not rely on the exact second. Where AISA does not issue your keys (the holder gives your application its key instead of a Secret AISA writes), the holder's setup decides when the old key stops working; plan for the time in the header all the same. An application that sees the header should read the key again from the mounted file, or log a warning so the pod gets restarted; the holder sees the same requests in `aisa_deprecated_key_requests_total{consumer}`. A request made with the current key never carries the header. `AISA_KEY_ROTATED_AT` in the Secret tells which key is current: when it is later than the time the application read its key, the application holds an old one.

### Response Headers

Every inference response from the proxy includes headers for tracing and client-side rate/budget awareness:

- `X-Aisa-Request-Id`: The proxy-generated request ID (sent on every response, including errors and fail-open responses), matching `request_id` in AISA access logs and usage events.
- `X-Aisa-Budget-Remaining`: Remaining tokens in the consumer's monthly budget (when the consumer has a budget), or in the budget the holder set for a group of applications it belongs to, whichever is smaller.
- `X-Aisa-Quota-Remaining`: Remaining tokens in the consumer's sliding quota window (when quotas are enabled and Redis answered).
- `X-Aisa-Quota-Reset`: Whole seconds until the oldest usage in the current sliding window expires (`0` when the window is empty; omitted when quotas are disabled or Redis failed open).
- `X-Aisa-Key-Deprecated`: Only when the request was made with a key that has been replaced: the time, RFC 3339 in UTC, when that key stops working (see [Key Rotation](#key-rotation-grace-period--volume-mounts)).

### Reading your limits

The headers above come with an answer, so they cost a request. To learn what is left before spending tokens, such as a batch job that plans its run, or a UI that shows its user what remains, call `GET /v1/aisa/limits` with the same key, below the same base URL (`$AISA_BASE_URL/aisa/limits`):

```bash
curl -s -H "Authorization: Bearer $AISA_API_KEY" "$AISA_BASE_URL/aisa/limits"
```

```json
{
  "consumer": "batch-jobs",
  "quota": {"tokens_per_hour": 200000, "remaining": 187500, "reset_seconds": 1320},
  "budget": {"monthly_tokens": 5000000, "spent": 1200000, "remaining": 3800000, "period": "2026-11", "on_exhausted": "downgrade"}
}
```

- The numbers are those an inference response would carry in its headers at that moment: `quota.remaining` and `quota.reset_seconds` are `X-Aisa-Quota-Remaining` and `X-Aisa-Quota-Reset`, `budget.remaining` is `X-Aisa-Budget-Remaining`, except that the header can be lower when the holder has given a group of applications this one belongs to a budget with less left: the answer has the application's own budget only. A used-up quota or budget is answered with `remaining: 0`, not with an error.
- `quota.reset_seconds`, like `X-Aisa-Quota-Reset`, is when the window starts to free up: the oldest usage in it expires, which does not always free enough. With `remaining: 0`, a request may still be refused after it; the `Retry-After` of a 429 is what says when to retry.
- `quota` is `null` when the holder runs aisa without quotas, or aisa could not read the usage at that moment. `budget` is `null` when the consumer has no budget. `period` is the calendar month the budget counts; `on_exhausted` says what happens when it is used up (`reject` or `downgrade`).
- The request uses no tokens and counts against no quota. The holder sees how often it is called, so poll it when the answer can change what you do, not in a tight loop.
- Errors are those of the table below: 401 `invalid_api_key`, 403 `no_quota`, 503 `consumers_unavailable`, `quota_unavailable` or `budget_unavailable`, and 503 `aisa_unreachable` when aisa is down.

### Helm Chart Values (`values.yaml`)

Allow operators to toggle between in-cluster AISA and direct provider configuration:

```yaml
inference:
  # In-cluster AISA proxy integration
  aisa:
    enabled: true
    secretName: "my-app-aisa-key"
    reloader: true  # Enables stakater/reloader annotation

  # Direct provider fallback (used when aisa.enabled is false)
  direct:
    enabled: false
    openaiApiKey: ""
    baseUrl: "https://api.openai.com/v1"
```

In the Helm deployment template:

```yaml
{{- if .Values.inference.aisa.enabled }}
env:
  - name: AISA_BASE_URL
    valueFrom:
      secretKeyRef:
        name: {{ .Values.inference.aisa.secretName }}
        key: OPENAI_BASE_URL
        optional: true
  - name: AISA_API_KEY
    valueFrom:
      secretKeyRef:
        name: {{ .Values.inference.aisa.secretName }}
        key: OPENAI_API_KEY
        optional: true
{{- end }}
```

---

## 4. Registering the Application in AISA & Quota Profiles

To have `aisa` issue a key and manage the `Secret`, declare the consumer using either the Web UI or Consul KV.

### Quota Profiles (Concrete Rates)

AISA enforces token quotas via a sliding 60-minute window in Redis. When declaring a consumer, select an appropriate profile:

| Profile | Typical Capacity (`tokens_per_hour`) | Typical Rate | Intended Workload |
|---|---|---|---|
| `batch` | `100,000` to `200,000` | ~30–50 tokens/sec (~1 request/min) | Background jobs, scrapers, bulk data processing, embeddings |
| `interactive` | `1,000,000` to `5,000,000` | ~300–1,500 tokens/sec (~10–30 rpm) | User-facing chat, real-time UI queries, interactive agents |

A consumer without `quota_profile` is denied with 403 `no_quota`, unless the holder has set a default profile; no consumer is unlimited.

> [!TIP]
> Choose `batch` for non-urgent tasks to prevent background processes from consuming quota needed by user-facing services.

### Option A: AISA Admin Web UI (`/admin`)

1. Open the AISA Admin Dashboard (`http://<aisa-admin-url>/admin`).
2. Navigate to **Consumers** and click **Create Consumer**.
3. Specify:
   - **Name**: `my-app`
   - **Namespace**: `my-namespace`
   - **Target Secret**: `my-app-aisa-key`
   - **Quota Profile**: `interactive`
4. Submit the form. `aisa` creates the Secret in `my-namespace` within seconds.

### Option B: Consul KV Declaration (GitOps / Terraform)

Write a JSON declaration to `aisa/consumers/<name>` in Consul KV:

```json
{
  "quota_profile": "interactive",
  "namespace": "my-namespace",
  "secret": "my-app-aisa-key"
}
```

*(Note: In future releases, consumer self-declaration will be supported via a namespace-scoped `Consumer` CRD or a Deployment annotation such as `aisa.hlan.net/consumer: my-app`.)*

---

## 5. Model Discovery

Applications can dynamically discover models available in the cluster using two approaches:

### Level 1: HTTP Discovery (OpenAI SDK — Standard & Portable)

AISA's proxy exposes `GET /v1/models` in OpenAI-compatible format. Only models with at least one healthy backend instance are returned. This approach works in all environments and requires **no Kubernetes permissions**.

#### Python (Official `openai` SDK)

```python
import os
from openai import OpenAI

client = OpenAI(
    base_url=os.getenv("OPENAI_BASE_URL"),
    api_key=os.getenv("OPENAI_API_KEY"),
)

# Lists all currently available, healthy models
available_models = [m.id for m in client.models.list().data]
print("Available cluster models:", available_models)
```

#### Go (`github.com/sashabaranov/go-openai`)

```go
package main

import (
	"context"
	"fmt"
	"os"

	openai "github.com/sashabaranov/go-openai"
)

func main() {
	cfg := openai.DefaultConfig(os.Getenv("OPENAI_API_KEY"))
	if baseURL := os.Getenv("OPENAI_BASE_URL"); baseURL != "" {
		cfg.BaseURL = baseURL
	}
	client := openai.NewClientWithConfig(cfg)

	models, err := client.ListModels(context.Background())
	if err != nil {
		panic(err)
	}
	for _, m := range models.Models {
		fmt.Println("Available model:", m.ID)
	}
}
```

### Level 2: Kubernetes Native Discovery (`Model` CRD)

AISA publishes cluster-scoped `Model` CRDs (`models.aisa.hlan.net/v1alpha1`). By default, `aisa` binds a ClusterRole to `system:serviceaccounts`, allowing pods to inspect models by **features** and **capabilities** ([`KUBERNETES_OBJECTS.md`](../concepts/KUBERNETES_OBJECTS.md#model)):

```yaml
apiVersion: aisa.hlan.net/v1alpha1
kind: Model
metadata:
  name: qwen3-8b-6f1d2c9a
  labels:
    feature.aisa.hlan.net/TextGeneration: "true"
    capability.aisa.hlan.net/tools: "true"
    capability.aisa.hlan.net/vision: "true"
    aisa.hlan.net/metered: "false"
    dataclass.aisa.hlan.net/public: "true"
    dataclass.aisa.hlan.net/non-public: "true"
spec:
  model: "qwen3:8b"       # Name to specify in API requests
  contextLength: 32768
  metered: false          # True when the model's use is charged to your monthly budget
  dataClasses: [non-public, public]   # The classes of data the holder allows the model for
status:
  available: true         # True when at least one backend is healthy
```

#### Preferring a model that does not use up the budget

`spec.metered` is `true` when the model's use is charged to the consumer's monthly budget, that is when the holder has given it a price above zero, and `false` otherwise. Every model's tokens still count towards the hourly quota; only metered ones count towards the monthly budget. An application that can do a task with more than one model can prefer one that is not metered, and fall back to a metered one when none is available:

```bash
kubectl get models.aisa.hlan.net -l feature.aisa.hlan.net/TextGeneration,aisa.hlan.net/metered=false
```

Whether a model is metered follows its price, not where it runs; the object says nothing about the provider or the price itself.

#### Choosing a model that is allowed for your data

`spec.dataClasses` lists the classes of data that the holder of this aisa allows the model to be used for: `public`, `non-public`, `restricted`, `confidential` and `secret`. A model lists every class it is allowed for, so select by the class of the data you send, not by the highest one:

```bash
kubectl get models.aisa.hlan.net -l feature.aisa.hlan.net/TextGeneration,dataclass.aisa.hlan.net/restricted
```

A model for which the holder has named no class is allowed for `public` data only. aisa does not check what a request carries: sending only data of an allowed class is the application's to see to. The classes are the holder's policy for this install, and say nothing about the provider.

> [!WARNING]
> **ServiceAccount Token Requirement:**
> Reading the `Model` CRD requires access to the Kubernetes API. If your pod sets `automountServiceAccountToken: false` (common in security-hardened workloads such as batch services), the pod cannot communicate with the Kubernetes API server and **cannot use Level 2**. Use **Level 1 HTTP Discovery (`GET /v1/models`)** instead, which works purely through the proxy endpoint.

---

## 6. Error, Timeout & Quota Semantics

When designing error handling in client applications:

### Status Codes and Error Types

Every error is an OpenAI-style body, `{"error": {"message": …, "type": …, "code": …}}`. The answers of aisa's decision have a `code`; the proxy's own answers have only a `type`. Match on `code` first, then on `type`; the message is for people and may change.

| HTTP Status | `type` / `code` | From | Description | Client Action |
|---|---|---|---|---|
| **400** | `invalid_request_error` / `missing_model` | aisa | The request names no model | Send `model` in the body |
| **400** | `invalid_request_error` / `invalid_model` | aisa | The model name is longer than 256 bytes | Use a name from `GET /v1/models` |
| **401** | `invalid_request_error` / `invalid_api_key` | aisa | No `Authorization: Bearer` key, a key aisa does not know, or a replaced key after its grace period | Re-read the Secret (restart the pod, or mount it as a file), or check the consumer's declaration |
| **404** | `invalid_request_error` / `model_not_found` | aisa | The model is neither a model aisa offers nor an alias of one | Use a name from `GET /v1/models`, or ask the holder to add yours as an alias |
| **403** | `invalid_request_error` / `no_quota` | aisa | The consumer has no quota profile, and the holder has set no default | Ask the holder to give the consumer a `quota_profile` |
| **413** | `invalid_request_error` / `request_too_large` | aisa | The body is too large for aisa to find the model in it (the proxy normally spares aisa the body) | Make the request smaller |
| **429** | `tokens` / `rate_limit_exceeded` | aisa | The consumer's hourly token quota is used up | Wait for `Retry-After` seconds; or ask for a larger quota profile |
| **429** | `insufficient_quota` / `budget_exhausted` | aisa | The consumer's monthly token budget on priced models is used up, and its budget says `reject` | Use a free model, or wait for the next month; ask the holder for a larger budget or a downgrade |
| **429** | `insufficient_quota` / `group_budget_exhausted` | aisa | The holder's monthly budget for a group of applications this one belongs to (a business area, an environment) is used up on priced models, whatever is left of its own | Use a free model, or wait for the next month; the holder decides |
| **429** | `insufficient_quota` / `provider_budget_exhausted` | aisa | The holder's monthly budget for the provider account that serves the model is used up, for every consumer | Use a model of another provider or a local one; the holder decides |
| **429** | `provider_rate_limited` | proxy | The provider limits the gateway's account | Back off with jitter and retry |
| **431** | `invalid_request_error` | proxy | The request has more headers than the proxy reads | Send fewer headers |
| **4xx** | `invalid_request_error` | proxy | The provider rejected the request (its own text is not passed on) | Check the request against the model's limits, such as its context length |
| **502** | `provider_error` | proxy | The provider failed, or refused the gateway's credentials; or every backend of the model failed in a row (a fast failure is retried on another backend, when there is one) | Retry later; the holder sees the cause in the gateway's log |
| **5xx** | `gateway_error` | proxy | The gateway could not reach a provider | Retry later |
| **503** | `server_error` / `consumers_unavailable`, `quota_unavailable` or `budget_unavailable` | aisa | aisa cannot verify keys, or the consumer's quota or budget, at the moment, and refuses rather than guesses | Retry with backoff |
| **503** | `aisa_unreachable` | proxy | aisa is down and this model's backends do not serve without it; or, for `GET /v1/aisa/limits`, aisa is down | Retry with backoff, or use a local model that fails open |
| **503** | `no_backend` | proxy | The model exists, and no healthy backend serves it; or aisa was unreachable and the name has no route | Retry later: the model may be on a machine that is asleep |

**Coming from Ollama.** Ollama names a model `name:tag`, and an application that called it directly carries such names in its settings, such as `llama3.2:3b`. aisa offers a model under one name, the one in `GET /v1/models`, and the holder can list other names for it as aliases (`aisa/models/<model>`, [`CONSUL.md`](../concepts/CONSUL.md#model-descriptions-consul-kv)). A name that is neither is answered 404 `model_not_found`, so a misspelt name is told apart from a model that is down. The response's `model` field names the model aisa offers, not the alias.

Sample 429 quota error response, with `Retry-After: 142`:

```json
{
  "error": {
    "message": "token quota exhausted: 1000412 of 1000000 tokens per hour used",
    "type": "tokens",
    "code": "rate_limit_exceeded"
  }
}
```

A consumer with a monthly budget sees `X-Aisa-Budget-Remaining` on every answer: the tokens it may still use this month on priced models, 0 when none are left. When the holder has also given a budget to a group of applications it belongs to, the header is the smaller of the two, so it is still what the application may use. The budget bounds priced models only; a free local model is always served, subject to the hourly quota. When the budget is used up, the holder's choice for the consumer decides: `reject`, a 429 as above, or `downgrade`, in which case the request is served by the budget's local model instead, and the answer's `model` field names it. An application that must know which model answered reads that field, not the one it asked for.

### Timeouts & Streaming (`stream: true`)

1. **Upstream Timeouts:**
   - Model inference requests can be long-running (especially with large local models or complex reasoning). The proxy waits for a backend's next byte **300 seconds** by default; the holder can raise it per backend to at most **600 seconds** ([`CONSUL.md`](../concepts/CONSUL.md#backends-consul-catalog), meta `timeout`).
   - The timeout applies to the wait for the next byte, so a streamed answer can take longer than it in total, and a non-streamed one cannot. Stream (`stream: true`) when an answer may take minutes.
   - Client HTTP clients (such as `httpx` or `requests`) should set an explicit read timeout of at least 300 s rather than relying on default short timeouts.
2. **Streaming Semantics:**
   - The AISA proxy natively streams Server-Sent Events (SSE) when `stream: true` is passed.
   - For OpenAI SDKs and compatible servers (such as Ollama), token counts are transmitted in the final chunk (`stream_options: {"include_usage": true}`).
   - If a client disconnects mid-stream, AISA's usage ledger records an estimated token count based on the consumer's recent average for that model to prevent unmetered quota draining.
3. **Usage Field Integrity (`usage.total_tokens`):**
   - The AISA proxy (APISIX) **does not strip or alter** the response JSON body from the upstream model provider.
   - The response `usage` object (`prompt_tokens`, `completion_tokens`, `total_tokens`) passes through untouched, allowing client applications to perform local cost and token tracking without discrepancy.

---

## 7. Verification & Testing

### 7.1 In-Cluster Verification

Verify that the Secret and proxy connectivity are operational within the cluster.

#### Step 1: Check Secret Creation

Verify that AISA has reconciled the Secret in your target namespace:

```bash
kubectl get secret my-app-aisa-key -n my-namespace
```

Inspect the base URL stored in the Secret:

```bash
kubectl get secret my-app-aisa-key -n my-namespace -o jsonpath='{.data.OPENAI_BASE_URL}' | base64 -d
# Output: http://aisa-apisix.aisa.svc.cluster.local/v1
```

#### Step 2: Test Inference from an Ephemeral Pod

Run an ephemeral curl container mounting the Secret.

> [!CAUTION]
> Wrap the command in `sh -c '...'` so that `$OPENAI_API_KEY` and `$OPENAI_BASE_URL` are evaluated **inside the container**, not by your local shell:

```bash
kubectl run aisa-test -n my-namespace --rm -it --restart=Never \
  --image=curlimages/curl \
  --env-from=secret/my-app-aisa-key -- \
  sh -c 'curl -fsS -H "Authorization: Bearer $OPENAI_API_KEY" "$OPENAI_BASE_URL/models"'
```

If successful, the command prints the JSON list of available models.

### 7.2 Local Development & Outside-Cluster Testing

To test applications running locally (or in Docker Compose) against in-cluster AISA without deploying into Kubernetes:

1. **Port-Forward the AISA Proxy:**
   ```bash
   kubectl port-forward -n aisa svc/aisa-apisix 8080:80
   ```
2. **Retrieve the Consumer API Key:**
   ```bash
   OPENAI_API_KEY=$(kubectl get secret my-app-aisa-key -n my-namespace -o jsonpath='{.data.OPENAI_API_KEY}' | base64 -d)
   OPENAI_BASE_URL="http://localhost:8080/v1"
   ```
3. **Test with Curl or SDK:**
   ```bash
   curl -s -H "Authorization: Bearer $OPENAI_API_KEY" "$OPENAI_BASE_URL/models"
   ```

---

## 8. Implementation Checklist for Agents

When updating a client repository (e.g. `chat-ui` or `batch-jobs`):

- [ ] **Preserve Direct Keys**: Verify direct provider settings (direct API keys, custom endpoints) remain operational and are not hijacked by AISA variables.
- [ ] **Select Integration Pattern**:
  - For single-engine apps: Implement implicit hierarchy (`Direct Keys` → `AISA` → `Local fallback`).
  - For multi-provider apps: Treat `aisa` as an explicit provider choice and map secrets to `AISA_*` variables using `secretKeyRef`.
- [ ] **Startup Logging**: Log resolved provider, base URL, and model at startup (**never log secret keys**).
- [ ] **Secret Binding in Manifests**: Use `optional: true` referencing the designated AISA secret name in the Kubernetes Deployment / Helm chart.
- [ ] **ServiceAccount Verification**: If `automountServiceAccountToken: false` is enabled, rely strictly on Level 1 HTTP discovery (`GET /v1/models`).
- [ ] **Model Resolution**: Prefer dynamic model querying (`client.models.list()`) or configurable model names (`OPENAI_MODEL` / `AISA_MODEL`) over hardcoded identifiers.
- [ ] **Verification**: Test using `sh -c` pod commands or local `kubectl port-forward` to ensure end-to-end connectivity.
- [ ] **Documentation**: Document in the application's README how to configure the app for standalone/direct inference vs. in-cluster AISA inference.
