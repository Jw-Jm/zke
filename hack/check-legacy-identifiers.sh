#!/usr/bin/env bash
#
# Rejects legacy self-owned identifiers in the working tree and, with
# --artifacts, in build output that is shipped but not tracked: frontend
# bundles, binaries, rendered Kubernetes resources and runtime logs.
#
# Third-party names, upstream provenance and files their owner deliberately
# keeps untouched are listed below with the reason they are allowed.

set -euo pipefail

repository_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${repository_root}"

artifact_dirs=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --artifacts)
      if [[ $# -lt 2 || ! -d "$2" ]]; then
        echo "--artifacts requires an existing directory" >&2
        exit 2
      fi
      artifact_dirs+=("$(cd "$2" && pwd)")
      shift 2
      ;;
    -h | --help)
      echo "usage: $0 [--artifacts DIR]..."
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

# Text is searched for the bare token. Arbitrary binary data contains the three
# letters by chance (country-code tables, PKIX OIDs, digests), so binaries only
# match tokens that a self-owned identifier actually produces. A binary that
# carries only the bare module name is caught through its `go version -m`
# build info, which is text.
text_pattern='zke|yunce'
binary_pattern='yunce|zke[-_.:/]'

# Path-level exceptions. Keep this list short: each entry needs a reason.
is_excepted_path() {
  case "$1" in
    # Agent instructions are maintained by their owner, not by this change.
    AGENTS.md | CLAUDE.md | web/console/AGENTS.md | web/console/CLAUDE.md) return 0 ;;
    # Design plans, acceptance notes and their tooling are preserved as-is;
    # they are the user's working material, not live identifiers.
    docs/architecture/YCE-AIOps-final-design-v1.*.md) return 0 ;;
    docs/architecture/YCK-AIOps-final-design-v1.4.md) return 0 ;;
    docs/architecture/aiops-acceptance.md) return 0 ;;
    docs/architecture/aiops-k8sgpt-holmesgpt.md) return 0 ;;
    docs/features/kubernetes-describe-k8sgpt-coverage.md) return 0 ;;
    docs/YCE-AIOps-final-design-v1.*.md) return 0 ;;
    docs/ZKE-AIOps-final-design-v1.0-revised.md) return 0 ;;
    docs/check/* | hack/aiops-acceptance/*) return 0 ;;
    # This checker names the legacy identifiers it rejects.
    hack/check-legacy-identifiers.sh) return 0 ;;
    *) return 1 ;;
  esac
}

# Line-level exceptions. These are narrower than the path exceptions above:
# the surrounding file keeps being checked.
is_allowed_line() {
  local path="$1"
  local line="$2"
  local integrity_re='^[[:space:]]*resolution: \{integrity: sha(1|256|384|512)-[A-Za-z0-9+/=]+\}[[:space:]]*$'

  case "${path}" in
    # The README keeps one upstream provenance line; it is not a live identifier.
    README.md)
      [[ "${line}" == *github.com/Jw-Jm/zke* ]] && return 0
      ;;
    # The comparison records the original names alongside their replacements.
    CHANGES.md)
      case "${line}" in
        '# 从原始 ZKE 到当前云策 YCE 的修改说明' | '| 方面 | 原始 ZKE | 当前 YCE |' | \
        '| 工程与运行标识 | Go 模块为 `github.com/togettoyou/zke`，使用 `zke-server`、`zke-agent` 和 `ZKE_*` | Go 模块为 `yce`，'* | \
        '| 集群指标身份 | 使用 `zke_cluster_id` 限定集群 | 采集、摄取和查询侧统一使用 `yce_cluster_id`。'*) return 0 ;;
      esac
      ;;
    # docs/README.md keeps the user's navigation entry for the v1.1 plan, whose
    # title records that the plan was based on the ZKE baseline.
    docs/README.md)
      [[ "${line}" == *YCE-AIOps-final-design-v1.1.md* ]] && return 0
      ;;
    # A lock-file integrity digest is a random base64 hash, not an identifier.
    # Only digest lines are allowed; package names stay checked.
    web/console/pnpm-lock.yaml)
      [[ "${line}" =~ ${integrity_re} ]] && return 0
      ;;
  esac

  return 1
}

# Lists every file worth checking as a NUL-terminated stream: tracked and
# untracked source, then ignored build output that still ships to users
# (frontend bundle, local binaries) and any caller-supplied artifact tree.
collect_files() {
  git ls-files -z --cached --others --exclude-standard | while IFS= read -r -d '' path; do
    [[ -f "${path}" ]] && printf '%s\0' "${path}"
  done
  if [[ -d web/console/dist ]]; then
    find web/console/dist -type f -print0
  fi
  if [[ -d bin ]]; then
    find bin -type f -print0
  fi
  if [[ ${#artifact_dirs[@]} -gt 0 ]]; then
    for dir in "${artifact_dirs[@]}"; do
      find "${dir}" -type f -print0
    done
  fi
}

failed=0

while IFS= read -r -d '' path; do
  path="${path#./}"
  is_excepted_path "${path}" && continue

  # An artifact directory may sit under a checkout whose own name contains the
  # old token; only the names inside the artifact tree are identifiers.
  scanned_path="${path}"
  if [[ ${#artifact_dirs[@]} -gt 0 ]]; then
    for dir in "${artifact_dirs[@]}"; do
      case "${path}" in
        "${dir}"/*)
          scanned_path="${path#"${dir}"/}"
          break
          ;;
      esac
    done
  fi

  IFS='/' read -r -a segments <<< "${scanned_path}"
  for segment in "${segments[@]}"; do
    lowered="$(printf '%s' "${segment}" | tr '[:upper:]' '[:lower:]')"
    case "${lowered}" in
      *zke* | *yunce*)
        echo "legacy identifier in path: ${path}"
        failed=1
        break
        ;;
    esac
  done

  # Source maps reproduce the already-checked sources verbatim, and their
  # remaining content is machine-generated: minified third-party keys and
  # absolute build paths. Scanning them only produces noise, so the path and
  # the emitted bundle are checked instead.
  case "${path}" in
    *.map) continue ;;
  esac

  # grep -I tells text from binary without needing platform-specific tooling.
  if LC_ALL=C grep -Iq . "${path}"; then
    while IFS= read -r match; do
      content="${match#*:}"
      is_allowed_line "${path}" "${content}" && continue
      # Generated bundles put whole files on one line; keep the report readable.
      echo "${path}:${match%%:*}:${content:0:200}"
      failed=1
    done < <(LC_ALL=C grep -inI -E "${text_pattern}" "${path}" || true)
  elif [[ -s "${path}" ]]; then
    while IFS= read -r token; do
      echo "${path}: binary contains ${token}"
      failed=1
    done < <(LC_ALL=C grep -aioE "${binary_pattern}" "${path}" | sort -u || true)
  fi
done < <(collect_files)

if [[ "${failed}" -ne 0 ]]; then
  echo "legacy platform identifiers found; the platform name is YCE/yce/Yce" >&2
  exit 1
fi

echo "no legacy platform identifiers found"
