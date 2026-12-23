# external-dns-porkbun-webhook

[![ci](https://github.com/mattgmoser/external-dns-porkbun-webhook/actions/workflows/ci.yaml/badge.svg)](https://github.com/mattgmoser/external-dns-porkbun-webhook/actions/workflows/ci.yaml)
[![release](https://github.com/mattgmoser/external-dns-porkbun-webhook/actions/workflows/release.yaml/badge.svg)](https://github.com/mattgmoser/external-dns-porkbun-webhook/actions/workflows/release.yaml)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/external-dns-porkbun-webhook)](https://artifacthub.io/packages/helm/external-dns-porkbun-webhook/external-dns-porkbun-webhook)

A production-grade [External-DNS](https://kubernetes-sigs.github.io/external-dns/) **webhook provider** for [Porkbun](https://porkbun.com/) DNS.

Works with ExternalDNS to watch the Kubernetes sources you enable and keep a Porkbun zone in sync automatically. With the chart defaults, a new Ingress or Service hostname becomes a Porkbun DNS record after ExternalDNS asks this webhook to reconcile it.

## Why this exists

Porkbun isn't built into upstream External-DNS, and the existing community webhooks have gaps (no multi-arch images, dated External-DNS versions, no Helm chart). This project aims to be the canonical, batteries-included Porkbun integration:

- **Multi-arch images** - `linux/amd64`, `linux/arm64`, `linux/arm/v7` (Pi support)
- **Official ExternalDNS chart integration** - secure same-Pod sidecar values included
- **Prometheus metrics** + Grafana-friendly histograms
- **Health and readiness probes** with credential and zone-access validation
- **Conservatively rate limited** - serializes Porkbun API calls with a safe minimum gap
- **Retry-safe writes** - idempotency keys plus bounded retries prevent duplicates after ambiguous failures
- **One bad name stays one bad name** - an invalid hostname or a record Porkbun refuses is left alone and reported, while every other name is still updated
- **No gap when a target changes** - records are rewritten in place, so a name keeps resolving throughout
- **Broad DNS type coverage** - including priority-aware MX/SRV and ALIAS interoperability
- **Dry-run mode** for safe testing
- **Distroless container** (small, runs as nonroot)
- **Domain filter scoping** - narrow what the webhook can touch
- **Tested** with an in-memory mock Porkbun API
- **Apache 2.0** licensed

## Quickstart (Helm)

The supported chart wraps the **official ExternalDNS chart** and configures this provider as its native sidecar. ExternalDNS's provider protocol has no authentication, so the provider listener is bound to `127.0.0.1:8888` and is reachable only from the ExternalDNS container in the same Pod. The separate `:8080` ops listener remains available for health checks and metrics.

Start by creating a namespace and an existing Secret. Avoid putting API keys in Helm values: Helm stores release values in the cluster and command-line values can remain in shell history.

Use a dedicated Porkbun API key and restrict it in [Porkbun's API key settings](https://porkbun.com/account/api):

- **Permissions: DNS only.** Reading is always included. Without this restriction a leaked key can also change the domain's nameservers, download its certificate's private key and spend the account's credit. The webhook only reads, creates, edits and deletes DNS records.
- **Domain:** the managed zone.
- **IP address:** the cluster's egress address, if it is stable. `api.porkbun.com` also has IPv6 addresses, so include the cluster's IPv6 prefix if its Pods have IPv6 egress.

Porkbun answers with `LOGIN_EMAIL_PROTECTED` when a key restricted like this tries to change the server that receives mail for the account's own login address. The webhook leaves that one name alone and logs it.

```sh
kubectl create namespace external-dns --dry-run=client -o yaml | kubectl apply -f -
kubectl -n external-dns create secret generic porkbun-creds \
  --from-literal=PORKBUN_API_KEY="$YOUR_API_KEY" \
  --from-literal=PORKBUN_SECRET_API_KEY="$YOUR_SECRET_API_KEY" \
  --dry-run=client -o yaml | kubectl apply -f -
```

Write a values file that holds only your own settings. Everything else, including both image versions, then comes from the chart and moves with it on every upgrade:

```yaml
# external-dns-porkbun-values.yaml
external-dns:
  provider:
    webhook:
      # Helm replaces lists instead of merging them: this list is complete.
      env:
        - name: PORKBUN_API_KEY
          valueFrom:
            secretKeyRef:
              name: porkbun-creds
              key: PORKBUN_API_KEY
        - name: PORKBUN_SECRET_API_KEY
          valueFrom:
            secretKeyRef:
              name: porkbun-creds
              key: PORKBUN_SECRET_API_KEY
        - name: PORKBUN_DOMAIN
          value: example.com
        - name: DOMAIN_FILTER
          value: example.com
        - name: LOG_FORMAT
          value: json
  domainFilters:
    - example.com
  txtOwnerId: my-cluster
  # The chart's defaults, written out so that a later default cannot change what
  # this release owns, sees or deletes.
  txtPrefix: external-dns-%{record_type}.
  annotationPrefix: external-dns.alpha.kubernetes.io/
  policy: upsert-only
```

Change these before installing:

- Secret name if you did not use `porkbun-creds`
- `PORKBUN_DOMAIN`, the Porkbun zone. One release manages one zone; install another release, with its own `txtOwnerId`, for another zone
- `DOMAIN_FILTER` and `domainFilters`, the names to manage inside that zone
- `txtOwnerId` to a stable identifier that no other cluster uses for this zone

Change `external-dns.txtPrefix` if this zone already has ExternalDNS ownership records with another prefix, and set `external-dns.extraArgs.txt-wildcard-replacement` if `_wildcard` is a real first label in the zone. A controller that ran without a prefix has to be carried over as `txtPrefix: ""`. With the wrong prefix ExternalDNS does not recognise its records: it reports that everything is up to date and never updates them. `helm show values edns-porkbun/external-dns-porkbun-webhook --version 0.9.0` lists every default.

A new Porkbun domain usually points its bare name and `*` at Porkbun's parking page (`pixie.porkbun.com`). ExternalDNS never takes over a record it did not create, so delete those two in Porkbun first if it should manage either name.

Never change `txtOwnerId`, `txtPrefix`, or `txt-wildcard-replacement` casually after ExternalDNS has created records; those fields are its ownership boundary. If this is an upgrade, preserve the values already used by the cluster. For a new installation, the `_wildcard` default keeps generated ownership records valid; choose a different stable token if it could collide with a real first label.

```sh
helm repo add edns-porkbun https://mattgmoser.github.io/external-dns-porkbun-webhook
helm repo update
helm upgrade --install external-dns \
  edns-porkbun/external-dns-porkbun-webhook \
  --version 0.9.0 \
  --namespace external-dns \
  --values external-dns-porkbun-values.yaml
```

The chart starts with ExternalDNS's safer `upsert-only` policy. Before opting into `sync`, which also deletes records Kubernetes no longer asks for, rehearse it with [`DRY_RUN`](#rehearsing-a-change), and consider a limit on deletions:

```yaml
        - name: MAX_DELETES   # in the env list above
          value: "10"
```

A reconciliation that would take away the last address of more names than that, or the last record of names without an address, removes none of them, still applies everything else, and reports the names as [held](#names-that-are-held). An ingress controller that restarts and briefly reports no addresses is enough to make ExternalDNS plan the removal of every record it owns.

The chart disables automatic ServiceAccount-token mounts and explicitly projects the token only into the ExternalDNS container. The webhook sidecar therefore does not inherit the controller's Kubernetes credentials. Porkbun credentials are environment variables read at process start; after rotating the Secret, restart the Deployment so the sidecar loads the new values:

```sh
kubectl -n external-dns rollout restart deployment/external-dns
```

### Names that are held

The webhook handles each DNS name by itself. It leaves a name exactly as it is, and still applies every other change, when:

- an endpoint for it is invalid, for example a malformed hostname, one in Unicode instead of punycode, a CNAME with two targets or a `set-identifier` annotation, or the cluster asks for nothing but a record type Porkbun does not have;
- Porkbun refuses one of its records, for example a CNAME beside a TXT record. In a zone that has reached Porkbun's limit of 2,500 records, that includes every new record, and a change of record type, which needs one more record for a moment;
- its records or their owner changed in Porkbun after ExternalDNS read them. The next cycle works with the new state. The webhook checks this right before it starts to write a batch, so a change that someone makes while a long batch is running can still be overwritten;
- two ownership records name different owners for it;
- Porkbun gave no clear answer to the last change, for example because of a timeout. The name waits for up to two minutes, until it is clear whether the change took effect;
- its deletion would exceed `MAX_DELETES`.

A name also stays held when it would need a CNAME beside another record, or an `ALIAS` beside an address. That is the usual result of moving an Ingress from an IP address to a hostname with the default `upsert-only` policy: ExternalDNS asks for the CNAME but never removes the old address record. Delete that record and its ownership record (by default `external-dns-a.<name>`) in Porkbun, or use `policy: sync`.

As long as it has a change for such a name, ExternalDNS logs a soft error on every cycle. The webhook container's log names each held name and the reason, and `edns_porkbun_held_names` counts them, with or without a change. A name with several targets is changed one record at a time, so if Porkbun refuses one of them, those before it have already changed. Before `0.9.0`, one invalid annotation anywhere in the cluster made ExternalDNS exit and stopped DNS updates for every name.

Annotations meant for another provider, such as `webhook-*`, are ignored with a warning.

Do not set ExternalDNS's `--txt-cache-interval` with this webhook; the chart refuses it. With that cache, ExternalDNS can recreate a record without its ownership record and then never updates or deletes it, and it does not retry a held or failed change until the interval ends. The webhook has its own short cache (`CACHE_TTL`).

### Webhook timeouts and large changes

ExternalDNS defaults to a 15-second total webhook deadline and exits when it expires. Porkbun operations are serialized, more than a second apart, and a new hostname takes two of them. The chart therefore gives ExternalDNS five minutes (`30s` + `4m30s`), and the webhook ends a batch itself after `APPLY_TIMEOUT` (`4m30s`), which ExternalDNS retries. Keep `APPLY_TIMEOUT` at least 25 seconds below ExternalDNS's total if you change either.

A batch that does not fit finishes over several cycles: roughly 80 to 120 new hostnames per five minutes. Every name completed by then stays, together with its ownership record. Kubernetes objects take turns, so one Ingress with thousands of hostnames does not keep the others waiting.

A Porkbun zone has room for 2,500 records. The webhook refuses lists far beyond that: more than 4 MiB of names in its zone (about 35,000 short hostnames) or more than 8 MiB of changes at once (about 22,000 new ones), and fewer when host, namespace or object names are long. ExternalDNS then retries, but **nothing in the zone is applied** until the list is shorter. The webhook's log says `request body too large`; look for an Ingress with a very long host list. ExternalDNS does not apply its `batch-change-size` setting to webhook providers.

### TXT representation

Porkbun stores TXT content as one unquoted string. The webhook removes one matching outer pair of double quotes when ExternalDNS supplies it, which covers common SPF, DKIM, and verification records while preserving ordinary boundary whitespace. DNS multi-string segment boundaries are not preserved as distinct segments, and values that depend on escaped embedded quotes may be normalized during a read/write round trip. Verify those uncommon records after reconciliation instead of relying on byte-for-byte presentation identity.

### Chart history and migration

Chart `0.3.0` and earlier deployed only the webhook in a separate Pod and exposed its unauthenticated mutation API through a ClusterIP Service. Those immutable releases remain available for history and are unsupported; `0.3.0` is explicitly marked deprecated. Chart `0.4.0` replaces that topology with the official ExternalDNS chart and the same-Pod sidecar described above, so the latest Artifact Hub package is active again without weakening the security boundary.

Do not use the generic install command above to migrate an existing standalone-chart release. First preserve the separately managed controller's `txtOwnerId`, `txtPrefix`, `txt-wildcard-replacement`, domain filters, and policy. If it has no prefix, write `txtPrefix: ""`; leaving the line out would apply this chart's default. If the old chart created credentials from inline `porkbun.apiKey` values, create an independently managed Secret under a different name before uninstalling or upgrading it—preferably with a rotated Porkbun key—and point the new values at that name. Reusing the legacy Secret name does not protect it: either operation removes that chart-owned Secret from the release. If the old chart used `porkbun.existingSecret`, verify that Secret still exists and is not owned by the legacy Helm release.

Choose one controller path:

- If ExternalDNS is already managed directly with the official chart, keep that release. Add this project's version-pinned [`docs/external-dns-values.yaml`](docs/external-dns-values.yaml) sidecar settings to it, roll out the same-Pod configuration, and then remove the old standalone webhook release.
- To adopt this wrapper, stop and remove the separately managed ExternalDNS controller and the old standalone webhook release, then install `0.9.0` with the preserved ownership settings and independent credential Secret. Never overlap two writable controllers for the same names.

As a final guard, the first in-place Helm upgrade from `0.3.0` or earlier is rejected unless `migration.acknowledgeControllerReplacement=true` is explicitly set. That acknowledgement only confirms that you completed the controller handoff; it does not perform the migration. A fresh `0.4.0` or later install, or an acknowledged migration, creates a release-owned topology marker, so later routine upgrades of that release do not need the acknowledgement again.

## Configuration

Environment variables consumed by the binary:

| Variable | Required | Default | Description |
|---|---|---|---|
| `PORKBUN_API_KEY` | yes | - | Porkbun API key (`pk1_...`) |
| `PORKBUN_SECRET_API_KEY` | yes | - | Porkbun secret API key (`sk1_...`) |
| `PORKBUN_DOMAIN` | yes | - | Apex zone, e.g. `example.com` |
| `DOMAIN_FILTER` | no | `[PORKBUN_DOMAIN]` | Comma-separated list of names inside the zone. Each covers itself and everything below it; a leading dot leaves out the name itself |
| `WEBHOOK_LISTEN` | no | `127.0.0.1:8888` | Provider server bind; keep the loopback default for the sidecar |
| `OPS_LISTEN` | no | `:8080` | Health/readiness/metrics bind |
| `DRY_RUN` | no | `false` | Log changes but don't apply. ExternalDNS's own `--dry-run` flag does **not** do this |
| `MAX_DELETES` | no | `0` | Most names one reconciliation may delete; above that, none are deleted. `0` means no limit |
| `APPLY_TIMEOUT` | no | `4m30s` | Longest time to spend on one batch of changes. Must be shorter than ExternalDNS's webhook deadline |
| `CACHE_TTL` | no | `1m` | Memory cache for `Records()` calls |
| `LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error` |
| `LOG_FORMAT` | no | `text` | `text` or `json` |

## How it works

```
┌──────────────────────┐         ┌────────────────────────┐
│  external-dns        │ webhook │ external-dns-porkbun-  │
│  (upstream chart)    │◄───────►│ webhook (this project) │
└──────────────────────┘  HTTP   └───────────┬────────────┘
            ▲                                 │
            │ watches                         │ Porkbun JSON API
            │ Ingress/Service/Gateway         ▼
┌──────────────────────┐         ┌────────────────────────┐
│ your kubernetes      │         │ api.porkbun.com        │
│ workloads            │         │ (your DNS records)     │
└──────────────────────┘         └────────────────────────┘
```

External-DNS reconciles cluster-state into desired DNS records. For Porkbun (not a built-in provider) it makes RPC calls to a webhook server over HTTP. This project IS that webhook server.

### Supported record types

The provider reads and writes `A`, `AAAA`, `CNAME`, `TXT`, `MX`, `NS`, `SRV`, `TLSA`, `CAA`, `SSHFP`, `HTTPS`, and `SVCB`. With the TXT registry, `CAA`, `SSHFP`, `HTTPS` and `SVCB` records are effectively create-only: ExternalDNS `v0.24.0` does not recognise its own ownership records for those four types, so it never updates or deletes them. Porkbun `ALIAS` records are presented to ExternalDNS as CNAME endpoints with `providerSpecific.alias=true`; an apex CNAME is automatically stored as `ALIAS`. Porkbun accepts an `ALIAS` beside `TXT` or `MX` records, but not beside `A` or `AAAA`. The chart's `external-dns-%{record_type}.` TXT prefix keeps apex ownership records inside the managed zone, and `_wildcard` replaces an otherwise invalid `*` label in wildcard ownership records, as required by the [ExternalDNS TXT registry](https://kubernetes-sigs.github.io/external-dns/latest/docs/registry/txt/). Preserve established registry settings during upgrades; changing them requires a planned migration. An established prefix without that template or without the final dot, such as `external-dns-` from chart `0.3.0`, has two limits: this release cannot manage a name equal to `PORKBUN_DOMAIN` or to a `DOMAIN_FILTER` entry, and ExternalDNS publishes a hostname whose first label is longer than 44 to 48 characters, depending on the record type, without an ownership record, so it never updates or deletes it. MX and SRV priorities are translated between ExternalDNS's target syntax and Porkbun's separate `prio` field.

`DNAME` is not supported because Porkbun has no such record type. A name for which the cluster asks for nothing else is [held](#names-that-are-held), so a record that it has already stays.

A record of a supported type that someone added in Porkbun and that the provider cannot parse is ignored with a warning. Its name and type are never changed; everything else in the zone is managed as usual.

### Upgrading

With a values file that holds only your own settings, as in the quickstart, an
upgrade is `helm repo update` and the same `helm upgrade` command with the new
version.

Earlier versions of this README exported all of the chart's values to a file.
Such a file pins `external-dns.image` and
`external-dns.provider.webhook.image`, so re-using it keeps the **old controller
and webhook images**, including for a security release. Delete both blocks from
it, and the chart supplies the right ones. After an upgrade, the notes Helm
prints list the images that are running and warn when they are not the ones the
chart was released with.

The chart pins the bundled ExternalDNS controller image to an exact digest and
refuses to render if that pin is removed or replaced with a floating tag,
because a floating tag lets the controller runtime change without a chart
release. The repository may point to a mirror, as long as the mirror keeps the
multi-platform index and with it the digest.

Preview an upgrade with `helm upgrade --dry-run=server`. A client-side preview,
which includes `helm diff` on Helm 3, cannot see that a release was already
migrated from chart `0.3.0` and stops at that check.

### Upgrading to chart 0.9.0

Chart `0.9.0` keeps the bundled controller and the official chart dependency of `0.8.0`. No values change is needed for a working installation, but the chart now refuses some values it used to accept, because they lose records or cannot work:

| Refused | Do this instead |
|---|---|
| `extraArgs.dry-run`, or `EXTERNAL_DNS_DRY_RUN`, without the webhook's `DRY_RUN`. A value from a reference or a template counts as on | Set `DRY_RUN` to `"true"` in `provider.webhook.env`; the controller's flag [does not stop writes](#rehearsing-a-change) |
| `extraArgs.txt-cache-interval`, or `EXTERNAL_DNS_TXT_CACHE_INTERVAL`, other than `0` | Remove it; it can cost a record its ownership record. The webhook has its own cache (`CACHE_TTL`) |
| `registry: noop` with `policy: sync` | Use `registry: txt`, or `policy: upsert-only`. The combination deletes every record in scope that Kubernetes does not declare. After a move to `txt`, ExternalDNS leaves the existing records alone, because they have no ownership record. If a zone really belongs to one cluster alone, use the official chart with [`docs/external-dns-values.yaml`](docs/external-dns-values.yaml) instead |
| `DOMAIN_FILTER` without a usable name (such as `,`), or with a name outside `PORKBUN_DOMAIN` | List names inside the zone. The webhook refuses both at startup too; `,` used to widen the scope to the whole zone |
| `domainFilters` and `extraArgs.domain-filter` that share no name with `DOMAIN_FILTER`, unless a regex filter replaces them | Make them agree; nothing was being managed |
| An `env` list without the credentials, `PORKBUN_DOMAIN` or `DOMAIN_FILTER` | Repeat every entry; Helm replaces lists |
| `extraVolumes` or `extraVolumeMounts` without the Kubernetes API token | Keep the `kube-api-access-external-dns` entries beside your own |
| `extraArgs` as a list, or with a key that is not a plain flag name, such as `dry-run=true` | Write it as a map of flag names to values |
| An `extraArgs` flag that the official chart already renders, such as `txt-owner-id` or `policy` | Set the value that the message names; ExternalDNS does not start when the flag is given twice |
| `extraArgs.dry-run` as a quoted value or a list | Write `true` or `false` without quotes; ExternalDNS does not start otherwise |
| `extraArgs.enable-legacy-annotation-prefix` with the old `annotationPrefix` | Follow [the steps for the move](#upgrading-to-externaldns-v0220); ExternalDNS does not start with both |
| `txtOwnerId`, `txtPrefix`, `txtSuffix`, `annotationPrefix` or a `domainFilters` entry that YAML changes on the way to the controller, such as `team #1`, which arrives as `team` | Set the value that the message names; it is what the controller has been using |
| `txtPrefix` or `txtSuffix` with whitespace around it | Remove it. ExternalDNS did not recognise its ownership records with a leading space, and picks them up again once it is gone |
| `txtOwnerId` containing a comma (except with `registry: noop`), or a `txt-wildcard-replacement` that has uppercase letters or is not a string | ExternalDNS cannot read its own ownership records back with either. Inspect the existing `TXT` records before you change them |
| Settings beside `external-dns` instead of under it, including a leftover `porkbun` block from chart `0.3.0` | Move them under `external-dns` or delete them; they were ignored. Keys that start with `x-` stay free for YAML anchors |

In return, it accepts a mirror as `external-dns.image.repository`, `valueFrom` for `PORKBUN_DOMAIN` and `DOMAIN_FILTER`, and an `env` list without the two listener entries.

What changes at runtime:

- One invalid endpoint, or one record Porkbun refuses, no longer stops the others. Look for [held names](#names-that-are-held) after upgrading: a problem that used to crash ExternalDNS is now a soft error. If you alerted on controller restarts, add the [alerts](#metrics) on soft errors and held names.
- A changed target or record type is rewritten in place. Porkbun keeps the record's ID and notes.
- An endpoint's `webhook-*` and `record-type` annotations, and `alias` on an address record, are ignored instead of rejected.
- The webhook ends a batch after `APPLY_TIMEOUT` (`4m30s`). If you gave ExternalDNS a webhook deadline shorter than five minutes, set `APPLY_TIMEOUT` lower as well.

### Upgrading to chart 0.8.0

Chart `0.8.0` moves the dependency to the official ExternalDNS chart `1.24.0`, the first official chart whose appVersion is `0.24.0`. The bundled controller is unchanged: it is the same `v0.24.0` image, pinned by the same digest. With this chart's defaults the rendered manifests differ from `0.7.2` only in the webhook image tag and in the `helm.sh/chart` and `app.kubernetes.io/version` labels, which now read `external-dns-1.24.0` and `0.24.0`. If you keep a values file exported from an earlier chart, delete its two image blocks as described in [Upgrading](#upgrading); otherwise the upgrade keeps running the old images. Pass your values file explicitly rather than using `--reuse-values`, for the reason given in [Upgrading to ExternalDNS v0.22.0](#upgrading-to-externaldns-v0220).

- Chart `1.24.0` adds three values, which you can set under `external-dns`:
  - `eventsEmit` sets `--events-emit` and, when the chart creates RBAC (`rbac.create`, the default), grants the `events.k8s.io` `create` permission it needs. Previously this took both `extraArgs` and `rbac.additionalPermissions`; when you move to `eventsEmit`, remove the old `extraArgs.events-emit` entry. Valid entries are `RecordReady`, `RecordDeleted` and `RecordError`.
  - `fqdnTemplates` sets `--fqdn-template`. The chart writes each entry into the Deployment unquoted, so keep each resulting template on one line: embedded newlines can break rendering or change the argument.
  - `hostUsers` sets the Pod's `hostUsers` field. Set it to `false` to run the Pod in its own user namespace. That needs Pod user-namespace support in the cluster (the `UserNamespacesSupport` feature gate, beta from Kubernetes 1.30 and enabled by default from 1.33), a container runtime that supports it, and a node kernel and filesystem that support ID-mapped mounts for the projected token volume. Leave it unset on clusters without that support.
- The upstream default for `provider.webhook.securityContext` is now restricted. This chart already set every one of those fields, so the webhook container's security context is unchanged.
- The bundled `DNSEndpoint` and `DNSRecord` CRDs now validate objects at admission. CRDs are cluster-wide, and Helm creates them only when they do not already exist and never upgrades them, so what applies is whichever schema is installed in the cluster: these arrive with a release's first install in a cluster without them, or when you apply them yourself. That schema admits only the record types ExternalDNS `v0.24.0` knows: `A`, `AAAA`, `CNAME`, `DNAME`, `MX`, `NAPTR`, `NS`, `PTR`, `SRV`, `TLSA` and `TXT`. A `DNSEndpoint` (`crd` source) or `DNSRecord` (`registry: crd`) for `CAA`, `SSHFP`, `HTTPS` or `SVCB` is then rejected, although the webhook can still read and write those types. This chart's defaults use neither the `crd` source nor the `crd` registry. Tools that render the chart and apply the result, such as Argo CD, do apply and update the bundled CRDs, so moving such a deployment to this chart installs the new schemas. Two such deployments of different chart versions in one cluster would keep overwriting each other's CRDs; let only one of them manage the CRDs (for Argo CD, set `skipCrds: true` on the others).

### Upgrading to ExternalDNS v0.24.0

Chart `0.7.0` moves the bundled controller from ExternalDNS v0.23.0 to v0.24.0, pinned by digest, still on the official chart `1.23.0`: no official chart ships v0.24.0 yet. With this chart's TXT registry and default sources the upgrade needs no values changes beyond the two image tags above. Every argument the chart renders was run through the v0.24.0 binary, and the webhook provider protocol is unchanged.

- v0.24.0 is built with Go 1.27.3. It clears 19 of the 22 fixable findings the v0.23.0 image now carries, including all 5 HIGH findings. Four findings remain: three Debian 12 base advisories (`tzdata`, `ca-certificates`) that upstream has not yet picked up, and one in `golang.org/x/crypto/openpgp` with no fix. None has a severity assigned, so this package's Artifact Hub grade moves from D to unrated rather than to A.
- Endpoints without targets are now dropped by the controller instead of being sent to the provider ([kubernetes-sigs/external-dns#6752](https://github.com/kubernetes-sigs/external-dns/pull/6752)). The `ingress` and `service` sources never produce them. If you enable `--source=crd`, a `DNSEndpoint` whose targets are emptied previously stopped the controller with `failed to AdjustEndpoints with code 400` and left the record in place; under `policy: sync` it now deletes the record and its ownership TXT. Check `DNSEndpoint` targets, or set `--default-targets`, before upgrading.
- `--namespace` accepts several values, `$KUBECONFIG` is honoured, and the `DNSEndpoint` CRD is validated at admission. None affects this chart's defaults. The other breaking changes are in sources this chart does not enable: `gateway-tcproute`, `gateway-httproute`, `skipper-routegroup`, and the Scaleway and CoreDNS providers.
- The rendered `app.kubernetes.io/version` label still comes from the dependency chart and reads `0.23.0`; the running controller is the pinned v0.24.0 image. Chart `0.8.0` moves to the official chart `1.24.0`, which corrects it.

### Upgrading to ExternalDNS v0.23.0

Chart `0.6.0` moves the bundled controller from ExternalDNS v0.22.0 to v0.23.0, pinned by digest, on the official chart `1.22.0`. With this chart's TXT registry and default sources the upgrade needs no values changes beyond the two image tags above. Upgrading from `0.4.x` or earlier also crosses v0.22.0, so read the next section first.

- Ownership TXT records are now deleted and replaced using the value read from the zone, rather than a re-serialization of their labels ([kubernetes-sigs/external-dns#6680](https://github.com/kubernetes-sigs/external-dns/pull/6680)). Under v0.22, an ownership record whose stored value differed from that serialization, such as one written by an older ExternalDNS, was silently left behind when its record was deleted and duplicated when it was updated. v0.23 deletes or rewrites it in place. It does not go back and clean up orphans that v0.22 already left.
- Webhook request and response bodies are capped at 32 MiB (`--webhook-provider-max-body-size`). A Porkbun zone's record listing is far below that.
- If you enable `--txt-encrypt-enabled`, which this chart does not, read upstream's [encryption recommendations](https://kubernetes-sigs.github.io/external-dns/latest/docs/registry/txt/#encryption) first. Go 1.27 changed gzip output, so encrypted ownership values are no longer byte-stable across versions.
- Upstream added `--enable-legacy-annotation-prefix`, which also reads `external-dns.alpha.kubernetes.io/` annotations during a prefix migration. This chart does not set it, because its pinned prefix already preserves behaviour.
- The `crd` registry now needs `--crd-registry-namespace` when upgrading from v0.22.0. This chart uses the TXT registry.

Chart `0.6.1` moves the dependency to the official chart `1.23.0`, whose appVersion is `0.23.0`, so the rendered `app.kubernetes.io/version` label now matches the pinned v0.23.0 controller. Pass your values file explicitly rather than using `--reuse-values`, for the reason given below.

### Upgrading to ExternalDNS v0.22.0

ExternalDNS v0.22.0 changed the default annotation prefix to `external-dns.kubernetes.io/` **with no fallback**, and made `--policy` a required flag. A release that still annotates with `external-dns.alpha.kubernetes.io/` would stop being seen by the controller after the change, and under `policy: sync` the planner deletes the records behind those hostnames.

This chart therefore pins `external-dns.annotationPrefix` to `external-dns.alpha.kubernetes.io/`, so upgrading is behaviour preserving, and rejects an unset, malformed, or unrecognised prefix at render time. Resources that take their hostname from an Ingress `spec.rules[].host` are unaffected either way, because that path does not involve annotations.

To move to the new prefix, change your values file, not a `--set` flag that the next upgrade would forget, and do it in this order. Any other order hides annotations from the controller for a while, and `policy: sync` deletes the records behind them:

1. Make the controller read both prefixes, and upgrade:

   ```yaml
   external-dns:
     annotationPrefix: external-dns.kubernetes.io/
     extraArgs:
       enable-legacy-annotation-prefix: true
   ```

2. Change the annotations on your resources from `external-dns.alpha.kubernetes.io/` to `external-dns.kubernetes.io/`.
3. Remove `enable-legacy-annotation-prefix` and upgrade again.

The flag needs ExternalDNS v0.23.0 or newer, which this chart has bundled since `0.6.0`.

Do not use `--reuse-values` for any upgrade. It replaces the new chart's defaults with the previous release's values, so the release would report the new chart version while still running the **old** ExternalDNS and webhook images -- defeating the point of a security release. Pass your values file explicitly.

#### Rehearsing a change

Set `DRY_RUN` to `"true"` in the webhook's `env` list to see what a change of policy, filter or version would do. The webhook then logs every write it would make, with `dry_run: true`, and makes none.

**ExternalDNS's own `--dry-run` flag does not protect the zone.** It only reaches providers that are built into ExternalDNS. With a webhook provider the controller logs that nothing will be changed and then sends every change, deletes included. The chart refuses to render with that flag unless `DRY_RUN` is on as well. Upstream's [version update playbook](https://kubernetes-sigs.github.io/external-dns/latest/docs/version-update-playbook/) recommends the flag for providers in general; use `DRY_RUN` here.

#### Source prerequisites

Two v0.22.0 source migrations are **not** guarded by this chart, because they depend on CRDs it does not install. Check these before upgrading if you use them:

- `gateway-tlsroute` now requires Gateway API `v1` `TLSRoute` (standard channel since Gateway API v1.5.0). On older CRDs the informer never syncs and DNS reconciliation stops silently.
- `ambassador-host` now requires `getambassador.io/v3alpha1`.

The chart's default sources are `ingress` and `service`, neither of which is affected.

## Endpoints

The webhook side serves the [ExternalDNS webhook protocol v1](https://kubernetes-sigs.github.io/external-dns/latest/docs/tutorials/webhook-provider/):

- `GET /` - domain filter negotiation
- `GET /records` - return current managed records
- `POST /records` - apply changes (create/update/delete)
- `POST /adjustendpoints` - pre-store canonicalisation (e.g. enforces 600s TTL minimum)

The ops side (separate port) serves:

- `GET /healthz` - liveness (just "ok")
- `GET /readyz` - readiness - green only when credentials work and the configured zone can be retrieved
- `GET /metrics` - Prometheus exposition

## Metrics

| Metric | Type | Description |
|---|---|---|
| `edns_porkbun_ready` | gauge | 1 if creds + connectivity good |
| `edns_porkbun_held_names` | gauge | Names the webhook refuses to change at the moment; see [Names that are held](#names-that-are-held) |
| `edns_porkbun_apply_errors_total` | counter | Batches that failed, held a name, or were refused as too large or unreadable |
| `edns_porkbun_api_requests_total{operation,outcome}` | counter | Requests sent to Porkbun, retries included. `outcome` is `success`, `rejected`, `rate_limited`, `failed` or `canceled` |
| `edns_porkbun_endpoints` | gauge | Currently advertised endpoints |
| `edns_porkbun_changes_total{kind=create|update|delete}` | counter | Endpoints ExternalDNS asked to change. Repeated requests for the same change count again |
| `edns_porkbun_requests_total{route,method,code}` | counter | HTTP request count |
| `edns_porkbun_request_duration_seconds{route,method,code}` | histogram | HTTP latency |

The bundled official ExternalDNS chart can add the webhook endpoint to its `ServiceMonitor`; set `external-dns.serviceMonitor.enabled=true` when Prometheus Operator is configured to discover that namespace.

These alerts cover most problems. The first metric comes from ExternalDNS itself, on its own port, and also covers a key that may read but not write, and a list of hostnames that is too long:

```yaml
- alert: ExternalDNSNotApplying
  expr: external_dns_controller_consecutive_soft_errors > 0
  for: 15m
  annotations:
    summary: ExternalDNS could not apply all changes; the webhook container's log says why
- alert: PorkbunNamesHeld
  expr: edns_porkbun_held_names > 0
  for: 15m
  annotations:
    summary: "{{ $value }} DNS name(s) cannot be synced; the webhook container's log says why"
- alert: PorkbunUnreachable
  expr: edns_porkbun_ready == 0
  for: 10m
  annotations:
    summary: The webhook cannot read the Porkbun zone
```

## Operations

### Undoing a bad sync

Porkbun keeps restore points of a zone and can put one back. To use one after an unwanted `policy: sync` run:

1. Stop the controller so that it does not repeat the change: `kubectl -n external-dns scale deployment/external-dns --replicas=0`. Pause Argo CD or Flux first if it manages the release.
2. Find a restore point and preview it as described in Porkbun's [recovery guide](https://porkbun.com/llms/guides/recover-a-broken-zone). The guide lists which record types cannot be restored; `ALIAS`, which this provider uses for the bare domain, is one of them.
3. Fix the cause, rehearse with [`DRY_RUN`](#rehearsing-a-change), then scale the controller back up.

### Before adding a record by hand

ExternalDNS recognises its records by a `TXT` record beside each of them, such as `external-dns-a.app.example.com` for `app.example.com`. If one of those outlives its record, ExternalDNS does not notice it, and takes whatever you add under that name for its own; `policy: sync` then deletes it. That can happen if the Pod is killed in the middle of a change or restarts during a Porkbun outage, and very old ExternalDNS versions left ownership records without a record type in their name. So before you add a record by hand under a name that ExternalDNS once managed, delete its ownership record.

### Moving to another cluster

A new cluster takes over the records of the old one if it has the same `txtOwnerId`, `txtPrefix` and `txt-wildcard-replacement`. Stop the old ExternalDNS before you start the new one.

With a different `txtOwnerId`, ExternalDNS leaves the old records alone, because they belong to the old owner. Delete them in Porkbun, **together with their ownership records**. If only the ownership records are left, ExternalDNS creates its records without adding ownership records of its own, and then never updates or deletes them. It does that with every DNS provider. To repair such a name, delete both the record and the old ownership record; ExternalDNS then creates both again.

### Clusters shared by several teams

By default ExternalDNS watches every namespace. Anyone who may create an Ingress or Service can therefore claim any hostname inside `domainFilters`, including one that already belongs to another team: ExternalDNS merges or picks between the two. An invalid endpoint only affects its own name, but ExternalDNS offers no protection for a name itself. If the teams do not trust each other, consider:

- `external-dns.namespaced: true` with `external-dns.sourceNamespace`, and one release per trusted namespace, each with its own `txtOwnerId` and a separate part of the zone.
- A NetworkPolicy that lets only your monitoring reach ports `7979` and `8080` of the ExternalDNS Pod. The port that accepts changes is on loopback and needs none.
- An admission policy that limits each namespace to its own hostnames. Cover Ingress hosts, Ingress TLS hosts and the `external-dns.alpha.kubernetes.io/hostname` annotation on both kinds.

## Development

Requires Go 1.27.5 or newer, as `go.mod` states. CI builds and tests with the release named by the Dockerfile's builder image, which is the one that ships; `scripts/verify-go-version.sh` checks that it is not older than `go.mod` asks for.

```sh
make build            # build local binary
make test             # unit tests with race detector
make test-coverage    # generate coverage.html
make lint             # vet + gofmt + golangci-lint
make helm-check       # render the wrapper + direct upstream configurations
scripts/smoke-test.sh bin/external-dns-porkbun-webhook   # start it and check its endpoints
make docker           # multi-arch buildx push
```

Tests use an in-memory mock of the Porkbun API; they don't need real credentials.

### Verifying what you run

From `0.9.0`, the image of every released chart has a signed statement that this repository's release workflow built it. The workflow does not publish the chart until it has verified that statement. Check it with the GitHub CLI:

```sh
gh attestation verify --repo mattgmoser/external-dns-porkbun-webhook \
  oci://ghcr.io/mattgmoser/external-dns-porkbun-webhook:0.9.0
```

The chart package is signed with the [key in this repository](charts/external-dns-porkbun-webhook/keys/66B9EDBB9FE0C877.asc), fingerprint `1CD0 80E5 799F 3F24 960E 7919 66B9 EDBB 9FE0 C877`:

```sh
curl -fsSL https://raw.githubusercontent.com/mattgmoser/external-dns-porkbun-webhook/main/charts/external-dns-porkbun-webhook/keys/66B9EDBB9FE0C877.asc \
  | gpg --dearmor > porkbun-chart-key.gpg
helm pull edns-porkbun/external-dns-porkbun-webhook --version 0.9.0 \
  --verify --keyring porkbun-chart-key.gpg
```

### Container vulnerability reports

The release workflow scans the webhook image by immutable digest on every
published architecture. It reports all Trivy findings and rejects any finding
with an available fix, at any severity. The pre-publication binary scan
prevents known findings from consuming an image version; the final digest scan
blocks chart publication and mutable-channel promotion. The latest immutable
release is rescanned daily so newly disclosed findings are not missed. This
project does not maintain a Trivy ignore list.

Artifact Hub calculates the chart's security grade from both runtime images
declared by the chart. In its security report, findings under
`ghcr.io/mattgmoser/external-dns-porkbun-webhook` belong to this project, while
findings under `registry.k8s.io/external-dns/external-dns` belong to the pinned
official ExternalDNS dependency. Both remain visible, and the upstream image is
updated when a tested supported release becomes available. The daily run also
scans the controller image the latest release pins, on every architecture, and
compares it with the newest ExternalDNS release. It fails when that release
scans better, so the pin can move; upstream findings with nothing better to
adopt are listed as warnings in the run summary.

To run the webhook locally against a real Porkbun zone:

```sh
PORKBUN_API_KEY=pk1_... \
PORKBUN_SECRET_API_KEY=sk1_... \
PORKBUN_DOMAIN=example.com \
LOG_LEVEL=debug \
go run ./
```

## Status

Actively maintained. Issues, feature requests, and PRs welcome - see [CONTRIBUTING.md](CONTRIBUTING.md). Security disclosures go to [SECURITY.md](SECURITY.md).

## License

[Apache 2.0](LICENSE).
