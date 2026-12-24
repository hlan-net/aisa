# aisa — AI Service [Access, Admin, Authority]

> **Status: early development, v0.3.5.** aisa installs into a cluster from one Helm chart with its proxy, authenticates the consumers declared in Consul, issues their keys into their applications' Secrets, publishes the models as `Model` objects, accounts usage events, enforces token quotas and monthly budgets per consumer and per provider account, downgrades to a local model when a budget is used up, can front a paid provider such as Gemini or Vertex AI, and has an admin interface, a Terraform module for Vault and Consul and a Grafana dashboard. The Gemini, OpenAI and Claude APIs are validated behind it with real keys. Next come budgets for groups of consumers; v0.4.0 proves the contract with a second proxy.

Pick the A that fits your day:
- **Access**: decides who may use which model, through a decision API that your gateway asks before every request.
- **Admin**: quotas, budgets, prices and model backends, managed in one place.
- **Authority**: the single source of truth for usage. It keeps the books, and your gateway just proxies.

**aisa** offers inference to the applications of a Kubernetes cluster as a service of the cluster itself, on HashiCorp-based infrastructure. It stands between the applications and the model providers, with an existing AI gateway as its proxy, and adds:

- **credentials and provider keys from Vault**, and **consumers, backends, prices and budgets from Consul**
- **token quotas and budgets** per client, both enforced in tokens and shown in currency, with optional downgrade to a local model when a budget runs out
- **normalized usage metrics** per client and model, with a Grafana dashboard and alert rules
- **a proxy it does not write itself**: an existing AI gateway carries the traffic. [Apache APISIX](https://apisix.apache.org/) is the first.

The name is Finnish: an *aisa* is the shaft that hitches a cart to the horse pulling it, and *pitää aisoissa* means "to keep in check". aisa connects your applications to models and keeps their use in check.

## Why

Proxying requests and translating between providers are solved problems. What is missing is governance that:
- is **native to Vault and Consul**. LiteLLM and Bifrost only offer Vault in their paid tiers, and none of the open source gateways integrates with Consul.
- is **not tied to one gateway**. In existing gateways, budgets and usage accounting live inside the gateway itself.

aisa is not a gateway. A gateway keeps proxying, streaming and translating between providers; aisa decides who may use what, hands the request the holder's credentials and accounts for it. An application manages no provider key.

A comparison that helps: to an application, aisa is to its cluster roughly what Amazon Bedrock, Microsoft Foundry or Google's Vertex AI is to its cloud. One endpoint, the platform's own identity, a catalog of models, quotas and metering, with the inference done by shared capacity behind it. The difference is who owns that capacity: in a cloud the front and the capacity are one product of one vendor, while aisa is only the front, and the capacity is whatever providers the holder has contracts with, from an Ollama box to a cloud API.

What aisa is, its parts and the direction it is taking are in [docs/concepts/ARCHITECTURE.md](docs/concepts/ARCHITECTURE.md#what-aisa-is).

## How it fits together

```
            ┌──────────────── aisa ────────────────┐
 Vault ────▶│ identities · provider keys            │
 Consul ───▶│ backends · prices · budgets           │──▶ /metrics (aisa_*)
            │ decision API · usage ledger · render  │
            └────▲─────────────▲────────────┬──────┘
      1. decide  │  2. usage   │  3. config │
            ┌────┴─────────────┴────────────▼──────┐
 clients ──▶│ proxy: an AI gateway (APISIX, …)      │──▶ Ollama / vLLM / cloud APIs
            └───────────────────────────────────────┘
```

Three contracts connect aisa to its proxy: a **decision API** (forward-auth pattern), **usage events** (access log sink) and **config rendering** (consul-template). See [docs/concepts/PROXY_CONTRACT.md](docs/concepts/PROXY_CONTRACT.md).

## Documents

| Document | Contents |
|---|---|
| [ROADMAP.md](ROADMAP.md) | Mission, current state and versioned milestones |
| [CHANGELOG.md](CHANGELOG.md) | Notable changes per release |
| **Concepts** | |
| [ARCHITECTURE.md](docs/concepts/ARCHITECTURE.md) | Components, traffic path, failure modes, reference deployment |
| [PROXY_CONTRACT.md](docs/concepts/PROXY_CONTRACT.md) | The three aisa ↔ proxy contracts, the `aisa_*` metrics and the proxy checklist |
| [VAULT.md](docs/concepts/VAULT.md) | Consumer credentials and provider keys from Vault |
| [CONSUL.md](docs/concepts/CONSUL.md) | Backends, prices, budgets and consumers in Consul |
| [KUBERNETES_OBJECTS.md](docs/concepts/KUBERNETES_OBJECTS.md) | What applications see: `Model` objects and a Secret with their key (draft) |
| **Features** | |
| [quotas-and-budgets.md](docs/features/quotas-and-budgets.md) | Token quotas and monthly budgets, both in tokens |
| [usage-metrics.md](docs/features/usage-metrics.md) | Metrics, dashboard and alerts |
| [admin-interface.md](docs/features/admin-interface.md) | Administration Web UI and REST management API |
| [client-integration.md](docs/features/client-integration.md) | Client application integration guide for Kubernetes without breaking direct provider access |
| **Process** | |
| [SPIKES.md](docs/process/SPIKES.md) | Unknowns to verify before implementation |
| [USER_STORIES.md](docs/process/USER_STORIES.md) | Who aisa is built for (US-1 to US-4), with acceptance criteria and gaps |

## Running aisa

aisa needs a Vault and a Consul to start. The dev stack has both, and runs aisa itself on port 8084; to run the one in the working tree against it:

```bash
docker compose -f dev/compose.yaml up -d --build --wait
VAULT_ADDR=http://127.0.0.1:8200 VAULT_TOKEN=dev-root CONSUL_HTTP_ADDR=127.0.0.1:8500 \
  AISA_REDIS_ADDR=127.0.0.1:6379 go run ./cmd/aisa
curl localhost:8080/healthz
```

The variables that are most often set are below; the comment at the top of [cmd/aisa/main.go](cmd/aisa/main.go) lists all of them, and the chart in `deploy/helm/aisa/` sets them from its values.

| Variable | Meaning | Default |
|---|---|---|
| `VAULT_ADDR` | Vault's address, required: the hashes of the consumers' keys are there | |
| `CONSUL_HTTP_ADDR` | Consul's address, required: the consumers are declared there | |
| `AISA_REDIS_ADDR` | Redis `host:port` for the counters; without it token quotas and budgets are off | |
| `AISA_ADDR` | Address to listen on | `:8080` |
| `AISA_ADMIN_ENABLED` | Enable administration Web UI and API at `/admin` | `false` |
| `AISA_LOG_LEVEL` | `debug`, `info`, `warn` or `error`; logs are JSON lines on stdout | `info` |
| `AISA_SHUTDOWN_TIMEOUT` | Time that requests in flight get to finish after SIGTERM | `10s` |

| Endpoint | Meaning |
|---|---|
| `GET /healthz` | Answers while the process runs (liveness) |
| `GET /readyz` | 200 when every dependency can be used, else 503 with the names of those that failed (readiness) |
| `GET /metrics` | The `aisa_*` metrics of [PROXY_CONTRACT.md](docs/concepts/PROXY_CONTRACT.md#4-metrics-output-of-aisa), in the Prometheus format |
| `GET /admin/` | Embedded administration Web dashboard |
| `/admin/api/*` | Administration REST API for consumers, quotas, budgets, backends, and models |

## Development

The milestones are in [ROADMAP.md](ROADMAP.md). The dev stack for the spikes and integration tests is described in [dev/README.md](dev/README.md).

```bash
docker compose -f dev/compose.yaml up -d --build --wait   # Vault, Consul, Redis, APISIX, mock backends, stub aisa
./dev/smoke.sh                                              # end-to-end check
./scripts/install-git-hooks.sh   # pre-push hook: go vet + go test
./scripts/check-versions.sh      # Go toolchain and module updates
```

Pull requests go into `main` from a feature branch; see [.github/pull_request_template.md](.github/pull_request_template.md). Coding agents start from [CLAUDE.md](CLAUDE.md) / [AGENTS.md](AGENTS.md).

## License

[Apache License 2.0](LICENSE)
