#!/usr/bin/env bash
#
# Start a throwaway IvorySQL instance whose PostgreSQL protocol is protected by
# TLS, and print the connection URL the integration tests should use.
#
# The service container GitHub Actions starts cannot mount files, and a
# PostgreSQL private key must be owned by the database user, so the certificates
# are baked into a derived image instead of bind-mounted from the runner.
#
# Usage: hack/start-tls-test-database.sh [--stop|--github-env]
#
# The default output is a shell-safe assignment list, so a local run can eval
# it and CI can append --github-env output to $GITHUB_ENV:
#
#   eval "$(hack/start-tls-test-database.sh)"
#   go test ./...
#   hack/start-tls-test-database.sh --stop
#
# The instance listens on a random loopback port, uses a temporary database
# directory and is removed by --stop. It never touches an existing database.

set -euo pipefail

container_prefix="yce-test-db"
tmp_base="${TMPDIR:-/tmp}"
tmp_base="${tmp_base%/}"
state_directory="${tmp_base}/yce-test-db"

if [[ "${1:-}" == "--stop" ]]; then
  if [[ -s "${state_directory}/container" ]]; then
    container="$(cat "${state_directory}/container")"
    docker rm -f "${container}" >/dev/null 2>&1 || true
  fi
  rm -rf "${state_directory}"
  exit 0
fi

if [[ $# -gt 1 ]]; then
  echo "usage: $0 [--stop|--github-env]" >&2
  exit 2
fi
output_mode="shell"
if [[ "${1:-}" == "--github-env" ]]; then
  output_mode="github"
fi

rm -rf "${state_directory}"
mkdir -p "${state_directory}/tls"
umask 077

# The certificate covers the loopback name the tests dial, so verify-full also
# checks the host name rather than only the chain.
openssl req -x509 -newkey rsa:2048 -sha256 -nodes -days 1 \
  -subj "/CN=YCE CI test database" \
  -keyout "${state_directory}/tls/ca.key" \
  -out "${state_directory}/tls/ca.crt" >/dev/null 2>&1
openssl req -newkey rsa:2048 -sha256 -nodes \
  -subj "/CN=localhost" \
  -keyout "${state_directory}/tls/database.key" \
  -out "${state_directory}/tls/database.csr" >/dev/null 2>&1
printf 'subjectAltName=DNS:localhost,IP:127.0.0.1\nextendedKeyUsage=serverAuth\n' \
  >"${state_directory}/tls/database.ext"
openssl x509 -req -sha256 -days 1 \
  -in "${state_directory}/tls/database.csr" \
  -CA "${state_directory}/tls/ca.crt" \
  -CAkey "${state_directory}/tls/ca.key" \
  -CAcreateserial \
  -extfile "${state_directory}/tls/database.ext" \
  -out "${state_directory}/tls/database.crt" >/dev/null 2>&1
rm -f "${state_directory}/tls/ca.key" "${state_directory}/tls/database.csr" \
  "${state_directory}/tls/database.ext" "${state_directory}/tls/ca.srl"
chmod 644 "${state_directory}/tls/ca.crt" "${state_directory}/tls/database.crt"
cat >"${state_directory}/tls/pg_hba.conf" <<'HBA'
local all all trust
hostssl all all all scram-sha-256
HBA
chmod 644 "${state_directory}/tls/pg_hba.conf"

cat >"${state_directory}/Dockerfile" <<'DOCKERFILE'
FROM ivorysql/ivorysql:5.6-bookworm
COPY tls/ /run/yce-tls/
RUN chown -R ivorysql:ivorysql /run/yce-tls \
    && chmod 600 /run/yce-tls/database.key \
    && chmod 644 /run/yce-tls/database.crt /run/yce-tls/ca.crt
DOCKERFILE

docker build --quiet --tag "${container_prefix}:local" "${state_directory}" >/dev/null

container="${container_prefix}-$$-${RANDOM}"
docker run --detach --name "${container}" \
  --publish 127.0.0.1::5432 \
  --env IVORYSQL_DB=yce_test \
  --env IVORYSQL_USER=yce_test \
  --env IVORYSQL_PASSWORD=yce_test \
  --env POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256 \
  "${container_prefix}:local" \
  postgres \
  -c listen_addresses='*' \
  -c ssl=on \
  -c ssl_cert_file=/run/yce-tls/database.crt \
  -c ssl_key_file=/run/yce-tls/database.key \
  -c ssl_ca_file=/run/yce-tls/ca.crt \
  -c hba_file=/run/yce-tls/pg_hba.conf >/dev/null

printf '%s' "${container}" >"${state_directory}/container"

trap 'docker rm -f "${container}" >/dev/null 2>&1 || true' EXIT

healthy=false
# The image runs a temporary server during initialization, then shuts it down
# and starts the final one. Wait for that transition first, or the probe can
# pass against a server that is about to exit.
for _ in $(seq 1 60); do
  if docker logs "${container}" 2>&1 | grep -q 'PostgreSQL init process complete'; then
    break
  fi
  sleep 1
done
for _ in $(seq 1 60); do
  # The image runs a temporary server during initialization, so a local-socket
  # check can succeed before the final server is up. Probe a verified TLS
  # connection over TCP instead, which is what the tests will use.
  if docker exec -e PGPASSWORD=yce_test -e PGSSLMODE=verify-full \
    -e PGSSLROOTCERT=/run/yce-tls/ca.crt "${container}" \
    psql "host=127.0.0.1 user=yce_test dbname=yce_test" -c 'select 1' >/dev/null 2>&1; then
    healthy=true
    break
  fi
  sleep 1
done
if [[ "${healthy}" != "true" ]]; then
  echo "test database did not become ready" >&2
  docker logs "${container}" >&2 || true
  exit 1
fi
trap - EXIT

port="$(docker port "${container}" 5432/tcp | sed -n 's/.*:\([0-9][0-9]*\)$/\1/p' | head -n 1)"
if [[ -z "${port}" ]]; then
  echo "could not resolve the published database port" >&2
  exit 1
fi

# Refuse a plaintext or unverified connection before handing the URL to the
# tests: the point of this fixture is that verify-full really works.
docker exec \
  -e PGPASSWORD=yce_test -e PGSSLMODE=verify-full \
  -e PGSSLROOTCERT=/run/yce-tls/ca.crt \
  "${container}" \
  psql "host=127.0.0.1 port=5432 user=yce_test dbname=yce_test" \
  -c 'select 1' >/dev/null 2>&1 || {
  echo "verify-full connection to the test database failed" >&2
  docker logs "${container}" >&2 || true
  exit 1
}

url="postgres://yce_test:yce_test@127.0.0.1:${port}/yce_test?sslmode=verify-full&sslrootcert=${state_directory}/tls/ca.crt"
if [[ "${output_mode}" == "github" ]]; then
  echo "YCE_TEST_DATABASE_URL=${url}"
else
  printf "export YCE_TEST_DATABASE_URL='%s'\n" "${url}"
  printf "export YCE_TEST_DB_CONTAINER='%s'\n" "${container}"
fi
