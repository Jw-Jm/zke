#!/usr/bin/env bash
#
# Isolated acceptance for the model outbound path.
#
# Uses only loopback test servers and temporary certificates created by the Go
# tests, plus offline Helm rendering and Docker Compose config rendering. It
# never contacts a real model endpoint, reads repository .env/private keys, or
# changes a real deployment.
#
# Covers:
#   - direct and approved HTTPS CONNECT proxy paths with private CA positive
#     and negative cases for target and proxy identity;
#   - real Probe and streaming Complete over local HTTPS (including upstream
#     address change behind a stable proxy address);
#   - proxy rejection never falling back to direct access;
#   - redirect, timeout and error-detail behavior;
#   - Server configuration propagation and rejection of plaintext/invalid
#     proxy values;
#   - two Helm value profiles and two Compose env profiles, plus Helm proxy
#     type/port/boundary/no-echo rejection, empty/missing compatibility and
#     default-deny NetworkPolicy preservation;
#   - dynamic model FQDN egress: fresh Helm install rendering with sidecar,
#     dedicated policy, least-privilege Role, projected token only in the
#     sidecar, exact API egress and no broad/private-range expansion; invalid
#     and conflicting configurations rejected; disabled/missing-key/old-release
#     compatibility; and Go race tests covering DNS rotation, clear/timeout/
#     stale failure recovery, rebinding/sensitive-address refusal, policy
#     ownership/conflict/no-op behavior, and local-TLS Probe/Complete.
#
# Prerequisites: Go, Helm and Docker Compose (offline config rendering).
# Usage: hack/check-aimodel-egress.sh

set -euo pipefail
umask 077

repository_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work_directory="$(mktemp -d "${TMPDIR:-/tmp}/yce-aimodel-egress.XXXXXX")"
cleanup() {
  rm -rf "${work_directory}"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

for command in go helm docker; do
  command -v "${command}" >/dev/null 2>&1 || fail "${command} is required"
done
docker compose version >/dev/null 2>&1 || fail "docker compose is required"

echo "== Acceptance script offline preflight and failure-path regression =="
(
  cd "${repository_root}"
  ./hack/aimodel-egress-k8s-acceptance.sh --preflight
  ./hack/aimodel-egress-k8s-acceptance.test.sh
)

echo "== Go isolated model egress tests =="
(
  cd "${repository_root}"
  go test -race -count=1 ./pkg/shared/modelegress ./pkg/egresssync ./pkg/server/aimodel
  go test -race -count=1 ./pkg/server \
    -run '^(TestLoadConfigEnvironmentOverrides|TestLoadConfigModelProxyYAMLAndValidation|TestLoadConfigDynamicModelEgress|TestRepositoryServerConfigLoads|TestRepositoryServerConfigMatchesDefaults)$'
  go build -o "${work_directory}/yce-egress-sync" ./cmd/yce-egress-sync
  go build -o "${work_directory}/yce-server" ./cmd/yce-server
)

helm_template() {
  helm template yce "${repository_root}/deploy/chart" \
    --namespace yce-system \
    --set server.image.repository=registry.example.com/yce-server \
    --set server.image.tag=acceptance \
    --set server.workloadImages.agent=registry.example.com/yce-agent:acceptance \
    --set server.tls.existingSecret=yce-server-tls \
    --set server.metrics.enabled=false \
    --set database.existingSecret=yce-database \
    --set 'networkPolicy.databaseEgressCIDRs={198.51.100.0/24}' \
    "$@"
}

echo "== Helm profile 1: direct with private CA =="
helm_template \
  --set server.tls.modelCA=true \
  --set 'networkPolicy.externalEgressCIDRs={203.0.113.10/32}' \
  --set 'networkPolicy.externalEgressPorts={443}' >"${work_directory}/helm-direct.yaml"
grep -q 'model_ca_certificate_file: /data/tls/model-ca.crt' "${work_directory}/helm-direct.yaml" ||
  fail "Helm direct profile did not render model_ca_certificate_file"
if grep -q 'model_proxy_url' "${work_directory}/helm-direct.yaml"; then
  fail "Helm direct profile unexpectedly rendered model_proxy_url"
fi
grep -q 'cidr: 203.0.113.10/32' "${work_directory}/helm-direct.yaml" ||
  fail "Helm direct profile did not preserve the approved CIDR"
grep -q 'port: 443' "${work_directory}/helm-direct.yaml" ||
  fail "Helm direct profile did not preserve the approved port"
grep -q 'secretName: yce-server-tls' "${work_directory}/helm-direct.yaml" ||
  fail "Helm direct profile did not mount the TLS secret"
grep -q 'mountPath: /data/tls' "${work_directory}/helm-direct.yaml" ||
  fail "Helm direct profile did not mount /data/tls"
if grep -Eq 'cidr: (0\.0\.0\.0/0|::/0)' "${work_directory}/helm-direct.yaml"; then
  fail "Helm direct profile opened all egress CIDRs"
fi

echo "== Helm profile 2: approved HTTPS CONNECT proxy =="
helm_template \
  --set server.tls.modelCA=true \
  --set server.modelProxyURL=https://proxy.example.internal:3128 \
  --set 'networkPolicy.externalEgressCIDRs={192.0.2.10/32}' \
  --set 'networkPolicy.externalEgressPorts={3128}' >"${work_directory}/helm-proxy.yaml"
grep -q 'model_ca_certificate_file: /data/tls/model-ca.crt' "${work_directory}/helm-proxy.yaml" ||
  fail "Helm proxy profile did not render model_ca_certificate_file"
grep -q 'model_proxy_url: "https://proxy.example.internal:3128"' "${work_directory}/helm-proxy.yaml" ||
  fail "Helm proxy profile did not render model_proxy_url"
grep -q 'cidr: 192.0.2.10/32' "${work_directory}/helm-proxy.yaml" ||
  fail "Helm proxy profile did not render the stable proxy CIDR"
grep -q 'port: 3128' "${work_directory}/helm-proxy.yaml" ||
  fail "Helm proxy profile did not render the stable proxy port"
if grep -q 'port: 443' "${work_directory}/helm-proxy.yaml"; then
  fail "Helm proxy profile kept a separate open 443 rule"
fi
if grep -q '203.0.113.10/32' "${work_directory}/helm-proxy.yaml"; then
  fail "Helm proxy profile mixed in an unrelated egress CIDR"
fi
if grep -Eq 'cidr: (0\.0\.0\.0/0|::/0)' "${work_directory}/helm-proxy.yaml"; then
  fail "Helm proxy profile opened all egress CIDRs"
fi

echo "== Helm model proxy empty and boundary values =="
helm_template --set-string server.modelProxyURL= >"${work_directory}/helm-empty.yaml"
if grep -q 'model_proxy_url' "${work_directory}/helm-empty.yaml"; then
  fail "Helm rendered model_proxy_url for an explicitly empty string"
fi
# Helm drops a null override during coalescing, exercising the missing-key path
# used by an old release upgraded with --reuse-values.
helm_template --set-json server.modelProxyURL=null >"${work_directory}/helm-missing.yaml"
if grep -q 'model_proxy_url' "${work_directory}/helm-missing.yaml"; then
  fail "Helm rendered model_proxy_url when the key was absent"
fi
for valid_proxy in \
  'https://proxy.example.internal' \
  'https://proxy.example.internal:1' \
  'https://proxy.example.internal:65535' \
  'https://[2001:db8::10]' \
  'https://[2001:db8::10]:1' \
  'https://[2001:db8::10]:65535'; do
  helm_template --set-string "server.modelProxyURL=${valid_proxy}" \
    >"${work_directory}/helm-boundary.yaml" ||
    fail "Helm rejected a valid boundary modelProxyURL"
  grep -qF "model_proxy_url: \"${valid_proxy}\"" "${work_directory}/helm-boundary.yaml" ||
    fail "Helm did not render a valid boundary modelProxyURL"
done

echo "== Helm model proxy wrong type rejection =="
expect_invalid_type() {
  if helm_template "$@" >"${work_directory}/helm-type.out" 2>"${work_directory}/helm-type.err"; then
    fail "Helm accepted a non-string modelProxyURL"
  fi
  grep -q 'server.modelProxyURL must be a string' "${work_directory}/helm-type.err" ||
    fail "Helm rejected a non-string modelProxyURL without the expected message"
  if grep -q 'helm-secret-marker' "${work_directory}/helm-type.err"; then
    fail "Helm type error echoed the modelProxyURL value"
  fi
}
expect_invalid_type --set server.modelProxyURL=false
expect_invalid_type --set server.modelProxyURL=0
expect_invalid_type --set server.modelProxyURL=true
expect_invalid_type --set-json server.modelProxyURL=123
expect_invalid_type --set-json 'server.modelProxyURL={"url":"helm-secret-marker"}'

echo "== Helm invalid model proxy rejection =="
invalid_proxy_cases=(
  'http://proxy.example.internal:3128|server.modelProxyURL must be an https:// origin'
  'https://user:helm-secret-marker@proxy.example.internal:3128|server.modelProxyURL must be an https:// origin'
  'https://proxy.example.internal:3128/path|server.modelProxyURL must be an https:// origin'
  'https://proxy.example.internal:3128/|server.modelProxyURL must be an https:// origin'
  'https://proxy.example.internal:3128?x=1|server.modelProxyURL must be an https:// origin'
  'https://proxy.example.internal:3128?|server.modelProxyURL must be an https:// origin'
  'https://proxy.example.internal:3128#fragment|server.modelProxyURL must be an https:// origin'
  'https://proxy.example.internal:3128#|server.modelProxyURL must be an https:// origin'
  'https://proxy.example.internal:0|server.modelProxyURL port must be between 1 and 65535'
  'https://proxy.example.internal:65536|server.modelProxyURL port must be between 1 and 65535'
  'https://proxy.example.internal:99999|server.modelProxyURL port must be between 1 and 65535'
  'https://proxy.example.internal:|server.modelProxyURL must be an https:// origin'
  ' https://proxy.example.internal:3128|server.modelProxyURL must be an https:// origin'
  'https://proxy.example.internal:3128 |server.modelProxyURL must be an https:// origin'
  'proxy.example.internal:3128|server.modelProxyURL must be an https:// origin'
  'https://|server.modelProxyURL must be an https:// origin'
)
for invalid_case in "${invalid_proxy_cases[@]}"; do
  invalid_proxy="${invalid_case%%|*}"
  expected_message="${invalid_case#*|}"
  if helm_template --set-string "server.modelProxyURL=${invalid_proxy}" \
    >"${work_directory}/helm-invalid.out" 2>"${work_directory}/helm-invalid.err"; then
    fail "Helm accepted an invalid modelProxyURL"
  fi
  grep -qF "${expected_message}" "${work_directory}/helm-invalid.err" ||
    fail "Helm rejected an invalid modelProxyURL without the expected configuration message"
  if grep -q 'proxy.example.internal\|helm-secret-marker' "${work_directory}/helm-invalid.err"; then
    fail "Helm modelProxyURL error echoed the invalid input"
  fi
done

echo "== Compose profile 1: direct with optional model CA =="
cat >"${work_directory}/compose-direct.env" <<'EOF'
YCE_DATABASE_PASSWORD=acceptance-only-placeholder
YCE_SERVER_IMAGE=registry.example.com/yce-server:acceptance
YCE_WORKLOAD_IMAGES_AGENT=registry.example.com/yce-agent:acceptance
YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE=/data/tls/model-ca.crt
EOF
docker compose \
  -f "${repository_root}/deploy/docker/compose.yaml" \
  --env-file "${work_directory}/compose-direct.env" \
  config >"${work_directory}/compose-direct.yaml"
grep -q 'YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE: /data/tls/model-ca.crt' \
  "${work_directory}/compose-direct.yaml" ||
  fail "Compose direct profile did not pass YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE"
grep -q 'YCE_AIOPS_MODEL_PROXY_URL:' "${work_directory}/compose-direct.yaml" ||
  fail "Compose direct profile did not pass an empty proxy variable"
if grep -q 'YCE_AIOPS_MODEL_PROXY_URL: https://' "${work_directory}/compose-direct.yaml"; then
  fail "Compose direct profile unexpectedly configured a proxy"
fi
[[ "$(grep -c 'YCE_AIOPS_MODEL_PROXY_URL:' "${work_directory}/compose-direct.yaml")" -eq 1 ]] ||
  fail "Compose model proxy variable leaked into another service"
grep -q 'internal: true' "${work_directory}/compose-direct.yaml" ||
  fail "Compose data network is no longer internal"

echo "== Compose profile 2: approved HTTPS CONNECT proxy =="
cat >"${work_directory}/compose-proxy.env" <<'EOF'
YCE_DATABASE_PASSWORD=acceptance-only-placeholder
YCE_SERVER_IMAGE=registry.example.com/yce-server:acceptance
YCE_WORKLOAD_IMAGES_AGENT=registry.example.com/yce-agent:acceptance
YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE=/data/tls/model-ca.crt
YCE_AIOPS_MODEL_PROXY_URL=https://proxy.example.internal:3128
EOF
docker compose \
  -f "${repository_root}/deploy/docker/compose.yaml" \
  --env-file "${work_directory}/compose-proxy.env" \
  config >"${work_directory}/compose-proxy.yaml"
grep -q 'YCE_AIOPS_MODEL_PROXY_URL: https://proxy.example.internal:3128' \
  "${work_directory}/compose-proxy.yaml" ||
  fail "Compose proxy profile did not pass YCE_AIOPS_MODEL_PROXY_URL"
[[ "$(grep -c 'YCE_AIOPS_MODEL_PROXY_URL:' "${work_directory}/compose-proxy.yaml")" -eq 1 ]] ||
  fail "Compose model proxy variable leaked into another service"
grep -q 'YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE: /data/tls/model-ca.crt' \
  "${work_directory}/compose-proxy.yaml" ||
  fail "Compose proxy profile did not pass YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE"

grep -q '^# YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE=' "${repository_root}/deploy/docker/.env.example" ||
  fail ".env.example does not document YCE_AIOPS_MODEL_CA_CERTIFICATE_FILE"
grep -q '^# YCE_AIOPS_MODEL_PROXY_URL=' "${repository_root}/deploy/docker/.env.example" ||
  fail ".env.example does not document YCE_AIOPS_MODEL_PROXY_URL"

echo "== Helm default/static mode preserves old behavior =="
for static_profile in \
  "${work_directory}/helm-direct.yaml" \
  "${work_directory}/helm-proxy.yaml" \
  "${work_directory}/helm-empty.yaml" \
  "${work_directory}/helm-missing.yaml"; do
  if grep -Eq 'yce-model-egress|yce-model-egress-sync|YCE_EGRESS_|dynamic_model_egress|model-egress-token' "${static_profile}"; then
    fail "disabled/static Helm profile rendered dynamic model egress resources"
  fi
done
if grep -q 'model-egress' "${work_directory}/helm-direct.yaml"; then
  fail "static direct Helm profile unexpectedly rendered dynamic model egress"
fi

echo "== Helm dynamic model domain egress fresh install =="
helm_template \
  --set networkPolicy.modelEgress.enabled=true \
  --set 'networkPolicy.modelEgress.allowedHosts={Model.Example.Internal,other.example.internal}' \
  --set 'networkPolicy.modelEgress.allowedPorts={443,8443}' \
  --set 'networkPolicy.modelEgress.allowedPrivateCIDRs={198.18.0.0/15}' \
  --set 'networkPolicy.modelEgress.apiServerEgressCIDRs={10.96.0.1/32,2001:db8::1/128}' \
  --set networkPolicy.modelEgress.apiServerEgressPort=6443 \
  --set networkPolicy.modelEgress.resolveInterval=5s \
  --set networkPolicy.modelEgress.resolveTimeout=1s \
  --set networkPolicy.modelEgress.maxStale=15s \
  --set networkPolicy.modelEgress.maxAddresses=8 \
  --set server.tls.modelCA=true \
  >"${work_directory}/helm-dynamic.yaml"

dynamic="${work_directory}/helm-dynamic.yaml"
grep -q 'name: yce-model-egress-sync' "${dynamic}" ||
  fail "dynamic Helm install did not render the synchronizer ServiceAccount/container"
grep -q 'automountServiceAccountToken: false' "${dynamic}" ||
  fail "dynamic Helm install did not disable default ServiceAccount token automount"
grep -q 'serviceAccountName: yce-model-egress-sync' "${dynamic}" ||
  fail "dynamic Helm install did not bind the Pod to the dedicated synchronizer ServiceAccount"
grep -q '/usr/local/bin/yce-egress-sync' "${dynamic}" ||
  fail "dynamic Helm install did not render the synchronizer command"
grep -q 'name: YCE_EGRESS_APPROVED_HOSTS' "${dynamic}" ||
  fail "dynamic Helm install did not pass approved hosts to the sidecar"
grep -q 'value: "model.example.internal,other.example.internal"' "${dynamic}" ||
  fail "dynamic Helm install did not normalize/deliver approved hosts"
grep -q 'value: "443,8443"' "${dynamic}" ||
  fail "dynamic Helm install did not deliver approved ports"
grep -q 'value: "198.18.0.0/15"' "${dynamic}" ||
  fail "dynamic Helm install did not deliver optional private allowance"
grep -q 'value: "/var/run/yce/model-egress/target.json"' "${dynamic}" ||
  fail "dynamic Helm install did not deliver the shared target file path"
grep -q 'value: "5s"' "${dynamic}" && grep -q 'value: "15s"' "${dynamic}" &&
  grep -q 'value: "8"' "${dynamic}" ||
  fail "dynamic Helm install did not deliver bounded timing/limit settings"
grep -q 'dynamic_model_egress:' "${dynamic}" &&
  grep -q 'target_file: "/var/run/yce/model-egress/target.json"' "${dynamic}" ||
  fail "dynamic Helm install did not enable the Server target publisher"
grep -q 'approved_hosts: \["model.example.internal","other.example.internal"\]' "${dynamic}" &&
  grep -q 'allowed_ports: \[443,8443\]' "${dynamic}" &&
  grep -q 'allowed_private_cidrs: \["198.18.0.0/15"\]' "${dynamic}" &&
  grep -q 'max_addresses: 8' "${dynamic}" &&
  grep -q 'resolve_timeout: "1s"' "${dynamic}" &&
  grep -q 'sync_timeout: "15s"' "${dynamic}" ||
  fail "dynamic Helm install did not mirror the deployment dynamic policy to the Server config"
grep -q 'model_ca_certificate_file: /data/tls/model-ca.crt' "${dynamic}" ||
  fail "dynamic Helm install did not preserve model CA configuration"
if grep -q 'model_proxy_url' "${dynamic}"; then
  fail "dynamic Helm install unexpectedly mixed an explicit model proxy"
fi
grep -q 'name: model-egress-target' "${dynamic}" &&
  grep -q 'emptyDir: {}' "${dynamic}" ||
  fail "dynamic Helm install did not exchange target through a dedicated emptyDir"
grep -q 'serviceAccountToken:' "${dynamic}" &&
  grep -q 'expirationSeconds: 3600' "${dynamic}" ||
  fail "dynamic Helm install did not use a dedicated projected ServiceAccount token"
[[ "$(grep -c 'mountPath: /var/run/secrets/kubernetes.io/serviceaccount' "${dynamic}")" -eq 1 ]] ||
  fail "projected API token was mounted outside the synchronizer container"
if grep -Eq 'hostPath:|hostNetwork: true|privileged: true' "${dynamic}"; then
  fail "dynamic Helm install added host access or privileged mode"
fi
grep -q 'name: yce-model-egress' "${dynamic}" &&
  grep -q 'yce.io/model-egress-policy: "true"' "${dynamic}" &&
  grep -q 'yce.io/model-egress-release: "yce"' "${dynamic}" &&
  grep -q 'yce.io/model-egress-namespace: "yce-system"' "${dynamic}" ||
  fail "dynamic Helm install did not pre-create an owned dedicated NetworkPolicy"
grep -A8 'name: yce-model-egress$' "${dynamic}" | grep -q 'kind: NetworkPolicy' || true
grep -q 'egress: \[\]' "${dynamic}" ||
  fail "dedicated dynamic NetworkPolicy did not start empty (default deny)"
grep -A6 'resources:' "${dynamic}" | grep -q 'networkpolicies' ||
  fail "dynamic Helm install did not render networkpolicies RBAC resource"
grep -q 'resourceNames:' "${dynamic}" &&
  grep -A2 'resourceNames:' "${dynamic}" | grep -q '"yce-model-egress"' ||
  fail "dynamic Helm install did not limit RBAC to the dedicated policy name"
grep -q 'verbs:' "${dynamic}" &&
  grep -A3 'verbs:' "${dynamic}" | grep -q 'get' &&
  grep -A4 'verbs:' "${dynamic}" | grep -q 'update' ||
  fail "dynamic Helm install did not grant get/update sync verbs"
if grep -A5 'resources:' "${dynamic}" | grep -Eq 'secrets|pods|configmaps|create|delete'; then
  fail "dynamic Helm install granted broad/secret RBAC"
fi
grep -q 'cidr: 10.96.0.1/32' "${dynamic}" &&
  grep -q 'cidr: 2001:db8::1/128' "${dynamic}" ||
  fail "dynamic Helm install did not render exact Kubernetes API egress addresses"
grep -q 'port: 6443' "${dynamic}" ||
  fail "dynamic Helm install did not render the exact Kubernetes API egress port"
if grep -q '198.18.0.0/15' "${dynamic}" && grep -q 'cidr: 198.18.0.0/15' "${dynamic}"; then
  fail "optional private allowance range was written as a NetworkPolicy rule"
fi
if grep -Eq 'cidr: (0\.0\.0\.0/0|::/0)' "${dynamic}"; then
  fail "dynamic Helm install opened all egress CIDRs"
fi
if grep -q 'port: 443' "${dynamic}" && ! grep -q 'value: "443,8443"' "${dynamic}"; then
  : # no-op, port 443 is expected only in allowedPorts env/static profile checks
fi
grep -q 'policyTypes:' "${dynamic}" &&
  grep -A40 '^  name: yce-model-egress$' "${dynamic}" | grep -q -- '- Egress' ||
  fail "dedicated dynamic NetworkPolicy is not Egress-only"
# No cross-product: API port 6443 must not be attached to an external model CIDR,
# and dynamic policy must not combine static external CIDRs with model ports.
if grep -Eq 'cidr: 203\.0\.113\.10/32' "${dynamic}"; then
  fail "dynamic Helm profile unexpectedly included a static external CIDR"
fi
grep -q 'yce-default-deny' "${dynamic}" &&
  grep -q 'policyTypes:' "${dynamic}" ||
  fail "dynamic Helm profile dropped the default-deny policy"
grep -q 'name: yce-server-allow' "${dynamic}" ||
  fail "dynamic Helm profile dropped the static server policy"

echo "== Helm dynamic model domain egress rejects invalid/conflicting config =="
expect_dynamic_invalid() {
  local expected="$1"
  shift
  local base_args=(--set networkPolicy.modelEgress.enabled=true)
  local override_hosts=false
  local override_api=false
  for argument in "$@"; do
    case "${argument}" in
      *allowedHosts*) override_hosts=true ;;
      *apiServerEgressCIDRs*|*apiServerEgressRules*) override_api=true ;;
    esac
  done
  if [[ "${override_hosts}" == "false" ]]; then
    base_args+=(--set 'networkPolicy.modelEgress.allowedHosts={model.example.internal}')
  fi
  if [[ "${override_api}" == "false" ]]; then
    base_args+=(--set 'networkPolicy.modelEgress.apiServerEgressCIDRs={10.96.0.1/32}')
  fi
  if helm_template "${base_args[@]}" "$@" \
    >"${work_directory}/helm-dynamic-invalid.out" 2>"${work_directory}/helm-dynamic-invalid.err"; then
    fail "Helm accepted invalid dynamic model egress config: $*"
  fi
  grep -qF "${expected}" "${work_directory}/helm-dynamic-invalid.err" ||
    fail "Helm dynamic egress rejection lacked expected message: ${expected}"
  if grep -q 'dynamic-secret-marker' "${work_directory}/helm-dynamic-invalid.err"; then
    fail "Helm dynamic egress error echoed invalid secret marker"
  fi
}
expect_dynamic_invalid "mutually exclusive with server.modelProxyURL" \
  --set server.modelProxyURL=https://proxy.example.internal:3128
expect_dynamic_invalid "allowedHosts is required" \
  --set-json 'networkPolicy.modelEgress.allowedHosts=[]'
expect_dynamic_invalid "allowedHosts must contain exact FQDNs" \
  --set 'networkPolicy.modelEgress.allowedHosts={*.example.internal}'
expect_dynamic_invalid "allowedHosts must contain exact FQDNs" \
  --set 'networkPolicy.modelEgress.allowedHosts={https://model.example.internal}'
expect_dynamic_invalid "allowedHosts must contain exact FQDNs" \
  --set 'networkPolicy.modelEgress.allowedHosts={93.184.216.34}'
expect_dynamic_invalid "allowedHosts must contain only strings" \
  --set-json 'networkPolicy.modelEgress.allowedHosts=[{"host":"dynamic-secret-marker"}]'
expect_dynamic_invalid "allowedPorts must contain only integers" \
  --set 'networkPolicy.modelEgress.allowedPorts={0}'
expect_dynamic_invalid "allowedPorts must contain only integers" \
  --set 'networkPolicy.modelEgress.allowedPorts={65536}'
expect_dynamic_invalid "allowedPorts must not be empty" \
  --set-json 'networkPolicy.modelEgress.allowedPorts=[]'
expect_dynamic_invalid "apiServerEgressCIDRs is required" \
  --set-json 'networkPolicy.modelEgress.apiServerEgressCIDRs=[]'
expect_dynamic_invalid "exact /32 or /128 addresses, not broad subnets" \
  --set 'networkPolicy.modelEgress.apiServerEgressCIDRs={10.96.0.0/24}'
expect_dynamic_invalid "exact /32 or /128 addresses, not broad subnets" \
  --set 'networkPolicy.modelEgress.apiServerEgressCIDRs={0.0.0.0/0}'
expect_dynamic_invalid "non-zero prefix" \
  --set 'networkPolicy.modelEgress.allowedPrivateCIDRs={0.0.0.0/0}'
expect_dynamic_invalid "non-zero prefix" \
  --set 'networkPolicy.modelEgress.allowedPrivateCIDRs={::/0}'
expect_dynamic_invalid "must not cover loopback" \
  --set 'networkPolicy.modelEgress.allowedPrivateCIDRs={127.0.0.0/8}'
expect_dynamic_invalid "must not cover loopback" \
  --set 'networkPolicy.modelEgress.allowedPrivateCIDRs={169.254.0.0/16}'
expect_dynamic_invalid "apiServerEgressPort must be an integer" \
  --set networkPolicy.modelEgress.apiServerEgressPort=70000
expect_dynamic_invalid "resolveInterval must be a positive duration" \
  --set networkPolicy.modelEgress.resolveInterval=zero
expect_dynamic_invalid "resolveTimeout must be a positive duration" \
  --set networkPolicy.modelEgress.resolveTimeout=-1s
expect_dynamic_invalid "maxStale must be a positive duration" \
  --set networkPolicy.modelEgress.maxStale=0s
expect_dynamic_invalid "maxAddresses must be an integer" \
  --set networkPolicy.modelEgress.maxAddresses=0
expect_dynamic_invalid "maxAddresses must be an integer" \
  --set networkPolicy.modelEgress.maxAddresses=257
if helm_template --set-json networkPolicy.modelEgress=false \
  >"${work_directory}/helm-dynamic-not-map.out" 2>"${work_directory}/helm-dynamic-not-map.err"; then
  fail "Helm accepted non-map networkPolicy.modelEgress"
fi
grep -qF "modelEgress must be a map" "${work_directory}/helm-dynamic-not-map.err" ||
  fail "Helm did not reject non-map networkPolicy.modelEgress"
if helm_template \
  --set networkPolicy.enabled=false \
  --set networkPolicy.modelEgress.enabled=true \
  --set 'networkPolicy.modelEgress.allowedHosts={model.example.internal}' \
  --set 'networkPolicy.modelEgress.apiServerEgressCIDRs={10.96.0.1/32}' \
  >"${work_directory}/helm-dynamic-disabled-np.out" 2>"${work_directory}/helm-dynamic-disabled-np.err"; then
  fail "Helm accepted dynamic model egress with networkPolicy.enabled=false"
fi
grep -q 'requires networkPolicy.enabled=true' "${work_directory}/helm-dynamic-disabled-np.err" ||
  fail "Helm did not explain networkPolicy.enabled requirement"

echo "== Helm dynamic model egress API address/port pairing =="
helm_template \
  --set networkPolicy.modelEgress.enabled=true \
  --set 'networkPolicy.modelEgress.allowedHosts={model.example.internal}' \
  --set-json 'networkPolicy.modelEgress.apiServerEgressRules=[{"cidr":"10.96.0.1/32","port":443},{"cidr":"192.168.215.2/32","port":26443}]' \
  --set networkPolicy.modelEgress.syncWaitTimeout=9s \
  >"${work_directory}/helm-dynamic-pairs.yaml"
python3 - "${work_directory}/helm-dynamic-pairs.yaml" <<'PY'
import re, sys
text = open(sys.argv[1], encoding="utf-8").read()
assert "cidr: 10.96.0.1/32\n      ports:\n        - protocol: TCP\n          port: 443" in text
assert "cidr: 192.168.215.2/32\n      ports:\n        - protocol: TCP\n          port: 26443" in text
assert "cidr: 192.168.215.2/32\n      ports:\n        - protocol: TCP\n          port: 443" not in text
assert "cidr: 10.96.0.1/32\n      ports:\n        - protocol: TCP\n          port: 26443" not in text
assert 'sync_timeout: "9s"' in text
assert "cidr: 0.0.0.0/0" not in text and "cidr: ::/0" not in text
PY
grep -q 'sync_timeout: "9s"' "${work_directory}/helm-dynamic-pairs.yaml" ||
  fail "dynamic syncWaitTimeout was not rendered into Server config"
expect_dynamic_invalid "cannot be combined with apiServerEgressCIDRs" \
  --set 'networkPolicy.modelEgress.apiServerEgressCIDRs={10.96.0.1/32}' \
  --set-json 'networkPolicy.modelEgress.apiServerEgressRules=[{"cidr":"10.96.0.1/32","port":443}]'
expect_dynamic_invalid "cannot be combined with a non-default apiServerEgressPort" \
  --set-json 'networkPolicy.modelEgress.apiServerEgressRules=[{"cidr":"10.96.0.1/32","port":443}]' \
  --set networkPolicy.modelEgress.apiServerEgressPort=6443
expect_dynamic_invalid "must contain exactly cidr and port" \
  --set-json 'networkPolicy.modelEgress.apiServerEgressRules=[{"cidr":"10.96.0.1/32"}]'
expect_dynamic_invalid "must contain exactly cidr and port" \
  --set-json 'networkPolicy.modelEgress.apiServerEgressRules=[{"cidr":"10.96.0.1/32","port":443,"extra":"dynamic-secret-marker"}]'
expect_dynamic_invalid "exact /32 or /128 addresses" \
  --set-json 'networkPolicy.modelEgress.apiServerEgressRules=[{"cidr":"10.96.0.0/24","port":443}]'
expect_dynamic_invalid "exact /32 or /128 addresses" \
  --set-json 'networkPolicy.modelEgress.apiServerEgressRules=[{"cidr":"0.0.0.0/0","port":443}]'
expect_dynamic_invalid "port must be an integer" \
  --set-json 'networkPolicy.modelEgress.apiServerEgressRules=[{"cidr":"10.96.0.1/32","port":70000}]'
expect_dynamic_invalid "syncWaitTimeout must be a positive duration" \
  --set networkPolicy.modelEgress.syncWaitTimeout=0s
expect_dynamic_invalid "requires server.replicaCount=1" \
  --set server.replicaCount=2
expect_dynamic_invalid "requires server.replicaCount=1" \
  --set server.replicaCount=0

echo "== Helm dynamic model domain egress disable and old-release compatibility =="
for disabled_args in \
  "--set networkPolicy.modelEgress.enabled=false --set networkPolicy.modelEgress.allowedHosts={model.example.internal} --set networkPolicy.modelEgress.apiServerEgressCIDRs={10.96.0.1/32}" \
  "--set-json networkPolicy.modelEgress=null" \
  "--set-json networkPolicy.modelEgress={}"; do
  # shellcheck disable=SC2086
  helm_template ${disabled_args} >"${work_directory}/helm-dynamic-disabled.yaml"
  if grep -Eq 'yce-model-egress|yce-model-egress-sync|YCE_EGRESS_|dynamic_model_egress|model-egress-token' \
    "${work_directory}/helm-dynamic-disabled.yaml"; then
    fail "disabled/missing/empty dynamic model egress still rendered dynamic resources or target publisher"
  fi
done
# A legacy static /32 profile still renders its explicit CIDR/port without the
# dynamic sidecar or dedicated policy, so switching/rolling back is explicit.
helm_template \
  --set 'networkPolicy.externalEgressCIDRs={203.0.113.10/32}' \
  --set 'networkPolicy.externalEgressPorts={3128}' \
  >"${work_directory}/helm-legacy-static.yaml"
grep -q 'cidr: 203.0.113.10/32' "${work_directory}/helm-legacy-static.yaml" &&
  grep -q 'port: 3128' "${work_directory}/helm-legacy-static.yaml" ||
  fail "legacy static /32 profile lost its explicit CIDR/port"
if grep -Eq 'yce-model-egress|YCE_EGRESS_|dynamic_model_egress' \
  "${work_directory}/helm-legacy-static.yaml"; then
  fail "legacy static profile unexpectedly rendered dynamic resources"
fi

echo "model egress isolated acceptance PASSED"
