#!/usr/bin/env bash
# Reruns the isolated metrics scrape-interval reload acceptance on OrbStack
# Docker. Each run uses unique loopback-only container names, synthetic local
# targets, the locked vmagent and VictoriaMetrics images, the production scrape
# configuration alignment option, and the real Server ingest Gateway.
#
# Usage:
#   hack/run-metrics-reload-acceptance.sh [after|before|both]
#
# Evidence JSON and logs are written under ~/.yce-acceptance (override with
# YCE_RELOAD_EVIDENCE_DIR). Only resources labeled with the invocation's run ID
# are removed on exit. A skipped test, an empty run, a missing/incomplete
# evidence file, a non-passing test, or a failed cleanup all fail this script.

set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

mode="${1:-after}"
case "$mode" in
  after|before|both) ;;
  *) echo "usage: $0 [after|before|both]" >&2; exit 2 ;;
esac

if ! command -v python3 >/dev/null 2>&1; then
  echo "python3 is required to validate acceptance evidence" >&2
  exit 1
fi

evidence_dir="${YCE_RELOAD_EVIDENCE_DIR:-$HOME/.yce-acceptance}"
mkdir -p "$evidence_dir"
stamp="$(date -u +%Y%m%dT%H%M%SZ)-$$"
evidence="$evidence_dir/reload-window-${mode}-${stamp}.json"
log="$evidence_dir/reload-window-${mode}-${stamp}.log"
rm -f -- "$evidence" "$log"

export YCE_LIVE_METRICS_RELOAD_WINDOW_E2E=1
export YCE_LIVE_METRICS_RELOAD_WINDOW_MODE="$mode"
export YCE_LIVE_METRICS_RELOAD_EVIDENCE="$evidence"
export YCE_LIVE_DOCKER_CONTEXT="${YCE_LIVE_DOCKER_CONTEXT:-orbstack}"

echo "running metrics reload acceptance mode=$mode context=$YCE_LIVE_DOCKER_CONTEXT"
echo "evidence=$evidence"
echo "log=$log"

set +e
go test ./pkg/agent -run '^TestLiveMetricsReloadWindow$' -timeout 45m -count=1 -v 2>&1 | tee "$log"
test_status=${PIPESTATUS[0]}
set -e
if [ "$test_status" -ne 0 ]; then
  echo "metrics reload acceptance FAILED (go test exit $test_status); a skip, an unavailable Docker context or a test failure is not acceptance" >&2
  echo "log=$log" >&2
  exit "$test_status"
fi

# `go test` can exit zero while the only selected test was skipped. Acceptance
# requires the test to have actually run and passed.
if grep -Eq -- '--- SKIP: TestLiveMetricsReloadWindow' "$log"; then
  echo "metrics reload acceptance REFUSED: TestLiveMetricsReloadWindow was skipped" >&2
  echo "log=$log" >&2
  exit 1
fi
if ! grep -Eq -- '--- PASS: TestLiveMetricsReloadWindow' "$log"; then
  echo "metrics reload acceptance REFUSED: no passing TestLiveMetricsReloadWindow run in $log" >&2
  exit 1
fi
if [ ! -s "$evidence" ]; then
  echo "metrics reload acceptance REFUSED: evidence JSON is missing or empty: $evidence" >&2
  exit 1
fi

python3 - "$evidence" "$mode" <<'PY'
import json
import sys

path, mode = sys.argv[1], sys.argv[2]
expected = ["before", "after"] if mode == "both" else [mode]
try:
    with open(path, encoding="utf-8") as handle:
        payload = json.load(handle)
except (OSError, json.JSONDecodeError) as error:
    raise SystemExit(f"metrics reload acceptance REFUSED: unusable evidence {path}: {error}")
if not isinstance(payload, list) or not payload:
    raise SystemExit(f"metrics reload acceptance REFUSED: empty evidence in {path}")
found = [item.get("mode") for item in payload if isinstance(item, dict)]
if found != expected:
    raise SystemExit(
        f"metrics reload acceptance REFUSED: evidence modes {found}, want {expected}"
    )
for item in payload:
    if item.get("cleanup_verified") is not True:
        raise SystemExit(
            f"metrics reload acceptance REFUSED: {item.get('mode')} cleanup was not verified"
        )
    if item.get("interval_sequence") != ["30s", "25s", "30s"]:
        raise SystemExit(
            f"metrics reload acceptance REFUSED: {item.get('mode')} interval sequence "
            f"{item.get('interval_sequence')}"
        )
    if not item.get("images") or not item.get("containers"):
        raise SystemExit(
            f"metrics reload acceptance REFUSED: {item.get('mode')} lacks image/container evidence"
        )
    raw = item.get("raw_samples") or {}
    if not raw.get("series"):
        raise SystemExit(
            f"metrics reload acceptance REFUSED: {item.get('mode')} has no raw sample evidence"
        )
    resource = item.get("explicit_resource") or {}
    resource_series = resource.get("series") or []
    resource_raw = resource.get("raw_samples") or {}
    if not resource_series:
        raise SystemExit(
            f"metrics reload acceptance REFUSED: {item.get('mode')} lacks explicit resource series"
        )
    missing_raw = [key for key in resource_series if key not in resource_raw]
    if missing_raw:
        raise SystemExit(
            f"metrics reload acceptance REFUSED: {item.get('mode')} lacks explicit resource raw samples {missing_raw}"
        )
    if item.get("mode") == "before":
        if resource.get("honor_timestamps") is not True:
            raise SystemExit("metrics reload acceptance REFUSED: before mode must use pre-fix honor_timestamps=true")
        if resource.get("stale_markers_during_reload", 0) <= 0:
            raise SystemExit("metrics reload acceptance REFUSED: before mode did not store an explicit resource reload stale marker")
        if not (resource.get("instant_poll") or {}).get("violations") and \
                (resource.get("range_replay") or {}).get("missing_points", 0) == 0:
            raise SystemExit("metrics reload acceptance REFUSED: before mode did not reproduce an explicit resource query window")
    if item.get("mode") == "after":
        if resource.get("honor_timestamps") is not False:
            raise SystemExit("metrics reload acceptance REFUSED: after mode must not honor endpoint timestamps for kubelet-resource")
        if (resource.get("instant_poll") or {}).get("violations"):
            raise SystemExit("metrics reload acceptance REFUSED: after mode has explicit resource instant violations")
        if (resource.get("range_replay") or {}).get("missing_points") != 0:
            raise SystemExit("metrics reload acceptance REFUSED: after mode has missing explicit resource range points")
        if resource.get("stale_markers_during_reload") != 0:
            raise SystemExit("metrics reload acceptance REFUSED: after mode stored explicit resource reload stale markers")
        for key in resource_series:
            record = resource_raw.get(key) or {}
            if record.get("samples", 0) <= 0:
                raise SystemExit(f"metrics reload acceptance REFUSED: after mode has no raw samples for {key}")
            if record.get("stale_markers") != 0:
                raise SystemExit(f"metrics reload acceptance REFUSED: after mode stored stale markers for {key}")
            if record.get("max_gap_ms", 0) > 35000:
                raise SystemExit(f"metrics reload acceptance REFUSED: after mode raw gap too large for {key}")
        if (item.get("instant_poll") or {}).get("violations"):
            raise SystemExit("metrics reload acceptance REFUSED: after mode has instant-query violations")
        if (item.get("range_replay") or {}).get("missing_points") != 0:
            raise SystemExit("metrics reload acceptance REFUSED: after mode has missing range points")
        if raw.get("stale_markers_during_reload") != 0:
            raise SystemExit("metrics reload acceptance REFUSED: after mode stored reload stale markers")
        negatives = item.get("negative_checks") or {}
        required = {
            "invalid_config",
            "invalid_config_recovery",
            "invalid_config_resource_kept",
            "scrape_failure_up_zero",
            "scrape_failure_recovery",
            "resource_scrape_failure_up_zero",
            "resource_scrape_failure_business_absent",
            "resource_scrape_failure_recovery",
            "single_business_series_disappearance",
            "single_business_series_recovery",
            "single_resource_series_disappearance",
            "single_resource_series_recovery",
            "target_deletion",
            "resource_target_deletion",
        }
        missing = sorted(required - set(negatives))
        if missing:
            raise SystemExit(
                f"metrics reload acceptance REFUSED: after mode lacks negative checks {missing}"
            )
PY

echo "metrics reload acceptance PASSED"
echo "evidence=$evidence"
echo "log=$log"
