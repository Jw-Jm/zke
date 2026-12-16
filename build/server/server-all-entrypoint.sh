#!/bin/sh
set -eu

# Supervises IvorySQL, the metrics storage and YCE Server.
#
# Order matters: the Server runs migrations before it listens, and it must not
# offer ingest before there is somewhere to write. Any one of the three exiting
# brings the container down — a half-running YCE still answers the Console and
# still holds its Agents, so the part that stopped would go unnoticed.

config_file="${YCE_CONFIG_FILE:-/etc/yce/yce-server.yaml}"
metrics_data_path="${YCE_METRICS_STORAGE_DATA_PATH:-/var/lib/victoria-metrics}"
metrics_listen_address="${YCE_METRICS_LISTEN_ADDRESS:-127.0.0.1:8428}"
metrics_retention_period="${YCE_METRICS_RETENTION_PERIOD:-1}"
metrics_enabled="${YCE_OBSERVABILITY_METRICS_ENABLED:-true}"
database_user="${IVORYSQL_USER:-yce}"
database_name="${IVORYSQL_DB:-yce}"
database_password="${IVORYSQL_PASSWORD:-}"

mkdir -p /data "$metrics_data_path"
tls_directory=/data/tls

# The bundled stack never serves plaintext. A private CA and one certificate
# per listener are generated into the data volume on first start and reused on
# every restart, so no certificate or key is baked into the image and no
# external PKI is required for the development stack. The CA signing key is
# removed after issuance; a restart reuses the certificates rather than
# replacing the trust root.
#
# Strict verifiers (OpenSSL -x509_strict, Python's default client) reject a
# trust anchor without keyUsage and a leaf without an Authority Key Identifier,
# so both carry the extensions hack/generate-dev-tls.sh writes for the Compose
# stack.
prepare_tls() {
    mkdir -p "$tls_directory"
    chmod 755 "$tls_directory"

    if [ ! -s "$tls_directory/ca.crt" ]; then
        (umask 077
            openssl req -x509 -newkey rsa:2048 -sha256 -nodes -days 3650 \
                -subj "/CN=YCE local CA" \
                -addext "basicConstraints=critical,CA:TRUE" \
                -addext "keyUsage=critical,keyCertSign,cRLSign" \
                -addext "subjectKeyIdentifier=hash" \
                -keyout "$tls_directory/ca.key" \
                -out "$tls_directory/ca.crt" >/dev/null 2>&1)
    fi

    issue_certificate() {
        name="$1"
        sans="$2"
        if [ -s "$tls_directory/$name.crt" ] && [ -s "$tls_directory/$name.key" ]; then
            return
        fi
        (
            umask 077
            openssl req -newkey rsa:2048 -sha256 -nodes \
                -subj "/CN=$name" \
                -keyout "$tls_directory/$name.key" \
                -out "$tls_directory/$name.csr" >/dev/null 2>&1
            printf '%s\n' \
                'basicConstraints=critical,CA:FALSE' \
                'keyUsage=critical,digitalSignature,keyEncipherment' \
                'extendedKeyUsage=serverAuth' \
                'subjectKeyIdentifier=hash' \
                'authorityKeyIdentifier=keyid:always,issuer:always' \
                "subjectAltName=$sans" \
                > "$tls_directory/$name.ext"
            openssl x509 -req -sha256 -days 825 \
                -in "$tls_directory/$name.csr" \
                -CA "$tls_directory/ca.crt" \
                -CAkey "$tls_directory/ca.key" \
                -CAcreateserial \
                -extfile "$tls_directory/$name.ext" \
                -out "$tls_directory/$name.crt" >/dev/null 2>&1
            rm -f "$tls_directory/$name.csr" "$tls_directory/$name.ext"
        )
    }
    issue_certificate http "DNS:localhost,IP:127.0.0.1"
    issue_certificate pod-access "DNS:localhost,IP:127.0.0.1"
    issue_certificate database "DNS:localhost,IP:127.0.0.1"
    issue_certificate metrics "DNS:localhost,IP:127.0.0.1"
    cp "$tls_directory/ca.crt" "$tls_directory/database-ca.crt"
    cp "$tls_directory/ca.crt" "$tls_directory/metrics-ca.crt"
    cp "$tls_directory/ca.crt" "$tls_directory/http-ca.crt"
    # TCP clients must complete TLS; only the local socket is trusted, which is
    # what the bundled health checks and maintenance commands use.
    cat >"$tls_directory/pg_hba.conf" <<'HBA'
local all all trust
hostssl all all all scram-sha-256
HBA
    chmod 644 "$tls_directory"/*.crt "$tls_directory/pg_hba.conf"
    for database_user_name in ivorysql postgres; do
        if id "$database_user_name" >/dev/null 2>&1; then
            chown "$database_user_name:$database_user_name" \
                "$tls_directory/database.key" "$tls_directory/database.crt"
            break
        fi
    done
    chmod 600 "$tls_directory/database.key" "$tls_directory/metrics.key" \
        "$tls_directory/http.key" "$tls_directory/pod-access.key"
    # Every listener certificate is issued above. Drop the signing key so the
    # running container cannot mint another identity; a lost certificate is
    # recovered from the /data backup, not reissued in place.
    rm -f "$tls_directory/ca.key" "$tls_directory/ca.srl"
}
prepare_tls

# The bundled database is a development/test convenience, so it gets no fixed
# password. When none is configured, reuse the one in an explicit URL, or
# generate one on first start and keep it on the data volume so restarts and
# upgrades still authenticate. The URL-safe requirement is the same as for any
# password embedded in a connection URL.
if [ -z "$database_password" ]; then
    if [ -n "${YCE_DATABASE_URL:-}" ]; then
        database_password="$(printf '%s\n' "$YCE_DATABASE_URL" |
            sed -n 's#^[A-Za-z][A-Za-z0-9+.-]*://[^:/@]*:\([^@/]*\)@.*#\1#p')"
    else
        password_file=/data/ivorysql-password
        if [ -s "$password_file" ]; then
            database_password="$(cat "$password_file")"
        else
            database_password="$(od -An -tx1 -N24 /dev/urandom | tr -d ' \n')"
            (umask 077; printf '%s' "$database_password" > "$password_file")
        fi
    fi
fi
if [ -n "$database_password" ]; then
    IVORYSQL_PASSWORD="$database_password"
    export IVORYSQL_PASSWORD
fi
if [ -z "${YCE_DATABASE_URL:-}" ]; then
    YCE_DATABASE_URL="postgres://${database_user}:${database_password}@127.0.0.1:5432/${database_name}?sslmode=verify-full&sslrootcert=/data/tls/database-ca.crt"
    export YCE_DATABASE_URL
fi

# Both listeners are pinned to loopback: 5432 for the PostgreSQL protocol and
# 1521 for IvorySQL's Oracle-compatible listener, which stays bound even in pg
# mode. The image is not made safe by leaving the ports unpublished — a shared
# container network could still reach them.
/usr/local/bin/docker-entrypoint.sh postgres \
    -c listen_addresses=127.0.0.1 \
    -c ivorysql.listen_addresses=127.0.0.1 \
    -c ssl=on \
    -c ssl_cert_file=/data/tls/database.crt \
    -c ssl_key_file=/data/tls/database.key \
    -c ssl_ca_file=/data/tls/database-ca.crt \
    -c hba_file=/data/tls/pg_hba.conf &
database_pid=$!
metrics_pid=""
server_pid=""

shutdown() {
    for pid in "$server_pid" "$metrics_pid" "$database_pid"; do
        if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
            kill -TERM "$pid" 2>/dev/null || true
        fi
    done
}
trap shutdown INT TERM

# alive reports whether every process that was started is still running. An
# empty pid means that process was deliberately not started.
alive() {
    for pid in "$database_pid" "$metrics_pid" "$server_pid"; do
        if [ -n "$pid" ] && ! kill -0 "$pid" 2>/dev/null; then
            return 1
        fi
    done
    return 0
}

attempt=0
until PGSSLMODE=verify-full PGSSLROOTCERT=/data/tls/database-ca.crt \
    pg_isready -h 127.0.0.1 -U "$database_user" -d "$database_name" >/dev/null 2>&1; do
    if ! kill -0 "$database_pid" 2>/dev/null; then
        wait "$database_pid"
        exit $?
    fi
    attempt=$((attempt + 1))
    if [ "$attempt" -ge 60 ]; then
        echo "IvorySQL did not become ready within 60 seconds" >&2
        shutdown
        wait "$database_pid" 2>/dev/null || true
        exit 1
    fi
    sleep 1
done

# Storage follows the Server's own switch rather than a second one: with
# metrics off nothing would ever write to it.
if [ "$metrics_enabled" != "false" ]; then
    /usr/local/bin/victoria-metrics \
        -storageDataPath="$metrics_data_path" \
        -httpListenAddr="$metrics_listen_address" \
        -tls \
        -tlsCertFile="$tls_directory/metrics.crt" \
        -tlsKeyFile="$tls_directory/metrics.key" \
        -retentionPeriod="$metrics_retention_period" &
    metrics_pid=$!

    attempt=0
    until wget --no-check-certificate -qO- "https://127.0.0.1:8428/health" >/dev/null 2>&1; do
        if ! kill -0 "$metrics_pid" 2>/dev/null; then
            wait "$metrics_pid"
            exit $?
        fi
        attempt=$((attempt + 1))
        if [ "$attempt" -ge 60 ]; then
            echo "metrics storage did not become ready within 60 seconds" >&2
            shutdown
            wait "$metrics_pid" 2>/dev/null || true
            wait "$database_pid" 2>/dev/null || true
            exit 1
        fi
        sleep 1
    done
fi

/usr/local/bin/yce-server --config "$config_file" &
server_pid=$!

while alive; do
    sleep 1
done

# The Server's status is the container's whenever the Server is what stopped.
status=1
if ! kill -0 "$server_pid" 2>/dev/null; then
    if wait "$server_pid"; then
        status=0
    else
        status=$?
    fi
fi
shutdown
wait "$server_pid" 2>/dev/null || true
wait "$metrics_pid" 2>/dev/null || true
wait "$database_pid" 2>/dev/null || true
exit "$status"
