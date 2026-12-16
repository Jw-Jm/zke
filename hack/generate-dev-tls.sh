#!/usr/bin/env bash
#
# Generate the private CA and listener certificates the development Compose
# stack uses. Production deployments use the CA their own PKI already provides;
# this script exists so a local stack can exercise the same verified TLS paths
# without disabling verification anywhere.
#
# Usage: hack/generate-dev-tls.sh OUTPUT_DIRECTORY [EXTRA_DNS ...]
#
# EXTRA_DNS names are added to the Server and Pod Access certificates, for a
# browser that reaches the stack by another host name.
#
# The signing key is written to OUTPUT_DIRECTORY/private and is deliberately
# kept out of every directory the stack mounts: a container that can serve a
# certificate has no reason to be able to issue one.

set -euo pipefail

if [[ $# -lt 1 ]]; then
  echo "usage: $0 OUTPUT_DIRECTORY [EXTRA_DNS ...]" >&2
  exit 2
fi
output_directory="$1"
shift

umask 077
mkdir -p "${output_directory}"
output_directory="$(cd "${output_directory}" && pwd)"

if [[ -e "${output_directory}/ca.crt" || -e "${output_directory}/server" ||
  -e "${output_directory}/database" || -e "${output_directory}/metrics" ]]; then
  echo "refusing to overwrite existing TLS material in ${output_directory}" >&2
  exit 1
fi

server_directory="${output_directory}/server"
database_directory="${output_directory}/database"
metrics_directory="${output_directory}/metrics"
private_directory="${output_directory}/private"
mkdir -p "${server_directory}" "${database_directory}" "${metrics_directory}" "${private_directory}"

# The CA needs both the CA bit and keyCertSign/cRLSign. Strict X.509 1.1.1+
# verification (OpenSSL 4 `-x509_strict`, Python 3.14's default verifier)
# rejects a trust anchor that lacks a Key Usage extension, and rejects any leaf
# whose issuer has no matching Authority Key Identifier.
openssl req -x509 -newkey rsa:2048 -sha256 -nodes -days 3650 \
  -subj "/CN=YCE development CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" \
  -addext "subjectKeyIdentifier=hash" \
  -keyout "${private_directory}/ca.key" \
  -out "${output_directory}/ca.crt" >/dev/null 2>&1

issue() {
  local directory="$1"
  local name="$2"
  shift 2
  local sans="DNS:localhost,IP:127.0.0.1"
  for name_or_ip in "$@"; do
    if [[ "${name_or_ip}" =~ ^[0-9.]+$ || "${name_or_ip}" == *:* ]]; then
      sans="${sans},IP:${name_or_ip}"
    else
      sans="${sans},DNS:${name_or_ip}"
    fi
  done
  openssl req -newkey rsa:2048 -sha256 -nodes \
    -subj "/CN=${name}" \
    -keyout "${directory}/${name}.key" \
    -out "${directory}/${name}.csr" >/dev/null 2>&1
  # Every extension a strict verifier expects on a server leaf: an explicit
  # non-CA basic constraint, the key usages that match the RSA key, the server
  # EKU, the SAN, a Subject Key Identifier and an Authority Key Identifier that
  # points back at the CA's Subject Key Identifier.
  printf '%s\n' \
    'basicConstraints=critical,CA:FALSE' \
    'keyUsage=critical,digitalSignature,keyEncipherment' \
    'extendedKeyUsage=serverAuth' \
    'subjectKeyIdentifier=hash' \
    'authorityKeyIdentifier=keyid:always,issuer:always' \
    "subjectAltName=${sans}" \
    >"${directory}/${name}.ext"
  openssl x509 -req -sha256 -days 825 \
    -in "${directory}/${name}.csr" \
    -CA "${output_directory}/ca.crt" \
    -CAkey "${private_directory}/ca.key" \
    -CAcreateserial \
    -CAserial "${private_directory}/ca.srl" \
    -extfile "${directory}/${name}.ext" \
    -out "${directory}/${name}.crt" >/dev/null 2>&1
  rm -f "${directory}/${name}.csr" "${directory}/${name}.ext"
}

# The browser reaches these two listeners on the host; the Agent registration
# CA is the same public certificate, so enrollment trusts the CA rather than
# whatever it downloaded first.
issue "${server_directory}" http "$@"
issue "${server_directory}" pod-access "$@"
cp "${output_directory}/ca.crt" "${server_directory}/http-ca.crt"
cp "${output_directory}/ca.crt" "${server_directory}/database-ca.crt"
cp "${output_directory}/ca.crt" "${server_directory}/metrics-ca.crt"

# The Server reaches the database and metrics storage by their Compose service
# names, so those names are the SAN a verified client checks.
issue "${database_directory}" database database
cp "${output_directory}/ca.crt" "${database_directory}/database-ca.crt"
# The database accepts TCP clients only over TLS. A plaintext PostgreSQL
# connection is refused by pg_hba, not merely discouraged by the Server.
cat >"${database_directory}/pg_hba.conf" <<'HBA'
# Local socket for the container's own maintenance commands.
local all all trust
# No plaintext host rule: every TCP client must complete TLS first.
hostssl all all all scram-sha-256
HBA
issue "${metrics_directory}" metrics victoriametrics

chmod 644 "${output_directory}"/ca.crt \
  "${server_directory}"/*.crt "${database_directory}"/*.crt "${metrics_directory}"/*.crt \
  "${database_directory}/pg_hba.conf"
chmod 600 "${private_directory}/ca.key" \
  "${server_directory}"/*.key "${database_directory}"/*.key "${metrics_directory}"/*.key

echo "development PKI written to ${output_directory}"
echo "browser trust anchor: ${output_directory}/ca.crt"
echo "signing key (never mount this directory): ${private_directory}"
openssl x509 -in "${output_directory}/ca.crt" -noout -fingerprint -sha256
