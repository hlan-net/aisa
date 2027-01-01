# Concept: Vault integration

Related: [`ARCHITECTURE.md`](./ARCHITECTURE.md), [`CONSUL.md`](./CONSUL.md), [`../../ROADMAP.md`](../../ROADMAP.md).

## Goals

- No secrets in Git or in any committed gateway config.
- Provider keys (OpenAI and others) live in Vault. Clients never see them.
- Consumer credentials live in Vault and can be rotated there; the consumers themselves are declared in Consul ([`CONSUL.md`](./CONSUL.md#consumers-consul-kv)).
- Every component authenticates to Vault with short-lived credentials (Kubernetes auth), never a static token.
- **Gateways never talk to Vault directly.** That keeps proxies simple and avoids depending on each gateway's own Vault support.

## Who reads what

The mount name (`secret/`) and the `aisa/` prefix are configurable in the Terraform module.

| Reader | Auth | Reads | Why |
|---|---|---|---|
| aisa | Kubernetes auth, role `aisa` | `secret/aisa/consumers/*` (KV v2; reads, and creates and updates the hashes of the keys it issues), `consul/creds/aisa` (its Vault Agent) | Validates consumer credentials in `/v1/decide`; issues the keys of consumers with a Secret ([`KUBERNETES_OBJECTS.md`](./KUBERNETES_OBJECTS.md#the-consumers-secret)); reads the consumers' declarations, quota profiles and catalog from Consul with that token |
| consul-template (next to the gateway) | Kubernetes auth, role `aisa-render` | `secret/aisa/providers/*` (KV v2), `consul/creds/aisa-render`, and the paths of [credentials that Vault issues](#credentials-that-vault-issues) that the holder adds | Renders provider keys into the gateway config |
| The holder, through aisa's admin interface | The holder's own token, sent with the request (`X-Vault-Token`) | Writes `secret/aisa/providers/*` and lists the names; reads no value | Enters a provider credential without the Vault CLI ([`admin-interface.md`](../features/admin-interface.md#7-provider-credentials), [#133](https://github.com/hlan-net/aisa/issues/133)) |

The Consul tokens are dynamic: how often they rotate, and what a rotation does to the readers, is in [`CONSUL.md`](./CONSUL.md#acls).

Each role can only reach its own paths. aisa's policy:

```hcl
path "secret/data/aisa/consumers/*"     { capabilities = ["create", "read", "update"] }
path "secret/metadata/aisa/consumers"   { capabilities = ["list"] }
path "secret/metadata/aisa/consumers/*" { capabilities = ["list", "delete"] }
path "consul/creds/aisa"                { capabilities = ["read"] }
```

aisa's policy has no path under `providers/`, and gets none: the service that answers the consumers holds no provider's key. When the holder enters a provider credential in the admin interface, aisa makes that one write with the token the holder gave, for the length of the request, and never with its own; Vault's policies decide whether it is allowed, and Vault's audit log names the holder. A policy for such a token:

```hcl
path "secret/data/aisa/providers/*"   { capabilities = ["create", "update"] }
path "secret/metadata/aisa/providers" { capabilities = ["list"] }
```

## Consumer credentials

> **Direction** ([`ARCHITECTURE.md`](./ARCHITECTURE.md#where-things-are-written-and-what-aisa-makes-of-them)): Vault holds secrets only. A consumer is declared in Consul, with its quota profile and where its application runs ([`CONSUL.md`](./CONSUL.md#consumers-consul-kv)), and gets its credential as a Secret that aisa writes in its application's namespace, so the plaintext key is never handed over by hand ([`KUBERNETES_OBJECTS.md`](./KUBERNETES_OBJECTS.md#the-consumers-secret), [#32](https://github.com/hlan-net/aisa/issues/32)). What follows describes what is built.

### First version: consumer keys
```
secret/aisa/consumers/chat-ui     key_sha256=<hash>
secret/aisa/consumers/batch-jobs  key_sha256=<hash>
```
- Vault holds the **SHA-256 of the key**, and nothing else of the consumer: the consumer exists because it is declared in Consul KV (`aisa/consumers/<name>`), and a key whose consumer is not declared does not authenticate, however valid its hash. A `quota_profile` left in Vault from before v0.2.0 is ignored, with a warning in aisa's log; it belongs in the declaration. The plaintext key is shown once when created and handed to the client.
- A consumer has no fail policy: when aisa is unreachable the gateway cannot tell who the consumer is, so the policy belongs to the backend ([`CONSUL.md`](./CONSUL.md#backends-consul-catalog)).
- aisa caches the consumer list, refreshing it every 60 s (`AISA_CONSUMER_REFRESH`) and when a key is not found, so key validation does not call Vault on every request. Unknown keys cause at most one reload per 5 s (`AISA_CONSUMER_MISS_REFRESH`), and a request waits at most 2 s for it, so random keys cannot flood Vault or stall the gateway.
- A consumer's name is the last element of its path, the same as its key in Consul, and any name that Vault accepts works, except `unknown`: it is the label of requests without a known consumer, so a consumer with that name is left out, with an error in aisa's log.
- When Vault cannot be read, aisa keeps deciding with the consumers it has, and tries again after 1 s, then 2 s, 4 s and so on up to the refresh interval. This also covers a Vault that is not ready when aisa starts.
- When a single consumer cannot be read (denied by policy, a broken secret), the others are loaded all the same. That consumer keeps the keys it had when it was last read, for `AISA_CONSUMER_MAX_STALE` at most, and is counted in `aisa_consumers_unreadable`. A new consumer that cannot be read cannot authenticate.
- A path without consumers is an empty list, and every key is rejected. A KV mount that does not exist, or an answer that does not come from Vault, is a failed load instead, so a mistyped `AISA_VAULT_KV_MOUNT` does not lock out the consumers aisa has in memory.
- When Vault cannot be read at all, aisa keeps deciding with the consumers it has. After 15 min without a successful reload (`AISA_CONSUMER_MAX_STALE`) it fails closed: `/v1/decide` answers 503 and `/readyz` reports `consumers` as failed, because a key revoked in that time would otherwise still be accepted.
- aisa logs in to Vault again when Vault no longer accepts its token, not when a policy denies a path: a denied request would otherwise leave a new token behind every time.
- **A consumer with a Secret** (its declaration names a namespace and a Secret): aisa issues its keys, writes the hashes here and rotates them, and keeps `unwritten_sha256`, `superseded_sha256` and `issued_at` next to `key_sha256` to finish an issue that a crash interrupted and to end each grace period ([`KUBERNETES_OBJECTS.md`](./KUBERNETES_OBJECTS.md#the-consumers-secret)). Fields it does not know are kept. The decision API reads `superseded_sha256` with the hashes: a request made with a superseded key is answered with `X-Aisa-Key-Deprecated`, when the key stops working ([`PROXY_CONTRACT.md`](./PROXY_CONTRACT.md#1-decision-api-before-the-request)); a mark that is not RFC 3339 is ignored. A mark written by hand on a hash of such a consumer counts the same: the warning, and the hash's removal after the grace period. A hash written by hand for such a consumer is superseded by the next key aisa issues and removed after the grace period.
- **A consumer without a Secret**: its hashes are written by hand, or through the admin interface ([`admin-interface.md`](../features/admin-interface.md)). Rotation: `key_sha256` holds one hash, or several separated by commas, spaces or line ends. Add the new key's hash next to the old one, move the client to the new key, then remove the old hash (or rotate via the admin interface to replace the hash immediately). To warn a client that still uses the old key, a mark for its hash in `superseded_sha256` gives `X-Aisa-Key-Deprecated`, but only where aisa writes no Kubernetes objects (`AISA_KUBERNETES` unset), and there it only gives the warning: nothing removes the hash, so the key keeps working after the time the header gives, until the holder removes the old hash themselves. With `AISA_KUBERNETES` set, a mark for a consumer that names no Secret makes the next pass take the consumer's keys for keys aisa issued and remove all of its hashes, the current key's included ([`KUBERNETES_OBJECTS.md`](./KUBERNETES_OBJECTS.md#the-consumers-secret), step 5). A hash that two consumers share authenticates neither, and is logged as an error.
- aisa logs in with Kubernetes auth (role `aisa`, `AISA_VAULT_K8S_ROLE`) with a service account token of the audience `vault`, which the role binds (`audience=vault`): the Kubernetes API does not accept that token, so the Vault Agent that shares it cannot use the service account's rights there. In development `VAULT_TOKEN` replaces the login. The KV mount and the `aisa/` prefix are `AISA_VAULT_KV_MOUNT` and `AISA_VAULT_PREFIX`.

### Later: Vault-issued JWTs
> **Superseded for applications.** An application must not log in to Vault (US-1). Applications get their credential as a Secret from aisa ([`KUBERNETES_OBJECTS.md`](./KUBERNETES_OBJECTS.md#the-consumers-secret)); a service account token checked by aisa is the other option that keeps them unaware of Vault ([#32](https://github.com/hlan-net/aisa/issues/32)). The design below stays for people, who log in through Vault's OIDC auth method.

Clients authenticate with **JWTs from Vault's identity/OIDC provider** instead of static keys. Pods log in with Kubernetes auth, and people log in through an external identity provider via Vault's OIDC auth method (e.g. Entra ID). aisa validates the JWT against Vault's JWKS and maps a claim to the consumer. No long-lived gateway keys remain, and no gateway change is needed, because authentication happens in aisa.

## Provider keys

```
secret/aisa/providers/openai   api_key=<key>
```
A backend in Consul names its secret with the service meta `key` (`key = "openai"` for the one above). consul-template renders these into the gateway config (for APISIX, the `ai-proxy-multi` `auth.header`) inside the pod. It reads a secret again after `default_lease_duration`, which the template sets: a rotated key reaches the gateway within that time (spike S9). The rendered file is on an in-memory `emptyDir` and never written to disk.

The holder writes a key with `vault kv put`, or enters it in aisa's admin interface, which writes it with the holder's own Vault token and never shows it again ([`admin-interface.md`](../features/admin-interface.md#7-provider-credentials)).

Where the provider supports it, dynamic credentials are better than static keys, e.g. Azure OpenAI through Vault's Azure secrets engine.

> **Direction** (US-3 in [`USER_STORIES.md`](../process/USER_STORIES.md)): a key entered by hand carries what identifies it at the provider and its expiry date as metadata of the secret, readable without the secret's value. A reference to any Vault path and field is built, below.

### Credentials that Vault issues

Some providers have no static credential: Vertex AI accepts only a short-lived OAuth2 access token of a service account. Vault issues these, as its Consul secrets engine issues the proxy's Consul tokens, so aisa does not learn to mint them and never holds the service account ([#92](https://github.com/hlan-net/aisa/issues/92)). A backend names the path with the meta `key_path` and the field of the answer with `key_field`; `key` still names the account, for its budget ([`CONSUL.md`](./CONSUL.md#backends-consul-catalog)):

```
gcp/roleset/vertex/token   token=ya29.…  token_ttl=3599  expires_at_seconds=…
```

- **The holder adds the policy.** The `aisa-render` role reads the path, so its policy needs `path "gcp/roleset/vertex/token" { capabilities = ["read"] }`. aisa's Terraform cannot know the mount in advance; nothing outside that policy can be read, whatever a backend's meta names.
- **How often the token is read again.** Vault does not lease GCP access tokens: they are not renewable and cannot be revoked. consul-template therefore reads such a credential again after `default_lease_duration`, the same interval as a KV key, and every read issues a new token and rewrites the gateway's config. The shipped 10 s suits KV keys, not this; with a backend that has such a credential, set the proxy chart's `consulTemplate.vaultDefaultLeaseDuration` well below the token's lifetime, for example `15m`. A rotated KV key then also takes up to that long to reach the gateway. A change to consul-template that reads the expiry of such a token (`expires_at_seconds`) would remove the trade-off; until a release has it, the interval is the holder's choice.
- **A credential with a lease** (a secrets engine that leases what it issues) is renewed and read again by consul-template as its lease requires, whatever the interval.
- A KV secret stays under `key`: `key_path` is read as it is, without the KV v2 conventions of `secret/aisa/providers/<key>`.

## APISIX's own Vault support

APISIX's `$secret://vault/...` supports only KV v1 and a static token ([docs](https://apisix.apache.org/docs/apisix/terminology/secret/)). With config rendering, aisa does not need it. Adding KV v2 and Kubernetes auth to APISIX is still a worthwhile, independent upstream contribution ([`ROADMAP.md`](../../ROADMAP.md)).
