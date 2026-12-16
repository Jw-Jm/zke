# syntax=docker/dockerfile:1.7

# Both builder stages are pinned to the machine doing the building rather than
# to the image's target architecture. Nothing they produce is architecture-bound
# in a way that needs emulation: the Console bundle is static files, and Go
# cross-compiles from one host with CGO disabled. Under the default (target)
# platform a linux/arm64 build runs `pnpm install`, `vite build` and the Go
# compiler through QEMU, which costs more than every other step of this file put
# together. Pinning also makes these stages byte-identical across target
# platforms, so a two-architecture build runs them once instead of twice.
FROM --platform=$BUILDPLATFORM node:24-alpine AS console-build
WORKDIR /src/web/console
RUN corepack enable && corepack prepare pnpm@11.17.0 --activate
COPY web/console/package.json web/console/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/console/ ./
RUN pnpm build

FROM --platform=$BUILDPLATFORM golang:1.26.4-alpine AS server-build
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api/ ./api/
COPY cmd/ ./cmd/
COPY pkg/ ./pkg/
# Declared next to the only command that reads it. The version changes on every
# commit, and a build argument participates in the cache key of the commands
# that use it — keeping it below the module download leaves that layer alone.
#
# The build context excludes `.git`, so the caller supplies the version:
#   docker build --build-arg VERSION="$(git describe --tags --always --dirty)" ...
# An unstamped image still runs; it just reports "development".
ARG VERSION=development
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X yce/pkg/shared/buildinfo.version=${VERSION}" \
    -o /out/yce-server ./cmd/yce-server \
 && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X yce/pkg/shared/buildinfo.version=${VERSION}" \
    -o /out/yce-egress-sync ./cmd/yce-egress-sync

FROM alpine:3.22 AS server
RUN apk add --no-cache ca-certificates tzdata \
    && install -d /data /etc/yce /usr/share/yce/console
COPY --from=server-build /out/yce-server /usr/local/bin/yce-server
COPY --from=server-build /out/yce-egress-sync /usr/local/bin/yce-egress-sync
COPY --from=console-build /src/web/console/dist/ /usr/share/yce/console/
COPY configs/yce-server.yaml /etc/yce/yce-server.yaml
ENV YCE_CONSOLE_DIRECTORY=/usr/share/yce/console
WORKDIR /
VOLUME ["/data"]
EXPOSE 8080/tcp 8081/tcp 8443/udp
ENTRYPOINT ["/usr/local/bin/yce-server"]
CMD ["--config", "/etc/yce/yce-server.yaml"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD wget --no-check-certificate -qO- https://127.0.0.1:8080/readyz >/dev/null || exit 1

# Metrics storage for the all-in-one image, copied from the published image
# rather than built here. Pinned to the same release series as the default
# collector image, so both halves of the pipeline come from one version.
FROM victoriametrics/victoria-metrics:v1.149.0 AS metrics-storage

# YCE Server, its IvorySQL database and its metrics storage in one container, so
# a first deployment is one `docker run`. Three processes share a restart and a
# log stream; deployments that outgrow that move to Compose or the Chart. The
# bundled database is the development/test product, not a production database.
#
# The entrypoint pins both database listeners to container loopback and, when no
# password is supplied, generates one on first start and keeps it on the /data
# volume. It is therefore not protected by the port simply being unpublished.
FROM ivorysql/ivorysql:5.6-bookworm AS server-all
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates openssl tzdata wget \
    && rm -rf /var/lib/apt/lists/* \
    && install -d /data /etc/yce /usr/share/yce/console /var/lib/victoria-metrics
COPY --from=server-build /out/yce-server /usr/local/bin/yce-server
COPY --from=server-build /out/yce-egress-sync /usr/local/bin/yce-egress-sync
COPY --from=console-build /src/web/console/dist/ /usr/share/yce/console/
COPY --from=metrics-storage /victoria-metrics-prod /usr/local/bin/victoria-metrics
COPY configs/yce-server.yaml /etc/yce/yce-server.yaml
COPY --chmod=755 build/server/server-all-entrypoint.sh /usr/local/bin/yce-server-all-entrypoint
ENV IVORYSQL_DB=yce \
    IVORYSQL_USER=yce \
    YCE_CONSOLE_DIRECTORY=/usr/share/yce/console \
    YCE_OBSERVABILITY_METRICS_ENABLED=true \
    YCE_AGENT_INSTALL_REGISTRATION_CA_CERTIFICATE_FILE=/data/tls/http-ca.crt \
    YCE_OBSERVABILITY_METRICS_STORAGE_WRITE_URL=https://127.0.0.1:8428/api/v1/write \
    YCE_OBSERVABILITY_METRICS_STORAGE_QUERY_URL=https://127.0.0.1:8428/prometheus \
    YCE_METRICS_STORAGE_DATA_PATH=/var/lib/victoria-metrics \
    YCE_METRICS_RETENTION_PERIOD=1 \
    YCE_METRICS_LISTEN_ADDRESS=127.0.0.1:8428
WORKDIR /
VOLUME ["/var/local/ivorysql/ivorysql-5/data", "/data", "/var/lib/victoria-metrics"]
# 1521 (IvorySQL's Oracle-compatible listener), 5432 and 8428 are not exposed:
# the bundled database and the metrics storage are reachable only inside this
# container, and the entrypoint binds both database listeners to loopback so a
# shared container network cannot reach them either. Publishing 8428
# deliberately requires YCE_METRICS_LISTEN_ADDRESS.
EXPOSE 8080/tcp 8081/tcp 8443/udp
ENTRYPOINT ["/usr/local/bin/yce-server-all-entrypoint"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=5 \
    CMD PGSSLMODE=verify-full PGSSLROOTCERT=/data/tls/database-ca.crt \
    pg_isready -h 127.0.0.1 -U "$IVORYSQL_USER" -d "$IVORYSQL_DB" >/dev/null \
    && wget --no-check-certificate -qO- https://127.0.0.1:8080/readyz >/dev/null || exit 1
