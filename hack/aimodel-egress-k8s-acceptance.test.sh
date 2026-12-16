#!/usr/bin/env bash
#
# Cluster-free regression for hack/aimodel-egress-k8s-acceptance.sh. It
# exercises endpoint/port pairing, evidence redaction, cleanup ownership and
# the pre-existing-namespace failure path with mocked kubectl/docker only.
# It never contacts a Kubernetes cluster or Docker daemon.

set -euo pipefail
umask 077

repository_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
acceptance_script="${repository_root}/hack/aimodel-egress-k8s-acceptance.sh"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

test_directory="$(mktemp -d "${TMPDIR:-/tmp}/yce-egress-acceptance-test.XXXXXX")"
trap 'rm -rf "${test_directory}"' EXIT

# Source helper functions without running main.
# shellcheck source=hack/aimodel-egress-k8s-acceptance.sh
source "${acceptance_script}"

fixture_service='{"spec":{"clusterIP":"10.96.0.1","ports":[{"port":443,"name":"https","targetPort":26443}]}}'
fixture_slices='{"items":[{"ports":[{"port":26443,"name":"https"},{"port":6443,"name":"metrics"}],"endpoints":[{"addresses":["192.168.215.2"],"conditions":{"ready":true}},{"addresses":["192.168.215.3"],"conditions":{"ready":false}}]}]}'
rules="$(parse_api_egress_rules "${fixture_service}" "${fixture_slices}")"
python3 - "${rules}" <<'PY'
import json, sys
rules = json.loads(sys.argv[1])
assert {
    "cidr": "10.96.0.1/32",
    "port": 443,
} in rules
assert {
    "cidr": "192.168.215.2/32",
    "port": 26443,
} in rules
assert {
    "cidr": "192.168.215.2/32",
    "port": 6443,
} not in rules, "unmatched EndpointSlice port included"
assert {
    "cidr": "192.168.215.2/32",
    "port": 443,
} not in rules, "Service port leaked onto endpoint address"
assert {
    "cidr": "10.96.0.1/32",
    "port": 26443,
} not in rules, "EndpointSlice port leaked onto Service ClusterIP"
assert all(item["cidr"] != "192.168.215.3/32" for item in rules), "unready endpoint included"
PY
if parse_api_egress_rules '{"spec":{"clusterIP":"None","ports":[]}}' '{"items":[]}' >/dev/null 2>&1; then
  fail "parse_api_egress_rules accepted an empty discovery result"
fi

redacted="$(printf '%s\n' \
  'Authorization: Bearer bearer-secret-marker' \
  'password=password-secret-marker' \
  'https://user:url-secret-marker@database:5432/db' \
  '{"api_key":"json-secret-marker","token":"query-secret-marker"}' \
  'api_key=plain-secret-marker' \
  | redact_secrets)"
for marker in \
  bearer-secret-marker password-secret-marker url-secret-marker \
  json-secret-marker query-secret-marker plain-secret-marker; do
  if grep -q "${marker}" <<<"${redacted}"; then
    fail "redact_secrets leaked ${marker}: ${redacted}"
  fi
done

# Static contract checks for the cluster-facing command lines.
grep -q 'api-resources' "${acceptance_script}" || fail "script does not use API discovery"
if grep -Eq 'get resource[[:space:]]' "${acceptance_script}"; then
  fail "script still uses the invalid kubectl get resource discovery form"
fi
grep -q -- '--kube-context "${kubectl_context}"' "${acceptance_script}" ||
  fail "Helm does not pin --kube-context to the kubectl context"
grep -q -- '-n default get service kubernetes' "${acceptance_script}" ||
  fail "kubernetes Service lookup is not pinned to the default namespace"
grep -q 'endpointslices' "${acceptance_script}" ||
  fail "script does not discover EndpointSlices"
if grep -q 'rmi -f' "${acceptance_script}"; then
  fail "cleanup still force-removes images"
fi

python3 - "${acceptance_script}" <<'PY'
import sys
text = open(sys.argv[1], encoding="utf-8").read()
for forbidden in [
    "GO111MODULE",
    "command: [\"postgres\"]",
    "configMapRef",
    "create configmap database-env",
    "--from-literal=url",
    "--no-check-certificate",
    "PGPASSWORD",
    'go build -trimpath -o "${temp_root}/model-src/model" .',
]:
    assert forbidden not in text, forbidden
for required in [
    "secretRef: {name: database-env}",
    '--from-env-file="${temp_root}/db.env"',
    '--from-file=url="${temp_root}/database-url"',
    "            - postgres\n",
    'build_model_simulator "${preflight_directory}" main.go',
    'build_model_simulator "${temp_root}/src/model" main.go',
    "SSL_CERT_FILE=/data/tls/model-ca.crt",
    '--header "X-CSRF-Token: ${csrf}"',
]:
    assert required in text, required
# CSRF header must be unconditional, not only in the payload branch.
api_start = text.index("api_json() {")
api_end = text.index("settings_revision() {")
api_block = text[api_start:api_end]
assert api_block.count('--header "X-CSRF-Token: ${csrf}"') == 1, api_block
assert api_block.index('--header "X-CSRF-Token: ${csrf}"') < api_block.index('if [[ -n "${payload}" ]]'), api_block
PY

command -v go >/dev/null 2>&1 || fail "go is required to test the shared model simulator build path"
mkdir -p "${test_directory}/model-src"
write_model_source "${test_directory}/model-src/main.go"
build_model_simulator "${test_directory}/model-src" main.go \
  "${test_directory}/model-src/model" GO111MODULE=on ||
  fail "shared model simulator build path failed without a go.mod"
[[ -x "${test_directory}/model-src/model" ]] ||
  fail "shared model simulator build path did not produce an executable"

mkdir -p "${test_directory}/bin"
cat >"${test_directory}/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
printf 'kubectl %s\n' "$*" >>"${MOCK_LOG}"
joined="$*"
if [[ "${joined}" == *"get namespace"* && "${joined}" == *"jsonpath={.metadata.uid}"* ]]; then
  printf '%s' "${MOCK_NAMESPACE_UID:-}"
  exit 0
fi
if [[ "${joined}" == *"get namespace"* && "${joined}" == *"annotations.yce"* ]]; then
  printf '%s' "${MOCK_NAMESPACE_MARKER:-}"
  exit 0
fi
if [[ "${joined}" == *" logs "* ]]; then
  printf 'Authorization: Bearer mock-bearer-secret\npassword=mock-password-secret\n'
  exit 0
fi
if [[ "${joined}" == *"get networkpolicy"* ]]; then
  printf 'apiVersion: networking.k8s.io/v1\n'
  exit 0
fi
exit 0
MOCK
cat >"${test_directory}/bin/docker" <<'MOCK'
#!/usr/bin/env bash
printf 'docker %s\n' "$*" >>"${MOCK_LOG}"
exit 0
MOCK
chmod +x "${test_directory}/bin/kubectl" "${test_directory}/bin/docker"
export PATH="${test_directory}/bin:${PATH}"

reset_cleanup_state() {
  cleanup_done="false"
  port_forward_pid=""
  namespace_created="false"
  namespace_uid=""
  model_image_created="false"
  database_image_created="false"
  model_image_id=""
  database_image_id=""
  namespace="sentinel-ns"
  run_id="run-marker"
  temp_root=""
  evidence_directory="${test_directory}/evidence-$1"
  : >"${MOCK_LOG}"
}
export MOCK_LOG="${test_directory}/mock.log"

# 1. Cleanup with nothing created must not touch any cluster or image object.
reset_cleanup_state "none"
cleanup
if grep -Eq 'delete namespace|image rm' "${MOCK_LOG}"; then
  fail "cleanup acted when no resource was created by this run: $(cat "${MOCK_LOG}")"
fi

# 2. A pre-existing namespace is refused before the trap is installed and
#    never deleted. Only the collision check may run.
cat >"${test_directory}/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
printf 'kubectl %s\n' "$*" >>"${MOCK_LOG}"
exit 0
MOCK
chmod +x "${test_directory}/bin/kubectl"
: >"${MOCK_LOG}"
set +e
PATH="${test_directory}/bin:${PATH}" \
  YCE_EGRESS_K8S_SERVER_IMAGE=local/server:test \
  YCE_EGRESS_K8S_CONTEXT=orbstack \
  DOCKER_CONTEXT=orbstack \
  "${acceptance_script}" >"${test_directory}/collision.out" 2>"${test_directory}/collision.err"
collision_status=$?
set -e
if [[ "${collision_status}" -eq 0 ]]; then
  fail "acceptance script accepted a pre-existing namespace"
fi
grep -q 'already exists' "${test_directory}/collision.err" ||
  fail "pre-existing namespace failure was not reported: $(cat "${test_directory}/collision.err")"
if grep -Eq 'delete namespace|image rm' "${MOCK_LOG}"; then
  fail "pre-existing namespace failure deleted resources: $(cat "${MOCK_LOG}")"
fi

# Reinstall the cleanup mock after replacing kubectl for the collision test.
cat >"${test_directory}/bin/kubectl" <<'MOCK'
#!/usr/bin/env bash
printf 'kubectl %s\n' "$*" >>"${MOCK_LOG}"
joined="$*"
if [[ "${joined}" == *"get namespace"* && "${joined}" == *"jsonpath={.metadata.uid}"* ]]; then
  printf '%s' "${MOCK_NAMESPACE_UID:-}"
  exit 0
fi
if [[ "${joined}" == *"get namespace"* && "${joined}" == *"annotations.yce"* ]]; then
  printf '%s' "${MOCK_NAMESPACE_MARKER:-}"
  exit 0
fi
if [[ "${joined}" == *" logs "* ]]; then
  printf 'Authorization: Bearer mock-bearer-secret\npassword=mock-password-secret\n'
  exit 0
fi
if [[ "${joined}" == *"get networkpolicy"* ]]; then
  printf 'apiVersion: networking.k8s.io/v1\n'
  exit 0
fi
exit 0
MOCK
chmod +x "${test_directory}/bin/kubectl"

# 3. Cleanup with an identity mismatch must not delete or collect evidence, but
#    may remove only images this run successfully built.
reset_cleanup_state "mismatch"
namespace_created="true"
namespace_uid="uid-ours"
export MOCK_NAMESPACE_UID="uid-other"
export MOCK_NAMESPACE_MARKER="run-marker"
model_image_created="true"
model_image_id="sha256:model-image"
cleanup
if grep -q 'delete namespace' "${MOCK_LOG}"; then
  fail "cleanup deleted a namespace with mismatched identity"
fi
if grep -q 'image rm' "${MOCK_LOG}" && ! grep -q 'image rm sha256:model-image' "${MOCK_LOG}"; then
  fail "cleanup removed an image it did not build"
fi
if [[ -e "${evidence_directory}/server.log" ]]; then
  fail "cleanup collected evidence from an identity-mismatched namespace"
fi

# 4. Matching identity: collect redacted evidence and delete without force.
reset_cleanup_state "matching"
namespace_created="true"
namespace_uid="uid-ours"
export MOCK_NAMESPACE_UID="uid-ours"
export MOCK_NAMESPACE_MARKER="run-marker"
model_image_created="true"
model_image_id="sha256:model-image"
database_image_created="true"
database_image_id="sha256:db-image"
cleanup
grep -q 'delete namespace sentinel-ns' "${MOCK_LOG}" ||
  fail "matching identity namespace was not deleted"
if grep -Eq -- '--force|--grace-period=0|rmi -f|image rm -f' "${MOCK_LOG}"; then
  fail "cleanup used forced deletion: $(cat "${MOCK_LOG}")"
fi
grep -q 'image rm sha256:model-image' "${MOCK_LOG}" ||
  fail "created model image was not removed by identity"
grep -q 'image rm sha256:db-image' "${MOCK_LOG}" ||
  fail "created database image was not removed by identity"
for log_file in \
  "${evidence_directory}/server.log" \
  "${evidence_directory}/model-egress-sync.log"; do
  [[ -s "${log_file}" ]] || fail "missing evidence log ${log_file}"
  if grep -Eq 'mock-bearer-secret|mock-password-secret' "${log_file}"; then
    fail "evidence log leaked an unredacted secret: ${log_file}"
  fi
done
[[ -s "${evidence_directory}/networkpolicy.yaml" ]] ||
  fail "missing redacted networkpolicy evidence"

# 5. CNI probe classification: tool/TLS/DNS failures cannot masquerade as a
#    policy denial, and a successful response is never accepted as blocked.
set +e
(
  probe_model_host() { printf 'ssl_client: certificate verify failed\n'; return 1; }
  assert_model_host_blocked "model.example.internal" "tls-test"
) >"${test_directory}/cni-tls.out" 2>"${test_directory}/cni-tls.err"
cni_tls_status=$?
set -e
if [[ "${cni_tls_status}" -eq 0 ]]; then
  fail "blocked CNI check accepted a TLS/tool failure as policy denial"
fi
grep -q 'tool/TLS/DNS reason' "${test_directory}/cni-tls.err" ||
  fail "CNI blocked check did not reject TLS/tool false positive: $(cat "${test_directory}/cni-tls.err")"
(
  probe_model_host() { printf "wget: can't connect to remote host: Connection timed out\n"; return 1; }
  assert_model_host_blocked "model.example.internal" "network-test"
) || fail "blocked CNI check rejected a genuine connectivity failure"
set +e
(
  probe_model_host() { printf 'ok'; return 0; }
  assert_model_host_blocked "model.example.internal" "allowed-test"
) >"${test_directory}/cni-allowed.out" 2>"${test_directory}/cni-allowed.err"
cni_allowed_status=$?
set -e
if [[ "${cni_allowed_status}" -eq 0 ]]; then
  fail "blocked CNI check accepted a successful response"
fi
grep -q 'still allowed' "${test_directory}/cni-allowed.err" ||
  fail "CNI blocked check did not report still allowed: $(cat "${test_directory}/cni-allowed.err")"
(
  probe_model_host() { printf 'ok'; return 0; }
  assert_model_host_allowed "model.example.internal" "allowed-test"
) || fail "allowed CNI check rejected a successful health response"
set +e
(
  probe_model_host() { printf 'ssl_client: certificate verify failed\n'; return 1; }
  assert_model_host_allowed "model.example.internal" "tls-test"
) >"${test_directory}/cni-allowed-tls.out" 2>"${test_directory}/cni-allowed-tls.err"
cni_allowed_tls_status=$?
set -e
if [[ "${cni_allowed_tls_status}" -eq 0 ]]; then
  fail "allowed CNI check accepted a TLS failure"
fi

# 6. API helper regressions with a mocked strict-TLS curl: bodyless POST still
#    sends the CSRF header, non-2xx errors are explicit and redacted, and a
#    failed model test never causes a secondary KeyError/traceback.
mkdir -p "${test_directory}/api-bin" "${test_directory}/api-tmp"
cat >"${test_directory}/api-bin/curl" <<'MOCK'
#!/usr/bin/env bash
printf 'curl %s\n' "$*" >>"${MOCK_LOG}"
output=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --output)
      output="$2"
      shift 2
      ;;
    --stderr)
      shift 2
      ;;
    *)
      shift
      ;;
  esac
done
if [[ -n "${output}" ]]; then
  printf '%s' "${MOCK_CURL_BODY:-}" >"${output}"
fi
printf '%s' "${MOCK_CURL_STATUS:-200}"
MOCK
chmod +x "${test_directory}/api-bin/curl"
PATH="${test_directory}/api-bin:${PATH}"
temp_root="${test_directory}/api-tmp"
admin_jar="${test_directory}/api-tmp/admin.cookies"
ca_file="${test_directory}/api-tmp/ca.crt"
csrf="csrf-marker"
base_url="https://127.0.0.1:1"
: >"${admin_jar}"
: >"${ca_file}"

export MOCK_CURL_STATUS=200
export MOCK_CURL_BODY='{"data":{"revision":7,"succeeded":true}}'
: >"${MOCK_LOG}"
response="$(api_json POST /api/v1/platform/ai-model/test)"
[[ "${response}" == *'"succeeded":true'* ]] ||
  fail "api_json did not return the response body: ${response}"
grep -q -- '--request POST' "${MOCK_LOG}" ||
  fail "api_json did not send the POST method"
grep -q 'X-CSRF-Token: csrf-marker' "${MOCK_LOG}" ||
  fail "bodyless POST omitted X-CSRF-Token: $(cat "${MOCK_LOG}")"
grep -q -- '--cacert ' "${MOCK_LOG}" ||
  fail "api_json no longer verifies the Server CA"
if grep -Eq '(^| )(-k|--insecure)( |$)' "${MOCK_LOG}"; then
  fail "api_json disabled TLS verification: $(cat "${MOCK_LOG}")"
fi
revision="$(settings_revision)"
[[ "${revision}" == "7" ]] || fail "settings_revision = ${revision}, want 7"
test_model || fail "test_model rejected a successful response"

# Non-2xx must fail clearly, redact credentials, and avoid a Python KeyError.
export MOCK_CURL_STATUS=403
export MOCK_CURL_BODY='{"error":{"message":"Authorization: Bearer mock-bearer-secret"},"password":"mock-password-secret"}'
set +e
( api_json POST /api/v1/platform/ai-model/test ) \
  >"${test_directory}/api-403.out" 2>"${test_directory}/api-403.err"
api_403_status=$?
set -e
if [[ "${api_403_status}" -eq 0 ]]; then
  fail "api_json accepted an HTTP 403 response"
fi
grep -q 'HTTP POST /api/v1/platform/ai-model/test returned 403' \
  "${test_directory}/api-403.err" ||
  fail "HTTP 403 was not reported clearly: $(cat "${test_directory}/api-403.err")"
if grep -q 'mock-bearer-secret\|mock-password-secret' "${test_directory}/api-403.err"; then
  fail "HTTP error output leaked secrets: $(cat "${test_directory}/api-403.err")"
fi
set +e
( test_model ) >"${test_directory}/api-test-403.out" 2>"${test_directory}/api-test-403.err"
api_test_403_status=$?
set -e
if [[ "${api_test_403_status}" -eq 0 ]]; then
  fail "test_model accepted an HTTP 403 response"
fi
grep -q 'HTTP POST /api/v1/platform/ai-model/test returned 403' \
  "${test_directory}/api-test-403.err" ||
  fail "test_model did not report the HTTP 403: $(cat "${test_directory}/api-test-403.err")"
if grep -Eq 'KeyError|Traceback' "${test_directory}/api-test-403.err"; then
  fail "test_model produced a secondary Python exception: $(cat "${test_directory}/api-test-403.err")"
fi

# A 200 response missing data.succeeded or reporting failure must also fail
# clearly without KeyError.
export MOCK_CURL_STATUS=200
export MOCK_CURL_BODY='{"data":{}}'
set +e
( test_model ) >"${test_directory}/api-missing.out" 2>"${test_directory}/api-missing.err"
api_missing_status=$?
set -e
if [[ "${api_missing_status}" -eq 0 ]]; then
  fail "test_model accepted a response missing data.succeeded"
fi
grep -q 'missing data.succeeded' "${test_directory}/api-missing.err" ||
  fail "missing succeeded field was not reported clearly: $(cat "${test_directory}/api-missing.err")"
if grep -Eq 'KeyError|Traceback' "${test_directory}/api-missing.err"; then
  fail "missing succeeded field produced a traceback: $(cat "${test_directory}/api-missing.err")"
fi
export MOCK_CURL_BODY='{"data":{"succeeded":false,"failure":"timeout","status":0,"detail":"mock detail"}}'
set +e
( test_model ) >"${test_directory}/api-failed.out" 2>"${test_directory}/api-failed.err"
api_failed_status=$?
set -e
if [[ "${api_failed_status}" -eq 0 ]]; then
  fail "test_model accepted succeeded=false"
fi
grep -q 'model test failed: failure=timeout' "${test_directory}/api-failed.err" ||
  fail "failed model test was not explained: $(cat "${test_directory}/api-failed.err")"

echo "PASS: aimodel egress acceptance offline failure-path regression"
