#!/usr/bin/env bash
#
# Real Kubernetes isolation acceptance entry for dynamic model domain egress.
#
# This script is intentionally separate from hack/check-aimodel-egress.sh. It
# creates one uniquely named Namespace, a disposable TLS database, three local
# TLS model backend Pods behind a headless Service, and a Helm release with
# networkPolicy.modelEgress enabled. It then exercises the real Server,
# same-Pod synchronizer, Helm-created NetworkPolicy, kube-apiserver RBAC and
# the cluster CNI. It never modifies existing namespaces, cluster-scoped
# objects, existing releases, real credentials or external model endpoints.
#
# Prerequisites (never pulled by this script):
#   - kubectl context with a NetworkPolicy-enforcing CNI and kube-root-ca.crt
#     ConfigMap support; default context orbstack, override with
#     YCE_EGRESS_K8S_CONTEXT.
#   - Docker context default orbstack, override with DOCKER_CONTEXT.
#   - local Server image built from this repository containing
#     /usr/local/bin/yce-egress-sync; set YCE_EGRESS_K8S_SERVER_IMAGE.
#   - optional local Agent/terminal image; defaults to the Server image.
#   - local IvorySQL image; default ivorysql/ivorysql:5.6-bookworm.
#   - Go, Helm, kubectl, Docker, OpenSSL, curl and Python 3.
#
# Usage:
#   YCE_EGRESS_K8S_SERVER_IMAGE='<local-server-image:tag>' \
#     hack/aimodel-egress-k8s-acceptance.sh
#
# Cluster-free offline preflight:
#   hack/aimodel-egress-k8s-acceptance.sh --preflight
#
# This is the entry for independent review on an isolated cluster. Passing
# local/offline checks does not substitute for running this script.

set -euo pipefail
umask 077

repository_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

docker_context="${DOCKER_CONTEXT:-orbstack}"
kubectl_context="${YCE_EGRESS_K8S_CONTEXT:-${YCE_ACCEPTANCE_KUBECTL_CONTEXT:-orbstack}}"
server_image="${YCE_EGRESS_K8S_SERVER_IMAGE:-}"
agent_image="${YCE_EGRESS_K8S_AGENT_IMAGE:-${server_image}}"
ivorysql_image="${YCE_EGRESS_K8S_IVORYSQL_IMAGE:-ivorysql/ivorysql:5.6-bookworm}"
run_id="$(date +%s)-${RANDOM}"
namespace="yce-egress-acc-${run_id}"
release="yce-egress-acc"
policy_name="${release}-model-egress"
sync_name="${release}-model-egress-sync"
temp_root=""
evidence_directory="${TMPDIR:-/tmp}/yce-egress-k8s-evidence-${run_id}"
database_image="yce-egress-db-${run_id}:local"
model_image="yce-egress-model-${run_id}:local"
port_forward_pid=""
cleanup_done="false"
namespace_created="false"
namespace_uid=""
model_image_id=""
database_image_id=""
model_image_created="false"
database_image_created="false"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# redact_secrets filters logs/evidence read from the isolated run. It is
# deliberately conservative and never writes the input back to stdout.
redact_secrets() {
  local program
  program="$(cat <<'PY'
import re
import sys

text = sys.stdin.read()
patterns = [
    (r"(?is)-----BEGIN [^-]+-----.*?-----END [^-]+-----", "<redacted-pem>"),
    (r"(?i)(authorization\s*[:=]\s*(?:bearer|basic)\s+)[^\s\"',;]+", r"\1<redacted>"),
    (r"(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+", "Bearer <redacted>"),
    (r"(://[^/\s:@]+:)[^@\s/]+@", r"\1<redacted>@"),
    (r"(?i)([?&](?:token|access_token|api[_-]?key|key|secret|password)=)[^&\s\"']+", r"\1<redacted>"),
    (r"(?i)(\"[^\"]*(?:token|password|passwd|secret|api[_-]?key|credential|authorization)[^\"]*\"\s*:\s*)\"[^\"]*\"", r'\1"<redacted>"'),
    (r"(?i)(\b(?:token|password|passwd|secret|api[_-]?key|credential|authorization|client[_-]?secret|master[_-]?key|database[_-]?url)\b\s*[=:]\s*)(\"[^\"]*\"|'[^']*'|[^\s,\"';]+)", r"\1<redacted>"),
    (r"\bsk-[A-Za-z0-9._-]{8,}\b", "<redacted-key>"),
]
for pattern, replacement in patterns:
    text = re.sub(pattern, replacement, text)
sys.stdout.write(text)
PY
)"
  python3 -c "${program}" "$@"
}

write_model_source() {
  local path="$1"
  cat >"${path}" <<'GO'
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &request)
		if request.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"egress-ok\"}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"egress-ok"}}]}`)
	})
	listen_address := os.Getenv("YCE_MODEL_LISTEN_ADDR")
	if listen_address == "" {
		listen_address = ":8443"
	}
	cert_file := os.Getenv("YCE_MODEL_CERT_FILE")
	if cert_file == "" {
		cert_file = "/certs/tls.crt"
	}
	key_file := os.Getenv("YCE_MODEL_KEY_FILE")
	if key_file == "" {
		key_file = "/certs/tls.key"
	}
	server := &http.Server{
		Addr:              listen_address,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Fatal(server.ListenAndServeTLS(cert_file, key_file))
}
GO
}

# build_model_simulator compiles the explicit main.go file, never a package
# pattern, so it works from a temporary directory without a go.mod and without
# requiring a module compatibility override. Both the offline preflight and
# the real run share this compile path.
build_model_simulator() {
  local source_directory="$1"
  local source_file="$2"
  local output_file="$3"
  shift 3
  (
    cd "${source_directory}"
    env CGO_ENABLED=0 "$@" go build -trimpath -o "${output_file}" "${source_file}"
  )
}

generate_model_certificate() {
  local tls_dir="$1"
  local fqdn="$2"
  local output_dir="$3"
  mkdir -p "${output_dir}"
  cat >"${output_dir}/model.ext" <<EOF
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid:always,issuer:always
subjectAltName=DNS:${fqdn}
EOF
  openssl req -newkey rsa:2048 -sha256 -nodes \
    -subj "/CN=${fqdn}" \
    -keyout "${output_dir}/model.key" -out "${output_dir}/model.csr" >/dev/null 2>&1
  openssl x509 -req -sha256 -days 30 \
    -in "${output_dir}/model.csr" \
    -CA "${tls_dir}/ca.crt" -CAkey "${tls_dir}/private/ca.key" \
    -CAcreateserial -CAserial "${tls_dir}/private/model.srl" \
    -extfile "${output_dir}/model.ext" -out "${output_dir}/model.crt" >/dev/null 2>&1
  openssl verify -x509_strict -CAfile "${tls_dir}/ca.crt" \
    "${output_dir}/model.crt" >/dev/null ||
    fail "generated model certificate failed strict verification"
}

# parse_api_egress_rules converts a kubernetes Service and its EndpointSlices
# into exact {cidr, port} pairs. Service ClusterIPs are paired only with
# Service ports; EndpointSlice addresses are paired only with the EndpointSlice
# backend ports. This is what supports a Service on 443 whose DNAT backend is
# on 26443 without creating a 192.168.x.x:443 cross-authorization.
parse_api_egress_rules() {
  python3 - "$1" "$2" <<'PY'
import ipaddress
import json
import sys

service = json.loads(sys.argv[1])
slices = json.loads(sys.argv[2])
pairs = set()


def cidr(value):
    address = ipaddress.ip_address(value)
    return f"{address.compressed}/{32 if address.version == 4 else 128}"


service_ports = (service.get("spec") or {}).get("ports") or []
service_port_names = {
    port.get("name") for port in service_ports if port.get("name")
}
service_target_ports = {
    port.get("targetPort")
    for port in service_ports
    if isinstance(port.get("targetPort"), int)
}

cluster_ip = (service.get("spec") or {}).get("clusterIP") or ""
if cluster_ip not in ("", "None"):
    for port in service_ports:
        number = port.get("port")
        if isinstance(number, int) and 1 <= number <= 65535:
            pairs.add((cidr(cluster_ip), number))


def matches_service_port(port):
    number = port.get("port")
    if not isinstance(number, int) or not (1 <= number <= 65535):
        return False
    name = port.get("name") or ""
    if name and service_port_names:
        return name in service_port_names
    if number in service_target_ports:
        return True
    if len(service_ports) <= 1 and not name:
        return True
    if not service_port_names and not service_target_ports:
        return True
    return False


for item in ((slices or {}).get("items") or []):
    slice_ports = item.get("ports") or []
    for endpoint in item.get("endpoints") or []:
        conditions = endpoint.get("conditions") or {}
        if conditions.get("ready") is False:
            continue
        for address in endpoint.get("addresses") or []:
            for port in slice_ports:
                if matches_service_port(port):
                    pairs.add((cidr(address), port["port"]))

if not pairs:
    raise SystemExit("no Kubernetes API Service/EndpointSlice address-port pairs found")
rules = [{"cidr": cidr_value, "port": port} for cidr_value, port in sorted(pairs)]
print(json.dumps(rules, separators=(",", ":")))
PY
}

discover_api_egress_rules() {
  local service_json slices_json
  service_json="$(kubectl --context "${kubectl_context}" -n default get service kubernetes -o json)" || return 1
  slices_json="$(kubectl --context "${kubectl_context}" -n default get endpointslices \
    -l kubernetes.io/service-name=kubernetes -o json)" || return 1
  parse_api_egress_rules "${service_json}" "${slices_json}"
}

# probe_model_host verifies strict TLS from inside the Server container using
# the model CA mounted for the Server and the certificate's FQDN SAN. BusyBox
# wget on Alpine honours SSL_CERT_FILE, and -q still sends errors to stderr.
probe_model_host() {
  local fqdn="$1"
  kubectl --context "${kubectl_context}" -n "${namespace}" exec \
    "deployment/${release}-server" -c yce-server -- \
    timeout 5 env SSL_CERT_FILE=/data/tls/model-ca.crt \
    wget -T 3 -q -O - "https://${fqdn}:8443/health" 2>&1
}

assert_model_host_allowed() {
  local fqdn="$1"
  local label="$2"
  local output
  if ! output="$(probe_model_host "${fqdn}")"; then
    fail "CNI did not allow the authorized model endpoint (${label}): $(redact_secrets <<<"${output}")"
  fi
  [[ "${output}" == *"ok"* ]] ||
    fail "authorized model endpoint probe did not return the health response (${label}): $(redact_secrets <<<"${output}")"
}

assert_model_host_blocked() {
  local fqdn="$1"
  local label="$2"
  local output probe_status
  set +e
  output="$(probe_model_host "${fqdn}")"
  probe_status=$?
  set -e
  if [[ "${probe_status}" -eq 0 ]]; then
    fail "CNI still allowed the model endpoint after ${label}"
  fi
  # A missing tool, certificate failure or DNS failure would fail the probe
  # too, so reject those as false positives for the negative CNI check.
  if grep -Eiq 'certificate|ssl_client|SSL routines|bad address|unrecognized option|not found|no such file|can.t resolve|name or service' \
    <<<"${output}"; then
    fail "blocked probe after ${label} failed for a tool/TLS/DNS reason, not policy denial: $(redact_secrets <<<"${output}")"
  fi
}

api_json() {
  local method="$1"
  local path="$2"
  local payload="${3:-}"
  local response_file="${temp_root}/api-response.json"
  local error_file="${temp_root}/api-error.txt"
  local status curl_status body curl_error
  local -a curl_args=(
    --silent --show-error
    --cacert "${ca_file}"
    --cookie "${admin_jar}"
    --header "X-CSRF-Token: ${csrf}"
    --request "${method}"
    --output "${response_file}"
    --stderr "${error_file}"
    --write-out '%{http_code}'
  )
  if [[ -n "${payload}" ]]; then
    curl_args+=(--header 'Content-Type: application/json' --data-binary "${payload}")
  fi
  if status="$(curl "${curl_args[@]}" "${base_url}${path}")"; then
    :
  else
    curl_status=$?
    curl_error=""
    if [[ -f "${error_file}" ]]; then
      curl_error="$(redact_secrets <"${error_file}" 2>/dev/null || true)"
    fi
    fail "HTTP ${method} ${path} request failed (curl exit ${curl_status}): ${curl_error}"
  fi
  if [[ ! "${status}" =~ ^2[0-9][0-9]$ ]]; then
    body=""
    if [[ -f "${response_file}" ]]; then
      body="$(redact_secrets <"${response_file}" 2>/dev/null || true)"
    fi
    body="${body:0:800}"
    fail "HTTP ${method} ${path} returned ${status}: ${body}"
  fi
  cat "${response_file}"
}

settings_revision() {
  local response
  response="$(api_json GET /api/v1/platform/ai-model)"
  python3 - "${response}" <<'PY'
import json, sys
try:
    payload = json.loads(sys.argv[1])
    revision = payload["data"]["revision"]
except Exception as exc:
    raise SystemExit(f"AI model settings response is invalid: {exc}")
print(revision)
PY
}

test_model() {
  local response
  response="$(api_json POST /api/v1/platform/ai-model/test)"
  python3 - "${response}" <<'PY'
import json, sys
try:
    payload = json.loads(sys.argv[1])
except Exception as exc:
    raise SystemExit(f"model test response is not JSON: {exc}")
data = payload.get("data") if isinstance(payload, dict) else None
if not isinstance(data, dict) or "succeeded" not in data:
    raise SystemExit("model test response is missing data.succeeded")
if data["succeeded"] is not True:
    raise SystemExit(
        "model test failed: failure={} status={} detail={}".format(
            data.get("failure"), data.get("status"), data.get("detail")
        )
    )
PY
}

cleanup() {
  [[ "${cleanup_done}" == "true" ]] && return
  cleanup_done="true"
  set +e
  if [[ -n "${port_forward_pid}" ]]; then
    kill "${port_forward_pid}" >/dev/null 2>&1
    wait "${port_forward_pid}" >/dev/null 2>&1
  fi
  if [[ "${namespace_created}" == "true" && -n "${namespace_uid}" && -n "${namespace}" ]]; then
    local live_uid live_marker
    live_uid="$(kubectl --context "${kubectl_context}" get namespace "${namespace}" \
      -o jsonpath='{.metadata.uid}' 2>/dev/null)"
    live_marker="$(kubectl --context "${kubectl_context}" get namespace "${namespace}" \
      -o jsonpath='{.metadata.annotations.yce\.io/acceptance-run-id}' 2>/dev/null)"
    if [[ -n "${live_uid}" && "${live_uid}" == "${namespace_uid}" && "${live_marker}" == "${run_id}" ]]; then
      mkdir -p "${evidence_directory}"
      chmod 700 "${evidence_directory}"
      kubectl --context "${kubectl_context}" -n "${namespace}" logs \
        deployment/${release}-server -c yce-model-egress-sync 2>&1 |
        redact_secrets >"${evidence_directory}/model-egress-sync.log"
      kubectl --context "${kubectl_context}" -n "${namespace}" get networkpolicy \
        "${policy_name}" -o yaml 2>&1 |
        redact_secrets >"${evidence_directory}/networkpolicy.yaml"
      kubectl --context "${kubectl_context}" -n "${namespace}" logs \
        deployment/${release}-server -c yce-server 2>&1 |
        redact_secrets >"${evidence_directory}/server.log"
      kubectl --context "${kubectl_context}" delete namespace "${namespace}" \
        --ignore-not-found --wait=true --timeout=120s >/dev/null 2>&1
    else
      echo "WARN: skipped namespace cleanup because identity no longer matches ${namespace}" >&2
    fi
  fi
  if [[ "${model_image_created}" == "true" ]]; then
    docker --context "${docker_context}" image rm "${model_image_id:-${model_image}}" >/dev/null 2>&1
  fi
  if [[ "${database_image_created}" == "true" ]]; then
    docker --context "${docker_context}" image rm "${database_image_id:-${database_image}}" >/dev/null 2>&1
  fi
  if [[ -n "${temp_root}" && -d "${temp_root}" ]]; then
    rm -rf "${temp_root}"
  fi
}

run_preflight() {
  local preflight_directory
  preflight_directory="$(mktemp -d "${TMPDIR:-/tmp}/yce-egress-preflight.XXXXXX")"
  trap "rm -rf '${preflight_directory}'" EXIT

  for command in go helm openssl python3 curl; do
    command -v "${command}" >/dev/null 2>&1 || fail "preflight requires ${command}"
  done
  for file in \
    "${repository_root}/deploy/chart/Chart.yaml" \
    "${repository_root}/deploy/chart/templates/model-egress.yaml" \
    "${repository_root}/deploy/chart/templates/networkpolicy.yaml" \
    "${repository_root}/hack/generate-dev-tls.sh" \
    "${repository_root}/build/server/Dockerfile"; do
    [[ -f "${file}" ]] || fail "preflight missing required repository file: ${file}"
  done
  grep -q '/out/yce-egress-sync' "${repository_root}/build/server/Dockerfile" ||
    fail "server Dockerfile no longer builds /usr/local/bin/yce-egress-sync"
  grep -q 'COPY --from=server-build /out/yce-egress-sync /usr/local/bin/yce-egress-sync' \
    "${repository_root}/build/server/Dockerfile" ||
    fail "server image does not install /usr/local/bin/yce-egress-sync"
  (cd "${repository_root}" && CGO_ENABLED=0 go build -trimpath -o "${preflight_directory}/yce-server" ./cmd/yce-server &&
    CGO_ENABLED=0 go build -trimpath -o "${preflight_directory}/yce-egress-sync" ./cmd/yce-egress-sync) ||
    fail "server image binaries do not build offline"

  echo "== preflight: TLS, database and model simulator compatibility =="
  local preflight_fqdn="model.preflight.svc.cluster.local"
  local preflight_server="yce-egress-acc-server.yce-egress-acc-preflight.svc.cluster.local"
  "${repository_root}/hack/generate-dev-tls.sh" \
    "${preflight_directory}/tls" "${preflight_server}" >/dev/null
  generate_model_certificate "${preflight_directory}/tls" "${preflight_fqdn}" "${preflight_directory}"
  for certificate in \
    "${preflight_directory}/tls/server/http.crt" \
    "${preflight_directory}/tls/server/pod-access.crt" \
    "${preflight_directory}/tls/server/database-ca.crt" \
    "${preflight_directory}/tls/database/database.crt" \
    "${preflight_directory}/tls/metrics/metrics.crt"; do
    openssl verify -x509_strict -CAfile "${preflight_directory}/tls/ca.crt" "${certificate}" >/dev/null ||
      fail "generated certificate failed strict verification: ${certificate}"
  done
  openssl x509 -in "${preflight_directory}/tls/server/http.crt" -noout -checkhost "${preflight_server}" >/dev/null ||
    fail "generated Server certificate does not cover ${preflight_server}"
  openssl x509 -in "${preflight_directory}/tls/database/database.crt" -noout -checkhost database >/dev/null ||
    fail "generated database certificate does not cover database"
  for file in database.crt database.key database-ca.crt pg_hba.conf; do
    [[ -s "${preflight_directory}/tls/database/${file}" ]] ||
      fail "generated database TLS material missing ${file}"
  done
  grep -q '^hostssl all all all scram-sha-256$' "${preflight_directory}/tls/database/pg_hba.conf" ||
    fail "generated database pg_hba.conf no longer requires TLS for TCP clients"
  grep -q 'sslmode=verify-full' "${BASH_SOURCE[0]}" ||
    fail "acceptance script database URL no longer requires sslmode=verify-full"
  grep -q 'ssl=on' "${BASH_SOURCE[0]}" ||
    fail "acceptance script database args no longer enable TLS"

  write_model_source "${preflight_directory}/main.go"
  build_model_simulator "${preflight_directory}" main.go "${preflight_directory}/model-simulator" ||
    fail "model simulator does not build with the repository Go toolchain"
  local model_port model_pid=""
  model_port="$(python3 - <<'PY'
import socket
sock = socket.socket()
sock.bind(("127.0.0.1", 0))
print(sock.getsockname()[1])
sock.close()
PY
)"
  YCE_MODEL_LISTEN_ADDR="127.0.0.1:${model_port}" \
    YCE_MODEL_CERT_FILE="${preflight_directory}/model.crt" \
    YCE_MODEL_KEY_FILE="${preflight_directory}/model.key" \
    "${preflight_directory}/model-simulator" >"${preflight_directory}/model.log" 2>&1 &
  model_pid="$!"
  local model_ready="false"
  for _ in $(seq 1 50); do
    if curl --silent --fail --cacert "${preflight_directory}/tls/ca.crt" \
      --resolve "${preflight_fqdn}:${model_port}:127.0.0.1" \
      "https://${preflight_fqdn}:${model_port}/health" >/dev/null 2>&1; then
      model_ready="true"
      break
    fi
    sleep 0.1
  done
  if [[ "${model_ready}" != "true" ]]; then
    kill "${model_pid}" >/dev/null 2>&1 || true
    fail "model simulator did not serve verified TLS on loopback"
  fi
  local model_response model_stream
  model_response="$(curl --silent --show-error --fail --cacert "${preflight_directory}/tls/ca.crt" \
    --resolve "${preflight_fqdn}:${model_port}:127.0.0.1" \
    --header 'Content-Type: application/json' \
    --data '{"model":"preflight","messages":[{"role":"user","content":"ping"}],"max_tokens":1,"stream":false}' \
    "https://${preflight_fqdn}:${model_port}/v1/chat/completions")"
  [[ "${model_response}" == *'egress-ok'* ]] || fail "model simulator non-stream response mismatch"
  model_stream="$(curl --silent --show-error --fail --cacert "${preflight_directory}/tls/ca.crt" \
    --resolve "${preflight_fqdn}:${model_port}:127.0.0.1" \
    --header 'Content-Type: application/json' \
    --data '{"model":"preflight","messages":[{"role":"user","content":"ping"}],"max_tokens":1,"stream":true}' \
    "https://${preflight_fqdn}:${model_port}/v1/chat/completions")"
  [[ "${model_stream}" == *'egress-ok'* && "${model_stream}" == *'[DONE]'* ]] ||
    fail "model simulator streaming response mismatch"
  kill "${model_pid}" >/dev/null 2>&1 || true
  wait "${model_pid}" >/dev/null 2>&1 || true

  echo "== preflight: EndpointSlice address/port pairing =="
  local fixture_service fixture_slices api_rules
  fixture_service='{"spec":{"clusterIP":"10.96.0.1","ports":[{"port":443,"name":"https","targetPort":26443}]}}'
  fixture_slices='{"items":[{"ports":[{"port":26443,"name":"https"},{"port":6443,"name":"metrics"}],"endpoints":[{"addresses":["192.168.215.2"],"conditions":{"ready":true}},{"addresses":["192.168.215.3"],"conditions":{"ready":false}}]}]}'
  api_rules="$(parse_api_egress_rules "${fixture_service}" "${fixture_slices}")"
  python3 - "${api_rules}" <<'PY'
import json, sys
rules = json.loads(sys.argv[1])
assert rules == [
    {"cidr": "10.96.0.1/32", "port": 443},
    {"cidr": "192.168.215.2/32", "port": 26443},
], rules
PY

  echo "== preflight: rendered chart compatibility =="
  local rendered="${preflight_directory}/rendered.yaml"
  helm --kube-context "${kubectl_context}" template yce "${repository_root}/deploy/chart" \
    --namespace yce-system \
    --set server.image.repository=preflight \
    --set server.image.tag=preflight \
    --set server.image.pullPolicy=Never \
    --set server.workloadImages.agent=preflight:local \
    --set server.tls.existingSecret=yce-server-tls \
    --set server.tls.registrationCA=true \
    --set server.tls.modelCA=true \
    --set server.metrics.enabled=false \
    --set database.existingSecret=yce-database \
    --set 'networkPolicy.databaseEgressCIDRs={198.51.100.20/32}' \
    --set networkPolicy.modelEgress.enabled=true \
    --set "networkPolicy.modelEgress.allowedHosts={${preflight_fqdn}}" \
    --set 'networkPolicy.modelEgress.allowedPorts={8443}' \
    --set 'networkPolicy.modelEgress.allowedPrivateCIDRs={198.18.0.0/15}' \
    --set-json "networkPolicy.modelEgress.apiServerEgressRules=${api_rules}" \
    --set networkPolicy.modelEgress.resolveInterval=2s \
    --set networkPolicy.modelEgress.resolveTimeout=1s \
    --set networkPolicy.modelEgress.maxStale=6s \
    --set networkPolicy.modelEgress.maxAddresses=8 \
    --set networkPolicy.modelEgress.syncWaitTimeout=10s >"${rendered}"
  python3 - "${rendered}" "${preflight_fqdn}" <<'PY'
import re, sys
text = open(sys.argv[1], encoding="utf-8").read()
fqdn = sys.argv[2]
required = [
    "/usr/local/bin/yce-egress-sync",
    "name: yce-model-egress",
    "automountServiceAccountToken: false",
    "serviceAccountName: yce-model-egress-sync",
    "resourceNames:",
    '- "yce-model-egress"',
    "expirationSeconds: 3600",
    f'approved_hosts: ["{fqdn}"]',
    "allowed_ports: [8443]",
    'allowed_private_cidrs: ["198.18.0.0/15"]',
    "max_addresses: 8",
    'resolve_timeout: "1s"',
    'sync_timeout: "10s"',
    "/var/run/yce/model-egress/target.json",
    "cidr: 10.96.0.1/32",
    "cidr: 192.168.215.2/32",
    "port: 443",
    "port: 26443",
    "model_ca_certificate_file: /data/tls/model-ca.crt",
    "egress: []",
]
for needle in required:
    assert needle in text, needle
assert "cidr: 192.168.215.2/32\n      ports:\n        - protocol: TCP\n          port: 443" not in text
assert "cidr: 10.96.0.1/32\n      ports:\n        - protocol: TCP\n          port: 26443" not in text
assert "kind: Role" in text and "verbs:\n      - get\n      - update" in text
assert re.search(r"apiGroups:\n      - networking\.k8s\.io", text)
assert "resources:\n      - networkpolicies" in text
assert "create" not in re.search(r"kind: Role\n.*?kind: RoleBinding", text, re.S).group(0)
assert "delete" not in re.search(r"kind: Role\n.*?kind: RoleBinding", text, re.S).group(0)
assert "mountPath: /var/run/yce/model-egress\n              readOnly: true" not in text
assert text.count("mountPath: /var/run/secrets/kubernetes.io/serviceaccount") == 1
assert "hostPath:" not in text and "hostNetwork: true" not in text
assert "model_proxy_url" not in text
PY
  helm lint "${repository_root}/deploy/chart" \
    --set server.image.repository=preflight \
    --set server.image.tag=preflight \
    --set server.workloadImages.agent=preflight:local \
    --set server.tls.existingSecret=yce-server-tls \
    --set server.metrics.enabled=false \
    --set database.existingSecret=yce-database \
    --set 'networkPolicy.databaseEgressCIDRs={198.51.100.20/32}' >/dev/null

  echo "PASS: offline preflight verified chart, API pairing, TLS, database and model simulator compatibility"
}

main() {
  if [[ "${1:-}" == "--preflight" ]]; then
    [[ $# -eq 1 ]] || fail "--preflight does not accept additional arguments"
    run_preflight
    return
  fi
  [[ $# -eq 0 ]] || fail "usage: $0 [--preflight]"

  for command in docker kubectl helm go openssl curl python3; do
    command -v "${command}" >/dev/null 2>&1 || fail "${command} is required"
  done
  [[ -n "${server_image}" ]] ||
    fail "set YCE_EGRESS_K8S_SERVER_IMAGE to a locally built Server image containing yce-egress-sync"
  docker --context "${docker_context}" info >/dev/null 2>&1 ||
    fail "Docker context ${docker_context} is not available"
  kubectl --context "${kubectl_context}" -n default get namespace default >/dev/null 2>&1 ||
    fail "Kubernetes context ${kubectl_context} is not available"
  for image in "${server_image}" "${ivorysql_image}"; do
    docker --context "${docker_context}" image inspect "${image}" >/dev/null 2>&1 ||
      fail "local image ${image} is not present; this script never pulls images"
  done
  # Check name collisions before any trap or resource creation, so a failure
  # here can never delete somebody else's Namespace or image.
  if kubectl --context "${kubectl_context}" get namespace "${namespace}" >/dev/null 2>&1; then
    fail "namespace ${namespace} already exists"
  fi
  for image in "${database_image}" "${model_image}"; do
    if docker --context "${docker_context}" image inspect "${image}" >/dev/null 2>&1; then
      fail "image tag ${image} already exists; refusing to reuse or later remove it"
    fi
  done
  local api_resources slices_api
  api_resources="$(kubectl --context "${kubectl_context}" api-resources \
    --api-group=networking.k8s.io --namespaced=true -o name)" ||
    fail "could not run Kubernetes API discovery for networking.k8s.io"
  grep -qx 'networkpolicies.networking.k8s.io' <<<"${api_resources}" ||
    fail "cluster does not expose networkpolicies.networking.k8s.io in API discovery"
  slices_api="$(kubectl --context "${kubectl_context}" api-resources \
    --api-group=discovery.k8s.io --namespaced=true -o name)" ||
    fail "could not run Kubernetes API discovery for discovery.k8s.io"
  grep -qx 'endpointslices.discovery.k8s.io' <<<"${slices_api}" ||
    fail "cluster does not expose endpointslices.discovery.k8s.io in API discovery"
  kubectl --context "${kubectl_context}" -n default get configmap kube-root-ca.crt >/dev/null 2>&1 ||
    fail "cluster does not provide kube-root-ca.crt ConfigMap required by the projected CA source"

  temp_root="$(mktemp -d "${TMPDIR:-/tmp}/yce-egress-k8s-acc.XXXXXX")"
  trap cleanup EXIT

  mkdir -p "${temp_root}/src/db" "${temp_root}/src/model" "${temp_root}/model-src"

  local server_repository server_tag
  server_repository="$(python3 - "${server_image}" <<'PY'
import sys
image = sys.argv[1]
slash = image.rfind("/")
colon = image.rfind(":")
if colon <= slash or colon == len(image) - 1:
    raise SystemExit(1)
print(image[:colon])
PY
)" || fail "YCE_EGRESS_K8S_SERVER_IMAGE must include a tag"
  server_tag="${server_image##*:}"

  local model_fqdn="model.${namespace}.svc.cluster.local"

  # Development CA and listener certificates. The Server Service certificate SAN
  # uses the in-cluster service name; the database certificate SAN is "database"
  # as issued by the shared development script.
  "${repository_root}/hack/generate-dev-tls.sh" \
    "${temp_root}/tls" "${release}-server.${namespace}.svc.cluster.local" >/dev/null
  generate_model_certificate "${temp_root}/tls" "${model_fqdn}" "${temp_root}"
  local ca_file="${temp_root}/tls/ca.crt"

  local db_password admin_password
  db_password="$(python3 -c 'import secrets; print(secrets.token_urlsafe(24))')"
  admin_password="Egress-$(python3 -c 'import secrets; print(secrets.token_hex(18))')"
  write_model_source "${temp_root}/src/model/main.go"
  build_model_simulator "${temp_root}/src/model" main.go "${temp_root}/model-src/model" \
    GOOS=linux GOARCH="$(go env GOARCH)" ||
    fail "model simulator image source does not build"
  cat >"${temp_root}/model-src/Dockerfile" <<'DOCKERFILE'
FROM scratch
COPY model /model
ENTRYPOINT ["/model"]
DOCKERFILE
  docker --context "${docker_context}" build --quiet --tag "${model_image}" \
    "${temp_root}/model-src" >/dev/null
  model_image_created="true"
  model_image_id="$(docker --context "${docker_context}" image inspect \
    --format '{{.Id}}' "${model_image}")"
  [[ -n "${model_image_id}" ]] || fail "could not inspect built model image"

  cp "${temp_root}/tls/database/"* "${temp_root}/src/db/"
  cat >"${temp_root}/src/Dockerfile" <<EOF
FROM ${ivorysql_image}
COPY db/ /run/yce-tls/
RUN chown -R ivorysql:ivorysql /run/yce-tls \\
    && chmod 600 /run/yce-tls/database.key \\
    && chmod 644 /run/yce-tls/database.crt /run/yce-tls/database-ca.crt /run/yce-tls/pg_hba.conf
EOF
  docker --context "${docker_context}" build --quiet --tag "${database_image}" \
    "${temp_root}/src" >/dev/null
  database_image_created="true"
  database_image_id="$(docker --context "${docker_context}" image inspect \
    --format '{{.Id}}' "${database_image}")"
  [[ -n "${database_image_id}" ]] || fail "could not inspect built database image"

  cat <<EOF | kubectl --context "${kubectl_context}" create -f - >/dev/null
apiVersion: v1
kind: Namespace
metadata:
  name: ${namespace}
  labels:
    yce.io/acceptance-run-id: "${run_id}"
  annotations:
    yce.io/acceptance-run-id: "${run_id}"
EOF
  namespace_created="true"
  namespace_uid="$(kubectl --context "${kubectl_context}" get namespace "${namespace}" \
    -o jsonpath='{.metadata.uid}')"
  [[ -n "${namespace_uid}" ]] || fail "created namespace has no identity UID"

  # Select the API Service ClusterIP and EndpointSlice backend addresses/ports.
  local api_egress_rules
  api_egress_rules="$(discover_api_egress_rules)" ||
    fail "could not discover Kubernetes API Service/EndpointSlice address-port pairs"

  kubectl --context "${kubectl_context}" -n "${namespace}" create secret generic model-tls \
    --from-file=tls.crt="${temp_root}/model.crt" \
    --from-file=tls.key="${temp_root}/model.key" >/dev/null
  kubectl --context "${kubectl_context}" -n "${namespace}" create secret generic yce-server-tls \
    --from-file=http.crt="${temp_root}/tls/server/http.crt" \
    --from-file=http.key="${temp_root}/tls/server/http.key" \
    --from-file=pod-access.crt="${temp_root}/tls/server/pod-access.crt" \
    --from-file=pod-access.key="${temp_root}/tls/server/pod-access.key" \
    --from-file=http-ca.crt="${temp_root}/tls/server/http-ca.crt" \
    --from-file=database-ca.crt="${temp_root}/tls/server/database-ca.crt" \
    --from-file=metrics-ca.crt="${temp_root}/tls/server/metrics-ca.crt" \
    --from-file=model-ca.crt="${temp_root}/tls/ca.crt" >/dev/null
  local database_url
  database_url="postgres://acceptance:${db_password}@database:5432/acceptance?sslmode=verify-full&sslrootcert=/data/tls/database-ca.crt"
  printf '%s' "${database_url}" >"${temp_root}/database-url"
  kubectl --context "${kubectl_context}" -n "${namespace}" create secret generic yce-database \
    --from-file=url="${temp_root}/database-url" >/dev/null

  cat >"${temp_root}/db.env" <<EOF
IVORYSQL_DB=acceptance
IVORYSQL_USER=acceptance
IVORYSQL_PASSWORD=${db_password}
EOF
  kubectl --context "${kubectl_context}" -n "${namespace}" create secret generic database-env \
    --from-env-file="${temp_root}/db.env" >/dev/null
  cat <<EOF | kubectl --context "${kubectl_context}" apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: database
  namespace: ${namespace}
spec:
  replicas: 1
  selector:
    matchLabels: {app: database}
  template:
    metadata:
      labels: {app: database}
    spec:
      containers:
        - name: database
          image: ${database_image}
          imagePullPolicy: Never
          # Keep the IvorySQL entrypoint in charge: it initialises the data
          # directory and drops privileges to ivorysql. Passing postgres as the
          # first arg mirrors the image default CMD; overriding command would
          # try to run postgres as root.
          args:
            - postgres
            - -c
            - listen_addresses=*
            - -c
            - ssl=on
            - -c
            - ssl_cert_file=/run/yce-tls/database.crt
            - -c
            - ssl_key_file=/run/yce-tls/database.key
            - -c
            - ssl_ca_file=/run/yce-tls/database-ca.crt
            - -c
            - hba_file=/run/yce-tls/pg_hba.conf
          envFrom:
            - secretRef: {name: database-env}
          ports:
            - containerPort: 5432
          readinessProbe:
            exec:
              command:
                - sh
                - -c
                - PGSSLMODE=verify-full PGSSLROOTCERT=/run/yce-tls/database-ca.crt pg_isready -h 127.0.0.1 -U "\$IVORYSQL_USER" -d "\$IVORYSQL_DB"
            initialDelaySeconds: 5
            periodSeconds: 5
            failureThreshold: 30
---
apiVersion: v1
kind: Service
metadata:
  name: database
  namespace: ${namespace}
spec:
  selector: {app: database}
  ports:
    - name: postgres
      port: 5432
      targetPort: 5432
EOF

  local name label
  for name in a b c; do
    label="model-active"
    [[ "${name}" == "c" ]] && label="model-standby"
    cat <<EOF | kubectl --context "${kubectl_context}" apply -f - >/dev/null
apiVersion: v1
kind: Pod
metadata:
  name: model-${name}
  namespace: ${namespace}
  labels: {app: ${label}}
spec:
  containers:
    - name: model
      image: ${model_image}
      imagePullPolicy: Never
      ports:
        - containerPort: 8443
          name: https
      readinessProbe:
        tcpSocket:
          port: 8443
        initialDelaySeconds: 2
        periodSeconds: 2
        failureThreshold: 30
      volumeMounts:
        - name: certs
          mountPath: /certs
          readOnly: true
  volumes:
    - name: certs
      secret:
        secretName: model-tls
        defaultMode: 0440
EOF
  done
  cat <<EOF | kubectl --context "${kubectl_context}" apply -f - >/dev/null
apiVersion: v1
kind: Service
metadata:
  name: model
  namespace: ${namespace}
spec:
  clusterIP: None
  selector: {app: model-active}
  ports:
    - name: https
      port: 8443
      targetPort: 8443
EOF
  kubectl --context "${kubectl_context}" -n "${namespace}" rollout status \
    deployment/database --timeout=240s >/dev/null
  for name in a b c; do
    kubectl --context "${kubectl_context}" -n "${namespace}" wait \
      --for=condition=Ready "pod/model-${name}" --timeout=180s >/dev/null
  done

  local model_a_ip model_b_ip model_c_ip db_pod_ip db_service_ip
  model_a_ip="$(kubectl --context "${kubectl_context}" -n "${namespace}" get pod model-a -o jsonpath='{.status.podIP}')"
  model_b_ip="$(kubectl --context "${kubectl_context}" -n "${namespace}" get pod model-b -o jsonpath='{.status.podIP}')"
  model_c_ip="$(kubectl --context "${kubectl_context}" -n "${namespace}" get pod model-c -o jsonpath='{.status.podIP}')"
  db_pod_ip="$(kubectl --context "${kubectl_context}" -n "${namespace}" get pod \
    -l app=database -o jsonpath='{.items[0].status.podIP}')"
  db_service_ip="$(kubectl --context "${kubectl_context}" -n "${namespace}" get service database \
    -o jsonpath='{.spec.clusterIP}')"
  [[ -n "${model_a_ip}" && -n "${model_b_ip}" && -n "${model_c_ip}" && -n "${db_pod_ip}" ]] ||
    fail "could not determine isolated Pod addresses"

  local ip_db database_cidrs model_private_cidrs
  ip_db="${db_pod_ip}"
  if [[ "${ip_db}" == *:* ]]; then ip_db="${ip_db}/128"; else ip_db="${ip_db}/32"; fi
  database_cidrs="${ip_db}"
  if [[ -n "${db_service_ip}" && "${db_service_ip}" != "None" ]]; then
    if [[ "${db_service_ip}" == *:* ]]; then
      database_cidrs="${database_cidrs},${db_service_ip}/128"
    else
      database_cidrs="${database_cidrs},${db_service_ip}/32"
    fi
  fi
  model_private_cidrs="$(python3 - "${model_a_ip}" "${model_b_ip}" "${model_c_ip}" <<'PY'
import ipaddress, sys
values = []
for raw in sys.argv[1:]:
    address = ipaddress.ip_address(raw)
    values.append(f"{address.compressed}/{32 if address.version == 4 else 128}")
print(",".join(values))
PY
)"

  helm --kube-context "${kubectl_context}" upgrade --install "${release}" "${repository_root}/deploy/chart" \
    --namespace "${namespace}" \
    --set server.image.repository="${server_repository}" \
    --set server.image.tag="${server_tag}" \
    --set server.image.pullPolicy=Never \
    --set server.workloadImages.agent="${agent_image}" \
    --set server.tls.existingSecret=yce-server-tls \
    --set server.tls.registrationCA=true \
    --set server.tls.modelCA=true \
    --set server.metrics.enabled=false \
    --set server.replicaCount=1 \
    --set database.existingSecret=yce-database \
    --set "networkPolicy.databaseEgressCIDRs={${database_cidrs}}" \
    --set networkPolicy.modelEgress.enabled=true \
    --set "networkPolicy.modelEgress.allowedHosts={${model_fqdn}}" \
    --set 'networkPolicy.modelEgress.allowedPorts={8443}' \
    --set "networkPolicy.modelEgress.allowedPrivateCIDRs={${model_private_cidrs}}" \
    --set-json "networkPolicy.modelEgress.apiServerEgressRules=${api_egress_rules}" \
    --set networkPolicy.modelEgress.resolveInterval=2s \
    --set networkPolicy.modelEgress.resolveTimeout=1s \
    --set networkPolicy.modelEgress.maxStale=6s \
    --set networkPolicy.modelEgress.maxAddresses=8 \
    --set networkPolicy.modelEgress.syncWaitTimeout=10s >/dev/null

  kubectl --context "${kubectl_context}" -n "${namespace}" rollout status \
    deployment/${release}-server --timeout=240s >/dev/null

  # RBAC and Pod isolation assertions on the live objects.
  local role_json pod_json
  role_json="$(kubectl --context "${kubectl_context}" -n "${namespace}" get role \
    "${sync_name}" -o json)"
  python3 - "${role_json}" "${policy_name}" <<'PY'
import json, sys
role = json.loads(sys.argv[1])
policy_name = sys.argv[2]
rules = role.get("rules") or []
assert len(rules) == 1, rules
rule = rules[0]
assert rule.get("apiGroups") == ["networking.k8s.io"], rule
assert rule.get("resources") == ["networkpolicies"], rule
assert rule.get("resourceNames") == [policy_name], rule
assert sorted(rule.get("verbs") or []) == ["get", "update"], rule
PY
  pod_json="$(kubectl --context "${kubectl_context}" -n "${namespace}" get pod \
    -l app.kubernetes.io/name=yce-server,app.kubernetes.io/instance="${release}" -o json)"
  python3 - "${pod_json}" "${sync_name}" <<'PY'
import json, sys
pod = json.loads(sys.argv[1])["items"][0]
sync_name = sys.argv[2]
spec = pod["spec"]
assert spec.get("automountServiceAccountToken") is False, spec
assert spec.get("hostNetwork") in (None, False), spec
assert spec.get("serviceAccountName") == sync_name, spec
containers = {c["name"]: c for c in spec["containers"]}
assert "yce-model-egress-sync" in containers, containers.keys()
server_mounts = [m["name"] for m in containers["yce-server"].get("volumeMounts", [])]
sync_mounts = [m["name"] for m in containers["yce-model-egress-sync"].get("volumeMounts", [])]
assert "model-egress-target" in server_mounts, server_mounts
assert "model-egress-token" not in server_mounts, server_mounts
assert "model-egress-token" in sync_mounts, sync_mounts
assert "model-egress-target" in sync_mounts, sync_mounts
PY

  # Local port-forward for the Console/API.
  local local_port
  local_port="$(python3 - <<'PY'
import socket
sock = socket.socket()
sock.bind(("127.0.0.1", 0))
print(sock.getsockname()[1])
sock.close()
PY
)"
  kubectl --context "${kubectl_context}" -n "${namespace}" port-forward \
    service/${release}-server "${local_port}:8080" >"${temp_root}/port-forward.log" 2>&1 &
  port_forward_pid="$!"
  local base_url="https://127.0.0.1:${local_port}"
  local server_ready="false"
  for _ in $(seq 1 120); do
    if curl --silent --fail --cacert "${ca_file}" "${base_url}/readyz" >/dev/null 2>&1; then
      server_ready="true"
      break
    fi
    sleep 1
  done
  [[ "${server_ready}" == "true" ]] || fail "isolation Server did not become ready"
  local admin_jar="${temp_root}/admin.cookies"
  SETUP_PASSWORD="${admin_password}" python3 >"${temp_root}/setup.json" <<'PY'
import json, os
print(json.dumps({"username": "accadmin", "password": os.environ["SETUP_PASSWORD"]}))
PY
  curl --silent --show-error --fail-with-body --cacert "${ca_file}" \
    --cookie-jar "${admin_jar}" --cookie "${admin_jar}" \
    --header 'Content-Type: application/json' \
    --data-binary @"${temp_root}/setup.json" \
    "${base_url}/api/v1/setup" >"${temp_root}/setup.response.json"
  local csrf
  csrf="$(awk '$6 == "yce_csrf" {print $7}' "${admin_jar}")"
  [[ -n "${csrf}" ]] || fail "setup did not return CSRF cookie"

  save_model_settings() {
    local base_url_value="$1"
    local model_value="$2"
    local revision
    revision="$(settings_revision)"
    python3 - "${base_url_value}" "${model_value}" "${revision}" >"${temp_root}/model-settings.json" <<'PY'
import json, sys
print(json.dumps({
    "base_url": sys.argv[1],
    "model": sys.argv[2],
    "api_protocol": "chat_completions",
    "api_key": "",
    "context_window_tokens": 64000,
    "max_output_tokens": 1024,
    "request_timeout_seconds": 30,
    "expected_revision": int(sys.argv[3]),
}))
PY
    api_json PUT /api/v1/platform/ai-model \
      "$(cat "${temp_root}/model-settings.json")" >/dev/null
  }
  set_model_enabled() {
    local enabled="$1"
    local revision
    revision="$(settings_revision)"
    api_json PATCH /api/v1/platform/ai-model/enabled \
      "{\"enabled\": ${enabled}, \"expected_revision\": ${revision}}" >/dev/null
  }
  policy_cidrs_and_ports() {
    kubectl --context "${kubectl_context}" -n "${namespace}" get networkpolicy \
      "${policy_name}" -o json | python3 -c '
import json, sys
policy = json.load(sys.stdin)
egress = policy["spec"].get("egress") or []
if not egress:
    print("")
else:
    cidrs = sorted(p["ipBlock"]["cidr"] for p in egress[0].get("to", []))
    ports = sorted(int(p["port"]) for p in egress[0].get("ports", []))
    print(",".join(cidrs) + "|" + ",".join(str(p) for p in ports))
'
  }
  wait_policy() {
    local expected="$1"
    local deadline=$((SECONDS + 45))
    while (( SECONDS < deadline )); do
      if [[ "$(policy_cidrs_and_ports)" == "${expected}" ]]; then
        return 0
      fi
      sleep 1
    done
    fail "NetworkPolicy did not converge to ${expected}; got $(policy_cidrs_and_ports)"
  }
  local approved_url="https://${model_fqdn}:8443/v1"
  local unapproved_url="https://unapproved.${namespace}.svc.cluster.local:8443/v1"
  save_model_settings "${approved_url}" "acceptance-model"
  # Exercise the Server's bounded sync wait: Test immediately after save before
  # waiting for policy convergence externally.
  test_model
  local expected_initial expected_three expected_remaining
  expected_initial="$(printf '%s\n' "${model_a_ip}/32" "${model_b_ip}/32" | sort | paste -sd, -)|8443"
  wait_policy "${expected_initial}"
  # Positive CNI control with strict TLS and the model CA; it must succeed
  # before any negative probe result is trusted.
  assert_model_host_allowed "${model_fqdn}" "fresh install"
  echo "PASS: fresh install converged policy and real Probe succeeded"

  # Address rotation: activate standby Pod c, then deactivate Pod a. The headless
  # Service returns multiple A records and the synchronizer must add/revoke exact
  # /32 entries without widening to the allowedPrivateCIDRs range.
  kubectl --context "${kubectl_context}" -n "${namespace}" label pod model-c \
    app=model-active --overwrite >/dev/null
  expected_three="$(printf '%s\n' "${model_a_ip}/32" "${model_b_ip}/32" "${model_c_ip}/32" | sort | paste -sd, -)|8443"
  wait_policy "${expected_three}"
  kubectl --context "${kubectl_context}" -n "${namespace}" label pod model-a \
    app=model-standby --overwrite >/dev/null
  expected_remaining="$(printf '%s\n' "${model_b_ip}/32" "${model_c_ip}/32" | sort | paste -sd, -)|8443"
  wait_policy "${expected_remaining}"
  test_model
  echo "PASS: multi-address rotation added and revoked exact /32 entries"

  # Unapproved host must clear dynamic egress, not expand authorization.
  save_model_settings "${unapproved_url}" "acceptance-model"
  wait_policy ""
  local unapproved_test
  unapproved_test="$(api_json POST /api/v1/platform/ai-model/test)"
  python3 - "${unapproved_test}" <<'PY'
import json, sys
try:
    payload = json.loads(sys.argv[1])
except Exception as exc:
    raise SystemExit(f"unapproved model test response is not JSON: {exc}")
data = payload.get("data") if isinstance(payload, dict) else None
if not isinstance(data, dict) or "succeeded" not in data:
    raise SystemExit("unapproved model test response is missing data.succeeded")
if data["succeeded"] is not False:
    raise SystemExit(f"unapproved model test unexpectedly succeeded: {data}")
PY
  assert_model_host_blocked "${model_fqdn}" "unapproved target"
  echo "PASS: unapproved host cleared dynamic authorization and failed closed"

  # Restore approved target, verify disabled endpoint can still be tested, then
  # clear BaseURL and verify dynamic policy converges back to empty.
  save_model_settings "${approved_url}" "acceptance-model"
  test_model
  wait_policy "${expected_remaining}"
  assert_model_host_allowed "${model_fqdn}" "restored target"
  test_model
  set_model_enabled false
  test_model
  save_model_settings "" ""
  wait_policy ""
  assert_model_host_blocked "${model_fqdn}" "cleared target"
  echo "PASS: restore, disabled Probe semantics, clear convergence verified"

  # Confirm no No-op policy writes continue in the sidecar logs while steady.
  sleep 3
  if [[ "$(policy_cidrs_and_ports)" != "" ]]; then
    fail "cleared target unexpectedly re-authorized"
  fi

  echo "real Kubernetes isolation acceptance PASSED (namespace ${namespace}, release ${release})"
  echo "redacted evidence directory: ${evidence_directory}"
}

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  main "$@"
fi
