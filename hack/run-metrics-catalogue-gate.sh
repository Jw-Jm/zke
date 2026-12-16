#!/usr/bin/env bash
# Runs the metrics catalogue acceptance gate from design §11.
#
# One throwaway, empty VictoriaMetrics instance is started on a random loopback
# port. The repository's real-storage tests then run with -count=1 and no cache,
# seed their own samples, and prove every named query returns the series and
# values the catalogue contract declares. The report is parsed rather than
# trusted: a skipped test, an unmatched selection, a missing directory or
# Namespace subtest, or an empty run fails the gate even though `go test` would
# have exited zero.
#
# Usage:
#   hack/run-metrics-catalogue-gate.sh              # acceptance gate
#   hack/run-metrics-catalogue-gate.sh --self-test  # prove the gate blocks
#
# YCE_TEST_DOCKER_CONTEXT (or DOCKER_CONTEXT) selects the Docker context, for
# example `orbstack` on a Mac. Nothing outside loopback is contacted except the
# Docker image pull.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

readonly STORAGE_IMAGE="${YCE_METRICS_STORAGE_IMAGE:-victoriametrics/victoria-metrics:v1.149.0}"
readonly VMAGENT_IMAGE="${YCE_METRICS_VMAGENT_IMAGE:-victoriametrics/vmagent:v1.149.0}"
readonly EXPECTED_TESTS=(
  TestCatalogueQueriesRunAgainstRealStorage
  TestGPUPodOwnershipAgainstRealStorage
  TestExploreRunsAgainstRealStorage
  TestCatalogueStorageNegativePaths
  TestGPUCollectorRelabelAgainstVMagent
  TestCatalogueCoverageContract
  TestRenderedScrapeConfigProducesDeclaredFamilies
  TestCoverageContractRejectsIncompleteDeclarations
)
readonly TEST_PACKAGES=(./pkg/server/metricsquery ./pkg/agent)
readonly TEST_SELECTION='^(TestCatalogueQueriesRunAgainstRealStorage|TestGPUPodOwnershipAgainstRealStorage|TestExploreRunsAgainstRealStorage|TestCatalogueStorageNegativePaths|TestGPUCollectorRelabelAgainstVMagent|TestCatalogueCoverageContract|TestRenderedScrapeConfigProducesDeclaredFamilies|TestCoverageContractRejectsIncompleteDeclarations)$'

gate_name=""
gate_report_dir=""
selftest_dir=""
gate_run_id=""
gate_cleanup_needed=0

fail() {
  echo "metrics catalogue gate: $*" >&2
  exit 1
}

docker_context=()
if [ -n "${YCE_TEST_DOCKER_CONTEXT:-}" ]; then
  docker_context=(--context "${YCE_TEST_DOCKER_CONTEXT}")
elif [ -n "${DOCKER_CONTEXT:-}" ]; then
  docker_context=(--context "${DOCKER_CONTEXT}")
fi
docker_cmd=(docker "${docker_context[@]}")

if ! command -v python3 >/dev/null 2>&1; then
  fail "python3 is required"
fi
gate_run_id="$(python3 - <<'PY'
import secrets
print(secrets.token_hex(8))
PY
)" || fail "could not generate a unique gate run ID"
case "$gate_run_id" in
  ""|*[!0-9a-f]*) fail "invalid gate run ID: $gate_run_id" ;;
esac

# Removes only containers labelled with this invocation's random run ID. The
# short settle window also catches a container whose Docker create/start raced
# with an interrupt, without touching parallel runs or unrelated containers.
remove_run_containers() {
  local deadline=$((SECONDS + 10))
  local quiet=0 ids id container_name="yce-gpu-relabel-${gate_run_id}"
  while true; do
    ids="$("${docker_cmd[@]}" ps -aq \
      --filter "label=yce.metrics.gate.run-id=${gate_run_id}" 2>/dev/null || true)"
    "${docker_cmd[@]}" rm -f "$container_name" >/dev/null 2>&1 || true
    if [ -z "$ids" ]; then
      quiet=$((quiet + 1))
      if [ "$quiet" -ge 20 ]; then
        return 0
      fi
    else
      quiet=0
      while IFS= read -r id; do
        [ -n "$id" ] && "${docker_cmd[@]}" rm -f "$id" >/dev/null 2>&1 || true
      done <<<"$ids"
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      return 0
    fi
    sleep 0.1
  done
}

# Every exit path, including a failed readiness wait and an interrupt, removes
# only the exact temporary directories and run-scoped containers this
# invocation created. Go's t.Cleanup does not run on an abrupt group interrupt,
# so the outer gate is the fallback for the GPU vmagent test resources.
cleanup() {
  local status=$?
  local tmp_root="${TMPDIR:-/tmp}"
  tmp_root="${tmp_root%/}"
  trap - EXIT INT TERM
  if [ "$gate_cleanup_needed" -eq 1 ] && [ -n "$gate_run_id" ]; then
    remove_run_containers
  fi
  if [ -n "${gate_name:-}" ]; then
    "${docker_cmd[@]}" rm -f "${gate_name}" >/dev/null 2>&1 || true
    gate_name=""
  fi
  if [ -n "$gate_run_id" ]; then
    rm -rf -- "${tmp_root}/yce-metrics-gate-vmagent-${gate_run_id}"
  fi
  if [ -n "${gate_report_dir:-}" ]; then
    rm -rf -- "${gate_report_dir}"
    gate_report_dir=""
  fi
  if [ -n "${selftest_dir:-}" ]; then
    rm -rf -- "${selftest_dir}"
    selftest_dir=""
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if ! command -v "${docker_cmd[0]}" >/dev/null 2>&1; then
  fail "docker is required"
fi
if ! "${docker_cmd[@]}" version --format '{{.Server.Version}}' >/dev/null 2>&1; then
  fail "the Docker daemon is not reachable (${docker_cmd[*]})"
fi

# A leftover URL is either a real store or a mistake. Either way this gate must
# not use it: it writes samples and returns chart answers.
if [ -n "${YCE_TEST_METRICS_STORAGE_URL:-}" ]; then
  fail "refusing to run with YCE_TEST_METRICS_STORAGE_URL set; the gate starts its own loopback instance"
fi

free_loopback_port() {
  python3 - <<'PY'
import socket
sock = socket.socket()
sock.bind(("127.0.0.1", 0))
print(sock.getsockname()[1])
sock.close()
PY
}

ensure_image() {
  local image=$1
  if ! "${docker_cmd[@]}" image inspect "$image" >/dev/null 2>&1; then
    echo "pulling $image"
    "${docker_cmd[@]}" pull "$image" >/dev/null
  fi
}

start_storage() {
  local name=$1
  local port=$2
  echo "metrics catalogue gate: container=${name} storage_url=http://127.0.0.1:${port}"
  if ! "${docker_cmd[@]}" run -d --rm --name "$name" \
    --label "yce.metrics.gate.run-id=${gate_run_id}" \
    -p "127.0.0.1:${port}:8428" \
    "$STORAGE_IMAGE" \
    -search.latencyOffset=0s >/dev/null; then
    fail "could not start VictoriaMetrics container ${name}"
  fi
  local deadline=$((SECONDS + 60))
  while [ "$SECONDS" -lt "$deadline" ]; do
    if curl -fsS "http://127.0.0.1:${port}/health" >/dev/null 2>&1; then
      return 0
    fi
    if ! "${docker_cmd[@]}" ps --filter "name=^${name}$" --format '{{.Names}}' | grep -q .; then
      "${docker_cmd[@]}" logs "$name" >&2 || true
      fail "VictoriaMetrics container ${name} exited before becoming ready"
    fi
    sleep 0.25
  done
  "${docker_cmd[@]}" logs "$name" >&2 || true
  fail "VictoriaMetrics container ${name} did not become ready within 60s"
}

make_temp_dir() {
  local prefix=$1
  local tmpdir="${TMPDIR:-/tmp}"
  tmpdir="${tmpdir%/}"
  mktemp -d "${tmpdir}/${prefix}.XXXXXX"
}

generate_manifest() {
  local manifest=$1
  local log=$2
  local status=0
  YCE_METRICS_GATE_MANIFEST="$manifest" \
    go test ./pkg/server/metricsquery -run '^TestCatalogueGateManifest$' -count=1 \
    >"$log" 2>&1 || status=$?
  if [ "$status" -ne 0 ] || [ ! -s "$manifest" ]; then
    cat "$log" >&2
    fail "could not generate the stable subtest manifest"
  fi
}

run_gate() {
  local report status parser_status manifest
  ensure_image "$STORAGE_IMAGE"
  ensure_image "$VMAGENT_IMAGE"

  gate_report_dir="$(make_temp_dir yce-metrics-gate)"
  [ -n "$gate_report_dir" ] || fail "could not create a temporary report directory"
  manifest="$gate_report_dir/manifest.json"
  report="$gate_report_dir/report.json"
  generate_manifest "$manifest" "$gate_report_dir/manifest.log"

  gate_name="yce-metrics-gate-${gate_run_id}"
  gate_cleanup_needed=1
  local port
  port="$(free_loopback_port)"
  [ -n "$port" ] || fail "could not allocate a loopback port"
  start_storage "$gate_name" "$port"

  local storage_url="http://127.0.0.1:${port}"
  case "$storage_url" in
    "http://127.0.0.1:${port}") ;;
    *) fail "unexpected storage URL $storage_url" ;;
  esac

  echo "metrics catalogue gate: disposable VictoriaMetrics at $storage_url"
  status=0
  YCE_TEST_METRICS_STORAGE_URL="$storage_url" \
  YCE_REQUIRE_METRICS_STORAGE=1 \
  YCE_METRICS_GATE_RUN_ID="$gate_run_id" \
  YCE_TEST_DOCKER_CONTEXT="${YCE_TEST_DOCKER_CONTEXT:-${DOCKER_CONTEXT:-}}" \
    go test -count=1 -timeout 20m -json "${TEST_PACKAGES[@]}" -run "$TEST_SELECTION" \
    >"$report" 2>&1 || status=$?

  parser_status=0
  python3 hack/check-go-test-report.py "$report" "${EXPECTED_TESTS[@]}" \
    --manifest "$manifest" || parser_status=$?
  if [ "$status" -ne 0 ] || [ "$parser_status" -ne 0 ]; then
    echo "metrics catalogue gate: FAILED"
    return 1
  fi
  echo "metrics catalogue gate: PASSED"
}

write_report_helper() {
  cat >"$1" <<'PY'
import json
import sys

manifest_path, output_path, mode = sys.argv[1:4]
expected_tops = sys.argv[4:]
with open(manifest_path, encoding="utf-8") as handle:
    manifest = json.load(handle)
subtests = []
for top in sorted(manifest):
    for subtest in manifest[top]:
        subtests.append(f"{top}/{subtest}")
subtests.sort()
first_missing = mode == "missing-subtest"
first_skipped = mode == "skipped-subtest"
first_failed = mode == "failed-subtest"
events = []


def emit(action, test, **extra):
    event = {"Action": action, "Test": test}
    event.update(extra)
    events.append(json.dumps(event))


for top in expected_tops:
    if mode == "unmatched" and top == "TestCatalogueQueriesRunAgainstRealStorage":
        continue
    if mode == "skipped-top" and top == "TestCatalogueStorageNegativePaths":
        emit("run", top)
        emit("skip", top)
        continue
    if mode == "failed-top" and top == "TestGPUCollectorRelabelAgainstVMagent":
        emit("run", top)
        emit("fail", top)
        emit("output", top, Output="assertion failed\n")
        continue
    emit("run", top)
    emit("pass", top)

for index, name in enumerate(subtests):
    if first_missing and index == 0:
        continue
    emit("run", name)
    if first_skipped and index == 0:
        emit("skip", name)
    elif first_failed and index == 0:
        emit("fail", name)
        emit("output", name, Output="assertion failed\n")
    else:
        emit("pass", name)

with open(output_path, "w", encoding="utf-8") as handle:
    for event in events:
        handle.write(event + "\n")
PY
}

self_test() {
  local failures=0 manifest report status parser_status
  selftest_dir="$(make_temp_dir yce-metrics-gate-selftest)"
  [ -n "$selftest_dir" ] || fail "could not create a self-test temporary directory"
  local helper="$selftest_dir/make-report.py"
  write_report_helper "$helper"

  expect_blocked() {
    local description=$1
    local pattern=$2
    shift 2
    local output="$selftest_dir/expect-output.txt"
    local status=0
    "$@" >"$output" 2>&1 || status=$?
    if [ "$status" -eq 0 ]; then
      echo "SELF-TEST FAILED: $description was not blocked"
      failures=$((failures + 1))
      return
    fi
    if ! grep -Eq -- "$pattern" "$output"; then
      echo "SELF-TEST FAILED: $description exited $status without the expected assertion /$pattern/"
      tail -n 30 "$output" >&2
      failures=$((failures + 1))
      return
    fi
    echo "self-test: blocked $description"
  }

  manifest="$selftest_dir/manifest.json"
  generate_manifest "$manifest" "$selftest_dir/manifest.log"

  report="$selftest_dir/report.json"
  python3 "$helper" "$manifest" "$report" complete "${EXPECTED_TESTS[@]}"
  : >"$selftest_dir/empty.json"
  expect_blocked "an empty report (zero selected tests)" "no go test events" \
    python3 hack/check-go-test-report.py "$selftest_dir/empty.json" "${EXPECTED_TESTS[@]}" \
    --manifest "$manifest"

  python3 "$helper" "$manifest" "$report" complete "${EXPECTED_TESTS[@]}"
  if ! python3 hack/check-go-test-report.py "$report" "${EXPECTED_TESTS[@]}" \
    --manifest "$manifest" >/dev/null; then
    echo "SELF-TEST FAILED: a complete report did not pass the parser"
    failures=$((failures + 1))
  else
    echo "self-test: complete report passed the parser"
  fi

  python3 "$helper" "$manifest" "$report" unmatched "${EXPECTED_TESTS[@]}"
  expect_blocked "a missing expected test" "not run" \
    python3 hack/check-go-test-report.py "$report" "${EXPECTED_TESTS[@]}" --manifest "$manifest"

  python3 "$helper" "$manifest" "$report" skipped-top "${EXPECTED_TESTS[@]}"
  expect_blocked "a skipped acceptance test" "TestCatalogueStorageNegativePaths: skipped" \
    python3 hack/check-go-test-report.py "$report" "${EXPECTED_TESTS[@]}" --manifest "$manifest"

  python3 "$helper" "$manifest" "$report" failed-top "${EXPECTED_TESTS[@]}"
  expect_blocked "a failing assertion" "TestGPUCollectorRelabelAgainstVMagent: failed" \
    python3 hack/check-go-test-report.py "$report" "${EXPECTED_TESTS[@]}" --manifest "$manifest"

  local missing_subtest
  missing_subtest="$(python3 - "$manifest" <<'PY'
import json, sys
manifest = json.load(open(sys.argv[1], encoding="utf-8"))
names = sorted(f"{top}/{sub}" for top in manifest for sub in manifest[top])
print(names[0])
PY
)"
  python3 "$helper" "$manifest" "$report" missing-subtest "${EXPECTED_TESTS[@]}"
  expect_blocked "a missing directory/Namespace subtest" "missing subtests:.*${missing_subtest}" \
    python3 hack/check-go-test-report.py "$report" "${EXPECTED_TESTS[@]}" --manifest "$manifest"

  python3 "$helper" "$manifest" "$report" skipped-subtest "${EXPECTED_TESTS[@]}"
  expect_blocked "a skipped directory/Namespace subtest" "subtest\\(s\\) skipped" \
    python3 hack/check-go-test-report.py "$report" "${EXPECTED_TESTS[@]}" --manifest "$manifest"

  python3 "$helper" "$manifest" "$report" failed-subtest "${EXPECTED_TESTS[@]}"
  expect_blocked "a failed directory/Namespace subtest" "subtest\\(s\\) failed" \
    python3 hack/check-go-test-report.py "$report" "${EXPECTED_TESTS[@]}" --manifest "$manifest"

  # An unreachable backend must fail, not skip.
  status=0
  YCE_TEST_METRICS_STORAGE_URL="http://127.0.0.1:1" YCE_REQUIRE_METRICS_STORAGE=1 \
    go test ./pkg/server/metricsquery -run '^TestCatalogueQueriesRunAgainstRealStorage$' -count=1 \
    >"$selftest_dir/unreachable.log" 2>&1 || status=$?
  if [ "$status" -eq 0 ] || ! grep -Eq 'dial tcp 127.0.0.1:1' "$selftest_dir/unreachable.log"; then
    echo "SELF-TEST FAILED: unreachable storage was not blocked by its assertion"
    tail -n 20 "$selftest_dir/unreachable.log" >&2
    failures=$((failures + 1))
  else
    echo "self-test: blocked unreachable storage"
  fi

  # The declaration is enforced by fast tests. Each mutation gets a fresh copy
  # of the baseline so one mutation cannot mask or trigger another. Every
  # mutation script exits non-zero if its target text was not found, and the
  # expected assertion text must be present in the test output.
  local baseline="$selftest_dir/baseline"
  mkdir -p "$baseline"
  cp -R go.mod go.sum api pkg "$baseline/"
  local copy="$selftest_dir/copy"
  fresh_copy() {
    rm -rf -- "$copy"
    cp -R "$baseline" "$copy"
  }

  fresh_copy
  expect_blocked "a missing scrape allow-list family" "allow list drops it" \
    bash -c "cd '$copy' && python3 - <<'PY'
path = 'pkg/agent/kubernetes_metrics_collector.go'
text = open(path).read()
old = '\"container_cpu_user_seconds_total|\" +'
if old not in text:
    raise SystemExit('mutation target missing')
open(path, 'w').write(text.replace(old, '', 1))
PY
go test ./pkg/agent -run '^TestRenderedScrapeConfigProducesDeclaredFamilies\$' -count=1"

  fresh_copy
  expect_blocked "a missing query expectation" "cluster_memory_usage has no entry in testdata/catalog_expectations.json" \
    bash -c "cd '$copy' && python3 - <<'PY'
import json
path = 'pkg/server/metricsquery/testdata/catalog_expectations.json'
data = json.load(open(path))
if 'cluster_memory_usage' not in data['queries']:
    raise SystemExit('mutation target missing')
data['queries'].pop('cluster_memory_usage')
json.dump(data, open(path, 'w'))
PY
go test ./pkg/server/metricsquery -run '^TestCatalogueCoverageContract\$' -count=1"

  fresh_copy
  expect_blocked "a query removed from the catalogue" "removed_from_catalogue has no entry in testdata/catalog_expectations.json" \
    bash -c "cd '$copy' && python3 - <<'PY'
path = 'pkg/server/metricsquery/catalog.go'
text = open(path).read()
old = 'Name:  \"cluster_memory_usage\",'
if old not in text:
    raise SystemExit('mutation target missing')
open(path, 'w').write(text.replace(old, 'Name:  \"removed_from_catalogue\",', 1))
PY
go test ./pkg/server/metricsquery -run '^TestCatalogueCoverageContract\$' -count=1"

  fresh_copy
  expect_blocked "a wrong declared unit" "does not match the catalogue unit" \
    bash -c "cd '$copy' && python3 - <<'PY'
import json
path = 'pkg/server/metricsquery/testdata/catalog_expectations.json'
data = json.load(open(path))
query = data['queries'].get('cluster_memory_usage')
if not query or query.get('unit') == 'count':
    raise SystemExit('mutation target missing')
query['unit'] = 'count'
json.dump(data, open(path, 'w'))
PY
go test ./pkg/server/metricsquery -run '^TestCatalogueCoverageContract\$' -count=1"

  fresh_copy
  expect_blocked "a missing expected value field" "has no expected value" \
    bash -c "cd '$copy' && python3 - <<'PY'
import json
path = 'pkg/server/metricsquery/testdata/catalog_expectations.json'
data = json.load(open(path))
series = data['queries'].get('cluster_cpu_usage', {}).get('series', [])
if not series or 'value' not in series[0]:
    raise SystemExit('mutation target missing')
del series[0]['value']
json.dump(data, open(path, 'w'))
PY
go test ./pkg/server/metricsquery -run '^TestCatalogueCoverageContract\$' -count=1"

  fresh_copy
  expect_blocked "a null expected value" "has no expected value" \
    bash -c "cd '$copy' && python3 - <<'PY'
import json
path = 'pkg/server/metricsquery/testdata/catalog_expectations.json'
data = json.load(open(path))
series = data['queries'].get('cluster_cpu_usage', {}).get('series', [])
if not series or 'value' not in series[0]:
    raise SystemExit('mutation target missing')
series[0]['value'] = None
json.dump(data, open(path, 'w'))
PY
go test ./pkg/server/metricsquery -run '^TestCatalogueCoverageContract\$' -count=1"

  # One disposable store serves the two real-storage mutation cases.
  gate_name="yce-metrics-gate-selftest-${gate_run_id}"
  gate_cleanup_needed=1
  local port storage_url stopped_name
  port="$(free_loopback_port)"
  [ -n "$port" ] || fail "could not allocate a loopback port for the self-test"
  start_storage "$gate_name" "$port"
  storage_url="http://127.0.0.1:${port}"

  fresh_copy
  expect_blocked "a missing fixture sample" "coredns_requests is missing the expected series" \
    bash -c "cd '$copy' && python3 - <<'PY'
path = 'pkg/server/metricsquery/storage_integration_test.go'
text = open(path).read()
old = 'body = append(body, seedCoreDNSSamples(clusterID, at, offset)...)'
if old not in text:
    raise SystemExit('mutation target missing')
open(path, 'w').write(text.replace(old, '', 1))
PY
YCE_TEST_METRICS_STORAGE_URL='$storage_url' YCE_REQUIRE_METRICS_STORAGE=1 go test ./pkg/server/metricsquery -run '^TestCatalogueQueriesRunAgainstRealStorage\$/^coredns_requests\$' -count=1"

  fresh_copy
  expect_blocked "a wrong expected value" 'cluster_cpu_usage\[\] = .*, want' \
    bash -c "cd '$copy' && python3 - <<'PY'
import json
path = 'pkg/server/metricsquery/testdata/catalog_expectations.json'
data = json.load(open(path))
series = data['queries'].get('cluster_cpu_usage', {}).get('series', [])
if not series or not isinstance(series[0].get('value'), (int, float)):
    raise SystemExit('mutation target missing')
series[0]['value'] += 1
json.dump(data, open(path, 'w'))
PY
YCE_TEST_METRICS_STORAGE_URL='$storage_url' YCE_REQUIRE_METRICS_STORAGE=1 go test ./pkg/server/metricsquery -run '^TestCatalogueQueriesRunAgainstRealStorage\$/^cluster_cpu_usage\$' -count=1"

  stopped_name=$gate_name
  "${docker_cmd[@]}" rm -f "$stopped_name" >/dev/null 2>&1 || true
  gate_name=""
  if "${docker_cmd[@]}" ps -a --filter "name=^${stopped_name}$" --format '{{.Names}}' | grep -q .; then
    echo "SELF-TEST FAILED: the self-test store was not cleaned up"
    failures=$((failures + 1))
  else
    echo "self-test: self-test store cleaned up"
  fi

  # A storage container that cannot start goes through the real gate path with
  # the already-pinned vmagent image (no fictional image is pulled). The gate
  # must fail and clean up the exact container name it reported.
  local startup_tmp="$selftest_dir/startup-tmp" startup_log="$selftest_dir/startup.log"
  local startup_name startup_status=0
  mkdir -p "$startup_tmp"
  : >"$startup_tmp/other-task.keep"
  env -u YCE_TEST_METRICS_STORAGE_URL -u GOFLAGS \
    TMPDIR="$startup_tmp" \
    YCE_TEST_DOCKER_CONTEXT="${YCE_TEST_DOCKER_CONTEXT:-${DOCKER_CONTEXT:-}}" \
    YCE_METRICS_STORAGE_IMAGE="$VMAGENT_IMAGE" \
    bash ./hack/run-metrics-catalogue-gate.sh >"$startup_log" 2>&1 || startup_status=$?
  startup_name="$(sed -n 's/.*container=\([^ ]*\).*/\1/p' "$startup_log" | head -n 1)"
  if [ "$startup_status" -eq 0 ] || ! grep -Eq 'exited before becoming ready|could not start' "$startup_log"; then
    echo "SELF-TEST FAILED: an unstartable storage container did not fail through the gate"
    tail -n 20 "$startup_log" >&2
    failures=$((failures + 1))
  elif [ -z "$startup_name" ]; then
    echo "SELF-TEST FAILED: the gate did not report the named startup container"
    failures=$((failures + 1))
  elif "${docker_cmd[@]}" container inspect "$startup_name" >/dev/null 2>&1; then
    echo "SELF-TEST FAILED: failed startup left container $startup_name behind"
    "${docker_cmd[@]}" rm -f "$startup_name" >/dev/null 2>&1 || true
    failures=$((failures + 1))
  elif [ ! -f "$startup_tmp/other-task.keep" ]; then
    echo "SELF-TEST FAILED: failed startup removed an unrelated temporary file"
    failures=$((failures + 1))
  elif find "$startup_tmp" -mindepth 1 -maxdepth 1 ! -name other-task.keep -print -quit | grep -q .; then
    echo "SELF-TEST FAILED: failed startup left temporary files behind"
    find "$startup_tmp" -mindepth 1 -maxdepth 2 -print >&2
    failures=$((failures + 1))
  else
    echo "self-test: blocked an unstartable storage container and cleaned $startup_name"
  fi

  # An interrupt after the real GPU vmagent container has started must also
  # remove both containers (VictoriaMetrics and vmagent), the report directory,
  # the vmagent config directory and the self-test's own files, while leaving an
  # unrelated file in the same TMPDIR alone.
  local interrupt_tmp="$selftest_dir/interrupt-tmp" interrupt_log="$selftest_dir/interrupt.log"
  local interrupt_storage interrupt_vmagent
  mkdir -p "$interrupt_tmp"
  : >"$interrupt_tmp/other-task.keep"
  if ! python3 - "$interrupt_tmp" "$interrupt_log" "${YCE_TEST_DOCKER_CONTEXT:-${DOCKER_CONTEXT:-}}" <<'PY'
import json
import os
import re
import signal
import subprocess
import sys
import time

tmpdir, log_path, context = sys.argv[1:4]
tmpdir_real = os.path.realpath(tmpdir)
docker = ["docker"] + (["--context", context] if context else [])
env = os.environ.copy()
for key in (
    "YCE_TEST_METRICS_STORAGE_URL",
    "GOFLAGS",
    "YCE_METRICS_GATE_RUN_ID",
):
    env.pop(key, None)
env["TMPDIR"] = tmpdir
env["YCE_TEST_DOCKER_CONTEXT"] = context


def docker_run(*args, **kwargs):
    return subprocess.run(
        docker + list(args),
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        timeout=10,
        **kwargs,
    )


def find_vmagent():
    names = docker_run("ps", "--format", "{{.Names}}").stdout.splitlines()
    for name in names:
        if not name.startswith("yce-gpu-relabel-"):
            continue
        inspected = docker_run("inspect", "--format", "{{json .Mounts}}", name)
        if inspected.returncode != 0:
            continue
        try:
            mounts = json.loads(inspected.stdout)
        except json.JSONDecodeError:
            continue
        for mount in mounts:
            if mount.get("Destination") != "/etc/yce/scrape.yaml":
                continue
            source_real = os.path.realpath(mount.get("Source", ""))
            if source_real.startswith(tmpdir_real + os.sep):
                return name
    return ""


storage_name = ""
vmagent_name = ""
return_code = None
sent_signal = False
with open(log_path, "w", encoding="utf-8") as log:
    process = subprocess.Popen(
        ["bash", "./hack/run-metrics-catalogue-gate.sh"],
        stdout=log,
        stderr=subprocess.STDOUT,
        env=env,
        start_new_session=True,
    )
    deadline = time.time() + 180
    while time.time() < deadline and process.poll() is None:
        try:
            log_text = open(log_path, encoding="utf-8").read()
        except OSError:
            log_text = ""
        match = re.search(r"container=(\S+)", log_text)
        if match:
            storage_name = match.group(1)
        vmagent_name = find_vmagent()
        if vmagent_name and storage_name:
            storage_check = docker_run("container", "inspect", storage_name)
            if storage_check.returncode == 0:
                break
        time.sleep(0.1)
    if (
        process.poll() is None
        and vmagent_name
        and storage_name
        and docker_run("container", "inspect", storage_name).returncode == 0
    ):
        os.killpg(process.pid, signal.SIGINT)
        sent_signal = True
    if process.poll() is None:
        if not sent_signal:
            os.killpg(process.pid, signal.SIGTERM)
        try:
            return_code = process.wait(timeout=30)
        except subprocess.TimeoutExpired:
            os.killpg(process.pid, signal.SIGKILL)
            return_code = process.wait(timeout=30)
    else:
        return_code = process.returncode
    log.write(
        "\ninterrupt driver: "
        f"saw_vmagent={bool(sent_signal)} storage={storage_name} "
        f"vmagent={vmagent_name} rc={return_code}\n"
    )
sys.exit(0 if sent_signal and return_code != 0 else 1)
PY
  then
    echo "SELF-TEST FAILED: interrupting the gate did not stop it after vmagent started"
    tail -n 30 "$interrupt_log" >&2
    failures=$((failures + 1))
  else
    read -r interrupt_storage interrupt_vmagent <<<"$(sed -n 's/.*storage=\([^ ]*\) vmagent=\([^ ]*\).*/\1 \2/p' "$interrupt_log" | tail -n 1)"
    if [ -z "$interrupt_storage" ] || [ -z "$interrupt_vmagent" ] ||
      [ "$interrupt_storage" = "$interrupt_vmagent" ]; then
      echo "SELF-TEST FAILED: the interrupted gate did not report both container names"
      tail -n 20 "$interrupt_log" >&2
      failures=$((failures + 1))
    elif "${docker_cmd[@]}" container inspect "$interrupt_storage" >/dev/null 2>&1; then
      echo "SELF-TEST FAILED: an interrupted gate left storage container $interrupt_storage behind"
      "${docker_cmd[@]}" rm -f "$interrupt_storage" >/dev/null 2>&1 || true
      failures=$((failures + 1))
    elif "${docker_cmd[@]}" container inspect "$interrupt_vmagent" >/dev/null 2>&1; then
      echo "SELF-TEST FAILED: an interrupted gate left vmagent container $interrupt_vmagent behind"
      "${docker_cmd[@]}" rm -f "$interrupt_vmagent" >/dev/null 2>&1 || true
      failures=$((failures + 1))
    elif [ ! -f "$interrupt_tmp/other-task.keep" ]; then
      echo "SELF-TEST FAILED: an interrupted gate removed an unrelated temporary file"
      failures=$((failures + 1))
    elif find "$interrupt_tmp" -mindepth 1 -maxdepth 1 ! -name other-task.keep -print -quit | grep -q .; then
      echo "SELF-TEST FAILED: an interrupted gate left temporary files behind"
      find "$interrupt_tmp" -mindepth 1 -maxdepth 2 -print >&2
      failures=$((failures + 1))
    else
      echo "self-test: interrupted gate cleaned $interrupt_storage, $interrupt_vmagent and its files"
    fi
  fi

  if [ "$failures" -ne 0 ]; then
    echo "metrics catalogue gate self-test: $failures check(s) did not block" >&2
    return 1
  fi
  echo "metrics catalogue gate self-test: PASSED"
}

case "${1:-}" in
  "")
    run_gate
    ;;
  --self-test)
    self_test
    ;;
  *)
    fail "unknown argument: $1"
    ;;
esac
