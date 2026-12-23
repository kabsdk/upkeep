#!/usr/bin/env bash
# The alerts in monitoring/alerts.yml, with promtool in a container: the metrics that the agent and the Upkeep server
# write are in the format that node_exporter reads, every metric that an alert reads is one that they write, and each
# alert fires when it should and not before (monitoring/alerts_test.yml).
# Usage: test/monitoring/run.sh (make alerts-test). PROMETHEUS_IMAGE is the image with promtool.
set -euo pipefail
cd "$(dirname "$0")/../.."
image=${PROMETHEUS_IMAGE:-prom/prometheus:v2.53.0}
work=$(mktemp -d)
trap 'rm -rf -- "${work:?}"' EXIT
fail() { echo "FAIL $*" >&2; exit 1; }
promtool() { docker run --rm -i -v "$PWD/monitoring:/m:ro" --entrypoint promtool "$image" "$@"; }

# The samples are what the agent's own code writes for an agent in a group with everything to say at once, and the
# server's for a server with a blocked schedule.
UPKEEP_METRICS_SAMPLE=$work/upkeep.prom go test ./internal/agent -run '^TestMetricsText$' -count=1 >/dev/null ||
	fail "the agent's metrics: go test ./internal/agent -run TestMetricsText"
UPKEEP_SERVER_METRICS_SAMPLE=$work/upkeep-server.prom go test ./internal/server -run '^TestServerMetricsText$' -count=1 \
	>/dev/null || fail "the server's metrics: go test ./internal/server -run TestServerMetricsText"
promtool check metrics <"$work/upkeep.prom" || fail "promtool finds fault with the agent's metrics"
promtool check metrics <"$work/upkeep-server.prom" || fail "promtool finds fault with the server's metrics"
# On the server's machine node_exporter reads both files as one: a name in both must have one help text and one type,
# or it keeps only one file's series.
differ=$(cat "$work/upkeep.prom" "$work/upkeep-server.prom" | grep -E '^# (HELP|TYPE) ' | sort -u |
	awk '{print $2, $3}' | sort | uniq -d)
[ -z "$differ" ] || fail "a metric that both write has two help texts or types: $differ"
echo "PASS 1: the agent's and the server's metrics are as node_exporter reads them, also together"

missing=$(grep -o 'upkeep_[a-z_]*' monitoring/alerts.yml | grep -v -x 'upkeep_job' | sort -u |
	while read -r m; do grep -q "^$m[{ ]" "$work/upkeep.prom" "$work/upkeep-server.prom" || echo "$m"; done)
[ -z "$missing" ] || fail "alerts.yml reads metrics that neither the agent nor the server writes: $missing"
echo "PASS 2: every metric that an alert reads is one that the agent or the server writes"

promtool check rules /m/alerts.yml >/dev/null || fail "promtool check rules monitoring/alerts.yml"
promtool test rules /m/alerts_test.yml || fail "promtool test rules monitoring/alerts_test.yml"
echo "PASS 3: each alert fires when it should, and not before"
echo "all 3 passed"
