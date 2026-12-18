#!/usr/bin/env bash
# The tests of the command runner, of whole jobs and of the agent's service against a real systemd: systemd_test.go in
# internal/runner, internal/jobs and internal/agent, run as root in a container that boots systemd. Then, under a running
# command, the container is killed and started again, as after a power cut, and shut down in order and started again. At the
# end the agent itself reboots it.
# Usage: test/systemd/run.sh [IMAGE] (make systemd-test). IMAGE, or BASE_IMAGE, is almalinux:9 unless given, such as
# ubuntu:24.04; KEEP=1 leaves the container running.
set -euo pipefail
cd "$(dirname "$0")/../.."
for p in upkeep-agent upkeep-connect; do
	[ -x "bin/$p" ] || { echo "bin/$p is missing: make build first" >&2; exit 1; }
done
[ $# -le 1 ] || { echo "usage: $0 [IMAGE]" >&2; exit 2; }
base=${1:-${BASE_IMAGE:-almalinux:9}}
tag=upkeep-systemd-test:$(echo "$base" | tr ':/' '--')
name=upkeep-systemd-test-$$
work=$(mktemp -d)
cleanup() {
	if [ "${KEEP:-}" = 1 ]; then echo "KEEP=1: container $name is left"; else docker rm -f "$name" >/dev/null 2>&1 || true; fi
	rm -rf -- "${work:?}"
}
trap cleanup EXIT
fail() { echo "FAIL $*" >&2; exit 1; }

case "$base" in
ubuntu* | debian*) install='apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -y -q systemd systemd-sysv dbus e2fsprogs polkitd procps && apt-get clean' ;;
*) install='dnf install -y -q systemd procps-ng e2fsprogs && dnf clean all' ;;
esac
printf 'FROM %s\nRUN %s\nSTOPSIGNAL SIGRTMIN+3\nCMD ["/sbin/init"]\n' "$base" "$install" | docker build -q -t "$tag" - >/dev/null
docker rm -f "$name" >/dev/null 2>&1 || true
docker run -d --name "$name" --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock "$tag" >/dev/null

booted() {
	for _ in $(seq 60); do
		case "$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)" in running | degraded) return ;; esac
		sleep 1
	done
	fail "systemd didn't boot in the container"
}
booted
docker exec "$name" systemctl --version | head -1

CGO_ENABLED=0 go test -c -o "$work/runner.test" ./internal/runner
CGO_ENABLED=0 go test -c -o "$work/jobs.test" ./internal/jobs
CGO_ENABLED=0 go test -c -o "$work/agent.test" ./internal/agent
docker cp -q bin/upkeep-agent "$name:/usr/bin/upkeep-agent"
docker cp -q bin/upkeep-connect "$name:/usr/bin/upkeep-connect"
docker cp -q "$work/runner.test" "$name:/usr/bin/runner.test"
docker cp -q "$work/jobs.test" "$name:/usr/bin/jobs.test"
docker cp -q "$work/agent.test" "$name:/usr/bin/agent.test"
docker cp -q ansible/roles/agent/files/upkeep-agent.service "$name:/etc/systemd/system/upkeep-agent.service"
docker exec "$name" ln -s upkeep-agent /usr/bin/upkeep
docker exec "$name" chown root:root /usr/bin/upkeep-agent /usr/bin/upkeep-connect /usr/bin/runner.test /usr/bin/jobs.test /usr/bin/agent.test \
	/etc/systemd/system/upkeep-agent.service

part() { # part NAME PATTERN [PROGRAM]: run one part, which must run something and skip nothing
	docker exec -e UPKEEP_SYSTEMD_TEST="$1" "$name" "/usr/bin/${3:-runner.test}" -test.v -test.timeout 5m -test.run "$2" | tee "$work/log" |
		grep -E '^ *(---|[a-z_]+_test.go)|^FAIL|^PASS|^panic' || true
	grep -q '^PASS$' "$work/log" || { cat "$work/log"; fail "$1 on $base"; }
	if ! grep -q '^--- PASS' "$work/log" || grep -q -- '--- SKIP' "$work/log"; then fail "$1 on $base: tests were skipped"; fi
}
part 1 '^TestSystemd'
part jobs '^TestSystemd' jobs.test
left=$(docker exec "$name" systemctl list-units --all --plain --no-legend 'upkeep-*') || fail "can't list the units"
[ -z "$left" ] || fail "commands left units behind: $left"
part before-restart '^TestBeforeRestart$'
docker kill "$name" >/dev/null
docker start "$name" >/dev/null
booted
part after-restart '^TestAfterRestart$'
part before-restart '^TestBeforeRestart$'
docker stop -t 60 "$name" >/dev/null
docker start "$name" >/dev/null
booted
part after-shutdown '^TestAfterShutdown$'
part agent '^TestSystemd' agent.test
part agent-before-shutdown '^TestServiceBeforeShutdown$' agent.test
docker stop -t 60 "$name" >/dev/null
docker start "$name" >/dev/null
booted
part agent-after-shutdown '^TestServiceAfterShutdown$' agent.test
part agent-before-reboot '^TestServiceBeforeReboot$' agent.test
timeout 90 docker wait "$name" >/dev/null || fail "the agent didn't reboot the machine"
docker start "$name" >/dev/null
booted
part agent-after-reboot '^TestServiceAfterReboot$' agent.test
echo "all passed on $base"
