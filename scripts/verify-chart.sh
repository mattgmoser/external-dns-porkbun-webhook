#!/usr/bin/env bash
set -euo pipefail

chart_dir=${1:?chart directory is required}
upstream_chart=${2:?upstream chart URL is required}

rendered_wrapper=$(mktemp)
rendered_upstream=$(mktemp)
normalized_wrapper=$(mktemp)
normalized_upstream=$(mktemp)
wrapper_values=$(mktemp)
upstream_values=$(mktemp)
package_dir=$(mktemp -d)

cleanup() {
  rm -f \
    "$rendered_wrapper" \
    "$rendered_upstream" \
    "$normalized_wrapper" \
    "$normalized_upstream" \
    "$wrapper_values" \
    "$upstream_values"
  rm -rf "$package_dir"
}
trap cleanup EXIT

bash scripts/chart-test-values.sh "$chart_dir/values.yaml" > "$wrapper_values"
bash scripts/chart-test-values.sh docs/external-dns-values.yaml > "$upstream_values"

helm lint --strict "$chart_dir" --values "$wrapper_values"
helm template external-dns "$chart_dir" \
  --namespace external-dns \
  --values "$wrapper_values" > "$rendered_wrapper"
helm template external-dns "$upstream_chart" \
  --namespace external-dns \
  --values "$upstream_values" > "$rendered_upstream"

if command -v kubeconform >/dev/null 2>&1; then
  kubeconform_cmd=(kubeconform)
else
  kubeconform_cmd=(go run github.com/yannh/kubeconform/cmd/kubeconform@v0.8.0)
fi
"${kubeconform_cmd[@]}" \
  -strict \
  -summary \
  -kubernetes-version 1.24.0 < "$rendered_wrapper"

# The wrapper must stay a transparent, version-pinned rendering of the
# official chart apart from its release-owned migration marker. Helm source
# comments also differ because one chart is a dependency.
sed '/^# Source: external-dns-porkbun-webhook\/templates\/migration-state.yaml$/,/^---$/d' \
  "$rendered_wrapper" | grep -v '^# Source:' > "$normalized_wrapper"
grep -v '^# Source:' "$rendered_upstream" > "$normalized_upstream"
diff -u "$normalized_upstream" "$normalized_wrapper"

require_literal() {
  if ! grep -Fq -- "$1" "$rendered_wrapper"; then
    echo "missing chart invariant: $1" >&2
    exit 1
  fi
}

require_literal '        - name: external-dns'
require_literal '        - name: webhook'
require_literal '              value: 127.0.0.1:8888'
require_literal '      targetPort: http-webhook'
require_literal '  topology: official-external-dns-same-pod-sidecar'
require_literal 'image: registry.k8s.io/external-dns/external-dns:v0.24.0@sha256:'
require_literal '            - --annotation-prefix=external-dns.alpha.kubernetes.io/'

forbid_literal() {
  if grep -Fq -- "$1" "$rendered_wrapper"; then
    echo "this must not contain '$1':" >&2
    cat "$rendered_wrapper" >&2
    exit 1
  fi
}

if grep -Eq '^[[:space:]]+(port|containerPort):[[:space:]]+8888$' "$rendered_wrapper"; then
  echo 'provider port 8888 must not be exposed by a Service or declared as a public container port' >&2
  exit 1
fi

if [ "$(grep -Fc 'mountPath: /var/run/secrets/kubernetes.io/serviceaccount' "$rendered_wrapper")" -ne 1 ]; then
  echo 'the projected Kubernetes API token must be mounted into exactly one container' >&2
  exit 1
fi

if [ "$(grep -Fc 'automountServiceAccountToken: false' "$rendered_wrapper")" -lt 2 ]; then
  echo 'ServiceAccount and Pod token automounting must both be disabled' >&2
  exit 1
fi

helm package "$chart_dir" --destination "$package_dir" >/dev/null
chart_version=$(awk '$1 == "version:" {print $2; exit}' "$chart_dir/Chart.yaml")
package="$package_dir/external-dns-porkbun-webhook-${chart_version}.tgz"
test -f "$package"
archive_listing=$(tar tzf "$package")
dependency_chart='external-dns-porkbun-webhook/charts/external-dns/Chart.yaml'
grep -Fqx "$dependency_chart" <<< "$archive_listing"
dependency_version=$(tar xOf "$package" "$dependency_chart" | awk '$1 == "version:" {print $2; exit}')
dependency_app_version=$(tar xOf "$package" "$dependency_chart" | awk '$1 == "appVersion:" {print $2; exit}')
test "$dependency_version" = '1.24.0'
test "$dependency_app_version" = '0.24.0'
if grep -Fq 'artifacthub-repo.yml' <<< "$archive_listing"; then
  echo 'Artifact Hub repository metadata belongs beside index.yaml, not inside the chart' >&2
  exit 1
fi

# Rendering the packaged archive proves it is self-contained and does not need
# network access to resolve its pinned dependency at install time.
helm template external-dns "$package" \
  --namespace external-dns \
  --values "$wrapper_values" >/dev/null

# Supplying a fresh values file drops the old chart's keys. This exact upgrade
# shape must still stop instead of silently starting a second controller.
if helm template external-dns "$chart_dir" \
  --namespace external-dns \
  --is-upgrade \
  --values "$wrapper_values" >/dev/null 2>&1; then
  echo 'unacknowledged topology-changing upgrades must be rejected' >&2
  exit 1
fi

# A maintainer who has completed the documented controller handoff must have a
# deliberate escape hatch for an in-place migration.
helm template external-dns "$chart_dir" \
  --namespace external-dns \
  --is-upgrade \
  --values "$wrapper_values" \
  --set migration.acknowledgeControllerReplacement=true >/dev/null

# Helm's --set-string values are non-empty strings and therefore truthy in Go
# templates. Only the exact YAML boolean true may acknowledge this migration.
for string_acknowledgement in false true; do
  if helm template external-dns "$chart_dir" \
    --namespace external-dns \
    --is-upgrade \
    --values "$wrapper_values" \
    --set-string "migration.acknowledgeControllerReplacement=$string_acknowledgement" >/dev/null 2>&1; then
    echo "string migration acknowledgement must be rejected: $string_acknowledgement" >&2
    exit 1
  fi
done

# render VALUES [ARGS...] renders the chart with the CI values, then an overlay
# read from VALUES (use /dev/null for none), then any extra Helm arguments.
render() {
  local overlay=$1
  shift
  helm template external-dns "$chart_dir" \
    --namespace external-dns \
    --values "$wrapper_values" \
    --values "$overlay" \
    "$@"
}

checks=0
# rejects MESSAGE [ARGS...] < overlay: the chart must refuse to render, and must
# say MESSAGE. Checking the text keeps one guard from standing in for another
# that has stopped working.
rejects() {
  local message=$1 output
  shift
  cat > "$package_dir/overlay.yaml"
  checks=$((checks + 1))
  if output="$(render "$package_dir/overlay.yaml" "$@" 2>&1)"; then
    echo "these values must be rejected with '$message':" >&2
    cat "$package_dir/overlay.yaml" >&2
    printf '%s\n' "$*" >&2
    exit 1
  fi
  if ! grep -Fq -- "$message" <<< "$output"; then
    echo "expected the rejection to say '$message', got:" >&2
    printf '%s\n' "$output" >&2
    exit 1
  fi
}

# accepts [ARGS...] < overlay: the chart must render. The output is left in
# $rendered_wrapper.
accepts() {
  cat > "$package_dir/overlay.yaml"
  checks=$((checks + 1))
  if ! render "$package_dir/overlay.yaml" "$@" > "$rendered_wrapper"; then
    echo "these values must be accepted:" >&2
    cat "$package_dir/overlay.yaml" >&2
    exit 1
  fi
}

# Helm prints NOTES.txt only for an install, and Helm 3 does not simulate one
# without a cluster. This copy of the chart renders it as an ordinary template.
notes_chart="$package_dir/notes-chart"
cp -R "$chart_dir" "$notes_chart"
mv "$notes_chart/templates/NOTES.txt" "$notes_chart/NOTES.txt"
cat > "$notes_chart/templates/notes.yaml" << 'YAML'
notes: |
{{ tpl (.Files.Get "NOTES.txt") . | indent 2 }}
YAML

# notes [ARGS...] < overlay: like accepts, but leaves the text of NOTES.txt in
# $rendered_wrapper.
notes() {
  local chart_dir=$notes_chart # which render reads
  accepts --show-only templates/notes.yaml "$@"
}

# Placeholder values must fail before any workload reaches the cluster.
if helm template external-dns "$chart_dir" --namespace external-dns >/dev/null 2>&1; then
  echo 'default placeholder values must not be installable' >&2
  exit 1
fi

# Entries of the default env list, by position.
env='external-dns.provider.webhook.env'
zone="${env}[2].value"
scope="${env}[3].value"
listen="${env}[4].value"
ops="${env}[5].value"
dry_run="${env}[9].value"
none=/dev/null

for value in example.com '' ' '; do
  rejects 'PORKBUN_DOMAIN to the Porkbun apex zone' --set-string "$zone=$value" < "$none"
done
for value in example.com '' '\,' ' \, ' 'ci.example.test\,example.com'; do
  rejects 'DOMAIN_FILTER to the intended webhook scope' --set-string "$scope=$value" < "$none"
done
rejects 'replace example.com' --set-string 'external-dns.domainFilters[0]=example.com' < "$none"
rejects 'must not be empty' --set-string 'external-dns.domainFilters[0]=' < "$none"
rejects 'set external-dns.domainFilters' --set-json 'external-dns.domainFilters=[]' < "$none"
for value in change-me CHANGE-ME ''; do
  rejects 'txtOwnerId to a stable value' --set-string "external-dns.txtOwnerId=$value" < "$none"
done
rejects 'must not contain a comma' --set-string 'external-dns.txtOwnerId=cluster\,west' < "$none"

# One release manages one zone, and both filters have to agree about it.
rejects 'is outside PORKBUN_DOMAIN' --set-string "$scope=ci.example.test\,other.test" < "$none"
rejects 'is outside PORKBUN_DOMAIN' --set-string "$scope=notci.example.test" < "$none"
rejects 'have no name in common' --set-string 'external-dns.domainFilters[0]=other.test' < "$none"
accepts --set-string "$scope=.apps.CI.example.test.\, x.ci.example.test" < "$none"
accepts --set-string "$scope=apps.ci.example.test" --set-string 'external-dns.domainFilters[0]=a.apps.ci.example.test' < "$none"
accepts --set-string "$zone=xn--bcher-kva.example" --set-string "$scope=bücher.example" < "$none"
accepts --set-string "$scope=\$(SCOPE)" < "$none"
# extraArgs.domain-filter adds to domainFilters. One that cannot be read here may
# be the shared name, but says nothing about a scope outside the zone.
for value in '"svc.ci.example.test"' '["other.test", ".SVC.ci.example.test"]' '"{{true}}"' "\"\$(ZONE)\""; do
  accepts --set-string "$scope=svc.ci.example.test" --set-string 'external-dns.domainFilters[0]=apps.ci.example.test' \
    --set-json "external-dns.extraArgs.domain-filter=$value" < "$none"
done
for value in '"other.test"' '["other.test"]' '[]'; do
  rejects 'have no name in common' --set-string "$scope=svc.ci.example.test" --set-string 'external-dns.domainFilters[0]=apps.ci.example.test' \
    --set-json "external-dns.extraArgs.domain-filter=$value" < "$none"
done
rejects 'is outside PORKBUN_DOMAIN' --set-string "$scope=other.test" --set-json "external-dns.extraArgs.domain-filter=\"\$(ZONE)\"" < "$none"
# With a regex of either kind ExternalDNS ignores the literal filters.
for flag in regex-domain-filter regex-domain-exclusion; do
  variable="EXTERNAL_DNS_$(tr a-z- A-Z_ <<< "$flag")"
  accepts --set-string 'external-dns.domainFilters[0]=other.test' --set-string "external-dns.extraArgs.$flag=ci" < "$none"
  accepts --set-string 'external-dns.domainFilters[0]=other.test' --set-json "external-dns.env=[{\"name\":\"$variable\",\"value\":\"ci\"}]" < "$none"
  rejects 'have no name in common' --set-string 'external-dns.domainFilters[0]=other.test' --set-string "external-dns.extraArgs.$flag=" \
    --set-json "external-dns.env=[{\"name\":\"$variable\",\"value\":\"ci\"}]" < "$none"
  rejects 'is outside PORKBUN_DOMAIN' --set-string "$scope=other.test" --set-string "external-dns.extraArgs.$flag=ci" < "$none"
done

# The sidecar and its loopback listener are the security boundary.
for value in aws ' webhook '; do
  rejects 'provider.name must be exactly webhook' --set-string "external-dns.provider.name=$value" < "$none"
done
for value in ':8080' '0.0.0.0:8888' '127.0.0.1:8888 ' ''; do
  rejects 'WEBHOOK_LISTEN must be exactly' --set-string "$listen=$value" < "$none"
done
for value in '127.0.0.1:8080' ':8080 '; do
  rejects 'OPS_LISTEN must be exactly' --set-string "$ops=$value" < "$none"
done
for value in 'http://external-dns-webhook:8888' ' http://127.0.0.1:8888' ''; do
  rejects 'webhook-provider-url must be exactly' --set-string "external-dns.extraArgs.webhook-provider-url=$value" < "$none"
done
rejects 'more than once' \
  --set-string "${env}[10].name=WEBHOOK_LISTEN" --set-string "${env}[10].value=127.0.0.1:8888" < "$none"
rejects 'webhook-provider-url must be exactly' << 'YAML'
external-dns:
  extraArgs: null
YAML
rejects 'must be a map' --set-json 'external-dns.extraArgs=["--webhook-provider-url=http://127.0.0.1:8888"]' < "$none"
# A key that is not a plain flag name still renders as a flag.
for key in 'dry-run ' 'dry-run=true' 'dry-run # off' '--dry-run' 'txt-cache-interval=1h'; do
  rejects 'is not the plain name of a flag' --set-json "external-dns.extraArgs={\"webhook-provider-url\":\"http://127.0.0.1:8888\",\"$key\":null}" < "$none"
done

# ExternalDNS does not start when one of these flags is given twice.
for flag in annotation-prefix interval log-format log-level policy provider registry txt-owner-id txt-prefix txt-suffix; do
  rejects "extraArgs.$flag conflicts with a flag" --set-string "external-dns.extraArgs.$flag=x" < "$none"
done
rejects 'Set external-dns.txtOwnerId instead' --set-string 'external-dns.extraArgs.txt-owner-id=x' < "$none"
# The dependency renders these only when its own value is set.
for pair in annotation-filter=annotationFilter events=triggerLoopOnEvent gateway-listener-sets=enableGatewayListenerSets \
  gateway-namespace=gatewayNamespace label-filter=labelFilter; do
  accepts --set "external-dns.extraArgs.${pair%=*}=true" < "$none"
  own=true
  case $pair in *Filter | *Namespace) own='"a"' ;; esac
  rejects "Set external-dns.${pair#*=} instead" --set "external-dns.extraArgs.${pair%=*}=true" --set-json "external-dns.${pair#*=}=$own" < "$none"
done
accepts --set-string 'external-dns.txtPrefix=' --set-string 'external-dns.extraArgs.txt-suffix=-edns' < "$none"
accepts --set-json 'external-dns.extraArgs.interval=[]' < "$none"
# The others may repeat.
for flag in domain-filter events-emit exclude-domains fqdn-template managed-record-types namespace source; do
  accepts --set-string "external-dns.extraArgs.$flag=x" < "$none"
done

# ExternalDNS ignores its own dry-run flag for webhook providers. A value that
# cannot be read here may turn it on.
for value in true null '"true"' '"1"' '["true"]' '["false", "true"]' "\"\$(DRY)\"" '"{{ true }}"' '["{{ true }}"]'; do
  rejects 'does not stop a webhook provider' --set-json "external-dns.extraArgs.dry-run=$value" < "$none"
done
reference='"valueFrom":{"configMapKeyRef":{"name":"flags","key":"flag"}}'
for value in '"value":"TRUE"' "\"value\":\"\$(DRY)\"" '"value":"{{ true }}"' "$reference"; do
  variable="external-dns.env=[{\"name\":\"EXTERNAL_DNS_DRY_RUN\",$value}]"
  rejects 'does not stop a webhook provider' --set-json "$variable" < "$none"
  accepts --set-json "$variable" --set-string "$dry_run=true" < "$none"
done
for value in '"value":"false"' '"value":""'; do
  accepts --set-json "external-dns.env=[{\"name\":\"EXTERNAL_DNS_DRY_RUN\",$value}]" < "$none"
done
accepts --set-json 'external-dns.extraArgs.dry-run=false' < "$none"
# An empty list is off, because it renders no flag at all.
accepts --set-json 'external-dns.extraArgs.dry-run=[]' < "$none"
forbid_literal '--dry-run'
# Any other value renders as --dry-run=<value>, which ExternalDNS does not parse.
for value in '["false"]' '["true"]' '"false"' '"true"'; do
  rejects 'dry-run must be true or false without quotes' --set-json "external-dns.extraArgs.dry-run=$value" --set-string "$dry_run=true" < "$none"
done
# A flag wins over the variable of the same name.
variable='external-dns.env=[{"name":"EXTERNAL_DNS_DRY_RUN","value":"true"}]'
accepts --set-json "$variable" --set-json 'external-dns.extraArgs.dry-run=false' < "$none"
rejects 'does not stop a webhook provider' --set-json "$variable" --set-json 'external-dns.extraArgs.dry-run=[]' < "$none"
rejects 'does not stop a webhook provider' --set-json 'external-dns.env=[{"name":"EXTERNAL_DNS_DRY_RUN","value":"false"}]' \
  --set-json 'external-dns.extraArgs.dry-run=null' < "$none"
accepts --set-json 'external-dns.env=[{"name":"DRY_RUN","value":"true"}]' < "$none"
# The webhook must understand its own setting. It does not start with t or y.
for value in 1 true YES on; do
  accepts --set-json 'external-dns.extraArgs.dry-run=true' --set-string "$dry_run=$value" < "$none"
done
for value in t y false ''; do
  rejects 'does not stop a webhook provider' --set-json 'external-dns.extraArgs.dry-run=true' --set-string "$dry_run=$value" < "$none"
done

# Helm replaces lists. An override that drops a default entry must say so.
rejects 'env must contain PORKBUN_API_KEY' << 'YAML'
external-dns:
  provider:
    webhook:
      env:
        - name: DRY_RUN
          value: "true"
YAML
rejects 'no Kubernetes API token' << 'YAML'
external-dns:
  extraVolumes:
    - name: ca
      configMap:
        name: ca
  extraVolumeMounts:
    - name: ca
      mountPath: /etc/ssl/certs/extra.pem
YAML
# Kubernetes accepts only strings here, and its own message names no variable.
for value in true 10; do
  rejects 'DRY_RUN must be a string' --set-json "$dry_run=$value" < "$none"
done
# An empty path is no kubeconfig.
rejects 'no Kubernetes API token' --set-json 'external-dns.extraVolumes=[]' --set-json 'external-dns.env=[{"name":"KUBECONFIG","value":""}]' < "$none"
accepts --set-json 'external-dns.extraVolumes=[]' --set-json 'external-dns.extraVolumeMounts=[]' \
  --set-json 'external-dns.env=[{"name":"KUBECONFIG","value":"/etc/kube/config"}]' < "$none"
# The mount alone is not enough: without its volume the Pod is not valid.
for value in '[]' '[{"name":"ca","configMap":{"name":"ca"}}]'; do
  rejects 'no Kubernetes API token' --set-json "external-dns.extraVolumes=$value" < "$none"
done
accepts << 'YAML'
external-dns:
  extraVolumes:
    - name: token
      projected: { sources: [{ serviceAccountToken: { path: token } }] }
  extraVolumeMounts:
    - name: token
      mountPath: /var/run/secrets/kubernetes.io/serviceaccount
YAML
accepts << 'YAML'
external-dns:
  automountServiceAccountToken: true
  extraVolumes: []
  extraVolumeMounts: []
YAML
# The chart's serviceAccount setting only applies to an account that it creates.
accepts << 'YAML'
external-dns:
  automountServiceAccountToken: null
  serviceAccount: { create: false, name: existing }
  extraVolumes: []
  extraVolumeMounts: []
YAML
rejects 'would have no Kubernetes API token' << 'YAML'
external-dns:
  automountServiceAccountToken: null
  extraVolumes: []
  extraVolumeMounts: []
YAML
rejects 'would have no Kubernetes API token' << 'YAML'
external-dns:
  serviceAccount: { create: false, name: existing }
  extraVolumes: []
  extraVolumeMounts: []
YAML
# A complete short list works. The listeners default to the same addresses.
accepts << 'YAML'
external-dns:
  provider:
    webhook:
      env:
        - name: PORKBUN_API_KEY
          valueFrom: { secretKeyRef: { name: creds, key: api } }
        - name: PORKBUN_SECRET_API_KEY
          valueFrom: { secretKeyRef: { name: creds, key: secret } }
        - name: PORKBUN_DOMAIN
          valueFrom: { configMapKeyRef: { name: dns, key: zone } }
        - name: DOMAIN_FILTER
          value: apps.ci.example.test
YAML

# Ownership settings that make ExternalDNS lose track of its records.
for value in '' '*' bad.label -bad WILD ' _wildcard'; do
  rejects 'must be one valid 1-63 character DNS label in lowercase' \
    --set-string "external-dns.extraArgs.txt-wildcard-replacement=$value" < "$none"
done
for value in true false 1; do
  rejects 'txt-wildcard-replacement must be a string' --set-json "external-dns.extraArgs.txt-wildcard-replacement=$value" < "$none"
done
accepts --set-json 'external-dns.extraArgs.txt-wildcard-replacement="true"' < "$none"
require_literal '            - "--txt-wildcard-replacement=true"'
# The registry cache can cost a record its ownership record.
for value in '"1h"' '"0h1s"' 60 '["0s", "1m"]' "\"\$(CACHE)\"" '"{{ 0 }}"'; do
  rejects 'remove external-dns.extraArgs.txt-cache-interval' --set-json "external-dns.extraArgs.txt-cache-interval=$value" < "$none"
done
accepts --set-json 'external-dns.extraArgs.txt-cache-interval="1h"' --set external-dns.registry=noop < "$none"
for value in 0 '"0"' '"0s"' '"0m"' '"-0h0.0s"' '["0s"]' '[]'; do
  accepts --set-json "external-dns.extraArgs.txt-cache-interval=$value" < "$none"
done
for value in '"value":"1h"' "$reference"; do
  rejects 'remove external-dns.extraArgs.txt-cache-interval' \
    --set-json "external-dns.env=[{\"name\":\"EXTERNAL_DNS_TXT_CACHE_INTERVAL\",$value}]" < "$none"
done
for value in '"value":"0s"' '"value":""'; do
  accepts --set-json "external-dns.env=[{\"name\":\"EXTERNAL_DNS_TXT_CACHE_INTERVAL\",$value}]" < "$none"
done
variable='external-dns.env=[{"name":"EXTERNAL_DNS_TXT_CACHE_INTERVAL","value":"20m"}]'
accepts --set-json "$variable" --set-json 'external-dns.extraArgs.txt-cache-interval="0s"' < "$none"
rejects 'remove external-dns.extraArgs.txt-cache-interval' --set-json "$variable" --set-json 'external-dns.extraArgs.txt-cache-interval=[]' < "$none"
for value in true false null; do
  rejects 'txt-cache-interval needs a duration' --set-json "external-dns.extraArgs.txt-cache-interval=$value" --set external-dns.registry=noop < "$none"
done
# Without a registry nobody reads the owner back.
accepts --set-string 'external-dns.txtOwnerId=api\,us' --set external-dns.registry=noop < "$none"
rejects 'deletes every record in scope' --set external-dns.registry=noop --set external-dns.policy=sync < "$none"
accepts --set external-dns.registry=noop --set external-dns.policy=upsert-only < "$none"
accepts --set external-dns.policy=sync < "$none"
# The dependency's schema covers the policy, so no guard of ours has to.
for value in '' ' sync' delete-everything; do
  rejects "/policy': value must be one of" --set-string "external-dns.policy=$value" < "$none"
done
# The dependency renders these values without quotes, so YAML can change them.
rejects 'txtOwnerId "team #1" would reach the controller as "team"' --set-string 'external-dns.txtOwnerId=team #1' < "$none"
rejects 'txtOwnerId "team-west " would reach the controller as "team-west"' --set-string 'external-dns.txtOwnerId=team-west ' < "$none"
for value in 'team: west' 'team:' 'a: b: c' $'team\nwest'; do
  rejects 'would not reach the controller, because' --set-string "external-dns.txtOwnerId=$value" < "$none"
done
rejects 'txtPrefix "edns #1." would reach the controller as "edns"' --set-string 'external-dns.txtPrefix=edns #1.' < "$none"
rejects 'txtSuffix "-edns #1" would reach the controller as "-edns"' \
  --set-string 'external-dns.txtPrefix=' --set-string 'external-dns.txtSuffix=-edns #1' < "$none"
rejects 'domainFilters "b.ci.example.test #b" would reach the controller as "b.ci.example.test"' \
  --set-string 'external-dns.domainFilters[1]=b.ci.example.test #b' < "$none"
# ExternalDNS trims domain filters, so spaces around them do no harm.
accepts --set-string 'external-dns.domainFilters[1]= b.ci.example.test ' < "$none"
# A leading space does arrive, and is part of the owner in existing records.
for value in ' team-west' 'team#1:west' '"team" 1'; do
  accepts --set-string "external-dns.txtOwnerId=$value" < "$none"
  require_literal "            - --txt-owner-id=$value"
done
# A prefix or suffix becomes part of a DNS name, which does not keep the space.
for value in ' edns.' 'edns. '; do
  rejects 'does not recognise its own ownership records' --set-string "external-dns.txtPrefix=$value" < "$none"
done
for value in ' -edns' '-edns '; do
  rejects 'does not recognise its own ownership records' \
    --set-string 'external-dns.txtPrefix=' --set-string "external-dns.txtSuffix=$value" < "$none"
done

# The annotation prefix decides which annotations ExternalDNS honours. An unset
# or unrecognised value must never reach a cluster.
rejects 'set external-dns.annotationPrefix explicitly' --set-string 'external-dns.annotationPrefix=' < "$none"
rejects 'must end with /' --set-string 'external-dns.annotationPrefix=external-dns.alpha.kubernetes.io' < "$none"
rejects 'has surrounding whitespace' --set-string 'external-dns.annotationPrefix= external-dns.alpha.kubernetes.io/' < "$none"
rejects 'would reach the controller as "external-dns.alpha.kubernetes.io/"' --set-string 'external-dns.annotationPrefix=external-dns.alpha.kubernetes.io/ ' < "$none"
rejects 'must be a DNS subdomain' --set-string 'external-dns.annotationPrefix=Not A Prefix/' < "$none"
# A valid custom prefix must remain usable. Forcing a split-horizon release onto
# one of the upstream spellings would hide its annotations and cause deletions.
accepts --set-string 'external-dns.annotationPrefix=internal.example.com/' < "$none"
# The documented way to move to the new prefix without losing records.
accepts --set-string 'external-dns.annotationPrefix=external-dns.kubernetes.io/' \
  --set 'external-dns.extraArgs.enable-legacy-annotation-prefix=true' < "$none"
require_literal '            - --enable-legacy-annotation-prefix'
# With the old prefix still set, ExternalDNS refuses to start.
for value in true null; do
  rejects 'does not start with enable-legacy-annotation-prefix' --set-json "external-dns.extraArgs.enable-legacy-annotation-prefix=$value" < "$none"
done
rejects 'does not start with enable-legacy-annotation-prefix' \
  --set-json 'external-dns.env=[{"name":"EXTERNAL_DNS_ENABLE_LEGACY_ANNOTATION_PREFIX","value":"true"}]' < "$none"
accepts --set-json 'external-dns.extraArgs.enable-legacy-annotation-prefix=false' < "$none"

# Older controller tags carry fixable findings, and the dependency chart falls
# back to its floating appVersion tag when this one is empty, so any override
# that unpins the controller must fail rather than silently change it. A
# floating tag is rejected even for the pinned release, because only the digest
# makes the published runtime immutable. With a digest, any mirror will do.
for value in '' v0.21.0 v0.22.0 v0.23.0 v0.24.0 latest; do
  rejects 'must pin the ExternalDNS controller to an exact digest' --set-string "external-dns.image.tag=$value" < "$none"
done
rejects 'image.repository must not be empty' --set-string 'external-dns.image.repository=' < "$none"
accepts --set-string 'external-dns.image.repository=harbor.example.test/mirror/external-dns' < "$none"
require_literal 'image: harbor.example.test/mirror/external-dns:v0.24.0@sha256:'

# The notes name every image that is not the one this chart was released with. The
# first check fails when a new controller tag in values.yaml is not in NOTES.txt.
other_digest="sha256:$(printf '0%.0s' {1..64})"
notes < "$none"
forbid_literal 'WARNING:'
forbid_literal 'NOTE:'
notes --set-string "external-dns.image.tag=v0.24.0@$other_digest" < "$none"
require_literal 'WARNING: your values pin other images'
notes --set-string 'external-dns.provider.webhook.image.tag=0.8.0' < "$none"
require_literal 'WARNING: your values pin other images'
notes --set-string 'external-dns.image.repository=harbor.example.test/mirror/external-dns' \
  --set-string 'external-dns.provider.webhook.image.repository=harbor.example.test/mirror/webhook' < "$none"
forbid_literal 'WARNING:'
# The chart knows the webhook by its version alone, so it cannot judge a digest.
notes --set-string "external-dns.provider.webhook.image.tag=$chart_version@$other_digest" < "$none"
forbid_literal 'WARNING:'

# The first label of an ownership record has 63 characters for the host name, the
# record type and the parts of the prefix and suffix next to it.
bare='NOTE: with this txtPrefix or txtSuffix, the ownership record of a bare domain'
notes --set-string 'external-dns.txtPrefix=test-%{RECORD_TYPE}.' < "$none"
forbid_literal 'NOTE:'
for pair in external-dns-=44 edns.=57 =57 'edns-%{record_type}-=52' '%{RECORD_TYPE}.edns-=58'; do
  notes --set-string "external-dns.txtPrefix=${pair%=*}" < "$none"
  require_literal "$bare"
  require_literal "${pair##*=} characters can end up without an ownership record"
done
for pair in -edns=52 '-%{record_type}-edns.x=52' '-edns.%{record_type}=58'; do
  notes --set-string 'external-dns.txtPrefix=' --set-string "external-dns.txtSuffix=${pair%=*}" < "$none"
  require_literal "${pair##*=} characters can end up without an ownership record"
done

# The ownership record of an AAAA reads as that of an A when nothing, or only the
# letter a, is between the record type and the host name. Any other text is safe.
ambiguous='NOTE: this txtPrefix or txtSuffix has no -, . or _ between'
for value in 'dns-%{record_type}' 'dns-%{record_type}a' 'dns-%{record_type}A' '%{record_type}'; do
  notes --set-string "external-dns.txtPrefix=$value" < "$none"
  require_literal "$ambiguous"
done
for value in '%{record_type}-dns' 'a%{record_type}-dns' 'A%{record_type}-dns' '%{record_type}'; do
  notes --set-string 'external-dns.txtPrefix=' --set-string "external-dns.txtSuffix=$value" < "$none"
  require_literal "$ambiguous"
  require_literal 'wwwaaa'
done
for value in '%{record_type}dns' 'dns-%{record_type}-' '%{record_type}_' '%{record_type}-a' edns. ''; do
  notes --set-string "external-dns.txtPrefix=$value" < "$none"
  forbid_literal "$ambiguous"
done
for value in 'dns%{record_type}' '-%{record_type}-dns' 'a-%{record_type}' -edns; do
  notes --set-string 'external-dns.txtPrefix=' --set-string "external-dns.txtSuffix=$value" < "$none"
  forbid_literal "$ambiguous"
done

# A setting outside external-dns would be ignored without a message.
rejects 'txtPrefix' --set-string 'txtPrefix=edns.' < "$none"
accepts --set-json 'x-common={"a":1}' --set-json 'global={}' < "$none"

echo "chart guards: $checks configurations behaved as expected"
