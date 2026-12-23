# external-dns-porkbun-webhook

This chart installs the official ExternalDNS chart with the Porkbun provider as
a same-Pod webhook sidecar. The provider protocol has no authentication, so its
mutation API binds only to `127.0.0.1:8888`. The Service exposes the separate
`:8080` health and metrics endpoint, not the provider API.

Chart `0.4.0` replaces the unsupported standalone topology from earlier
releases; `0.3.0` is explicitly marked deprecated. It depends on ExternalDNS
chart `1.24.0`, running the ExternalDNS `0.24.0` controller image pinned by
digest.

## Prerequisites

- Kubernetes 1.24+
- Helm 3.8+
- A Porkbun domain with API access enabled
- An existing Secret containing `PORKBUN_API_KEY` and
  `PORKBUN_SECRET_API_KEY`

Use a dedicated Porkbun key. Limit its permissions to DNS (reading is always
included) and its domains to the managed one; without the first restriction a
leaked key can also change nameservers and spend account credit. If the cluster
has a stable egress address, restrict the key to that IP as well.

## Install

```sh
kubectl create namespace external-dns --dry-run=client -o yaml | kubectl apply -f -
kubectl -n external-dns create secret generic porkbun-creds \
  --from-literal=PORKBUN_API_KEY="$YOUR_API_KEY" \
  --from-literal=PORKBUN_SECRET_API_KEY="$YOUR_SECRET_API_KEY" \
  --dry-run=client -o yaml | kubectl apply -f -

helm repo add edns-porkbun https://mattgmoser.github.io/external-dns-porkbun-webhook
helm repo update
```

Put only your own settings in `external-dns-porkbun-values.yaml`. The chart
supplies the rest, including both image versions, so an upgrade moves them:

```yaml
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

- `PORKBUN_DOMAIN` is the Porkbun zone; `DOMAIN_FILTER` and `domainFilters` name
  what to manage inside it. One release manages one zone.
- `txtOwnerId` must be stable and unique per cluster.
- Change `txtPrefix` only if the zone already has ExternalDNS ownership records
  with another prefix, or to `""` if it has them without one. The default's
  record-type template and trailing dot keep the ownership record of the bare
  domain inside the zone.
- `extraArgs.txt-wildcard-replacement` (`_wildcard`) must not be a real first
  label in the zone. Never change established registry settings without a planned
  migration.

Then install:

```sh
helm upgrade --install external-dns \
  edns-porkbun/external-dns-porkbun-webhook \
  --version 0.9.0 \
  --namespace external-dns \
  --values external-dns-porkbun-values.yaml
```

The default policy is `upsert-only`. Before you choose `sync`, which also deletes
records no longer desired by Kubernetes, rehearse it by adding `DRY_RUN` with the
value `"true"` to the `env` list. ExternalDNS's own `--dry-run` flag does **not**
stop a webhook provider from writing, and the chart refuses it on its own. Also
consider `MAX_DELETES`, the most names one reconciliation may delete.

## Values

All provider and controller settings are nested under `external-dns` and are
passed to the upstream chart. Anything beside it is refused, because it would be
ignored. Run
`helm show values edns-porkbun/external-dns-porkbun-webhook --version 0.9.0` for
this chart's immutable defaults. The dependency's exact
[`external-dns` values](https://raw.githubusercontent.com/kubernetes-sigs/external-dns/external-dns-helm-chart-1.24.0/charts/external-dns/values.yaml)
are also version-pinned.

The supplied values isolate the Kubernetes API token to the ExternalDNS
container. The webhook does not receive that token. Credential Secrets are not
created by this chart and are never deleted with the release.

## Upgrading

A values file that holds only your own settings needs no change for a new
version. If yours was exported from the chart, as earlier instructions said,
delete `external-dns.image` and `external-dns.provider.webhook.image` from it;
otherwise the upgrade keeps running the old images. The notes Helm prints after
an upgrade list the running images and warn when they are not the ones the chart
was released with.

Preview with `helm upgrade --dry-run=server`, and never use `--reuse-values`.
Version-specific notes are in the
[project README](https://github.com/mattgmoser/external-dns-porkbun-webhook#upgrading).

## TXT representation

Porkbun stores TXT content as one unquoted string. The webhook removes one
matching outer pair of double quotes from ExternalDNS input. Common SPF, DKIM,
and verification values work, but multi-string segment boundaries are not
preserved as distinct segments and escaped embedded quotes may be normalized.
Verify records that rely on those presentation details after reconciliation.

## Migrating from chart 0.3.0 or earlier

Older charts installed only the webhook and expected a separately managed
ExternalDNS controller. Do not point the generic install command at that old
release. First record the controller's `txtOwnerId`, `txtPrefix`,
`txt-wildcard-replacement`, domain filters, and policy. If it has no prefix,
write `txtPrefix: ""`; leaving the line out would apply this chart's default.

If the old chart created credentials from inline `porkbun.apiKey` values,
create an independently managed Secret under a different name before
uninstalling or upgrading it, preferably with a rotated key, and point the new
values at that name. Reusing the legacy Secret name does not protect it: either
operation removes that chart-owned Secret from the release. If it used
`porkbun.existingSecret`, verify the Secret remains present and is not owned by
the legacy Helm release.

Then choose one path:

- Keep an ExternalDNS release already managed through the official chart, add
  this project's
  [version-pinned sidecar values](https://github.com/mattgmoser/external-dns-porkbun-webhook/blob/v0.9.0/docs/external-dns-values.yaml),
  roll it out, and remove the old standalone webhook release.
- To adopt this wrapper, stop and remove the separately managed controller and
  old webhook release, then install `0.9.0` with the preserved ownership values
  and independent Secret.

Never overlap writable controllers for the same names. As a final guard, the
first in-place upgrade from `0.3.0` or earlier is rejected unless
`migration.acknowledgeControllerReplacement=true` is explicitly set. The
acknowledgement confirms that you completed the handoff; it does not perform
the migration. A fresh `0.4.0` or later install, or an acknowledged migration,
creates a release-owned topology marker, so later routine upgrades do not need
the acknowledgement again.

## Security report scope

Artifact Hub calculates this chart's security grade from both declared runtime
images. Expand the report targets to distinguish this project's
`ghcr.io/mattgmoser/external-dns-porkbun-webhook` image from the official
`registry.k8s.io/external-dns/external-dns` dependency.

The release workflow scans the webhook image by immutable digest on every
published architecture. It reports all Trivy findings and rejects any finding
with an available fix, at any severity. The pre-publication binary scan
prevents known findings from consuming an image version; the final digest scan
blocks chart publication and mutable-channel promotion. The latest immutable
release is rescanned daily so newly disclosed findings are not missed. There is
no Trivy ignore list. Findings in the official ExternalDNS image remain visible
and are addressed by updating the pinned chart and image after a tested
supported release becomes available. The daily rescan also compares the pinned
controller with the newest ExternalDNS release and fails when that release
scans better.

## Operations

```sh
kubectl -n external-dns get pods
kubectl -n external-dns logs deployment/external-dns -c external-dns
kubectl -n external-dns logs deployment/external-dns -c webhook
kubectl -n external-dns rollout restart deployment/external-dns
```

Restart after rotating Porkbun credentials because the webhook reads its
environment at process start.

An endpoint that is invalid, or a record Porkbun refuses, only holds back its own
name. The webhook container's log gives the reason and the
`edns_porkbun_held_names` metric counts such names; alert on it being above zero,
and on ExternalDNS's own `external_dns_controller_consecutive_soft_errors`.

## Uninstall

```sh
helm uninstall external-dns -n external-dns
```

Externally managed credential Secrets remain in place.
