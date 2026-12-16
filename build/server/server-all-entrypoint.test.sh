#!/usr/bin/env bash
#
# Regression test for the TLS provisioning in
# build/server/server-all-entrypoint.sh.
#
# The all-in-one image mints its own CA and one certificate per listener on
# first start. A strict client rejects the material the old code wrote: the
# trust anchor had no keyUsage and the leaves had no Authority Key Identifier.
# This test extracts prepare_tls() from the real entrypoint, runs it in a
# private directory, and checks first-start generation, restart reuse, OpenSSL
# -x509_strict, host name matching and Python's default verifier. It does not
# start IvorySQL, the Server or the metrics storage, and it never writes /data.
#
# Usage: build/server/server-all-entrypoint.test.sh
#
# Set DOCKER_CONTEXT (or use `docker --context`) to verify the generated
# material with a container OpenSSL. That check is skipped when no Docker
# daemon is reachable or alpine/openssl:latest is unavailable.

set -euo pipefail

repository_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
entrypoint="${repository_root}/build/server/server-all-entrypoint.sh"
work_directory="$(mktemp -d "${TMPDIR:-/tmp}/yce-server-all-entrypoint.XXXXXX")"
cleanup() {
  rm -rf "${work_directory}"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

mode() {
  if stat -f '%Lp' "$1" >/dev/null 2>&1; then
    stat -f '%Lp' "$1"
  else
    stat -c '%a' "$1"
  fi
}

digest() {
  openssl dgst -sha256 <"$1"
}

[[ -s "${entrypoint}" ]] || fail "${entrypoint} is missing"

# Run the exact function the container calls, not a copy of the OpenSSL
# commands. The entrypoint body would start three services, so only the TLS
# function is extracted; the marker strings make an extraction failure loud.
tls_function="$(awk '
  /^prepare_tls\(\) \{/ { inside = 1 }
  inside { print }
  inside && /^\}$/ { exit }
' "${entrypoint}")"
[[ -n "${tls_function}" ]] || fail "prepare_tls() was not found in ${entrypoint}"
grep -q 'authorityKeyIdentifier' <<<"${tls_function}" ||
  fail "extracted function is not the TLS provisioning code"
eval "${tls_function}"

tls_directory="${work_directory}/tls"
prepare_tls

ca="${tls_directory}/ca.crt"
[[ -s "${ca}" ]] || fail "CA certificate was not generated"

# 1. First start leaves exactly the four listener certificates and no CA key.
for name in http pod-access database metrics; do
  [[ -s "${tls_directory}/${name}.crt" ]] || fail "${name}.crt was not generated"
  [[ -s "${tls_directory}/${name}.key" ]] || fail "${name}.key was not generated"
done
[[ ! -e "${tls_directory}/ca.key" ]] || fail "the CA signing key was left in ${tls_directory}"
[[ ! -e "${tls_directory}/ca.srl" ]] || fail "the CA serial file was left in ${tls_directory}"

# 2. Every leaf passes strict chain validation against the generated CA.
while IFS= read -r -d '' leaf; do
  openssl verify -x509_strict -CAfile "${ca}" "${leaf}" >/dev/null ||
    fail "strict verification failed for ${leaf}"
done < <(find "${tls_directory}" -maxdepth 1 -name '*.crt' -print0)

# 3. The CA carries the extensions a trust anchor needs.
ca_text="$(openssl x509 -in "${ca}" -noout -text)"
grep -q 'CA:TRUE' <<<"${ca_text}" || fail "CA basicConstraints is missing CA:TRUE"
grep -q 'Certificate Sign' <<<"${ca_text}" || fail "CA Key Usage is missing keyCertSign"
grep -q 'Subject Key Identifier' <<<"${ca_text}" ||
  fail "CA Subject Key Identifier is missing"

# 4. Every leaf names its issuer and itself, carries serverAuth and keeps the
#    loopback SAN.
for name in http pod-access database metrics; do
  leaf_text="$(openssl x509 -in "${tls_directory}/${name}.crt" -noout -text)"
  grep -q 'CA:FALSE' <<<"${leaf_text}" ||
    fail "${name}: basicConstraints is missing CA:FALSE"
  grep -q 'Authority Key Identifier' <<<"${leaf_text}" ||
    fail "${name}: Authority Key Identifier is missing"
  grep -q 'Subject Key Identifier' <<<"${leaf_text}" ||
    fail "${name}: Subject Key Identifier is missing"
  grep -q 'TLS Web Server Authentication' <<<"${leaf_text}" ||
    fail "${name}: extendedKeyUsage serverAuth is missing"
  grep -q 'DNS:localhost' <<<"${leaf_text}" ||
    fail "${name}: SAN localhost is missing"
  grep -q 'IP Address:127.0.0.1' <<<"${leaf_text}" ||
    fail "${name}: SAN 127.0.0.1 is missing"
done

# 5. Correct name verifies; a name that is not in the SAN does not.
leaf="${tls_directory}/http.crt"
openssl verify -x509_strict -CAfile "${ca}" -verify_hostname localhost "${leaf}" >/dev/null ||
  fail "localhost did not verify against the leaf SAN"
if openssl verify -x509_strict -CAfile "${ca}" -verify_hostname not-in-san.example \
  "${leaf}" >/dev/null 2>&1; then
  fail "a host name outside the SAN was accepted"
fi

# 6. A CA that did not sign the leaf cannot verify it.
openssl req -x509 -newkey rsa:2048 -sha256 -nodes -days 1 \
  -subj "/CN=unrelated test CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" \
  -addext "subjectKeyIdentifier=hash" \
  -keyout "${work_directory}/unrelated.key" \
  -out "${work_directory}/unrelated.crt" >/dev/null 2>&1
if openssl verify -x509_strict -CAfile "${work_directory}/unrelated.crt" "${leaf}" \
  >/dev/null 2>&1; then
  fail "a leaf verified against an unrelated CA"
fi

# 7. Python's default context accepts the chain and host name and rejects the
#    unrelated CA, which is the client the strict-validation report failed on.
python3 - "${work_directory}" <<'PY'
import socket, ssl, sys, threading

root = sys.argv[1]
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(root + "/tls/http.crt", root + "/tls/http.key")
listener = socket.socket()
listener.bind(("127.0.0.1", 0))
listener.listen(1)
port = listener.getsockname()[1]


def serve():
    for _ in range(2):
        try:
            connection, _ = listener.accept()
            with context.wrap_socket(connection, server_side=True) as tls:
                tls.sendall(b"yce-entrypoint-tls")
        except (OSError, ssl.SSLError):
            pass
    listener.close()


thread = threading.Thread(target=serve)
thread.start()

client = ssl.create_default_context(cafile=root + "/tls/ca.crt")
with socket.create_connection(("127.0.0.1", port), timeout=5) as raw:
    with client.wrap_socket(raw, server_hostname="localhost") as tls:
        if tls.recv(64) != b"yce-entrypoint-tls":
            raise SystemExit("python default verifier: wrong payload")
thread.join(timeout=5)

wrong = ssl.create_default_context(cafile=root + "/unrelated.crt")
try:
    with socket.create_connection(("127.0.0.1", port), timeout=5) as raw:
        wrong.wrap_socket(raw, server_hostname="localhost")
except (ssl.SSLError, ConnectionError):
    pass
else:
    raise SystemExit("python default verifier accepted an unrelated CA")
PY
echo "python default verification: ok"

# 8. Permissions and the database trust copies the entrypoint relies on.
[[ "$(mode "${tls_directory}")" == "755" ]] || fail "TLS directory permissions are not 755"
for name in http pod-access database metrics; do
  [[ "$(mode "${tls_directory}/${name}.key")" == "600" ]] ||
    fail "${name}.key permissions are not 600"
  [[ "$(mode "${tls_directory}/${name}.crt")" == "644" ]] ||
    fail "${name}.crt permissions are not 644"
done
for copy in http-ca database-ca metrics-ca; do
  cmp -s "${ca}" "${tls_directory}/${copy}.crt" ||
    fail "${copy}.crt is not a copy of the CA"
done
grep -q '^hostssl all all all scram-sha-256$' "${tls_directory}/pg_hba.conf" ||
  fail "pg_hba.conf has no hostssl rule"
if grep -qE '^host[[:space:]]' "${tls_directory}/pg_hba.conf"; then
  fail "pg_hba.conf contains a plaintext host rule"
fi

# 9. A restart (empty /data volume) reuses the existing trust root and leaves
#    it byte-identical.
ca_before="$(digest "${ca}")"
leaf_before="$(digest "${tls_directory}/http.crt")"
key_before="$(digest "${tls_directory}/http.key")"
prepare_tls
[[ "$(digest "${ca}")" == "${ca_before}" ]] || fail "restart replaced the CA"
[[ "$(digest "${tls_directory}/http.crt")" == "${leaf_before}" ]] ||
  fail "restart replaced the listener certificate"
[[ "$(digest "${tls_directory}/http.key")" == "${key_before}" ]] ||
  fail "restart replaced the listener key"
[[ ! -e "${tls_directory}/ca.key" ]] || fail "restart recreated the CA signing key"

# 10. The same material verifies with a container OpenSSL when Docker is usable.
if command -v docker >/dev/null 2>&1 &&
  docker image inspect alpine/openssl:latest >/dev/null 2>&1; then
  docker run --rm -v "${tls_directory}:/tls:ro" \
    --entrypoint sh alpine/openssl:latest -c '
      openssl verify -x509_strict -CAfile /tls/ca.crt /tls/http.crt /tls/pod-access.crt \
        /tls/database.crt /tls/metrics.crt >/dev/null
    ' || fail "container OpenSSL strict verification failed"
  echo "container OpenSSL verification: ok"
else
  echo "container OpenSSL verification: SKIP (docker or alpine/openssl:latest unavailable)"
fi

echo "server-all-entrypoint TLS: all checks passed"
