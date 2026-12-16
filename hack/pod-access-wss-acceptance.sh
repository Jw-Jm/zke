#!/usr/bin/env bash
#
# Authenticated Pod Access and Pod terminal acceptance on an isolated OrbStack
# Kubernetes cluster.
#
# This is the repeatable entry for the part unit tests cannot prove: a fresh
# Server and IvorySQL, a real Agent registered through the real enrollment
# endpoint, a real QUIC/mTLS connection, a dedicated test Pod, and a browser-
# shaped HTTPS/WSS client. It verifies:
#
#   - trusted HTTPS login with the generated development CA;
#   - a least-privilege Project role (cluster.read, cluster.pod.exec,
#     cluster.pod.port_forward only);
#   - Pod Access activation and the Pod's actual response body;
#   - WSS terminal send, harmless marker, and clean disconnect;
#   - unauthenticated, no-binding, protected Agent Namespace, cross-origin and
#     session-binding refusals;
#   - revocation closes an open terminal and is audited as denied;
#   - activation expiry returns 410;
#   - audit records the operations and target without terminal/Pod content.
#
# Everything it creates is uniquely named by this run. Existing yce-system and
# zke-system resources, cluster-scoped objects and user data are never touched
# or deleted. The temporary directory holding tokens and certificates is
# removed on exit; only a redacted evidence directory is kept.
#
# Prerequisites: Docker with the OrbStack context, kubectl with the OrbStack
# context, Go, curl, OpenSSL and Python 3. Images:
#   YCE_ACCEPTANCE_SERVER_IMAGE (default yce-server:orb-1214121104)
#   YCE_ACCEPTANCE_AGENT_IMAGE  (default yce-agent:orb-1214121104)
#   YCE_ACCEPTANCE_IVORYSQL_IMAGE (default ivorysql/ivorysql:5.6-bookworm)
# They must already exist locally; this script never pulls or publishes an
# image and never uses a public registry.
#
# Usage: hack/pod-access-wss-acceptance.sh

set -euo pipefail

repository_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
docker_context="${DOCKER_CONTEXT:-orbstack}"
kubectl_context="${YCE_ACCEPTANCE_KUBECTL_CONTEXT:-orbstack}"
server_image="${YCE_ACCEPTANCE_SERVER_IMAGE:-yce-server:orb-1214121104}"
agent_image="${YCE_ACCEPTANCE_AGENT_IMAGE:-yce-agent:orb-1214121104}"
ivorysql_image="${YCE_ACCEPTANCE_IVORYSQL_IMAGE:-ivorysql/ivorysql:5.6-bookworm}"
run_id="$(date +%s)-${RANDOM}"
temp_root="$(mktemp -d "${TMPDIR:-/tmp}/yce-pod-access-acceptance.XXXXXX")"
evidence_directory="${TMPDIR:-/tmp}/yce-pod-access-acceptance-evidence-${run_id}"
agent_namespace="yce-acc-agent-${run_id}"
app_namespace="yce-acc-app-${run_id}"
network_name="yce-acc-net-${run_id}"
database_container="yce-acc-db-${run_id}"
server_container="yce-acc-server-${run_id}"
database_image="yce-acc-db-${run_id}:local"
web_image="yce-acc-web-${run_id}:local"
cleanup_done="false"

umask 077

cleanup() {
  [[ "${cleanup_done}" == "true" ]] && return
  cleanup_done="true"
  set +e
  kubectl --context "${kubectl_context}" get namespace "${app_namespace}" >/dev/null 2>&1 &&
    kubectl --context "${kubectl_context}" -n "${app_namespace}" logs acc-test-pod \
      >"${evidence_directory}/pod.log" 2>&1
  kubectl --context "${kubectl_context}" get namespace "${agent_namespace}" >/dev/null 2>&1 &&
    kubectl --context "${kubectl_context}" -n "${agent_namespace}" logs deployment/yce-agent \
      >"${evidence_directory}/agent.log" 2>&1
  if docker --context "${docker_context}" inspect "${server_container}" >/dev/null 2>&1; then
    docker --context "${docker_context}" logs "${server_container}" 2>&1 |
      sed -E 's/(token|password|secret|cookie)([=:][^ ]*)?/\1=<redacted>/Ig' \
        >"${evidence_directory}/server.log" 2>/dev/null
  fi
  kubectl --context "${kubectl_context}" delete namespace "${app_namespace}" \
    --ignore-not-found --wait=false >/dev/null 2>&1
  kubectl --context "${kubectl_context}" delete namespace "${agent_namespace}" \
    --ignore-not-found --wait=false >/dev/null 2>&1
  docker --context "${docker_context}" rm -f "${server_container}" >/dev/null 2>&1
  docker --context "${docker_context}" rm -f "${database_container}" >/dev/null 2>&1
  docker --context "${docker_context}" network rm "${network_name}" >/dev/null 2>&1
  docker --context "${docker_context}" rmi -f "${database_image}" >/dev/null 2>&1
  docker --context "${docker_context}" rmi -f "${web_image}" >/dev/null 2>&1
  rm -rf "${temp_root}"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || fail "$1 is required"
}

for command in docker kubectl go curl openssl python3; do
  require_command "${command}"
done

docker --context "${docker_context}" info >/dev/null 2>&1 ||
  fail "Docker context ${docker_context} is not available"
kubectl --context "${kubectl_context}" get namespace default >/dev/null 2>&1 ||
  fail "Kubernetes context ${kubectl_context} is not available"
for image in "${server_image}" "${agent_image}" "${ivorysql_image}"; do
  docker --context "${docker_context}" image inspect "${image}" >/dev/null 2>&1 ||
    fail "image ${image} is not present locally"
done

mkdir -p "${temp_root}/data/pki" "${temp_root}/data/helm" \
  "${evidence_directory}" "${temp_root}/src/database" "${temp_root}/web"

# The development CA and every listener leaf. host.docker.internal is the name
# the in-cluster Agent uses for the Server; 127.0.0.1 is what the browser and
# curl use for Pod Access. The certificate script is the same one Compose uses.
"${repository_root}/hack/generate-dev-tls.sh" "${temp_root}/tls" host.docker.internal >/dev/null
for leaf in "${temp_root}"/tls/server/*.crt "${temp_root}"/tls/database/*.crt \
  "${temp_root}"/tls/metrics/*.crt; do
  openssl verify -x509_strict -CAfile "${temp_root}/tls/ca.crt" "${leaf}" >/dev/null ||
    fail "strict verification failed for ${leaf}"
done
ca_file="${temp_root}/tls/ca.crt"

read -r http_port pod_access_port quic_port <<<"$(python3 - <<'PY'
import socket
sockets = []
ports = []
for kind in (socket.SOCK_STREAM, socket.SOCK_STREAM, socket.SOCK_DGRAM):
    sock = socket.socket(socket.AF_INET, kind)
    sock.bind(("127.0.0.1", 0))
    sockets.append(sock)
    ports.append(sock.getsockname()[1])
print(*ports)
for sock in sockets:
    sock.close()
PY
)"
[[ "${http_port}" != "${pod_access_port}" ]] || fail "allocated duplicate HTTP ports"

database_password="$(python3 -c 'import secrets; print(secrets.token_urlsafe(24))')"
admin_password="Pod-$(python3 -c 'import secrets; print(secrets.token_hex(18))')"
cat >"${temp_root}/db.env" <<EOF
IVORYSQL_DB=acceptance
IVORYSQL_USER=acceptance
IVORYSQL_PASSWORD=${database_password}
POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256
EOF

cp "${temp_root}/tls/database/"* "${temp_root}/src/database/"
cat >"${temp_root}/src/Dockerfile" <<'DOCKERFILE'
FROM ivorysql/ivorysql:5.6-bookworm
COPY database/ /run/yce-tls/
RUN chown -R ivorysql:ivorysql /run/yce-tls \
    && chmod 600 /run/yce-tls/database.key \
    && chmod 644 /run/yce-tls/database.crt /run/yce-tls/database-ca.crt /run/yce-tls/pg_hba.conf
DOCKERFILE
docker --context "${docker_context}" build --quiet --tag "${database_image}" \
  "${temp_root}/src" >/dev/null

docker --context "${docker_context}" network create "${network_name}" >/dev/null
docker --context "${docker_context}" run --detach --name "${database_container}" \
  --network "${network_name}" --network-alias database \
  --env-file "${temp_root}/db.env" \
  "${database_image}" postgres \
  -c listen_addresses='*' -c ssl=on \
  -c ssl_cert_file=/run/yce-tls/database.crt \
  -c ssl_key_file=/run/yce-tls/database.key \
  -c ssl_ca_file=/run/yce-tls/database-ca.crt \
  -c hba_file=/run/yce-tls/pg_hba.conf >/dev/null

database_ready="false"
for _ in $(seq 1 90); do
  if docker --context "${docker_context}" exec "${database_container}" sh -c \
    'PGPASSWORD="$IVORYSQL_PASSWORD" PGSSLMODE=verify-full PGSSLROOTCERT=/run/yce-tls/database-ca.crt psql "host=127.0.0.1 user=$IVORYSQL_USER dbname=$IVORYSQL_DB" -c "select 1"' \
    >/dev/null 2>&1; then
    database_ready="true"
    break
  fi
  sleep 1
done
[[ "${database_ready}" == "true" ]] || fail "isolated TLS IvorySQL did not become ready"

cat >"${temp_root}/server.env" <<EOF
YCE_DATABASE_URL=postgres://acceptance:${database_password}@database:5432/acceptance?sslmode=verify-full&sslrootcert=/data/tls/database-ca.crt
YCE_POD_ACCESS_EXTERNAL_URL=https://127.0.0.1:${pod_access_port}
YCE_AGENT_PKI_DIRECTORY=/data/pki
YCE_AGENT_INSTALL_PUBLIC_HTTP_URL=https://host.docker.internal:${http_port}
YCE_AGENT_INSTALL_PUBLIC_QUIC_ADDRESS=host.docker.internal:${quic_port}
YCE_AGENT_INSTALL_REGISTRATION_CA_CERTIFICATE_FILE=/data/tls/http-ca.crt
YCE_WORKLOAD_IMAGES_AGENT=${agent_image}
YCE_OBSERVABILITY_METRICS_ENABLED=false
EOF

docker --context "${docker_context}" run --detach --name "${server_container}" \
  --network "${network_name}" \
  --env-file "${temp_root}/server.env" \
  --publish "127.0.0.1:${http_port}:8080" \
  --publish "127.0.0.1:${pod_access_port}:8081" \
  --publish "127.0.0.1:${quic_port}:8443/udp" \
  --volume "${temp_root}/tls/server:/data/tls:ro" \
  --volume "${temp_root}/data:/data" \
  "${server_image}" >/dev/null

base_url="https://127.0.0.1:${http_port}"
server_ready="false"
for _ in $(seq 1 120); do
  if curl --silent --fail --cacert "${ca_file}" "${base_url}/readyz" >/dev/null 2>&1; then
    server_ready="true"
    break
  fi
  sleep 1
done
[[ "${server_ready}" == "true" ]] || fail "isolated YCE Server did not become ready"

admin_jar="${temp_root}/admin.cookies"
setup_status="$(curl --silent --show-error --cacert "${ca_file}" "${base_url}/api/v1/setup")"
python3 - "${setup_status}" <<'PY' || fail "isolated Server did not report a fresh setup"
import json, sys
if json.loads(sys.argv[1])["data"]["required"] is not True:
    raise SystemExit(1)
PY
python3 - "${admin_password}" >"${temp_root}/setup.json" <<'PY'
import json, sys
print(json.dumps({"username": "accadmin", "password": sys.argv[1]}))
PY
curl --silent --show-error --fail-with-body --cacert "${ca_file}" \
  --cookie-jar "${admin_jar}" --cookie "${admin_jar}" \
  --header 'Content-Type: application/json' \
  --data-binary @"${temp_root}/setup.json" \
  "${base_url}/api/v1/setup" >"${temp_root}/setup.response.json"
csrf="$(awk '$6 == "yce_csrf" {print $7}' "${admin_jar}")"
[[ -n "${csrf}" ]] || fail "setup did not return a CSRF cookie"

create_id() {
  python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["data"]["id"])' "$1"
}
new_idempotency_key() {
  python3 -c 'import uuid; print(uuid.uuid4())'
}

cat >"${temp_root}/tenant.json" <<EOF
{"name":"acc-tenant-${run_id}"}
EOF
curl --silent --show-error --fail-with-body --cacert "${ca_file}" \
  --cookie "${admin_jar}" --header 'Content-Type: application/json' \
  --header "X-CSRF-Token: ${csrf}" --header "Idempotency-Key: $(new_idempotency_key)" \
  --data-binary @"${temp_root}/tenant.json" \
  "${base_url}/api/v1/tenants" >"${temp_root}/tenant.response.json"
tenant_id="$(create_id "${temp_root}/tenant.response.json")"

cat >"${temp_root}/project.json" <<EOF
{"name":"acc-project-${run_id}"}
EOF
curl --silent --show-error --fail-with-body --cacert "${ca_file}" \
  --cookie "${admin_jar}" --header 'Content-Type: application/json' \
  --header "X-CSRF-Token: ${csrf}" --header "Idempotency-Key: $(new_idempotency_key)" \
  --data-binary @"${temp_root}/project.json" \
  "${base_url}/api/v1/tenants/${tenant_id}/projects" >"${temp_root}/project.response.json"
project_id="$(create_id "${temp_root}/project.response.json")"

for namespace in "${agent_namespace}" "${app_namespace}"; do
  kubectl --context "${kubectl_context}" get namespace "${namespace}" >/dev/null 2>&1 &&
    fail "namespace ${namespace} already exists"
done
kubectl --context "${kubectl_context}" create namespace "${agent_namespace}" >/dev/null
kubectl --context "${kubectl_context}" create namespace "${app_namespace}" >/dev/null

cat >"${temp_root}/enrollment.json" <<EOF
{"cluster_name":"acc-cluster-${run_id}","agent_namespace":"${agent_namespace}"}
EOF
curl --silent --show-error --fail-with-body --cacert "${ca_file}" \
  --cookie "${admin_jar}" --header 'Content-Type: application/json' \
  --header "X-CSRF-Token: ${csrf}" --header "Idempotency-Key: $(new_idempotency_key)" \
  --data-binary @"${temp_root}/enrollment.json" \
  "${base_url}/api/v1/projects/${project_id}/cluster-enrollments" >"${temp_root}/enrollment.response.json"
python3 - "${temp_root}/enrollment.response.json" "${temp_root}/enrollment.token" >/dev/null <<'PY'
import json, sys
data = json.load(open(sys.argv[1]))["data"]
open(sys.argv[2], "w").write(data["token"])
PY

kubectl --context "${kubectl_context}" -n "${agent_namespace}" create secret generic \
  yce-agent-enrollment --from-file=token="${temp_root}/enrollment.token" >/dev/null
for _ in $(seq 1 30); do
  [[ -s "${temp_root}/data/pki/agent-listener-ca.crt" ]] && break
  sleep 1
done
[[ -s "${temp_root}/data/pki/agent-listener-ca.crt" ]] ||
  fail "Server managed PKI did not publish agent-listener-ca.crt"
cp "${temp_root}/data/pki/agent-listener-ca.crt" "${temp_root}/agent-listener-ca.crt"
cp "${temp_root}/tls/server/http-ca.crt" "${temp_root}/registration-ca.crt"
kubectl --context "${kubectl_context}" -n "${agent_namespace}" create secret generic \
  yce-agent-trust \
  --from-file=agent-listener-ca.crt="${temp_root}/agent-listener-ca.crt" \
  --from-file=registration-ca.crt="${temp_root}/registration-ca.crt" >/dev/null

cat >"${temp_root}/agent.yaml" <<EOF
identity:
  namespace: ${agent_namespace}
  secret_name: yce-agent-identity
registration:
  server_url: https://host.docker.internal:${http_port}
  timeout: 10s
connection:
  server_address: host.docker.internal:${quic_port}
  connect_timeout: 10s
log_level: info
EOF
kubectl --context "${kubectl_context}" -n "${agent_namespace}" create configmap \
  yce-agent-config --from-file=yce-agent.yaml="${temp_root}/agent.yaml" >/dev/null
kubectl --context "${kubectl_context}" -n "${agent_namespace}" create serviceaccount \
  yce-agent >/dev/null
cat <<EOF | kubectl --context "${kubectl_context}" apply -f - >/dev/null
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: yce-agent-test
  namespace: ${agent_namespace}
rules:
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["create"]
- apiGroups: [""]
  resources: ["secrets"]
  resourceNames: ["yce-agent-enrollment", "yce-agent-trust", "yce-agent-identity", "yce-agent-metrics-ingest"]
  verbs: ["get"]
- apiGroups: [""]
  resources: ["secrets"]
  resourceNames: ["yce-agent-identity"]
  verbs: ["update"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: yce-agent-test
  namespace: ${agent_namespace}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: yce-agent-test
subjects:
- kind: ServiceAccount
  name: yce-agent
  namespace: ${agent_namespace}
EOF

cat <<EOF | kubectl --context "${kubectl_context}" apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: yce-agent
  namespace: ${agent_namespace}
spec:
  replicas: 1
  selector:
    matchLabels: {app: yce-agent}
  template:
    metadata:
      labels: {app: yce-agent}
    spec:
      serviceAccountName: yce-agent
      containers:
      - name: yce-agent
        image: ${agent_image}
        imagePullPolicy: IfNotPresent
        args: ["--config", "/etc/yce-agent/yce-agent.yaml"]
        volumeMounts:
        - name: config
          mountPath: /etc/yce-agent
          readOnly: true
        securityContext:
          allowPrivilegeEscalation: false
          readOnlyRootFilesystem: true
          capabilities: {drop: ["ALL"]}
      volumes:
      - name: config
        configMap: {name: yce-agent-config}
EOF
kubectl --context "${kubectl_context}" -n "${agent_namespace}" rollout status \
  deployment/yce-agent --timeout=180s >/dev/null

cat <<EOF | kubectl --context "${kubectl_context}" apply -f - >/dev/null
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: yce-agent-workload
  namespace: ${app_namespace}
rules:
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "watch"]
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["get", "create"]
- apiGroups: [""]
  resources: ["pods/portforward"]
  verbs: ["get", "create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: yce-agent-workload
  namespace: ${app_namespace}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: yce-agent-workload
subjects:
- kind: ServiceAccount
  name: yce-agent
  namespace: ${agent_namespace}
EOF

cluster_id=""
for _ in $(seq 1 60); do
  curl --silent --show-error --fail-with-body --cacert "${ca_file}" \
    --cookie "${admin_jar}" \
    "${base_url}/api/v1/projects/${project_id}/clusters" >"${temp_root}/clusters.json"
  cluster_id="$(python3 - "${temp_root}/clusters.json" <<'PY'
import json, sys
clusters = json.load(open(sys.argv[1]))["data"].get("clusters", [])
for cluster in clusters:
    if cluster.get("status") == "active":
        print(cluster["id"])
        break
PY
)"
  [[ -n "${cluster_id}" ]] && break
  sleep 1
done
[[ -n "${cluster_id}" ]] || fail "Agent did not register and connect within the timeout"

pod_marker="YCE-POD-ACCESS-$(python3 -c 'import secrets; print(secrets.token_hex(12))')"
printf '%s\n' "${pod_marker}" >"${temp_root}/web/index.html"
cat >"${temp_root}/web/Dockerfile" <<'DOCKERFILE'
FROM alpine:3.20
RUN apk add --no-cache darkhttpd
COPY index.html /www/index.html
ENTRYPOINT ["darkhttpd", "/www", "--port", "8080", "--addr", "0.0.0.0"]
DOCKERFILE
docker --context "${docker_context}" build --quiet --tag "${web_image}" \
  "${temp_root}/web" >/dev/null

cat <<EOF | kubectl --context "${kubectl_context}" apply -f - >/dev/null
apiVersion: v1
kind: Pod
metadata:
  name: acc-test-pod
  namespace: ${app_namespace}
  labels: {app: acc-test}
spec:
  containers:
  - name: web
    image: ${web_image}
    imagePullPolicy: IfNotPresent
    ports:
    - containerPort: 8080
EOF
kubectl --context "${kubectl_context}" -n "${app_namespace}" wait \
  --for=condition=Ready pod/acc-test-pod --timeout=180s >/dev/null
pod_uid="$(kubectl --context "${kubectl_context}" -n "${app_namespace}" get pod \
  acc-test-pod -o jsonpath='{.metadata.uid}')"

echo "isolated environment ready: cluster=${cluster_id} app=${app_namespace} agent=${agent_namespace}"
echo "redacted evidence will be written to ${evidence_directory}"

(
  cd "${repository_root}"
  YCE_ACCEPTANCE_SERVER_URL="${base_url}" \
  YCE_ACCEPTANCE_CA_FILE="${ca_file}" \
  YCE_ACCEPTANCE_ADMIN_USER=accadmin \
  YCE_ACCEPTANCE_ADMIN_PASSWORD="${admin_password}" \
  YCE_ACCEPTANCE_TENANT_ID="${tenant_id}" \
  YCE_ACCEPTANCE_PROJECT_ID="${project_id}" \
  YCE_ACCEPTANCE_CLUSTER_ID="${cluster_id}" \
  YCE_ACCEPTANCE_APP_NAMESPACE="${app_namespace}" \
  YCE_ACCEPTANCE_AGENT_NAMESPACE="${agent_namespace}" \
  YCE_ACCEPTANCE_POD=acc-test-pod \
  YCE_ACCEPTANCE_POD_UID="${pod_uid}" \
  YCE_ACCEPTANCE_CONTAINER=web \
  YCE_ACCEPTANCE_POD_PORT=8080 \
  YCE_ACCEPTANCE_POD_MARKER="${pod_marker}" \
  YCE_ACCEPTANCE_REPORT_DIR="${evidence_directory}" \
    go test ./pkg/server/httpapi -run '^TestPodAccessWSSAcceptance$' -count=1 -v
) 2>&1 | tee "${evidence_directory}/go-test.log"

echo "Pod Access/WSS acceptance passed; evidence: ${evidence_directory}"
