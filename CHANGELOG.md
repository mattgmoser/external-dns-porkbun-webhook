# Changelog

## 0.9.0

One bad record can no longer stop DNS updates for everything else, and a change no longer takes a name offline. The chart also refuses several settings that render but lose records. See [Upgrading to chart 0.9.0](README.md#upgrading-to-chart-090) for the settings it now refuses.

### Fixed: one bad name stopped every name

- An invalid endpoint anywhere in the cluster made the webhook answer 400, on which ExternalDNS exits. One `set-identifier`, `webhook-*` or `record-type` annotation, an `alias` annotation on a load balancer with an IP address, a CNAME with two targets or a malformed hostname therefore put ExternalDNS into a crash loop and stopped updates for every name, and neither container's log said which object was to blame. Anyone allowed to create an Ingress or Service could cause it. Such a name is now held: it stays exactly as it is in Porkbun, everything else is applied, and the log names the Kubernetes object and the reason. ExternalDNS reports a soft error until it is fixed.
- Annotations meant for another provider (`webhook-*`, `record-type`, and `alias` on an address record) are now ignored with a warning. They say nothing about a Porkbun record.
- A record that Porkbun refused stopped the batch, so names after it waited for a lucky ordering, and a refused update kept every new name from being created. The webhook now goes on with the next name. Throttling, outages, timeouts and refused credentials still stop the batch.
- A record in the zone that the provider could not parse, for example one added by hand, stopped all reading and writing. It is now left out with a warning, and only its own name and type are off limits.
- A cluster with more than about 32,000 endpoints, or a single Ingress with a hostname annotation of about 250 KB, exceeded the webhook's 4 MiB request limit, and ExternalDNS exited on the resulting 413. The limit is now 32 MiB for the list of all endpoints, as in ExternalDNS, 4 MiB for the names in this zone, and 8 MiB for the changes to it, about 22,000 new short hostnames. Endpoints outside the zone no longer use memory. A request above a limit gets a status that ExternalDNS retries. When a batch does not fit into one cycle, Kubernetes objects take turns.
- An ownership record that Porkbun refused to delete or to update made every later read fail, and with it every update in the zone, until the Pod was restarted. It now costs only its own name.

### Fixed: a change could take a name offline

- A changed target was deleted before its replacement was created, at least 1.1 seconds later. Resolvers that asked in between could cache the missing name for up to 30 minutes, and if Porkbun refused the new target, the record **and its ownership record** were gone. Records are now rewritten in place, one at a time. A record whose change is refused keeps its old value.
- A change of record type, such as from an IP address to a load balancer hostname, deleted the old record at the start of the batch and created the new one at its end. It is now rewritten in place too.

### Fixed: records without an owner, and owners without a record

- When Porkbun was slow to finish a create, the webhook gave up, removed the ownership record, and the record then appeared without an owner. ExternalDNS never updated or deleted it. The ownership record is now kept, and the name left alone, until the outcome is clear.
- A Pod that stopped in the middle of a deletion could leave an ownership record behind. If someone later created that name by hand, ExternalDNS took it for its own and `policy: sync` deleted it. The webhook now finishes the name it is working on before it exits.
- Before writing, the webhook now compares the zone with what it last told ExternalDNS. If another controller has claimed a name since, or if someone has added or changed a record there, the name is left for the next cycle instead of being deleted or adopted.
- If another cluster had left an ownership record behind, ExternalDNS created its own record at that name without one, and never updated or deleted it. Unless the names are too similar to tell, such a name is now held, and the log says which `TXT` record to delete.
- A name with two ownership values of the same owner lost only one of them when it was deleted. The other claimed whatever was added there later.
- An ordinary TXT value that shared a name with an ownership record and sorted before it hid the owner from ExternalDNS. That still happens with encrypted ownership records, which look like any other text.
- A first sync that did not fit into ExternalDNS's deadline, from about 270 hostnames with this chart, never published any: all ownership records were written first, removed in the next cycle, and written again. Each name is now finished before the next one starts.

### Fixed: other

- After a connection to Porkbun died silently, for example because a router restarted, every retry used the same dead HTTP/2 connection for up to 15 minutes. The client now uses HTTP/1.1, which replaces it on the first retry.
- The webhook ends a batch after `APPLY_TIMEOUT` (default `4m30s`), before ExternalDNS's own deadline. ExternalDNS exits when that expires.
- A write batch of 10 seconds or more made the webhook report itself as not ready.
- `DOMAIN_FILTER` without a usable name, such as `,` or `.`, widened the scope to the whole zone. The webhook now refuses to start, also if only one of several entries names nothing.
- A zone with an internationalized name could not be used with an explicit `DOMAIN_FILTER`.
- The webhook tells Go about the container's memory limit, so that it collects garbage before the kernel ends the process.
- Whitespace around the API keys, such as the newline that `kubectl create secret --from-file` keeps, is removed.
- After a 429 the client waits for the time Porkbun asks for, at most five minutes, before any further request, not only before the retry of the same one.
- A reply from Porkbun without a recognizable status was taken for a refusal. It now counts as no answer. A zone listing without a list of records was taken for an empty zone.

### Added

- `MAX_DELETES` limits how many names one reconciliation may remove, or leave without an address. It is off by default.
- Metrics `edns_porkbun_held_names` and `edns_porkbun_api_requests_total`, and latency buckets up to 300 seconds.
- Porkbun's warnings are logged. The most useful one says that the zone is delegated to other nameservers, so that stored records do not resolve.

### Chart

- Refuse ExternalDNS's `--dry-run` unless the webhook's `DRY_RUN` is on. ExternalDNS ignores the flag for webhook providers: it logs that nothing will be changed and then sends every change, deletes included.
- Refuse the TXT registry's cache (`--txt-cache-interval`), with which ExternalDNS can recreate a record without its ownership record.
- Refuse `registry: noop` with `policy: sync`, filters that name another zone or do not overlap, an `env`, `extraVolumes` or `extraVolumeMounts` override that drops a required entry, a `txtOwnerId` with a comma, and a `txt-wildcard-replacement` that has uppercase letters or is not a string.
- Refuse `extraArgs` with which ExternalDNS does not start: a flag that the official chart already renders, a quoted or listed `dry-run`, and `enable-legacy-annotation-prefix` with the old prefix.
- Refuse an owner, prefix or filter that would reach the controller as another value. The official chart renders them without quotes, so `team #1` and `team #2` both arrived as the owner `team`.
- Accept a mirror as the controller's image repository, `valueFrom` for the zone and its filter, and an `env` list without the listener entries.
- Add a values schema that refuses settings placed beside `external-dns`, where they were ignored.
- The notes after an install or upgrade list the images that are running and warn when the values file pins other ones than the chart was released with. They also warn about a `txtPrefix` or `txtSuffix` with which the ownership record of an `AAAA` record reads as that of an `A` record.

### Documentation

- **The described move to the annotation prefix `external-dns.kubernetes.io/` deleted records under `policy: sync`.** The README now uses `enable-legacy-annotation-prefix`, which does not.
- The quickstart uses a values file with only your own settings, so that upgrades bring new images. It also covers Porkbun's DNS-only key permission and its parking records.
- New sections on alerts, on undoing a bad sync with Porkbun's restore points, on clusters shared by several teams, and on verifying images and charts.
- Correct the claim that every supported record type can be managed with the TXT registry: `CAA`, `SSHFP`, `HTTPS` and `SVCB` are create-only with it.

### Build and release tooling

- Pin every GitHub Action to a commit. Check the bundled ExternalDNS chart against a pinned SHA-256 before it is signed as part of this one; `Chart.lock` does not cover its contents.
- Publish a signed build attestation for every image, build releases without cached layers, and promote exactly the digest that was scanned. The chart is released, and `latest`, `0.9` and `0` move, only after the attestation of that digest has been verified.
- Start the binary and the container image in CI, and scan main-branch candidates. Until now a broken image or a finding in the base image only showed up after a version number was used up.
- CI takes its Go release from the Dockerfile. Dependabot's Go updates changed only that file and therefore always failed CI, which kept a fixable finding in the published image for 30 days.
- Run Trivy `v0.77.0`, Helm `v3.22.2`, golangci-lint `v2.16.0` and chart-releaser `1.10.1` in CI, release and the daily security scan. On the same inputs and vulnerability database, Trivy `v0.77.0` reports exactly what `v0.72.0` did.
- chart-releaser `1.9.0` and later create a GitHub release as a draft, upload its assets and only then publish it. An interrupted upload now leaves a draft with no tag instead of a published release with missing assets. The release workflow's reconcile step finds this release's drafts and, once every other check has passed, deletes them before a rerun. It deletes a draft only if it looks exactly like one that chart-releaser left for this release; any other draft for the tag stops the step without changes. A partial published release is now deleted by its validated ID rather than by tag name.
- Pin chart-releaser's archive SHA-256 in the release workflow instead of trusting `checksums.txt` from the same release, and escape the version in the release workflow's changelog check, which treated `.` as any character.

## 0.8.0

### Security

- Rebuild the webhook on Go `1.27.5`, `golang.org/x/net` `v0.65.0` and a current `gcr.io/distroless/static-debian13:nonroot` digest. This clears the 9 fixable findings the `0.7.2` image now reports on every published architecture. The daily release scan has failed since 2026-11-11, first on CVE-2026-97054 alone (fixed in Go `1.27.4`), and on all 9 since 2026-12-10:
  - Go standard library `1.27.3`: CVE-2026-97054 (MEDIUM); and CVE-2026-97044, CVE-2026-97047, CVE-2026-97048, CVE-2026-97049, CVE-2026-97050 and CVE-2026-97053 (no severity assigned).
  - `golang.org/x/net` `v0.62.0`: CVE-2026-97044 and CVE-2026-97047 (no severity assigned).
- From 2026-11-15, CI's `govulncheck` step failed on GO-2026-6859 (CVE-2026-97054), which it flagged through the webhook's HTTP client and server symbols, and so blocked every dependency update. On Go `1.27.3` it now reports five reachable advisories, in the HTTP, JSON and IDNA code paths. Scanned before tagging, on 2026-12-11 with Trivy 0.72.0, the `0.8.0` image had no findings on any of the three architectures, and `govulncheck` reports none.
- The bundled ExternalDNS controller stays on `v0.24.0`, pinned by the same digest, because it is still the newest upstream release. Its image now reports 17 findings on every architecture. One is HIGH: CVE-2026-78661 in `golang.org/x/net` `v0.61.0`, which had no severity assigned when `0.7.2` shipped. Three are MEDIUM: CVE-2026-97045 (`golang.org/x/net`), CVE-2026-97054 (Go `1.27.3`) and CVE-2026-128085 (`go.opentelemetry.io/otel/trace`). The other 13 have no severity assigned. They are the 8 unrated Go `1.27.3` and `golang.org/x/net` findings listed above; GO-2026-5932 (`golang.org/x/crypto/openpgp`); and four advisories in upstream's Debian 12 base (DLA-4792-1, DLA-4854-1 and DLA-4867-1 for `tzdata`, and DLA-4845-1 for `ca-certificates`). The HIGH finding sets this package's Artifact Hub grade to D until upstream publishes a rebuilt controller. The daily `scan-bundled-controller` job fails as soon as a newer stable release scans better.

### ExternalDNS chart 1.24.0

- Move the dependency to the official ExternalDNS chart `1.24.0`, whose appVersion is `0.24.0`. The rendered `app.kubernetes.io/version` label now matches the running controller. With this chart's defaults the rendered manifests otherwise differ from `0.7.2` only in the webhook image tag and the `helm.sh/chart` label.
- New upstream values, set under `external-dns`: `eventsEmit`, which sets `--events-emit` and, with the chart's RBAC, grants the `events.k8s.io` `create` permission it needs; `fqdnTemplates`, one single-line template per entry; and `hostUsers`.
- Upstream now defaults the webhook container to a restricted security context. This chart already set every one of those fields, so nothing changes.
- The bundled `DNSEndpoint` and `DNSRecord` CRDs now validate objects at admission. Helm creates CRDs only when they are absent and never upgrades them, so clusters that already have them keep their current schema. Where the new schema is installed, a `DNSEndpoint` or `DNSRecord` for `CAA`, `SSHFP`, `HTTPS` or `SVCB` is rejected, because ExternalDNS `v0.24.0` does not know those types. This chart's defaults use neither the `crd` source nor the `crd` registry. Argo CD and other tools that apply the rendered chart do update CRDs, so they install the new schemas on upgrade.

### Dependencies and tooling

- Update `github.com/miekg/dns` to `v1.1.74` (a DNSSEC signature-check fix; the webhook uses the package only to parse, validate and canonicalise `SVCB`, `HTTPS` and `CAA` values, and never calls the changed code) and the other `golang.org/x` modules.
- Run `govulncheck` `v1.11.0` and `azure/setup-helm` `v5.1.0` in CI and release.
- This release supersedes Dependabot PRs #35 to #39. #36 to #39 failed CI because `govulncheck` blocked on Go `1.27.3`. #35 failed `scripts/verify-go-version.sh`, because it moved only the Dockerfile builder to `golang:1.27.4`, and both that tag and its distroless digest are now out of date.

## 0.7.2

### Security

- Rebuild the webhook with `golang.org/x/net` `v0.62.0`. This clears the 2 fixable findings that have failed the daily release scan of the `0.7.1` image on every published architecture since 2026-10-28: CVE-2026-78661 and CVE-2026-97045, neither with a severity assigned. Both are in the module's HTML parser, `golang.org/x/net/html`, which the webhook binary does not link on any published platform. The scanner flags the module version, so a rebuild is still needed to clear them.
- The bundled ExternalDNS controller stays on `v0.24.0`, which is still the newest upstream release. Its image is built with `golang.org/x/net` `v0.61.0`, so it reports the same two findings. It now reports 7 findings on every architecture, none with a severity assigned: those two; GO-2026-5932 (`golang.org/x/crypto/openpgp`), which has no fix; and four advisories in upstream's Debian 12 base that upstream has not picked up: DLA-4792-1, DLA-4854-1 and DLA-4867-1 (`tzdata`) and DLA-4845-1 (`ca-certificates`). This package's Artifact Hub grade therefore stays unrated.

### Build and release tooling

- The daily security workflow now also scans the ExternalDNS controller image that the latest release pins, on every published architecture, and compares it with the newest stable ExternalDNS release. The job fails when that release scans better, judged first by its most severe finding, which sets Artifact Hub's grade, and then by the number of findings with a fix. Its summary gives the digest to pin. Everything else is a warning in the run summary: residual findings with nothing better to adopt, and a newer release whose image is not yet on `registry.k8s.io` or lacks a supported architecture. Dependabot tracks only the official chart dependency, not the controller image, so until now the image was checked by hand. Run against chart `0.6.1`'s `v0.23.0` pin, the check fails and names the `v0.24.0` digest that `0.7.0` adopted.
- Add `scripts/bump-version.sh`, which moves every reference to the current release to a new version in one step: the chart version and `appVersion`, the Artifact Hub image, the webhook image tag in both values files, the version-pinned README commands and links, and CI's link-check exclusion. It changes nothing if an expected reference is missing. It requires those files to be unmodified in git and restores them from git if a write fails. It also lists any other mention of the old version for review, and reminds you to rewrite the Artifact Hub change notes.
- Move the Trivy scan and report check from `scripts/verify-image-vulnerabilities.sh` into `scripts/scan-image.sh`, which the release gate and the controller check now share. The check now accepts `linux/arm64` images that record the default `v8` variant explicitly, as the ExternalDNS image does. The release gate's rule is unchanged: it rejects any finding with a fix.

## 0.7.1

### Fixed

- Keep the case and any final dot of each desired endpoint's `DNSName` in `AdjustEndpoints`. The webhook used to lowercase names and strip a final dot there. ExternalDNS's webhook client stores each endpoint's source objects by name, record type and set identifier, and re-attaches them only to adjusted endpoints with the same values. So a hostname such as `App.example.com` (from a hostname annotation, a `DNSEndpoint` or another source that keeps case), or `app.example.com.` from a `DNSEndpoint`, lost its source object. With `--events-emit`, ExternalDNS then emitted no `RecordReady` or `RecordError` event for it. With the `crd` source, the `v0.24` `DNSEndpoint` status reporter skipped it. DNS records were always written correctly. Names that were already lowercase with no final dot were never affected; that includes every Ingress `spec.rules[].host`, which Kubernetes validates as lowercase. The rewrite dates from `0.3.0`, but had no effect until ExternalDNS `v0.22.0`, bundled since `0.5.0`, began carrying source objects across the webhook.
- Names still reach Porkbun lowercased and without a final dot, because `ApplyChanges` canonicalises every endpoint before writing. ExternalDNS's planner and domain filters ignore ASCII case and a final dot, so a mixed-case name does not cause repeated updates. `AdjustEndpoints` still rewrites two kinds of name, because keeping them would not match the stored record:
  - Surrounding whitespace is trimmed. The domain filter does not ignore it, so without the trim a `DNSEndpoint` named `app.example.com ` would drop out of the plan, and `policy: sync` would delete its record.
  - A non-ASCII name is canonicalised as before. Go lowercases a few such letters, such as `İ`, to ASCII ones, which ExternalDNS's IDNA mapping does not.
- Record types and targets are still canonicalised in `AdjustEndpoints`. So a `DNSEndpoint` with a lowercase `recordType`, which the CRD bundled with chart `1.23.0` still admits, keeps losing its source object.
- Known limitation, from ExternalDNS's TXT registry: it looks up existing ownership TXT records using the desired name's spelling. For a hostname with uppercase letters it therefore misses an ownership TXT already stored for that name in lowercase, in practice an orphan left after its primary record was removed. If the orphan holds exactly the value the registry generates, the provider finds that record and writes nothing new. Otherwise ExternalDNS writes a second ownership TXT beside it, and reads whichever of the two sorts first. Deleting the hostname later then leaves one marker behind. If the marker read first belongs to another owner, the record is left alone, as it would be for a lowercase name. With `--txt-cache-interval`, the registry's cached records also keep the source's spelling, so a delete within the interval makes the same miss. Lowercase ASCII names, with or without a final dot, are matched as before.
- New tests run the provider through the upstream webhook client over HTTP, and through the upstream TXT registry and planner in process.

## 0.7.0

### Security

- Move the bundled ExternalDNS controller to `v0.24.0`, pinned by digest. The `v0.23.0` image is built with Go `1.27.0` and `golang.org/x/net` `v0.59.0`, and now carries 22 fixable findings, 5 of them HIGH. Those 5 set this package's Artifact Hub grade to D. `v0.24.0` is built with Go `1.27.3` and `golang.org/x/net` `v0.61.0` and clears 19 of the 22, including all 5 HIGH findings.
- Four findings remain in the `v0.24.0` image, none with a severity assigned:
  - three in upstream's Debian 12 base, which have Debian fixes upstream has not yet picked up: DLA-4792-1 and DLA-4854-1 (`tzdata`), and DLA-4845-1 (`ca-certificates`);
  - one with no fix: GO-2026-5932 (`golang.org/x/crypto/openpgp`).
- Because none of the four is rated, the grade becomes unrated rather than A. It stays unrated even after upstream rebuilds on a patched base, until the `openpgp` finding is resolved or dropped.
- Rebuild the webhook on Go `1.27.3` and the patched `gcr.io/distroless/static-debian13:nonroot` base. This clears the 2 fixable findings that have failed the daily release scan of the `0.6.1` image on every published architecture since 2026-10-21: CVE-2026-111943 (HIGH, Go standard library) and DSA-6572-1 (`ca-certificates` `20250419`, fixed in `20250419+deb13u1`). Dependabot's base-image PR still pinned the earlier, unpatched distroless digest, so this release pins the current one.

### ExternalDNS v0.24.0

- Update to ExternalDNS `v0.24.0`, still on the official chart `1.23.0`, because no official chart ships it yet. Every argument this chart renders, including a `policy: sync` production configuration, was run through the `v0.24.0` binary before pinning. The webhook provider protocol, the TXT ownership format and the planner's conflict resolution are unchanged.
- ExternalDNS now drops endpoints without targets instead of sending them to the provider (kubernetes-sigs/external-dns#6752). The `ingress` and `service` sources never produce them. With `--source=crd`, a `DNSEndpoint` whose targets are emptied used to stop the controller with `failed to AdjustEndpoints with code 400`, leaving the record in place. Under `policy: sync` it now deletes the record and its ownership TXT.
- The rendered `app.kubernetes.io/version` label still follows the dependency chart and reads `0.23.0`; the running controller is the pinned `v0.24.0` image.

### Build and dependencies

- Build against `sigs.k8s.io/external-dns` `v0.24.0`, which requires Go `1.27.3`. `go mod tidy` drops the now-redundant `toolchain` line, so `go.mod`'s `go` directive selects the release. `scripts/verify-go-version.sh` now follows Go's own rule: the `toolchain` line when there is one, otherwise the `go` directive, which must name an exact patch release. It previously demanded a `toolchain` line, which failed Dependabot's ExternalDNS update.
- Make the `verify-go-version` regression suite self-contained. One case compared the real Dockerfile against a fixture pinned to Go `1.27.2`, so every legitimate Go update failed the suite instead of reaching the version check.
- Require the release's chart values, example values and Artifact Hub image list to name the same controller. Artifact Hub grades the package on the images that list names.

## 0.6.1

### Security

- Rebuild the webhook on Go `1.27.2` and `golang.org/x/net` `v0.60.0`, clearing the 18 fixable findings that have failed the daily release scan of the `0.6.0` image on every published architecture since 2026-10-09:
  - Go standard library `1.27.1`: CVE-2026-78667, CVE-2026-78669 and CVE-2026-97031 (HIGH); CVE-2026-56866, CVE-2026-78663, CVE-2026-94439, CVE-2026-94448 and CVE-2026-97032 (MEDIUM); CVE-2026-56857 (LOW); and CVE-2026-78659, CVE-2026-78660, CVE-2026-94440 and CVE-2026-97030 (no severity assigned).
  - `golang.org/x/net` `v0.59.0`: CVE-2026-78669 (HIGH); CVE-2026-78663 and CVE-2026-97032 (MEDIUM); and CVE-2026-78659 and CVE-2026-78660 (no severity assigned).
- The bundled ExternalDNS `v0.23.0` controller is unchanged. Its image is built with Go `1.27.0` and `golang.org/x/net` `v0.59.0`, so it now reports the same upstream findings as well as DLA-4792-1 (`tzdata`) from its Debian 12 base. No rebuilt official release exists yet: `v0.23.0` is still the newest tag on `registry.k8s.io`. It stays pinned by digest, and it sets this package's Artifact Hub security grade until upstream ships one. Moving back to `v0.22.0` would be worse: it has more findings, and it restores the ownership-record orphaning that `0.6.0` fixed.

### Changed

- Update the official ExternalDNS chart dependency to `1.23.0`. Its templates, default values and schema are identical to `1.22.0`, so rendered manifests change only in their `helm.sh/chart` and `app.kubernetes.io/version` labels. The version label now reports the running `0.23.0` controller rather than `0.22.0`, and neither label is part of the Deployment selector or Pod template, so upgrading does not restart the Pod for this change.
- Pin the distroless runtime base by index digest. It is the same image `0.6.0` was built from, so a local pre-release image scan and the release build cannot pick up different bases.

### Build and dependencies

- Name the Go builder image as a literal tag (`golang:1.27.2-alpine`). Dependabot cannot parse the previous `ARG`-interpolated `FROM`, so it never proposed Go security releases. A new CI check, `scripts/verify-go-version.sh`, requires every `golang` image the Dockerfile builds with (each `FROM` stage, and any image named by `--from`) and the `go.mod` toolchain line to name the same Go release, because CI tests with the latter and the published image is built with the former. It fails closed on Dockerfile forms it cannot verify: unofficial parser directives, image names containing variables, inner quotes or escapes (which BuildKit's shell lexer rewrites), digest-qualified `golang` references (BuildKit resolves the digest even when it names a different release than the tag), and any other mention of `golang` in an instruction.
- Fix the weekly Dependabot Helm job, which has failed since 2026-08-30. It also tried to update the controller image pinned in `values.yaml`, and its request to `registry.k8s.io` fails. It now manages only the chart dependency; the release process sets both image tags.
- Check Go modules and container images every day at 05:00 UTC, ahead of the daily release scan, and include the indirect `golang.org/x/*` modules that are linked into the binary. Dependabot's `daily` interval skips weekends, so this uses a cron schedule. Its default three-day cooldown is waived for `golang.org/x/*` and the base images only, so a security release does not wait out the week; direct dependencies keep it.

## 0.6.0

### Security

- Pin the bundled ExternalDNS controller to `v0.23.0` by digest. The `v0.22.0` image now carries four fixable findings: CVE-2026-84445 (HIGH, `google.golang.org/grpc` `v1.83.1`), CVE-2026-56855 and CVE-2026-78662 (MEDIUM, `golang.org/x/crypto` `v0.55.0`), and DLA-4792-1 (`tzdata`). `v0.23.0` carries only DLA-4792-1, from upstream's own Debian 12 base. Artifact Hub grades this package on both images.
- A values file saved from an earlier release pins the old controller digest, which still passes the chart's digest check. Re-export the values or bump `external-dns.image.tag` as well as the webhook tag when upgrading.

### ExternalDNS v0.23.0

- Update to ExternalDNS `v0.23.0` and the official chart `1.22.0`. The chart renders identically to `1.21.1` for these values apart from its version labels, and every argument it renders, including a `policy: sync` production configuration, was verified against the `v0.23.0` binary before pinning. The webhook provider protocol is unchanged.
- Ownership TXT records are now deleted and replaced using the value stored in the zone (kubernetes-sigs/external-dns#6680). With `v0.22`, an ownership record whose stored value differed from the re-serialized labels was skipped on delete, because the provider matches deletes by value, and duplicated on update. New regression tests seed exactly that record and fail against `v0.22.0`.
- Document the `v0.23.0` changes that reach this chart: the 32 MiB webhook body cap, the `--txt-encrypt-enabled` gzip change under Go 1.27, the new `--enable-legacy-annotation-prefix` migration flag, and the `crd` registry namespace change. None needs a values change with the TXT registry.
- The rendered `app.kubernetes.io/version` label follows the dependency chart's appVersion and reads `0.22.0`; the running controller is the pinned `v0.23.0` image.

### Build and dependencies

- Rebuild the webhook on Go `1.27.1`. The `sigs.k8s.io/external-dns` `v0.23.0` module requires Go `1.27`, which also supersedes the Go `1.26.8` bug-fix release.
- Update `github.com/sirupsen/logrus` to `v1.10.2` (no functional change) and the transitive modules `v0.23.0` requires.
- Update CI to golangci-lint `v2.14.0` (Go `1.27` support arrived in `v2.13.0`) and govulncheck `v1.8.0`.

### Testing

- Re-point the upstream TXT registry integration suite at the `v0.23.0` registry and planner it now exercises.

## 0.5.1

### Security

- Rebuild the webhook image on `gcr.io/distroless/static-debian13:nonroot`, clearing DLA-4792-1 (`tzdata` `2026b-0+deb12u1`, fixed in `2026c-0+deb12u1`), which had blocked the daily release scan of the `0.5.0` image on every published architecture since 2026-09-24. Debian 12 is now in LTS, where this update shipped, and the distroless Debian 12 base had still not picked it up as of 2026-09-26; the Debian 13 base ships `tzdata` `2026c-0+deb13u1` on `linux/amd64`, `linux/arm64`, and `linux/arm/v7`.

### Changed

- The runtime base moves from Debian 12 to Debian 13 distroless static. The webhook is a static `CGO_ENABLED=0` binary, so the base supplies only CA certificates, time-zone data, and the nonroot `65532` user; the binary, chart templates, and bundled ExternalDNS `v0.22.0` controller are unchanged.
- A saved values file pins `external-dns.provider.webhook.image.tag`. Bump it to `0.5.1`, or re-export the chart values, when upgrading; otherwise the release keeps running the `0.5.0` image.

## 0.5.0

### Security

- Rebuild the webhook on Go `1.26.7`, clearing eight fixable HIGH Go standard library findings that had blocked the daily release scan since the `0.4.1` image was published: CVE-2026-33818 (`encoding/asn1`), CVE-2026-39821 (`golang.org/x/net/idna`), CVE-2026-46600 (`golang.org/x/net/dns/dnsmessage`), CVE-2026-56853 (`net/http`), CVE-2026-56858 (`html/template`), CVE-2026-56859 (`encoding/xml`), CVE-2026-56860 (`net/url`), and CVE-2026-56862 (`crypto/tls`). Five of these were reachable from this binary's own call graph according to `govulncheck`.
- Pin the bundled ExternalDNS controller to the patched `v0.22.0` image by digest. The official chart dependency remains `1.21.1`, whose `0.21.0` appVersion image is built with Go `1.26.1` and contributed 55 fixable findings (37 HIGH) to this package's published image set; `v0.22.0` reports none. Every argument this chart renders was verified against the `v0.22.0` binary before pinning.
- Validate `annotationPrefix` and the controller image tag as raw values rather than trimmed ones. The dependency renders both verbatim, so a leading space passed a trimmed allowlist while the controller searched for annotation keys beginning with a space -- every annotation-derived endpoint would leave the desired set and `policy: sync` would delete the records behind them.
- Accept any DNS-subdomain `annotationPrefix`, not only the two upstream spellings. A split-horizon release may legitimately run a custom prefix, and forcing it onto one of ours would hide its annotations and cause exactly the deletion this guard exists to prevent.
- Fail closed when the bundled ExternalDNS controller image is not pinned to an exact digest. The dependency chart's own default is the `0.21.0` image, so a values file that clears or floats `external-dns.image.tag` -- which a coalesced values dump reintroduces as `tag: null` -- would otherwise silently downgrade the controller back to the vulnerable runtime.
- Escape Prometheus label values in the hand-rolled exposition renderer. No value emitted today can break out of its quoted string, because route names are internal constants and `net/http` rejects a non-token request method before a handler runs, but escaping removes the dependency on those invariants.

### ExternalDNS v0.22.0

- Update to ExternalDNS `v0.22.0`. The webhook provider protocol is unchanged (`application/external.dns.webhook+json;version=1`), and the serialised `Endpoint` and `plan.Changes` shapes are wire-compatible with `v0.21`, so this release interoperates with both controller versions.
- Pin `annotationPrefix` to `external-dns.alpha.kubernetes.io/`. ExternalDNS `v0.22.0` changed the default to `external-dns.kubernetes.io/` with no fallback; inheriting that silently would hide already-annotated hostnames from the controller, and under `policy: sync` the planner deletes the records it can no longer see. Migrate annotations first, then set the new prefix deliberately.
- Fail closed at render time when `annotationPrefix` or `policy` is unset, and when `annotationPrefix` is malformed or is not a recognised ExternalDNS prefix. `v0.22.0` made `--policy` required with no default.
- Keep `DNAME`, added to ExternalDNS's supported record types in `v0.22.0`, unmanaged: Porkbun has no `DNAME` record type. ExternalDNS only sends types listed in `--managed-record-types` (default `A`, `AAAA`, `CNAME`), so it is never sent unless an operator opts in, and an opt-in now produces a clear validation error rather than a silent drop.
- Update `github.com/miekg/dns` to `v1.1.73` and `github.com/sirupsen/logrus` to `v1.10.1`, superseding the two dependency updates whose CI runs failed on the Go `1.26.5` toolchain.

### Documentation

- Warn that a saved values file pins the webhook image tag, so re-using it unchanged across an upgrade keeps the old image, and show how to diff a saved copy against the new defaults.
- Warn against `--reuse-values` for this upgrade: it replaces the new chart's defaults with the previous release's values, leaving a release that reports chart `0.5.0` while still running both old images.
- Correct the dry-run instructions to set `DRY_RUN` in a values file, because `--set ...value=true` renders a YAML boolean and Kubernetes requires `EnvVar.value` to be a string.
- Document the two v0.22.0 source migrations this chart cannot guard, `gateway-tlsroute` requiring Gateway API `v1` `TLSRoute` and `ambassador-host` requiring `getambassador.io/v3alpha1`, either of which stops reconciliation silently on older CRDs.

### Testing

- Pin the upstream `DomainFilter` JSON contract with regression tests. The provider's scope guard inspects the filter through its JSON representation because the type's fields are unexported, so a renamed or dropped key would silently stop it rejecting exclusion and regular-expression filters it cannot honour. An upgrade that changes that shape now fails loudly in tests.
- Re-point the upstream TXT registry integration suite at the `v0.22.0` registry and planner it now exercises, confirming the paired ownership layouts this provider depends on are unchanged.

## 0.4.1

### Security and distribution

- Upgrade `golang.org/x/net` to `v0.56.0` for GO-2026-5942 / CVE-2026-46600 and `golang.org/x/text` to `v0.39.0` for GO-2026-5970 / CVE-2026-56852, removing both actionable package-level findings from the `0.4.0` webhook image; `govulncheck` reported no reachable vulnerable call path before the upgrade.
- Add a pre-publication compiled-binary scan, then scan the immutable release image on `linux/amd64`, `linux/arm64`, and `linux/arm/v7` with pinned Trivy `v0.72.0`; report every finding, retain the JSON reports, and block chart publication and mutable-channel promotion for any vulnerability with an available fix at any severity.
- Rescan the latest verified immutable webhook image daily so newly disclosed actionable vulnerabilities surface after release.
- Document that Artifact Hub aggregates the webhook image with the official ExternalDNS runtime image when calculating the chart's security grade, while keeping both images and all residual upstream findings visible.

## 0.4.0

### Helm and security

- Reactivate the Artifact Hub package with a supported chart that wraps the official ExternalDNS `1.21.1` chart and installs the Porkbun provider through its native webhook sidecar integration.
- Keep the unauthenticated provider API on `127.0.0.1:8888` inside the shared Pod and expose only the separate operations endpoint through the Service.
- Explicitly point ExternalDNS at `http://127.0.0.1:8888` so client resolution cannot diverge from the webhook's IPv4 loopback listener.
- Continue projecting Kubernetes API credentials only into the ExternalDNS container, so the webhook sidecar receives no controller token.
- Pin the Deployment strategy to `Recreate` so upgrades do not overlap independently rate-limited webhook sidecars.
- Preserve immutable standalone releases through `0.3.0` as unsupported migration history (`0.3.0` remains explicitly deprecated); document that legacy users must preserve TXT ownership settings and avoid running two writable controllers.
- Require an explicit controller-replacement acknowledgement for the first in-place upgrade from a legacy release, then record the safe topology so routine upgrades after a fresh or acknowledged `0.4.0` install remain repeatable.
- Reject placeholder domains and TXT owner IDs at render time, before an unsafe or nonfunctional workload reaches the cluster.
- Require the webhook provider, supported loopback provider URL, and exact listener split at render time so values overrides cannot remove the Porkbun sidecar or re-expose the unauthenticated mutation endpoint.
- Warn inline-credential users to create a differently named independent Secret before uninstalling or upgrading a legacy release that owns its credential Secret.

### Provider compatibility

- Accept and discard provider metadata that ExternalDNS v0.21 copies onto generated ownership TXT endpoints, while continuing to reject alias metadata on ordinary TXT records.
- Consume the TXT registry's current-endpoint `txt/force-update` control marker instead of rejecting its metadata repair path.
- Use apex-safe `external-dns-%{record_type}.` ownership names plus a stable wildcard replacement for new installs, and test non-apex, apex ALIAS, and wildcard writes through the exact v0.21 TXT registry.
- Write generated ownership TXT records before the records they protect, validate v0.21's paired mutation layouts, and conditionally clean invisible ownership orphans after partial creates, updates, or deletes.
- Reject multi-target CNAME and ALIAS endpoints before any Porkbun write because those record types are single-target by definition.

### Distribution

- Point the README badge at the package's permanent Artifact Hub URL instead of a search view that hid deprecated packages.
- Publish `artifacthub-repo.yml` beside the Helm index with the live repository ID, enabling Artifact Hub publisher verification.
- Replace the stale GitHub Pages landing page with installation instructions for the supported same-Pod chart.
- Declare the upstream chart dependency and both runtime images explicitly in chart metadata.
- Add native Helm dependency updates so Dependabot can track new supported ExternalDNS chart releases.
- Reject a release tag when the wrapper defaults, direct-integration example, or Artifact Hub image metadata do not point at that release's image.
- Accept only stable core-SemVer release tags, keep full-version image tags immutable across workflow retries, and move the `major.minor`, `major`, and `latest` image tags plus GitHub's latest release only after the highest stable release's chart, signature, and published index are verified.
- Bind image metadata and provenance to the exact source repository, revision, and GitHub Actions run; bind the chart-releaser tag to the source commit; and anchor chart provenance verification to the checked-in signing key.
- Safely recreate only validated zero- or one-asset partial chart releases after an interrupted upload, compare regenerated chart contents semantically, and require the published Helm index to match the immutable downloaded release asset's digest and URL.
- Document TXT multi-string segmentation and escaped-quote normalization instead of leaving those representation limits implicit.

## 0.3.0

### Security

- Make the official ExternalDNS v0.21 chart's same-Pod sidecar the canonical deployment. The provider API binds to `127.0.0.1:8888`; only the separate ops endpoint is exposed.
- Project the Kubernetes API token only into the ExternalDNS container, so the webhook sidecar does not inherit controller credentials.
- Deprecate the repository's standalone chart because it exposes an unauthenticated DNS mutation API through a Service. Legacy installs now require `legacyStandalone.acceptRisk=true`.
- Disable ServiceAccount token automounting and overlapping rollouts in the legacy standalone Deployment.
- Move CI and the container build to the security-patched Go 1.26.5 toolchain.
- Upgrade `golang.org/x/net` to v0.55.0, resolving reachable IDNA vulnerability `GO-2026-5026`.

### Reliability

- Update the project to ExternalDNS v0.21.0 and add a wire-level compatibility test that exercises this server through the upstream v0.21 webhook client.
- Attach a unique Porkbun idempotency key to every logical API call and reuse it across retries, preventing duplicate writes when a response is lost after a mutation commits.
- Preserve structured Porkbun error codes, request IDs, retry hints, and retryability; bound each HTTP attempt to 10 seconds and the client to two retries with context-cancellable rate/backoff waits.
- Validate an entire ExternalDNS change set before contacting Porkbun, including exact zone/domain-filter boundaries, record type, target syntax, TTL, and ALIAS representation.
- Normalize an unset ExternalDNS TTL to Porkbun's 600-second minimum, eliminating repeated invalid TTL edits, and handle wildcard owners without repeated IDNA warnings.
- Translate MX/SRV priority fields correctly and round-trip every Porkbun DNS type: A, AAAA, CNAME, ALIAS, TXT, MX, NS, SRV, TLSA, CAA, SSHFP, HTTPS, and SVCB.
- Strictly parse and canonically round-trip CAA, HTTPS, and SVCB presentation data without altering quoted or escaped values; preserve significant TXT boundary whitespace and reject malformed structured records before any write.
- Produce deterministic endpoint ordering, retain duplicate-record drift for the planner, and converge duplicates while preferring a correctly typed/TTL record.
- Start the protocol listener without a blocking provider preflight; background readiness retrieves the configured zone rather than only pinging the account. Validate boolean/cache/logging configuration instead of silently accepting unsafe values.
- Pin and document a tested ExternalDNS v0.21/chart v1.21.1 sidecar configuration, including stable TXT ownership, credential-aware readiness, security contexts, resources, and practical webhook deadlines.
- Validate the legacy chart's domain, credentials, risk acknowledgement, and singleton replica count before rendering.
- Keep legacy listener environment variables and declared container ports in sync.
- Roll legacy Pods when chart-managed inline credentials change.
- Fix ServiceMonitor discovery when the monitor object is placed in a different namespace from the Service.

### Build and release

- Migrate golangci-lint configuration and CI to golangci-lint v2.
- Stop the Makefile from treating lint failures as a missing optional tool.
- Render both the canonical upstream chart configuration and the deprecated standalone chart in CI.
- Scan reachable Go call paths with a pinned `govulncheck` in CI and before publication.
- Gate image publication on tests and chart verification, with job-scoped release permissions.
- Publish `main` and immutable `sha-*` candidate images from the default branch without moving `latest`; stable version tags publish the semver tags and advance `latest`.
- Prevent overlapping main-branch release runs from moving the mutable `main` image tag backwards, and enforce chart/example/changelog version consistency on tags.
- Publish max-mode build provenance and an SBOM alongside each multi-architecture image.
