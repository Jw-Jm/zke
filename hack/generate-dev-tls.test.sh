#!/usr/bin/env bash
#
# Regression test for hack/generate-dev-tls.sh.
#
# The development CA is what a local Compose stack trusts, so a certificate it
# issues has to pass the same checks a strict client performs: OpenSSL 4's
# -x509_strict, Python 3.14's default verifier, host name matching, and the
# rejection of a wrong CA. Every generated leaf is checked, not just one.
#
# Usage: hack/generate-dev-tls.test.sh
#
# Set DOCKER_CONTEXT (or use `docker --context`) to verify the same material
# with a container OpenSSL. The container check is skipped when no Docker
# daemon is reachable or alpine/openssl:latest is unavailable.

set -euo pipefail

repository_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
script="${repository_root}/hack/generate-dev-tls.sh"
work_directory="$(mktemp -d "${TMPDIR:-/tmp}/yce-generate-dev-tls.XXXXXX")"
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

[[ -x "${script}" ]] || fail "${script} is not executable"

# The private key directory must never be reachable from the generated leaf
# directories, and the CA key must stay owner-only.
"${script}" "${work_directory}/tls" extra.example 10.0.0.9 >/dev/null

ca="${work_directory}/tls/ca.crt"
[[ -s "${ca}" ]] || fail "CA certificate was not generated"

# 1. Every leaf passes strict chain validation against the development CA.
while IFS= read -r -d '' leaf; do
  openssl verify -x509_strict -CAfile "${ca}" "${leaf}" >/dev/null ||
    fail "strict verification failed for ${leaf}"
done < <(find "${work_directory}/tls/server" "${work_directory}/tls/database" \
  "${work_directory}/tls/metrics" -name '*.crt' -print0)

# 2. The CA carries the extensions a trust anchor needs.
ca_text="$(openssl x509 -in "${ca}" -noout -text)"
grep -q 'CA:TRUE' <<<"${ca_text}" || fail "CA basicConstraints is missing CA:TRUE"
grep -q 'Certificate Sign' <<<"${ca_text}" || fail "CA Key Usage is missing keyCertSign"
grep -q 'Subject Key Identifier' <<<"${ca_text}" || fail "CA Subject Key Identifier is missing"

# 3. Every leaf names its issuer and itself, and carries serverAuth + SAN.
leaf="${work_directory}/tls/server/http.crt"
leaf_text="$(openssl x509 -in "${leaf}" -noout -text)"
grep -q 'CA:FALSE' <<<"${leaf_text}" || fail "leaf basicConstraints is missing CA:FALSE"
grep -q 'Authority Key Identifier' <<<"${leaf_text}" ||
  fail "leaf Authority Key Identifier is missing"
grep -q 'Subject Key Identifier' <<<"${leaf_text}" ||
  fail "leaf Subject Key Identifier is missing"
grep -q 'TLS Web Server Authentication' <<<"${leaf_text}" ||
  fail "leaf extendedKeyUsage serverAuth is missing"
grep -q 'DNS:localhost' <<<"${leaf_text}" || fail "default SAN localhost is missing"
grep -q 'DNS:extra.example' <<<"${leaf_text}" || fail "extra DNS SAN was not preserved"
grep -q 'IP Address:10.0.0.9' <<<"${leaf_text}" || fail "extra IP SAN was not preserved"

# 4. Correct name verifies; a name that is not in the SAN does not.
openssl verify -x509_strict -CAfile "${ca}" -verify_hostname localhost "${leaf}" >/dev/null ||
  fail "localhost did not verify against the leaf SAN"
if openssl verify -x509_strict -CAfile "${ca}" -verify_hostname not-in-san.example \
  "${leaf}" >/dev/null 2>&1; then
  fail "a host name outside the SAN was accepted"
fi

# 5. A CA that did not sign the leaf cannot verify it.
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

# 6. Python's default context accepts the chain and host name and rejects the
#    unrelated CA. This is the client the strict-validation report failed on.
python3 - "${work_directory}" <<'PY'
import socket, ssl, sys, threading

root = sys.argv[1]
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(root + "/tls/server/http.crt", root + "/tls/server/http.key")
listener = socket.socket()
listener.bind(("127.0.0.1", 0))
listener.listen(1)
port = listener.getsockname()[1]


def serve():
    for _ in range(2):
        try:
            connection, _ = listener.accept()
            with context.wrap_socket(connection, server_side=True) as tls:
                tls.sendall(b"yce-dev-tls")
        except (OSError, ssl.SSLError):
            pass
    listener.close()


thread = threading.Thread(target=serve)
thread.start()

client = ssl.create_default_context(cafile=root + "/tls/ca.crt")
with socket.create_connection(("127.0.0.1", port), timeout=5) as raw:
    with client.wrap_socket(raw, server_hostname="localhost") as tls:
        if tls.recv(64) != b"yce-dev-tls":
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

# 7. Permissions: the signing key is owner-only and outside every leaf directory.
[[ "$(mode "${work_directory}/tls/private/ca.key")" == "600" ]] ||
  fail "CA key permissions are not 600"
[[ "$(mode "${work_directory}/tls/server/http.key")" == "600" ]] ||
  fail "leaf key permissions are not 600"
[[ "$(mode "${work_directory}/tls/server/http.crt")" == "644" ]] ||
  fail "leaf certificate permissions are not 644"
for directory in server database metrics; do
  if [[ -e "${work_directory}/tls/${directory}/ca.key" ]]; then
    fail "CA signing key leaked into tls/${directory}"
  fi
done

# 8. The original generation flow still refuses to overwrite an existing PKI.
fingerprint="$(openssl x509 -in "${ca}" -noout -fingerprint -sha256)"
if "${script}" "${work_directory}/tls" >/dev/null 2>&1; then
  fail "a second run overwrote an existing PKI"
fi
[[ "$(openssl x509 -in "${ca}" -noout -fingerprint -sha256)" == "${fingerprint}" ]] ||
  fail "the refused run changed the CA"

# 9. The same material verifies with a container OpenSSL when Docker is usable.
if command -v docker >/dev/null 2>&1 &&
  docker image inspect alpine/openssl:latest >/dev/null 2>&1; then
  docker run --rm -v "${work_directory}/tls:/tls:ro" \
    --entrypoint sh alpine/openssl:latest -c '
      for leaf in /tls/server/*.crt /tls/database/*.crt /tls/metrics/*.crt; do
        openssl verify -x509_strict -CAfile /tls/ca.crt "$leaf" >/dev/null || exit 1
      done
    ' || fail "container OpenSSL strict verification failed"
  echo "container OpenSSL verification: ok"
else
  echo "container OpenSSL verification: SKIP (docker or alpine/openssl:latest unavailable)"
fi

echo "generate-dev-tls: all checks passed"
