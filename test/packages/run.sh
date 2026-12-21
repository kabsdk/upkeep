#!/usr/bin/env bash
# The packages, installed as the guide does it, in a container with systemd: what they install and what they leave alone,
# an upgrade by the agent's own job, what they say when a service can't run, removing them, and moving to them from an
# install by hand. The machine is the server's, and an agent too.
# Usage: test/packages/run.sh [IMAGE] (make packages-test). IMAGE is almalinux:9 unless given, such as ubuntu:24.04;
# KEEP=1 leaves the container running.
set -euo pipefail
cd "$(dirname "$0")/../.."
[ $# -le 1 ] || { echo "usage: $0 [IMAGE]" >&2; exit 2; }
base=${1:-almalinux:9}
tag=upkeep-packages-test:$(echo "$base" | tr ':/' '--')
name=upkeep-packages-test-$$
work=$(mktemp -d)
cleanup() {
	if [ "${KEEP:-}" = 1 ]; then echo "KEEP=1: container $name is left"; else docker rm -f "$name" >/dev/null 2>&1 || true; fi
	rm -rf -- "${work:?}"
}
trap cleanup EXIT
on() { docker exec "$name" "$@"; }
fail() {
	echo "FAIL $base: $*" >&2
	on journalctl -n 40 --no-pager -t upkeep-agent -t upkeep-connect -t upkeep-server >&2 2>/dev/null || true
	exit 1
}
ok() { echo "PASS $base: $*"; }
until_ok() { # until_ok WHAT SECONDS COMMAND...
	local what=$1 seconds=$2
	shift 2
	for _ in $(seq $((seconds * 2))); do "$@" >/dev/null 2>&1 && return 0; sleep 0.5; done
	fail "$what"
}
says() { grep -qE -- "$1" <<<"$2" || fail "$3: it doesn't say /$1/: $2"; }
status_says() { local out; out=$(on upkeep status 2>&1) || true; grep -qE -- "$1" <<<"$out"; }
pid() { on systemctl show -p MainPID --value "$1"; }
runs_installed() { [ "$(on stat -Lc %d:%i "/proc/$(pid "$1")/exe")" = "$(on stat -Lc %d:%i "/usr/bin/$1")" ]; } # not an older program
booted() { until_ok "systemd doesn't boot" 60 on sh -c 'case "$(systemctl is-system-running)" in running | degraded) ;; *) false ;; esac'; }
unit_of() { on systemctl show -p FragmentPath --value "$1" | sed 's|^/lib/|/usr/lib/|'; }
as_root() { on sh -ec "$(sed 's/sudo //g' <<<"$1")"; } # what a package says to run
hint() { grep -oE "sudo rm .* && sudo systemctl restart $1" <<<"$2"; }
needrestart=/etc/needrestart/conf.d/upkeep.conf
other_needrestart() { # one with other text, about which dpkg would ask, and fail without a terminal
	[ "$kind" = rpm ] || on sh -c "mkdir -p ${needrestart%/*} && echo '# somebody wrote this' >$needrestart"
}

# Two versions of the packages, whose programs say which they are.
for v in 0.0.1 0.0.2; do
	CGO_ENABLED=0 go build -trimpath -ldflags "-X github.com/kabsdk/upkeep/internal/version.Version=$v" -o "$work/bin-$v/" ./cmd/...
	BIN=$work/bin-$v OUT=$work/$v PACKAGE_VERSION=$v UNCOMMITTED=yes bash tools/packages.sh >/dev/null
done

case "$base" in
ubuntu* | debian*)
	kind=deb
	image='apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -y -q systemd systemd-sysv procps'
	add=(env DEBIAN_FRONTEND=noninteractive apt-get install -y -q)
	again=("${add[@]}" --reinstall)
	remove=(env DEBIAN_FRONTEND=noninteractive apt-get purge -y -q)
	unchanged=(dpkg -V)
	;;
*)
	kind=rpm
	image='dnf install -y -q systemd procps-ng'
	add=(dnf install -y) # with -q it hides what a package says
	again=(dnf reinstall -y)
	remove=(dnf remove -y)
	unchanged=(rpm -V)
	;;
esac
printf 'FROM %s\nRUN %s\nSTOPSIGNAL SIGRTMIN+3\nCMD ["/sbin/init"]\n' "$base" "$image" | docker build -q -t "$tag" - >/dev/null
docker run -d --name "$name" --hostname upkeep.test.example --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock "$tag" >/dev/null
booted
for v in 0.0.1 0.0.2; do docker cp -q "$work/$v" "$name:/packages-$v"; done
on chown -R root:root /packages-0.0.1 /packages-0.0.2
file() { on sh -c "ls /packages-$2/$1[-_]*.$kind"; } # file PACKAGE VERSION
install() { on "${add[@]}" "$@" 2>&1 || fail "installing $* failed"; }

# 1. Installed, and nothing started.
other_needrestart
out=$(install "$(file upkeep-agent 0.0.1)" "$(file upkeep-server 0.0.1)" "$(file upkeep-ca 0.0.1)" "$(file upkeepctl 0.0.1)")
for u in upkeep-agent upkeep-connect upkeep-server; do
	[ "$(on systemctl is-enabled $u 2>&1 || true)" = disabled ] || fail "$u is enabled after the install"
	[ "$(on systemctl is-active $u 2>&1 || true)" = inactive ] || fail "$u was started by the install"
done
for u in upkeep-connect upkeep-server; do
	out=$(on getent passwd $u) || fail "there is no user $u"
	says '^[^:]*:x:[1-9][0-9]{0,2}:[1-9][0-9]{0,2}:[^:]*:/nonexistent:/usr/sbin/nologin$' "$out" "the user $u"
	on getent group $u >/dev/null || fail "there is no group $u"
done
out=$(on stat -c '%n %U:%G %a' /etc/upkeep /etc/upkeep/tls /usr/bin/upkeep-agent /usr/bin/upkeep-connect /usr/bin/upkeep-server \
	/usr/bin/upkeepctl /usr/bin/upkeep-ca /usr/lib/systemd/system/upkeep-agent.service)
[ "$(cut -d' ' -f2- <<<"$out" | tr '\n' ' ')" = "root:root 755 root:root 755 root:root 755 root:root 755 root:root 755 root:root 755 root:root 755 root:root 644 " ] ||
	fail "owners and modes: $out"
for p in upkeep-agent upkeep-server upkeepctl upkeep-ca; do
	out=$(on "${unchanged[@]}" "$p") || fail "$p isn't as the package has it: $out"
	on grep -q 'modernc.org/sqlite' "/usr/share/doc/$p/copyright" || fail "$p comes without the licences"
	[ "$(on "$p" version | awk '{print $NF}')" = 0.0.1 ] || fail "$p version says $(on "$p" version)"
done
on systemd-analyze verify /usr/lib/systemd/system/upkeep-agent.service /usr/lib/systemd/system/upkeep-connect.service \
	/usr/lib/systemd/system/upkeep-server.service >"$work/verify" 2>&1 || fail "systemd-analyze verify: $(cat "$work/verify")"
! grep -i upkeep "$work/verify" || fail "systemd-analyze verify warns"
if [ "$kind" = deb ]; then
	on grep -q override_rc $needrestart || fail "needrestart isn't told to leave commands alone"
else
	on rpm -q rpm-plugin-systemd-inhibit >/dev/null || fail "the plugin that holds up a reboot during a dnf upgrade isn't there"
	! on test -e /etc/needrestart || fail "/etc/needrestart is there"
fi
out=$(on upkeep-agent check-config 2>&1) && fail "check-config takes a config that isn't there"
says '/etc/upkeep/agent.yaml' "$out" "check-config without a config"
ok "installed: users, files, licences; nothing is started or enabled"

# 2. Set up as the guide does it, with a job that upgrades the agent, as a nightly patch does.
host=upkeep.test.example
on mkdir -p /usr/libexec/upkeep
docker exec -i "$name" sh -c 'cat >/usr/libexec/upkeep/upgrade && chmod 0755 /usr/libexec/upkeep/upgrade' <<EOF
#!/bin/sh
echo "before"
${add[@]} $(file upkeep-agent 0.0.2) || exit 1
sleep 2
echo "after"
EOF
docker exec -i "$name" sh -c 'cat >/etc/upkeep/agent.yaml && chmod 0640 /etc/upkeep/agent.yaml' <<EOF
version: 1
agent_name: $host
upkeep_server: {name: $host}
jobs:
  upgrade:
    steps:
      - {name: upgrade, lease: true, run: [/usr/libexec/upkeep/upgrade]}
      - {name: check, lease: true, run: [/usr/bin/upkeep-connect, version], timeout: 5s, retry: {every: 1s, for: 30s}}
  slow:
    steps:
      - {name: sleep, run: [/usr/bin/sleep, "15"]}
connection: {reconnect_max: 5s}
EOF
docker exec -i "$name" sh -c 'cat >/etc/upkeep/server.yaml && chmod 0644 /etc/upkeep/server.yaml' <<EOF
version: 1
name: $host
agents: [$host]
EOF
on upkeep-ca init /root/ca --key /root/ca.key >/dev/null || fail "upkeep-ca init"
certify() { # certify PROGRAM [--server]
	on sh -ec "$1 certificates --requests >/root/r; upkeep-ca sign /root/ca $host --key /root/ca.key ${2:-} </root/r >/root/s; $1 certificates --install </root/s" \
		>"$work/certify" 2>&1 || fail "$1's certificates: $(cat "$work/certify")"
}
out=$(on upkeep-agent check-config 2>&1) || fail "check-config: $out"
certify upkeep-agent
certify upkeep-server --server
on systemctl enable -q --now upkeep-server upkeep-agent || fail "the services don't start"
until_ok "the agent isn't connected" 30 status_says '^Server:   connected since '
! status_says '^Changed:' || fail "upkeep status says that something changed right after the install: $(on upkeep status)"
ok "set up as the guide does it, and connected"

# 3. The agent's own job upgrades it: the agent and upkeep-connect are the new ones, and the job goes on to its end.
agent=$(pid upkeep-agent) connect=$(pid upkeep-connect) server=$(pid upkeep-server)
docker exec -d "$name" sh -c 'upkeep run upgrade >/root/run.out 2>&1'
until_ok "the job that upgrades the agent didn't succeed" 90 status_says '^upgrade  *#1  .*  succeeded'
on grep -q '^after' /var/lib/upkeep/runs/upgrade-1/01.out || fail "the job's command was cut off: $(on cat /var/lib/upkeep/runs/upgrade-1/01.out)"
[ "$(on upkeep-agent version)" = "upkeep-agent 0.0.2" ] || fail "the job didn't upgrade the agent"
[ "$(pid upkeep-agent)" != "$agent" ] && [ "$(pid upkeep-connect)" != "$connect" ] || fail "the agent and upkeep-connect weren't both restarted"
[ "$(pid upkeep-server)" = "$server" ] || fail "the agent's upgrade restarted the server"
for u in upkeep-agent upkeep-connect; do
	runs_installed $u || fail "$u still runs the old program"
done
until_ok "the new agent isn't connected" 30 status_says '^Server:   connected since '
! status_says '^Changed:' || fail "the agent runs with something older than what is installed: $(on upkeep status)"
ok "the agent's own job upgraded it, and went on to its end"

# 4. The server's upgrade restarts it, and the agent connects again.
install "$(file upkeep-server 0.0.2)" "$(file upkeepctl 0.0.2)" "$(file upkeep-ca 0.0.2)" >/dev/null
[ "$(pid upkeep-server)" != "$server" ] || fail "the server wasn't restarted"
runs_installed upkeep-server || fail "the server still runs the old program"
until_ok "the agent didn't connect to the new server" 30 status_says '^Server:   connected since '
[ "$(on systemctl is-enabled upkeep-agent upkeep-server | sort -u)" = enabled ] || fail "an upgrade disabled a service"
ok "the server's upgrade restarted it"

# 5. A unit of the package that changed, and units that systemd uses in its place: one in /etc, and a link to one.
unit=/usr/lib/systemd/system/upkeep-agent.service
on sh -c "echo '# changed' >>$unit"
status_says "^Changed:  (/usr)?/lib/systemd/system/upkeep-agent.service changed" || fail "upkeep status doesn't say that the unit changed: $(on upkeep status)"
on sh -ec "mkdir -p /opt/u; cp $unit /opt/u/; ln -s /opt/u/upkeep-agent.service /etc/systemd/system/; systemctl restart upkeep-agent"
until_ok "the agent isn't back" 15 status_says '^Running:  nothing'
status_says '^Changed:  /etc/systemd/system/upkeep-agent.service' || fail "upkeep status doesn't say that systemd hasn't read the unit in /etc: $(on upkeep status)"
on cp /usr/lib/systemd/system/upkeep-connect.service /etc/systemd/system/
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" 2>&1) || fail "installing it again failed: $out"
says "used instead of this package's: [^ ]*/upkeep-agent.service /etc/systemd/system/upkeep-connect.service\\." "$out" "installing it again"
on rm /etc/systemd/system/upkeep-agent.service /etc/systemd/system/upkeep-connect.service
until_ok "upkeep status doesn't say that the unit in use went" 15 status_says '^Changed:  .*upkeep-agent.service'
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" 2>&1) || fail "installing it again failed: $out"
! grep -q 'instead of this package' <<<"$out" || fail "it warns of a unit that isn't there: $out"
until_ok "the agent isn't back" 15 status_says '^Running:  nothing'
! status_says '^Changed:' || fail "after the unit in /etc went: $(on upkeep status)"
ok "a unit that changed, or that is used instead of the package's, is said"

# 6. The new version can't run: the install succeeds, and says why, whether it is the config or not. Each is back once it
# is repaired.
on sh -ec 'cp -p /etc/upkeep/agent.yaml /root/good; cp -p /etc/upkeep/server.yaml /root/good-server; echo "colour: red" | tee -a /etc/upkeep/server.yaml >>/etc/upkeep/agent.yaml'
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)" 2>&1) || fail "a config that can't be used fails the package: $out"
says "upkeep-agent: the agent doesn't run" "$out" "with a config that can't be used"
says "upkeep-server: the server doesn't run" "$out" "with a server.yaml that can't be used"
[ "$(grep -c colour <<<"$out")" -ge 2 ] || fail "it doesn't name the key in both configs: $out"
on sh -ec 'cp -p /root/good /etc/upkeep/agent.yaml; cp -p /root/good-server /etc/upkeep/server.yaml
	systemctl stop upkeep-agent upkeep-server; cp -p /var/lib/upkeep/agent.json /root/; echo "not JSON" >/var/lib/upkeep/agent.json
	mv /etc/upkeep/tls/server.pem /root/; systemctl start upkeep-server; systemctl start upkeep-agent || :'
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)" 2>&1) || fail "a service that can't run fails the package: $out"
says "/var/lib/upkeep/agent.json" "$out" "with an agent.json that can't be read"
says "/etc/upkeep/tls/server.pem" "$out" "without the server's certificate"
on sh -ec 'cp -p /root/agent.json /var/lib/upkeep/; mv /root/server.pem /etc/upkeep/tls/'
until_ok "the agent doesn't come back once it is repaired" 60 status_says '^Server:   connected since '
ok "why a service can't run is said, and it comes back once that is repaired"

# 7. Not removed while a job's command runs. Then removed, and what the packages didn't bring stays. Installed again, the
# agent knows its runs.
docker exec -d "$name" upkeep run slow
until_ok "the slow job doesn't start" 15 status_says '^Running:  slow #1'
if out=$(on "${remove[@]}" upkeep-agent 2>&1); then fail "the agent was removed while a job runs: $out"; fi
says 'not removed, as a job is running: upkeep-slow-1-01.service' "$out" "removing it while a job runs"
until_ok "the job didn't go on after its agent wasn't removed" 40 status_says '^slow  *#1  .*  succeeded'
on "${remove[@]}" upkeep-agent upkeep-server >/dev/null 2>&1 || fail "removing them failed"
for u in upkeep-agent upkeep-connect upkeep-server; do
	[ "$(on systemctl is-active $u 2>&1 || true)" = inactive ] || fail "$u still runs"
	! on pgrep -x "$u" >/dev/null || fail "$u still runs"
	! on sh -c "ls /etc/systemd/system/*/$u.service" >/dev/null 2>&1 || fail "$u is still enabled"
	! on test -e /usr/bin/$u || fail "/usr/bin/$u is still there"
done
on sh -c 'ls /etc/upkeep/agent.yaml /etc/upkeep/server.yaml /etc/upkeep/tls/*.key /var/lib/upkeep/agent.json /var/lib/upkeep/runs/upgrade-1 /var/lib/upkeep-server/upkeep.db' \
	>/dev/null || fail "removing them took what isn't theirs"
install "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)" >/dev/null
[ "$(on systemctl is-active upkeep-agent 2>&1 || true)" = inactive ] || fail "installed again, the agent was started"
on systemctl enable -q --now upkeep-server upkeep-agent
until_ok "installed again, the agent isn't connected" 30 status_says '^Server:   connected since '
status_says '^upgrade  *#1  .*  succeeded' || fail "installed again, the agent doesn't know its runs"
ok "not removed while a job runs; removed, their config, keys and state stayed; installed again"

# 8. From an install by hand, as the changelog says: programs, services in /etc and users as the guide had them, with an
# older upkeep-connect.service that doesn't restart with the agent. Then the machine boots.
on "${remove[@]}" upkeep-agent upkeep-server >/dev/null 2>&1 || fail "removing them failed"
on userdel upkeep-connect
for p in upkeep-agent upkeep-connect upkeep-server; do docker cp -q "$work/bin-0.0.1/$p" "$name:/usr/bin/$p"; done
for u in upkeep-agent upkeep-connect upkeep-server; do
	grep -v '^PartOf=\|^Wants=upkeep-connect' "dist/systemd/$u.service" | docker exec -i "$name" sh -c "cat >/etc/systemd/system/$u.service"
done
other_needrestart
on sh -ec 'chown root:root /usr/bin/upkeep*; ln -sf upkeep-agent /usr/bin/upkeep
	groupadd -r upkeep-connect 2>/dev/null || getent group upkeep-connect >/dev/null
	useradd -r -g upkeep-connect -s /usr/sbin/nologin -d /nonexistent -M upkeep-connect
	systemctl daemon-reload; systemctl enable -q --now upkeep-server upkeep-agent upkeep-connect'
until_ok "installed by hand, the agent isn't connected" 30 status_says '^Server:   connected since '
[ "$(on upkeep-agent version)" = "upkeep-agent 0.0.1" ] || fail "the install by hand isn't the old version"
connect=$(pid upkeep-connect)
out=$(install "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)")
for u in upkeep-agent upkeep-connect upkeep-server; do runs_installed $u || fail "$u still runs the program that was installed by hand"; done
[ "$(pid upkeep-connect)" != "$connect" ] || fail "upkeep-connect wasn't restarted"
for u in upkeep-agent upkeep-server; do
	do=$(hint $u "$out") || fail "the package $u doesn't say what to do with the units in /etc: $out"
	as_root "$do" || fail "what the package says to do fails: $do"
done
[ "$kind" = rpm ] || on grep -q override_rc $needrestart || fail "the needrestart file that somebody wrote is still there"
docker restart -t 60 "$name" >/dev/null
booted
until_ok "after the boot, the agent isn't connected" 45 status_says '^Server:   connected since '
for u in upkeep-agent upkeep-connect upkeep-server; do
	[ "$(unit_of $u)" = /usr/lib/systemd/system/$u.service ] || fail "$u doesn't run with the package's unit: $(unit_of $u)"
done
status_says '^upgrade  *#1  .*  succeeded' || fail "the agent doesn't know its runs any more"
ok "from an install by hand to the packages, and through a boot"
echo "all passed on $base"
