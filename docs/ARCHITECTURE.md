# Architecture

## Overview

This project is one of the [ExternalDNS webhook providers](https://kubernetes-sigs.github.io/external-dns/latest/docs/tutorials/webhook-provider/) - an HTTP service that ExternalDNS calls to translate desired Kubernetes-DNS state into Porkbun API calls.

```
┌──────────────────────────────────────────────────────────────────┐
│ Kubernetes cluster                                               │
│                                                                  │
│  ┌────────────────────── ExternalDNS Pod ─────────────────────┐  │
│  │                                                            │  │
│  │  ┌───────────────────┐  localhost:8888  ┌───────────────┐ │  │
│  │  │ external-dns      │◄────────────────►│ webhook       │ │  │
│  │  │ watches resources │                  │ provider      │ │  │
│  │  │ computes Plan     │                  │ Porkbun client│ │  │
│  │  └───────────────────┘                  └───────┬───────┘ │  │
│  │                                 ops :8080       │         │  │
│  │                              probes / metrics   │         │  │
│  └────────────────────────────────────────────────┼─────────┘  │
└───────────────────────────────────────────────────┼────────────┘
                                                    │ HTTPS
                                                    ▼
                                         ┌────────────────────┐
                                         │ api.porkbun.com    │
                                         └────────────────────┘
```

## Packages

### `porkbun/`

Thin client for the Porkbun JSON DNS API. Endpoint coverage:

| API endpoint | Method |
|---|---|
| `/ping` | `Ping(ctx)` |
| `/dns/retrieve/{domain}` | `Retrieve(ctx, domain)` |
| `/dns/create/{domain}` | `Create(ctx, domain, input)` |
| `/dns/edit/{domain}/{id}` | `Edit(ctx, domain, id, input)` |
| `/dns/delete/{domain}/{id}` | `Delete(ctx, domain, id)` |

Operational behavior:
- **Rate limiting**: serializes calls with a conservative configurable minimum gap (default 1.1s). Porkbun documents 20 requests per 2 seconds for each key but does not enforce it yet, and other clients report throttling well below that. After a 429 the client sends nothing until `Retry-After` has passed, for at most five minutes, so that one bad header cannot stop DNS updates for a day. Calls that would wait longer than 10 seconds fail at once with a retryable error.
- **Retries**: by default, transient network failures, HTTP 408/429/5xx responses, `409 IDEMPOTENCY_KEY_IN_USE`, and Porkbun rate-limit errors get at most two retries with exponential backoff + ±25% jitter. One idempotency key is reused across attempts so retrying a write cannot duplicate the mutation. `IDEMPOTENCY_KEY_MISMATCH` remains a permanent error. Server retry hints are honored up to 10 seconds; longer delays return control to ExternalDNS instead of exhausting its webhook deadline.
- **Timeouts**: 10s per HTTP attempt by default (configurable via `WithHTTPClient`). The caller's context remains the overall request deadline.
- **HTTP/1.1 only**: when a connection dies silently, HTTP/2 sends every retry down the same dead connection for about 15 minutes ([golang/go#36026](https://github.com/golang/go/issues/36026)). HTTP/1.1 opens a new one after the first timeout, and serialized calls gain nothing from HTTP/2.
- **Uncertain outcomes**: a write that got no final answer is reported as `UncertainError`, because it may still take effect later. A reply without a known status counts as no answer. The provider then keeps the record's ownership marker.
- **Warnings**: Porkbun accepts writes to a zone that is delegated elsewhere and says so in a `warnings` field, which is logged once per message.

### `provider/`

Implements the External-DNS [`Provider`](https://pkg.go.dev/sigs.k8s.io/external-dns/provider) interface:

- `Records(ctx)` - pulls all records for the domain; round-trips A, AAAA, CNAME, TXT, MX, NS, SRV, TLSA, CAA, SSHFP, HTTPS, and SVCB; maps Porkbun ALIAS to ExternalDNS CNAME; and collapses same-name+type records into multi-target endpoints without hiding duplicate drift. A record that cannot be parsed is left out with a warning, and `ApplyChanges` refuses to touch its name and type.
- `ApplyChanges(ctx, plan)` - splits the batch into one part per DNS name (an ownership TXT belongs to the name it protects), validates every part before any API call, reads the zone again, and applies one name after the other. See [How a batch is applied](#how-a-batch-is-applied).
- `AdjustEndpoints(eps)` - returns an endpoint it cannot represent unchanged, for `ApplyChanges` to hold; drops metadata meant for other providers; and for the rest validates names, canonicalises record types and targets, maps apex CNAME to ALIAS, and bumps an unset or sub-600s TTL to Porkbun's effective 600s minimum. A name in Unicode counts as one it cannot represent, because ExternalDNS and today's browsers convert some of them to different names. It keeps the case and any final dot of `DNSName`, trimming surrounding whitespace: the ExternalDNS webhook client re-attaches each endpoint's source objects by name, record type and set identifier, and those objects drive Kubernetes events and `DNSEndpoint` status. `ApplyChanges` lowercases names and strips the final dot before writing.
- `GetDomainFilter()` - returns the configured filter so External-DNS can pre-narrow.

Caching: optional in-memory cache (`CACHE_TTL`, default 1m) avoids hammering Porkbun on every reconcile. Invalidated on every `ApplyChanges`.

#### How a batch is applied

ExternalDNS sends everything that changed in one request and exits if the answer is a 4xx. It retries after 500 to 510. So one bad name must neither fail the request with a 4xx nor stop the names after it:

1. **Hold what cannot be applied.** A name with an invalid endpoint is held as a whole, including its deletes: ExternalDNS plans a change of record type as a delete plus a create, and applying only the valid half would remove a live record. `AdjustEndpoints` hands an invalid endpoint back and remembers its name. ExternalDNS may drop that endpoint, because its filters do not match the spelling or the type, and then plan only the deletion of the live record, so every change to a remembered name is refused.
2. **Check the zone against what ExternalDNS was told.** The provider remembers the zone as `Records` last returned it, down to the record IDs. A name is held if its records are different now, or a `TXT` record that may be an ownership record of the name: a person or another controller has stepped in, and the plan does not know. The next cycle plans it again from a fresh read. Changes made after this check, while the batch is running, go unnoticed, because Porkbun has no conditional writes. A name is also held if two owners claim it, or if ExternalDNS wants to create it but left out the ownership record because another owner's is there. The plan does not say which record that is, so the provider goes by the names, and lets the create pass if one of this owner's records might be meant.
3. **Write one name at a time.** Within a name, an ownership record is created before, and deleted after, the record it protects. A record whose target or type changes is edited in place, so the name never resolves to nothing and a record whose change is refused keeps its old value. Of several record types, IPv4 addresses are written first and given up last. With several targets, those before it have changed by then. The exception is a CNAME or ALIAS that replaces several addresses: it cannot share its name with them, so all but one go first, and if Porkbun then refuses the new record, that one is what remains. (Porkbun does not document this for an ALIAS. Its name servers run on Cloudflare, where an ALIAS is a flattened CNAME.) The names of different Kubernetes objects alternate, so that one object with thousands of names does not use up every cycle.
4. **Finish what was started.** When the request ends, because of its deadline or because the Pod stops, no further name is started, but the current one gets up to 10 more seconds.
5. **Continue or stop.** A refusal that concerns one record holds that name. A timeout, an outage, throttling or refused credentials stop the batch.
6. **Settle ownership.** An ownership record that protects none of ExternalDNS's records has to go, or it would claim whatever is added under that name later.
   - After a refusal, the provider knows from the zone it read and from its own writes which ones those are. It does not read again: a record that a person has added just then must not pass for the one that was refused.
   - After a write without a clear answer, the zone has to show what happened. Until that request shows up there, or 2 minutes have passed, nothing touches the name.
   - What is left to do is done at the start of `Records`, before the read that ExternalDNS plans from, for up to 10 seconds. It never happens later in the cycle, nor in the readiness check: ExternalDNS does not create an ownership record that it has seen, so removing one after that read would let it create the record without an owner.

What is left to settle is only kept in memory. If Porkbun is unreachable, the process restarts before it is back, and the object behind the name is gone by then, an ownership record without its record remains.

Held names are reported in a `HeldError`, which the server answers with a 500 so that ExternalDNS logs a soft error and carries on.

### `webhook/`

HTTP server implementing the External-DNS webhook protocol (Content-Type `application/external.dns.webhook+json;version=1`):

- `GET /` - domain filter negotiation
- `GET /records` - current state
- `POST /records` - apply changes
- `POST /adjustendpoints` - pre-store canonicalisation

Plus an ops server (separate port) for `/healthz`, `/readyz`, and `/metrics`. The provider port binds to loopback in the canonical deployment; the ops port binds to all interfaces so kubelet and Prometheus can reach it. Readiness probes credentials and connectivity every 15s with a read that is at most a minute old, and keeps its last result while a batch is being written. It never writes.

`/adjustendpoints` receives the endpoints of every zone in the cluster, up to 32 MiB. Requests are read one endpoint at a time, and names outside this zone are dropped at once, so that one Ingress with a huge hostname list cannot exhaust the container's memory. ExternalDNS ignores those names anyway, because they do not match the filter it got from this webhook. Of this zone's own endpoints 4 MiB are accepted, and 8 MiB of changes at `POST /records`; both limits are measured to fit the chart's 96 MiB memory limit, together with a Go memory limit of five sixths of what the container may use. Anything above them is answered with a 507, and so is an answer that would be longer than the 32 MiB ExternalDNS accepts, because ExternalDNS would exit on it.

A batch ends after `APPLY_TIMEOUT`, before ExternalDNS's own deadline, because ExternalDNS exits when that expires. On shutdown a running batch is canceled at once. Finishing the current name and settling its ownership take at most 20 seconds, within the Pod's 30-second grace period.

### `main.go`

Reads env vars, configures logging, sets Go's memory limit from the container's (unless `GOMEMLIMIT` does), constructs the provider + webhook, and starts the protocol listener immediately. Background readiness verifies credentials and access to the configured zone without delaying ExternalDNS negotiation. The process runs until SIGINT/SIGTERM.

## Trade-offs and decisions

**Why no batched API?** Porkbun's `/dns/import` creates up to 500 records in one call, but it reports failures per record and cannot edit or delete. Creating each ownership record right before the record it protects is what makes an interrupted batch safe, so every change stays one HTTP call.

**Why a separate ops port?** The webhook protocol has no authentication. Keeping probes and metrics on `:8080` lets the mutating provider API bind only to `127.0.0.1:8888` while kubelet and Prometheus still reach operational endpoints.

**Why the official ExternalDNS sidecar chart?** Loopback is the protocol's security boundary. A standalone Service makes the provider's create/update/delete routes reachable by other workloads and is not the recommended upstream topology. Chart 0.4.0 wraps the official ExternalDNS chart; immutable standalone releases through 0.3.0 remain deprecated for migration history.

**Why distroless static?** Smallest possible image (~15MB total), no shell, no package manager, runs as nonroot UID 65532.

**Why no `/recordspec` support?** External-DNS's webhook v1 protocol doesn't include it; we follow v1 strictly. v2 is in proposal stage upstream - we'll add support when it lands.

## Failure modes

| Failure | Behavior |
|---|---|
| Porkbun API down (5xx) | Retry with backoff, then stop the batch; external-dns will retry next reconcile |
| Porkbun rate limit hit | Internal serialization keeps us below the limit; if hit anyway, stop the batch and send nothing until `Retry-After` has passed, for at most five minutes |
| One invalid endpoint, or one record Porkbun refuses | That name is held and reported; every other name is applied |
| Connection dies silently | The next retry opens a new connection |
| Batch longer than the deadline | Names finished so far stay; the rest follow in the next cycles |
| Pod stops in the middle of a batch | The name in progress is finished within the grace period. A hard kill can leave an ownership TXT without its record |
| Porkbun gives no clear answer to a write | The batch stops. That name is left alone for up to 2 minutes, until a read shows what happened |
| Someone changes a record during a cycle | That name is held and planned again in the next cycle |
| Credentials wrong | The webhook sidecar's `/readyz` probe goes red; logs and `edns_porkbun_ready` identify the failure |
| TXT record collision | external-dns's TXT registry handles ownership; we don't touch records without the owner-id TXT marker (when `policy=sync`) |
| Two webhooks managing overlapping names | The controllers can continuously undo each other's changes. Use non-overlapping `domainFilter` scopes and unique TXT ownership identifiers. |
