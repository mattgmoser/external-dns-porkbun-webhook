# Contributing

Thanks for your interest! This is a small but actively-maintained project, and contributions are welcome.

## Reporting bugs

Open an [issue](https://github.com/mattgmoser/external-dns-porkbun-webhook/issues) using the **Bug report** template. Include:
- What you tried (the Helm values, env vars, manifests, exact commands)
- What happened (logs, especially webhook + external-dns logs)
- What you expected
- Webhook version (`docker image inspect ghcr.io/mattgmoser/external-dns-porkbun-webhook | grep -i version`) and External-DNS version
- Kubernetes flavor + version (`kubectl version`)

If you can reproduce in [DRY_RUN mode](README.md#configuration), please include those logs - they're the most useful diagnostic.

## Asking for features

Feature requests via the **Feature request** issue template. Be specific about the use case - "X would be useful" beats "support X" every time. PRs always welcome.

## Submitting changes

1. Fork the repo and create a feature branch
2. `make lint test helm-check` should pass (lint uses golangci-lint v2)
3. Add tests for behavior changes - `provider/provider_test.go` has an in-memory mock of the Porkbun API, and `provider/isolation_test.go` runs whole reconciliations with ExternalDNS's real planner and TXT registry against it, so tests don't need real credentials. If you change how the provider reads or writes records, also [let the simulation play](#simulating-failures) for a few minutes
4. Open a PR against `main`. CI runs `vet`, `gofmt`, golangci-lint v2 and the race-enabled test suite, starts the binary and the container image, and renders both the supported wrapper chart and the direct upstream sidecar values.

## Simulating failures

Most bugs in this provider are about what happens after a request has failed: which records are ours, and which still have an ownership record. `provider/simulation_test.go` looks for them by playing random histories. In each, clusters change what they want, requests fail, get lost or take effect late, Pods stop, and people edit the zone. At the end it checks that every name is as wanted, that every record has its ownership record, and that nobody else's record was touched. It uses this provider, the real Porkbun client and ExternalDNS's own planner and TXT registry on a fake clock, and never the network.

`go test` plays the same few histories of each kind every time, and a workflow plays new ones every night. To do that yourself:

```sh
go test ./provider -run TestSimulation -v -sim.seconds 60 -sim.from $RANDOM
```

If a history ends wrong, the test prints the smallest version of it that still does, and the command that plays the original again with its full log:

```sh
go test ./provider -run 'TestSimulation/^people$' -sim.seed 4711 -v
```

A few outcomes are accepted, because no client could do better or because the README describes them. Each has its reason beside the rule; search for `Accepted` in `provider/simulation_*_test.go`. If you learn something about Porkbun that its documentation does not say, teach it to `simZone.refusal` first and see what breaks.

## Coding style

- `gofmt` enforced
- Public APIs need doc comments
- Logging via `github.com/sirupsen/logrus` with structured fields, not string concatenation
- New environment variables documented in [README.md](README.md) AND [main.go](main.go) header
- Don't add dependencies casually; prefer the standard library

## Running locally against real Porkbun

```sh
export PORKBUN_API_KEY=pk1_...
export PORKBUN_SECRET_API_KEY=sk1_...
export PORKBUN_DOMAIN=example.com
export DRY_RUN=true             # safe - won't apply changes
export LOG_LEVEL=debug
go run ./
```

Then in another terminal:

```sh
curl http://localhost:8080/healthz
curl http://localhost:8080/readyz   # validates credentials and configured-zone access
curl -H "Content-Type: application/external.dns.webhook+json;version=1" http://localhost:8888/records
```

## Releasing

Maintainers tag a SemVer release (`vX.Y.Z`) on `main`. The `release.yaml` workflow:
1. Re-runs tests and Helm verification as a publication gate
2. Builds, attests, starts and scans a multi-arch image at `ghcr.io/mattgmoser/external-dns-porkbun-webhook`, and verifies the attestation
3. Releases the signed same-Pod wrapper chart from `charts/external-dns-porkbun-webhook` to GitHub Pages

A push to `main` runs the image steps for a `sha-*` candidate as well. Tag only when that run is green: a published version can never be replaced.

If a release run fails, use **Re-run failed jobs**, not **Re-run all jobs**. A full rerun finds the image already published, does not build it again and therefore cannot attest it. If the image has no attestation by then, that version is lost, and the next patch version is the only way out.

Run `scripts/bump-version.sh X.Y.Z` to move the chart's `version` and `appVersion`, the webhook image tags in both chart/default values files, the Artifact Hub image annotation, the version-pinned README commands and links, and CI's link-check exclusion together. Commit your other changes to those files first: it changes nothing if an expected reference is missing, restores the files from git if a write fails, and lists any other mention of the old version for review. Then add the `## X.Y.Z` changelog section. The workflow rejects a `vX.Y.Z` tag unless every release version agrees.

To move to a new official ExternalDNS chart, change the version in `Chart.yaml`, `Chart.lock` and the Makefile together with `EXTERNAL_DNS_CHART_SHA256`, and the places CI names when they disagree. Review the archive that hash belongs to: the release signs it as part of this chart. `templates/NOTES.txt` repeats the controller image tag from `values.yaml`, and CI fails when the two differ.

## Project structure

```
.
├── main.go                  # CLI entry; env-based config
├── porkbun/                 # Thin Porkbun JSON API client
├── provider/                # External-DNS Provider implementation
├── webhook/                 # HTTP server + webhook protocol + metrics
├── charts/                  # Helm chart
├── .github/workflows/       # CI and release
└── docs/                    # Architecture, reference
```

## Code of Conduct

This project follows the [Contributor Covenant](CODE_OF_CONDUCT.md). Be kind. Disagreements are fine; personal attacks are not.
