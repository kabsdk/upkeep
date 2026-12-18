#!/usr/bin/env bash
# The alerts in monitoring/alerts.yml, with promtool in a container: the metrics that the agent writes are in the format
# that node_exporter reads, every metric that an alert reads is one that the agent writes, and each alert fires when it
# should and not before (monitoring/alerts_test.yml).
# Usage: test/monitoring/run.sh (make alerts-test). PROMETHEUS_IMAGE is the image with promtool.
set -euo pipefail
cd "$(dirname "$0")/../.."
image=${PROMETHEUS_IMAGE:-prom/prometheus:v2.53.0}
work=$(mktemp -d)
trap 'rm -rf -- "${work:?}"' EXIT
fail() { echo "FAIL $*" >&2; exit 1; }
promtool() { docker run --rm -i -v "$PWD/monitoring:/m:ro" --entrypoint promtool "$image" "$@"; }

# The sample is what the agent's own code writes for an agent in a group with everything to say at once.
UPKEEP_METRICS_SAMPLE=$work/upkeep.prom go test ./internal/agent -run '^TestMetricsText$' -count=1 >/dev/null ||
	fail "the agent's metrics: go test ./internal/agent -run TestMetricsText"
promtool check metrics <"$work/upkeep.prom" || fail "promtool finds fault with the agent's metrics"
echo "PASS 1: the agent's metrics are as node_exporter reads them"

missing=$(grep -o 'upkeep_[a-z_]*' monitoring/alerts.yml | grep -v -x 'upkeep_job' | sort -u |
	while read -r m; do grep -q "^$m[{ ]" "$work/upkeep.prom" || echo "$m"; done)
[ -z "$missing" ] || fail "alerts.yml reads metrics that the agent doesn't write: $missing"
echo "PASS 2: every metric that an alert reads is one that the agent writes"

promtool check rules /m/alerts.yml >/dev/null || fail "promtool check rules monitoring/alerts.yml"
promtool test rules /m/alerts_test.yml || fail "promtool test rules monitoring/alerts_test.yml"
echo "PASS 3: each alert fires when it should, and not before"
echo "all 3 passed"
