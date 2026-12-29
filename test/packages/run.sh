#!/usr/bin/env bash
# The packages, installed as the guide does it, in a container with systemd: what they install and what they leave alone,
# an upgrade by the agent's own job, what they say when a service cannot run, removing them, and moving to them from an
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
says() { grep -qE -- "$1" <<<"$2" || fail "$3: it does not say /$1/: $2"; }
status_says() { local out; out=$(on upkeep-agent status 2>&1) || true; grep -qE -- "$1" <<<"$out"; }
pid() { on systemctl show -p MainPID --value "$1"; }
program_of() { case $1 in upkeep-connect | upkeep-metrics) echo /usr/libexec/upkeep-agent/$1 ;; *) echo /usr/bin/$1 ;; esac; }
runs_installed() { [ "$(on stat -Lc %d:%i "/proc/$(pid "$1")/exe")" = "$(on stat -Lc %d:%i "$(program_of "$1")")" ]; } # not an older program
booted() { until_ok "systemd does not boot" 60 on sh -c 'case "$(systemctl is-system-running)" in running | degraded) ;; *) false ;; esac'; }
unit_of() { on systemctl show -p FragmentPath --value "$1" | sed 's|^/lib/|/usr/lib/|'; }
as_root() { on sh -ec "$(sed 's/sudo //g' <<<"$1")"; } # what a package says to run
metrics() { on bash -c "exec 3<>/dev/tcp/127.0.0.1/$1 && printf 'GET /metrics HTTP/1.0\r\n\r\n' >&3 && cat <&3"; } # metrics PORT: what Prometheus gets
metrics_say() { grep -qE -- "$2" <<<"$(metrics "$1")"; }
hint() { grep -oE "sudo rm .* && sudo systemctl restart $1" <<<"$2"; }
cut_off() { # cut_off OUT: the file that keeps upkeep-connect from starting is deleted, as the package says
	local own
	own=$(sed -n "s|.*this agent cannot connect: \(.*\) starts /usr/bin/upkeep-connect, .*|\1|p" <<<"$1")
	[ -n "$own" ] || return 1
	on rm $own && as_root "$(sed -n "s|\r||; s|.*this agent cannot connect: .* and then: ||p" <<<"$1")"
}
needrestart=/etc/needrestart/conf.d/upkeep.conf
other_needrestart() { # one with other text, about which dpkg would ask, and fail without a terminal
	[ "$kind" = rpm ] || on sh -c "mkdir -p ${needrestart%/*} && echo '# somebody wrote this' >$needrestart"
}

# Two versions of the packages, whose programs say which they are.
for v in 0.0.1 0.0.2; do
	CGO_ENABLED=0 GOWORK=off GOFLAGS=-mod=readonly go build -trimpath -ldflags "-X github.com/kabsdk/upkeep/internal/version.Version=$v" -o "$work/bin-$v/" ./cmd/...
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
# Docker lets every user of a container open any port.
docker run -d --name "$name" --hostname upkeep.test.example --sysctl net.ipv4.ip_unprivileged_port_start=1024 --privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock "$tag" >/dev/null
booted
for v in 0.0.1 0.0.2; do docker cp -q "$work/$v" "$name:/packages-$v"; done
on chown -R root:root /packages-0.0.1 /packages-0.0.2
file() { on sh -c "ls /packages-$2/$1[-_]*.$kind"; } # file PACKAGE VERSION
install() { on "${add[@]}" "$@" 2>&1 || fail "installing $* failed"; }

# 1. Installed, and nothing started. The server's package asks for upkeepctl, root's way in when nothing else works.
other_needrestart
if out=$(on "${add[@]}" "$(file upkeep-server 0.0.1)" 2>&1); then fail "the server was installed without upkeepctl"; fi
says upkeepctl "$out" "the server's package alone"
out=$(install "$(file upkeep-agent 0.0.1)" "$(file upkeep-server 0.0.1)" "$(file upkeepctl 0.0.1)")
for u in upkeep-agent upkeep-connect upkeep-server upkeep-metrics.socket upkeep-server-metrics.socket; do
	[ "$(on systemctl is-enabled $u 2>&1 || true)" = disabled ] || fail "$u is enabled after the install"
	[ "$(on systemctl is-active $u 2>&1 || true)" = inactive ] || fail "$u was started by the install"
done
for u in upkeep-connect upkeep-server upkeep-metrics upkeep-server-metrics; do
	out=$(on getent passwd $u) || fail "there is no user $u"
	says '^[^:]*:x:[1-9][0-9]{0,2}:[1-9][0-9]{0,2}:[^:]*:/nonexistent:/usr/sbin/nologin$' "$out" "the user $u"
	on getent group $u >/dev/null || fail "there is no group $u"
done
out=$(on stat -c '%n %U:%G %a' /etc/upkeep /usr/bin/upkeep-agent /usr/libexec/upkeep-agent \
	/usr/libexec/upkeep-agent/upkeep-connect /usr/libexec/upkeep-agent/upkeep-metrics /usr/bin/upkeep-server \
	/usr/bin/upkeepctl /usr/lib/systemd/system/upkeep-agent.service)
[ "$(cut -d' ' -f2- <<<"$out" | sort | uniq -c | tr -s '\n ' ' ')" = " 1 root:root 644 7 root:root 755 " ] ||
	fail "owners and modes: $out"
out=$(on sh -c "ls /usr/bin/upkeep* | tr '\n' ' '")
[ "$out" = "/usr/bin/upkeep-agent /usr/bin/upkeep-server /usr/bin/upkeepctl " ] || fail "there are other commands: $out"
for p in upkeep-agent upkeep-server upkeepctl; do
	out=$(on "${unchanged[@]}" "$p") || fail "$p is not as the package has it: $out"
	on grep -q 'modernc.org/sqlite' "/usr/share/doc/$p/copyright" || fail "$p comes without the licences"
	[ "$(on "$p" version | awk '{print $NF}')" = 0.0.1 ] || fail "$p version says $(on "$p" version)"
done
on systemd-analyze verify /usr/lib/systemd/system/upkeep-agent.service /usr/lib/systemd/system/upkeep-connect.service \
	/usr/lib/systemd/system/upkeep-server.service /usr/lib/systemd/system/upkeep-metrics.service /usr/lib/systemd/system/upkeep-metrics.socket \
	/usr/lib/systemd/system/upkeep-server-metrics.service /usr/lib/systemd/system/upkeep-server-metrics.socket >"$work/verify" 2>&1 || fail "systemd-analyze verify: $(cat "$work/verify")"
! grep -i upkeep "$work/verify" || fail "systemd-analyze verify warns"
if [ "$kind" = deb ]; then
	on grep -q override_rc $needrestart || fail "needrestart is not told to leave commands alone"
else
	on rpm -q rpm-plugin-systemd-inhibit >/dev/null || fail "the plugin that holds up a reboot during a dnf upgrade is not there"
	! on test -e /etc/needrestart || fail "/etc/needrestart is there"
fi
out=$(on upkeep-agent check-config 2>&1) && fail "check-config takes a config that is not there"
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
      - {name: check, lease: true, run: [/usr/bin/upkeep-agent, version], timeout: 5s, retry: {every: 1s, for: 30s}}
  slow:
    steps:
      - {name: sleep, lease: false, run: [/usr/bin/sleep, "15"]}
  waits:
    steps:
      - {name: check, lease: true, run: [/usr/bin/test, -e, /root/well], timeout: 5s, retry: {every: 20s, for: 5m}}
  backup:
    steps:
      - {name: backup, lease: false, run: [/usr/bin/upkeep-server, backup, /root/nightly.db]}
connection: {reconnect_max: 5s}
EOF
docker exec -i "$name" sh -c 'cat >/etc/upkeep/server.yaml && chmod 0644 /etc/upkeep/server.yaml' <<EOF
version: 1
name: $host
EOF
out=$(on upkeep-agent check-config 2>&1) || fail "check-config: $out"
says "^warning: there is no /etc/upkeep/agent.key: sudo upkeep-agent key makes it" "$out" "check-config without a key"
# A key each and a line of the other's, on a machine that is both. Nothing of that is there until root asks for it.
on ls /etc/upkeep | grep '\.key$\|^machines$' && fail "the packages made a key or a list"
server_logged() { on journalctl -u upkeep-server -o cat --no-pager | grep -qE -- "$1"; }
on systemctl start upkeep-server || fail "systemd cannot start the server"
until_ok "a server without a key does not say so" 10 server_logged "/etc/upkeep/server.key: sudo upkeep-server key makes it"
on systemctl stop upkeep-server
out=$(on sh -c 'umask 077 && upkeep-server key' 2>&1) || fail "upkeep-server key: $out"
says "^  sudo upkeep-agent register --server $host sha256//[A-Za-z0-9+/]{43}=$" "$out" "upkeep-server key"
on systemctl enable -q --now upkeep-server || fail "the server does not start without a list: $(on journalctl -u upkeep-server --no-pager -n 5)"
until_ok "a server without a list does not say so" 10 server_logged "there is no /etc/upkeep/machines yet, so no agent can connect"
added=$(on sh -c 'umask 077 && upkeep-server key 2>/dev/null | upkeep-agent add' 2>&1) || fail "upkeep-agent add: $added"
says "^  sudo upkeep-server add agent $host sha256//[A-Za-z0-9+/]{43}=$" "$added" "upkeep-agent add"
on systemctl enable -q --now upkeep-agent || fail "the agent does not start"
until_ok "upkeep-agent status does not say that the server refused it" 30 status_says "^  sudo upkeep-server add agent $host sha256//[A-Za-z0-9+/]{43}=$"
as_root "$(sed -n 's/^  sudo \(upkeep-server add .*\)/\1/p' <<<"$added")" >"$work/add" 2>&1 || fail "upkeep-server add: $(cat "$work/add")"
says "^agent $host is added\.$" "$(cat "$work/add")" "upkeep-server add"
says "^The Upkeep server goes by the list now\.$" "$(cat "$work/add")" "upkeep-server add"
until_ok "the agent is not connected" 30 status_says '^Server:   connected since '
for d in /etc/upkeep /var/lib/upkeep; do
	on ls -A "$d" | grep -q . || fail "$d is empty"
	out=$(on ls -A "/proc/$(pid upkeep-connect)/root$d") || fail "$d, as upkeep-connect has it: $out"
	[ -z "$out" ] || fail "upkeep-connect can see what is in $d: $out"
done
on sh -c 'echo "agent gone.test.example none" | upkeep-server add' >/dev/null 2>&1 || fail "a machine without a key"
# Root asks the server without an address, a token or a people port, and nobody else does.
out=$(on upkeepctl agents 2>&1) || fail "root cannot ask the server on its machine: $out"
says "^$host +online" "$out" "root's upkeepctl"
[ "$(on stat -c '%U %a' /run/upkeep-server-root/server.sock)" = "upkeep-server 600" ] || fail "root's socket: $(on stat -c '%U %a' /run/upkeep-server-root/server.sock)"
out=$(on upkeepctl agent pause $host --reason "to try it" 2>&1) || fail "root cannot pause an agent: $out"
out=$(on sh -c "echo \$(id -u nobody) >/proc/self/loginuid && exec upkeepctl agent resume $host --reason 'tried it'" 2>&1) || fail "root who logged in cannot resume an agent: $out"
out=$(on journalctl -u upkeep-server -o cat --no-pager)
says "^$host: root on the server's machine paused the agent$" "$out" "the server's log"
says "^$host: nobody as root on the server's machine resumed the agent$" "$out" "the server's log"
if out=$(docker exec -u nobody "$name" upkeepctl agents 2>&1); then fail "somebody who is not root asks the server: $out"; fi
says "Root needs neither for the one on this machine: sudo upkeepctl$" "$out" "upkeepctl for somebody who is not root"
if on sh -c 'command -v curl' >/dev/null; then
	for who in nobody upkeep-connect upkeep-server upkeep-server-metrics; do # the server's own user gets through the file's mode, and no further
		if out=$(docker exec -u $who "$name" curl -s --unix-socket /run/upkeep-server-root/server.sock http://x/api/v1/me 2>&1); then fail "$who asks on root's socket: $out"; fi
	done
	says "root's socket refused a connection: only root may ask there" "$(on journalctl -u upkeep-server -o cat --no-pager)" "the server's log"
fi
on kill -9 "$(pid upkeep-server)" # its socket is left behind
until_ok "root cannot ask the server after it was killed" 30 on upkeepctl agents
on systemctl stop upkeep-server
if out=$(on upkeepctl agents 2>&1); then fail "a server that does not run answers: $out"; fi
says "the Upkeep server on this machine has no socket for root, /run/upkeep-server-root/server.sock" "$out" "upkeepctl without the server"
if out=$(on env -u HOME UPKEEP_TOKEN_FILE=/none upkeepctl agents 2>&1); then fail "root's socket stands in for a token: $out"; fi
on systemctl start upkeep-server
until_ok "the agent is not connected again" 30 status_says '^Server:   connected since '
ok "root on the server's machine asks it without an address or a token, and nobody else does"
# Nobody but root can keep key and add from working, by holding what they lock.
docker exec -d -u nobody "$name" flock /etc/upkeep sleep 60
docker exec -d -u upkeep-server "$name" flock -s /etc/upkeep sleep 60
on timeout 10 upkeep-agent key >/dev/null 2>&1 || fail "upkeep-agent key waits for whoever is not root"
if docker exec -u nobody "$name" flock -n /run/upkeep-machines.lock true 2>/dev/null; then fail "somebody who is not root can lock what key and add lock"; fi
on pkill -x flock
for f in "agent.key root 600" "server.key upkeep-server 600" "machines root 644"; do
	set -- $f
	[ "$(on stat -c '%U %a' "/etc/upkeep/$1")" = "$2 $3" ] || fail "/etc/upkeep/$1: $(on stat -c '%U %a' "/etc/upkeep/$1")"
done
if out=$(on sh -c 'upkeep-agent add agent other.example.com $(upkeep-server key 2>/dev/null | cut -d" " -f3)' 2>&1); then fail "an agent got the server's key: $out"; fi
says "has the key of the Upkeep server on this machine" "$out" "upkeep-agent add of the server's key as an agent's"
for p in upkeep-agent upkeep-server; do
	out=$(on $p check-config 2>&1) || fail "$p check-config: $out"
	if grep '^warning.*/etc/upkeep' <<<"$out" | grep -v 'no key (none) for gone.test.example'; then fail "$p check-config, with a key and a list: $out"; fi
done
on chmod 0600 /etc/upkeep/machines
if out=$(on upkeep-server check-config 2>&1); then fail "check-config passes with a list that the server cannot read: $out"; fi
says "^  user upkeep-server cannot read /etc/upkeep/machines, which has mode 0600" "$out" "check-config of a list that the Upkeep server cannot read"
on chmod 0644 /etc/upkeep/machines
on chown root /etc/upkeep/server.key
[ "$(on upkeep-server check-config 2>&1 | grep -c '^  .*/etc/upkeep/server\.key')" = 1 ] || fail "check-config of root's own server.key: $(on upkeep-server check-config 2>&1)"
on chown upkeep-server /etc/upkeep/server.key
if out=$(docker exec -u nobody "$name" upkeep-agent key 2>&1); then fail "somebody who is not root gets the key: $out"; fi
says "only root may do this: sudo upkeep-agent key" "$out" "upkeep-agent key for somebody who is not root"
if out=$(on upkeep-agent key --new 2>&1); then fail "another key while the agent runs: $out"; fi
says "the agent runs.* Stop it first: sudo systemctl stop upkeep-agent$" "$out" "upkeep-agent key --new while the agent runs"
server=$(pid upkeep-server)
on sh -c 'systemctl stop upkeep-agent && upkeep-agent key --new && systemctl start upkeep-agent' >/dev/null 2>&1 || fail "upkeep-agent key --new"
until_ok "upkeep-agent status does not say that the server refuses the new key" 30 status_says "^Server: .* when it saw this machine's key: "
status_says "^  sudo upkeep-server add agent $host sha256//[A-Za-z0-9+/]{43}=$" || fail "upkeep-agent status has no command for the new key"
says "$host, and the list of machines has another key for it" "$(on journalctl -u upkeep-server -o cat --no-pager)" "the server's log"
says "^$host +lost since .*; somebody with its name was refused at .*: the list of machines has another key for it$" "$(on upkeepctl agents)" "upkeepctl, of an agent that is refused"
if out=$(on upkeep-agent key 2>/dev/null | docker exec -i "$name" upkeep-server add 2>&1); then fail "another key takes the place of one without --new: $out"; fi
on upkeep-agent key 2>/dev/null | docker exec -i "$name" upkeep-server add --new >/dev/null 2>&1 || fail "upkeep-server add --new"
until_ok "the agent is not connected with its new key" 60 status_says '^Server:   connected since '
[ "$(pid upkeep-server)" = "$server" ] || fail "the server restarted for a new key"
on sh -c 'systemctl stop upkeep-server && upkeep-server key --new && systemctl start upkeep-server' >/dev/null 2>&1 || fail "upkeep-server key --new"
until_ok "upkeep-agent status does not say that the server has another key" 60 status_says "^Server:   not connected since .*this machine's list does not have that"
on sh -c 'upkeep-server key 2>/dev/null | upkeep-agent add --new && systemctl restart upkeep-agent' >/dev/null 2>&1 || fail "upkeep-agent add --new"
until_ok "the agent is not connected to the server with its new key" 60 status_says '^Server:   connected since '
# A list that is lost, and a key with it, are not begun anew by accident, whether the server runs or not.
other="agent other.example.com sha256//$(on head -c 32 /dev/urandom | base64)"
for when in "is stopped" "has started without it" "tries to start without both"; do
	on systemctl stop upkeep-server
	on mv /etc/upkeep/machines /root/machines
	case $when in
	"has started without it") on systemctl start upkeep-server; until_ok "the server without a list does not answer root" 30 on upkeepctl agents ;;
	"tries to start without both") # systemd says that it is activating, again and again
		on mv /etc/upkeep/server.key /root/server.key
		on systemctl start --no-block upkeep-server
		until_ok "the server without its key does not say why it cannot start" 30 on sh -c 'journalctl -u upkeep-server -o cat --no-pager | grep -q "there is no /etc/upkeep/server.key, and agents may know this Upkeep server by the key that it had"' ;;
	esac
	if out=$(on upkeep-server check-config 2>&1); then fail "check-config passes without the list while the server $when: $out"; fi
	says "^  /etc/upkeep/machines has no line that counts, and the last one that the Upkeep server could use had a key for $host\. " "$out" "check-config without the list while the server $when"
	if out=$(on upkeep-server add $other 2>&1); then fail "a new list is begun while the server $when: $out"; fi
	says "the last list that the Upkeep server could use had a key for $host\. .*" "$out" "upkeep-server add to a list that is gone while the server $when"
	on test ! -e /etc/upkeep/machines || fail "upkeep-server add wrote a new list while the server $when"
	on test ! -e /etc/upkeep/server.key || on mv /etc/upkeep/server.key /root/server.key
	if out=$(on upkeep-server key 2>&1); then fail "another key is made while the server $when: $out"; fi
	says "agents may know this Upkeep server by the key that it had" "$out" "upkeep-server key without key and list while the server $when"
	on test ! -e /etc/upkeep/server.key || fail "upkeep-server key made another key while the server $when"
	on mv /root/server.key /etc/upkeep/server.key
	on mv /root/machines /etc/upkeep/machines
done
on sh -c 'ls -A /var/lib/upkeep-server' | grep -v '^upkeep.db\(-shm\|-wal\)\?$' && fail "asking for the last list left files behind"
# Another process of the server's user cannot hold up root for ever. It lives so short that it may take a few tries to stop it.
on systemctl stop upkeep-server
on touch /run/stop-it
docker exec -d -u upkeep-server "$name" sh -c 'while [ -e /run/stop-it ]; do pkill -STOP -u upkeep-server -f "^upkeep-server last-keys"; done'
waits_30s() { local out; out=$(on timeout 45 upkeep-server check-config 2>&1) || true; grep -q "this cannot tell whom the Upkeep server refuses because of a quarantine: the database's user does not answer within 30s\. " <<<"$out"; }
until_ok "check-config does not say that the database's user does not answer" 120 waits_30s
on rm /run/stop-it
on systemctl reset-failed upkeep-server 2>/dev/null || true
on systemctl restart upkeep-server
until_ok "the agent is not connected with the list that is back" 60 status_says '^Server:   connected since '

# A key that a quarantine put out stays out when the old line comes back, and both sides say what is wrong.
on cp -p /etc/upkeep/machines /root/old.machines
on cp -p /etc/upkeep/agent.key /root/old.key
out=$(on upkeepctl agent quarantine "$host" --reason "a break-in" 2>&1) || fail "no quarantine: $out"
if out=$(on upkeepctl agent quarantine "$host" --end --reason "too soon" 2>&1); then fail "the quarantine ends with the old key: $out"; fi
says "still has the key that $host had before the quarantine" "$out" "the end of a quarantine with the old key"
until_ok "upkeep-agent status does not say that the agent is quarantined" 60 status_says "$host is quarantined on the Upkeep server"
on systemctl stop upkeep-agent
line=$(on upkeep-agent key --new 2>/dev/null) || fail "no new key"
out=$(on upkeep-server add --new $line 2>&1) || fail "the new line is not added: $out"
out=$(on upkeepctl agent quarantine "$host" --end --reason "another key" 2>&1) || fail "the quarantine does not end: $out"
on systemctl start upkeep-agent
until_ok "the agent is not connected with its new key" 60 status_says '^Server:   connected since '
on cp -p /root/old.machines /etc/upkeep/machines
putback="the Upkeep server refuses $host: the list of machines has an old key for it again, sha256//.*\. Its key is $(cut -c1-16 <<<"${line##* }" | sed 's/+/[+]/g')…(, which the list had until .*)?: put that line back, which sudo upkeep-agent key prints on that machine, and see what wrote the old one" # without it while the server has not looked yet
out=$(on upkeep-server check-config 2>&1) || fail "check-config fails for an old line: $out"
says "$putback" "$out" "check-config with an old line"
out=$(on upkeep-server add agent another.test.example none 2>&1) || fail "another line is not added: $out"
says "^warning: the Upkeep server refuses 1 more of the list's agents, whose keys a quarantine put out\. " "$out" "upkeep-server add beside an old line"
on sed -i '/^agent another\.test\.example /d' /etc/upkeep/machines
says "^$host .*the list of machines has an old key for it again that a quarantine put out" "$(on upkeepctl agents)" "upkeepctl agents with an old line"
on systemctl stop upkeep-agent
on mv /etc/upkeep/agent.key /root/new.key
on mv /root/old.key /etc/upkeep/agent.key
on systemctl start upkeep-agent
until_ok "upkeep-agent status does not say that the key is out: $(on upkeep-agent status)" 60 status_says "a quarantine on the Upkeep server put this machine's key out, so it needs another one: sudo upkeep-agent key --new here"
status_says "To let this machine in" && fail "upkeep-agent status gives a command that cannot help: $(on upkeep-agent status)"
on systemctl stop upkeep-agent
on mv /root/new.key /etc/upkeep/agent.key
out=$(on upkeep-server add --new $line 2>&1) || fail "the new line is not put back: $out"
if grep -q "warning: the Upkeep server refuses" <<<"$out"; then fail "the line that counts is said to be refused: $out"; fi
on systemctl start upkeep-agent
until_ok "the agent is not connected with the line that is back" 60 status_says '^Server:   connected since '
ok "a key each, made by root alone, a list with both, and a new key for each"
# Keys that their owner made, without a server to ask: each is checked, put in place by hand as a deployment tool would, and is then the
# machine's own, with the line that came with it.
on systemctl stop upkeep-agent upkeep-server
line=$(on upkeepctl key agent $host --out /root/made.key 2>/dev/null) || fail "upkeepctl key agent"
[ "$(wc -l <<<"$line")" = 1 ] || fail "upkeepctl key agent prints more than a line: $line"
says "^agent $host sha256//[A-Za-z0-9+/]{43}=$" "$line" "upkeepctl key agent"
[ "$(on stat -c '%U %a' /root/made.key)" = "root 600" ] || fail "the key that upkeepctl made: $(on stat -c '%U %a' /root/made.key)"
if out=$(on upkeepctl key agent $host --out /root/made.key 2>&1); then fail "upkeepctl key wrote over a key: $out"; fi
says "^upkeepctl key: /root/made.key is there already, so nothing is written\. " "$out" "upkeepctl key with a file that is there"
if out=$(on upkeep-agent check-key /etc/upkeep/agent.key "${line##* }" 2>&1); then fail "check-key takes the key that is there for the new one: $out"; fi
says "^upkeep-agent: /etc/upkeep/agent.key is the key of the agent $host, and its hash is sha256//" "$out" "check-key with the hash of another key"
if out=$(on upkeep-server check-key /root/made.key "${line##* }" 2>&1); then fail "upkeep-server check-key takes an agent's key: $out"; fi
says "^upkeep-server: /root/made.key is the key of the agent $host, which upkeep-agent check-key checks: this is upkeep-server$" "$out" "upkeep-server check-key of an agent's key"
out=$(on upkeep-agent check-key /root/made.key "${line##* }" 2>&1) || fail "check-key of a key that upkeepctl made: $out"
[ "$out" = "/root/made.key: ok, the key of the agent $host with that hash" ] || fail "check-key says: $out"
on install -m 0600 /root/made.key /etc/upkeep/agent.key
[ "$(on upkeep-agent key 2>/dev/null)" = "$line" ] || fail "upkeep-agent key prints another line than upkeepctl key did: $(on upkeep-agent key 2>&1)"
server_line=$(on upkeepctl key server $host --out /root/made-server.key --pem /root/made.pem 2>/dev/null) || fail "upkeepctl key server"
says "^server $host sha256//[A-Za-z0-9+/]{43}=$" "$server_line" "upkeepctl key server"
[ "$(on stat -c '%U %a' /root/made-server.key /root/made.pem | sort -u)" = "root 600" ] || fail "the files that upkeepctl key server made: $(on stat -c '%n %U %a' /root/made-server.key /root/made.pem)"
out=$(on upkeep-server check-key /root/made-server.key "${server_line##* }" 2>&1) || fail "check-key of a server's key that upkeepctl made: $out"
on install -m 0600 -o upkeep-server -g upkeep-server /root/made-server.key /etc/upkeep/server.key
[ "$(on upkeep-server key 2>/dev/null)" = "$server_line" ] || fail "upkeep-server key prints another line than upkeepctl key did: $(on upkeep-server key 2>&1)"
[ "$(on grep -c "BEGIN CERTIFICATE" /root/made.pem)" = 2 ] && [ "$(on upkeep-server key --pem)" = "$(on cat /root/made.pem)" ] || fail "upkeep-server key --pem prints something else than upkeepctl key server --pem wrote"
out=$(on upkeep-server add --new $line 2>&1) || fail "the line of the agent's key that upkeepctl made is not added: $out"
out=$(on sh -c "echo '$server_line' | upkeep-agent add --new" 2>&1) || fail "the line of the server's key that upkeepctl made is not added: $out"
on rm /root/made.key /root/made-server.key /root/made.pem
on systemctl start upkeep-server upkeep-agent
until_ok "the agent is not connected with the keys that were put in place" 60 status_says '^Server:   connected since '
ok "keys that upkeepctl made, checked by check-key and put in place, are the machine's own"
! status_says '^Changed:' || fail "upkeep-agent status says that something changed right after the install: $(on upkeep-agent status)"
out=$(on upkeep-agent check-config 2>&1) || fail "check-config: $out"
says '^  metrics off; for Prometheus to get them: sudo systemctl enable --now upkeep-metrics.socket$' "$out" "check-config"
as_packaged() { on "${unchanged[@]}" upkeep-agent || true; on "${unchanged[@]}" upkeep-server || true; on find /usr/lib/upkeep-metrics /usr/lib/upkeep-server-metrics | sort; }
before=$(as_packaged)
on systemctl enable -q --now upkeep-metrics.socket upkeep-server-metrics.socket || fail "the metrics' sockets do not start"
until_ok "Prometheus does not get the agent's metrics" 10 metrics_say 9138 '^upkeep_agent_up 1$'
until_ok "Prometheus does not get the server's metrics" 10 metrics_say 9139 '^upkeep_server_up 1$'
until_ok "the agent's metrics do not say that it is connected" 40 metrics_say 9138 "^upkeep_connected\{server=\"$host\"\} 1$" # it writes them every 30 seconds
metrics_say 9139 "^upkeep_server_agent_info\{server=\"$host\",agent=\"gone.test.example\"\} 1$" || fail "the server's metrics: $(metrics 9139)"
for p in upkeep-agent upkeep-server; do
	out=$(on "$p" check-config 2>&1) || fail "$p check-config: $out"
	says '^  metrics on 127.0.0.1:913[89], for this machine only$' "$out" "$p check-config"
done
out=$(diff <(echo "$before") <(as_packaged)) || fail "the metrics' services changed what the packages brought: $out"
ok "set up as the guide does it, and connected, with metrics for Prometheus"

# 3. The agent's own job upgrades it: the agent and upkeep-connect are the new ones, and the job goes on to its end.
opened() { on systemctl show -p ActiveEnterTimestampMonotonic --value upkeep-metrics.socket upkeep-server-metrics.socket; }
ports=$(opened)
agent=$(pid upkeep-agent) connect=$(pid upkeep-connect) server=$(pid upkeep-server)
docker exec -d "$name" sh -c 'upkeep-agent run upgrade >/root/run.out 2>&1'
until_ok "the job that upgrades the agent did not succeed" 90 status_says '^upgrade  *#1  .*  succeeded'
on grep -q '^after' /var/lib/upkeep/runs/upgrade-1/01.out || fail "the job's command was cut off: $(on cat /var/lib/upkeep/runs/upgrade-1/01.out)"
[ "$(on upkeep-agent version)" = "upkeep-agent 0.0.2" ] || fail "the job did not upgrade the agent"
[ "$(pid upkeep-agent)" != "$agent" ] && [ "$(pid upkeep-connect)" != "$connect" ] || fail "the agent and upkeep-connect were not both restarted"
[ "$(pid upkeep-server)" = "$server" ] || fail "the agent's upgrade restarted the server"
for u in upkeep-agent upkeep-connect; do
	runs_installed $u || fail "$u still runs the old program"
done
until_ok "Prometheus does not get the new agent's metrics" 10 metrics_say 9138 '^upkeep_agent_info\{.*version="0.0.2"'
runs_installed upkeep-metrics || fail "upkeep-metrics still runs the old program"
until_ok "the new agent is not connected" 30 status_says '^Server:   connected since '
! status_says '^Changed:' || fail "the agent runs with something older than what is installed: $(on upkeep-agent status)"
ok "the agent's own job upgraded it, and went on to its end"

# 4. The server's upgrade restarts it, and the agent connects again. It needs an upkeepctl that is no older.
if out=$(on "${add[@]}" "$(file upkeep-server 0.0.2)" 2>&1); then fail "the server was upgraded without upkeepctl"; fi
says upkeepctl "$out" "the server's upgrade alone"
install "$(file upkeep-server 0.0.2)" "$(file upkeepctl 0.0.2)" >/dev/null
[ "$(pid upkeep-server)" != "$server" ] || fail "the server was not restarted"
runs_installed upkeep-server || fail "the server still runs the old program"
until_ok "Prometheus does not get the new server's metrics" 10 metrics_say 9139 '^upkeep_server_info\{.*version="0.0.2"'
[ "$(on stat -Lc %d:%i "/proc/$(pid upkeep-server-metrics)/exe")" = "$(on stat -Lc %d:%i /usr/bin/upkeep-server)" ] || fail "upkeep-server-metrics still runs the old program"
[ "$(opened)" = "$ports" ] || fail "an upgrade closed a port of the metrics, where another user could take it"
for p in upkeep-agent upkeep-server; do # as an upgrade in a network namespace of its own would
	status=0
	out=$(on unshare -n "$p" metrics-port 2>&1) || status=$?
	[ $status = 2 ] || fail "$p metrics-port in another network namespace gives $status: $out"
done
status_says '^Metrics:  on 127.0.0.1:9138, for this machine only$' || fail "after the upgrades: $(on upkeep-agent status)"
until_ok "the agent did not connect to the new server" 30 status_says '^Server:   connected since '
[ "$(on systemctl is-enabled upkeep-agent upkeep-server | sort -u)" = enabled ] || fail "an upgrade disabled a service"

# The people port, with a token that may quarantine.
out=$(on upkeepctl token test --role admin --expires 2999-01-01 --out /root/token) || fail "no token: $out"
{ printf 'people:\n  tokens:\n'; sed -n '/^    - name:/,$p' <<<"$out"; } |
	docker exec -i "$name" sh -c 'cat >>/etc/upkeep/server.yaml'
on systemctl restart upkeep-server || fail "the server does not start with a people port: $(on journalctl -u upkeep-server --no-pager -n 5)"
port=:9443
hash=$(on upkeep-server key 2>/dev/null | cut -d' ' -f3)
ctl() { docker exec -e UPKEEP_SERVER="https://$host$port $hash" -e UPKEEP_TOKEN_FILE=/root/token "$name" upkeepctl "$@"; }
until_ok "the people port does not answer" 30 ctl agents
until_ok "the agent did not connect to the server with a people port" 30 status_says '^Server:   connected since '
on systemctl restart upkeep-server
out=$(on upkeepctl agents 2>&1) || fail "root cannot ask a server with a people port that was just restarted: $out"

# The server's database, as root: a copy while it runs, and back in its place. SQLite never runs as root.
out=$(on upkeep-server backup /root/upkeep.db 2>&1) || fail "no backup while the server runs: $out"
says "The copy is /root/upkeep.db" "$out" "a backup"
[ "$(on stat -c '%U %a' /root/upkeep.db)" = "root 600" ] || fail "the copy is $(on stat -c '%U %a' /root/upkeep.db)"
if out=$(on upkeep-server restore /root/upkeep.db 2>&1); then fail "a restore while the server runs: $out"; fi
says "the Upkeep server runs.*sudo systemctl stop upkeep-server" "$out" "a restore while the server runs"
on systemctl is-active -q upkeep-server || fail "a restore that was refused stopped the server"
out=$(ctl agent quarantine gone.test.example --reason "after the copy" 2>&1) || fail "no quarantine: $out"
on kill -9 "$(pid upkeep-server)" # its log is still beside the database
on systemctl stop upkeep-server
out=$(on upkeep-server restore /root/upkeep.db 2>&1) || fail "no restore: $out"
says "What was there before is /var/lib/upkeep-server/upkeep.db.old-[0-9]{8}-[0-9]{6}, [0-9]+ MB" "$out" "a restore"
kept=$(sed -n 's/^What was there before is \([^ ,]*\),.*/\1/p' <<<"$out")
says "sudo rm $kept$" "$out" "a restore"
says "^As in the database that was here, gone.test.example is still quarantined.$" "$out" "a restore"
says "^Agents that are quarantined now: gone.test.example. Paused: none.$" "$out" "a restore"
says "^Then start the Upkeep server: sudo systemctl enable --now upkeep-server$" "$out" "a restore"
[ -z "$(on find /var/lib/upkeep-server -name 'upkeep.db.*' ! -path "$kept")" ] || fail "a restore left something: $(on ls -la /var/lib/upkeep-server)"
[ -z "$(on find /var/lib/upkeep-server ! -user upkeep-server)" ] || fail "root owns files in the server's directory: $(on ls -la /var/lib/upkeep-server)"
# Root takes only a file that nobody else can swap, and whoever has the server's user gets nothing of root's.
docker exec -u upkeep-server "$name" sh -c "mv $kept /var/lib/upkeep-server/real; ln -s /root/upkeep.db $kept"
if out=$(on upkeep-server restore "$kept" 2>&1); then fail "root read what the server's user linked to"; fi
says "$kept: permission denied" "$out" "a restore from a link of the server's user"
if out=$(on upkeep-server restore /tmp/upkeep.db 2>&1); then fail "root read a file in /tmp"; fi
says "a directory that only root can write, such as /root. Otherwise: sudo upkeep-server restore - < /tmp/upkeep.db" "$out" "a restore from /tmp"
for file in "$kept" /tmp/upkeep.db; do
	if out=$(on upkeep-server backup $file 2>&1); then fail "root wrote $file"; fi
	says "a directory that only root can write, such as /root. Otherwise: .umask 077; sudo upkeep-server backup - > $file" "$out" "a backup to $file"
done
on ln -s /root/upkeep.db /root/link
if out=$(on upkeep-server restore /root/link 2>&1); then fail "root followed a link"; fi
says "/root/link is a link: name the file itself" "$out" "a restore from a link"
docker exec -u upkeep-server "$name" sh -c 'mkdir /var/lib/upkeep-server/d; ln -s /root/upkeep.db /var/lib/upkeep-server/d/copy.db'
if out=$(on upkeep-server restore /var/lib/upkeep-server/d/copy.db 2>&1); then fail "root read what the server's user linked to in a folder of its own"; fi
says "copy.db: permission denied" "$out" "a restore from a link in a folder of the server's user"
on rm -r /var/lib/upkeep-server/d
docker exec -u upkeep-server "$name" sh -c "rm $kept; mv /var/lib/upkeep-server/real $kept"
out=$(on upkeep-server restore "$kept" 2>&1) || fail "no undoing of a restore: $out"
says "^Earlier restores kept these, [0-9]+ MB in all: $kept$" "$out" "the undoing of a restore"
on test -s "$kept" || fail "the undoing of a restore took what the first one had kept"
docker exec -t "$name" sh -c 'sleep 8 | upkeep-server restore -' >/dev/null 2>&1 &
child() { on pgrep -u upkeep-server; }
until_ok "no process of the server's user" 5 child
[ "$(on sh -c "cut -d' ' -f7 /proc/$(child)/stat")" = 0 ] || fail "the process of the server's user has root's terminal"
out=$(on sh -c "ls -l /proc/$(child)/fd")
if grep -E '/root|/dev/pts' <<<"$out"; then fail "the process of the server's user has something of root's: $out"; fi
wait $! || true
[ -z "$(on find /var/lib/upkeep-server ! -user upkeep-server)" ] || fail "root owns files in the server's directory: $(on ls -la /var/lib/upkeep-server)"
on systemctl start upkeep-server
until_ok "the agent does not come back to the restored server" 60 status_says '^Server:   connected since '
out=$(ctl agents 2>&1) || fail "upkeepctl after a restore: $out"
says "^gone.test.example +quarantined" "$out" "the agents after a restore"
on sh -c "journalctl -u upkeep-server --no-pager | grep -q 'the first start since upkeep-server restore put back a copy'" ||
	fail "the server's journal does not say that a copy was put back"
ok "a backup while the server runs, and a restore"

# A copy that the agent's own job made has that job's run without its end. The restored server hears the end from the agent, which
# had handed it in, and asks for it no more.
sent_again() { on journalctl -t upkeep-agent --no-pager | grep -c 'of backup-1.s messages, fewer than it had' || true; }
on upkeep-agent run backup >/dev/null || fail "the backup by a job"
sleep 2 # the agent hands in the rest
on systemctl stop upkeep-server
on rm -rf /var/lib/upkeep-server # as on a new machine
out=$(on upkeep-server restore /root/nightly.db 2>&1) || fail "no restore on a machine whose server never ran: $out"
[ "$(on stat -c '%U %a' /var/lib/upkeep-server)" = "upkeep-server 700" ] || fail "the data directory is $(on stat -c '%U %a' /var/lib/upkeep-server)"
says "the last run began" "$out" "a restore on a new machine"
says "is not known, as there was no database here" "$out" "a restore on a new machine"
on systemctl start upkeep-server
until_ok "the agent does not come back to the new server" 60 status_says '^Server:   connected since '
until_ok "the agent did not send the run again that was going on when the copy was made" 20 on sh -c "journalctl -t upkeep-agent --no-pager | grep -q 'of backup-1.s messages, fewer than it had'"
sleep 2
on systemctl restart upkeep-server
until_ok "the agent does not come back after that" 60 status_says '^Server:   connected since '
sleep 2
[ "$(sent_again)" = 1 ] || fail "the agent sent the run again $(sent_again) times, not once"
# A full disk is said to be that, and leaves the older copy.
on sh -c 'mkdir /root/small && mount -t tmpfs -o size=64k,mode=0700 none /root/small && echo older >/root/small/upkeep.db'
if out=$(on upkeep-server backup /root/small/upkeep.db 2>&1); then fail "a copy on a full disk: $out"; fi
says "cannot write /root/small/upkeep.db: no space left on device" "$out" "a full disk"
[ "$(on sh -c 'cat /root/small/upkeep.db; ls -A /root/small | wc -l')" = "older
1" ] || fail "a full disk cost the older copy, or left something: $(on ls -lA /root/small)"
ok "a copy made by a job, a new machine, and a full disk"

connected() { until_ok "the agent is not connected $1" 60 status_says '^Server:   connected since '; }
ok "the server's upgrade restarted it"

# 5. A unit of the package that changed, and units that systemd uses in its place: one in /etc, and a link to one.
unit=/usr/lib/systemd/system/upkeep-agent.service
on sh -c "echo '# changed' >>$unit"
status_says "^Changed:  (/usr)?/lib/systemd/system/upkeep-agent.service changed" || fail "upkeep-agent status does not say that the unit changed: $(on upkeep-agent status)"
on sh -ec "mkdir -p /opt/u; cp $unit /opt/u/; ln -s /opt/u/upkeep-agent.service /etc/systemd/system/; systemctl restart upkeep-agent"
until_ok "the agent is not back" 15 status_says '^Running:  nothing'
status_says '^Changed:  /etc/systemd/system/upkeep-agent.service' || fail "upkeep-agent status does not say that systemd has not read the unit in /etc: $(on upkeep-agent status)"
on cp /usr/lib/systemd/system/upkeep-connect.service /etc/systemd/system/
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" 2>&1) || fail "installing it again failed: $out"
says "used instead of this package's: [^ ]*/upkeep-agent.service /etc/systemd/system/upkeep-connect.service\\." "$out" "installing it again"
on rm /etc/systemd/system/upkeep-agent.service /etc/systemd/system/upkeep-connect.service
until_ok "upkeep-agent status does not say that the unit in use went" 15 status_says '^Changed:  .*upkeep-agent.service'
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" 2>&1) || fail "installing it again failed: $out"
! grep -q 'instead of this package' <<<"$out" || fail "it warns of a unit that is not there: $out"
until_ok "the agent is not back" 15 status_says '^Running:  nothing'
! status_says '^Changed:' || fail "after the unit in /etc went: $(on upkeep-agent status)"
ok "a unit that changed, or that is used instead of the package's, is said"

# upkeep-connect where it was in 0.1.0: in a copy of its unit, and in a drop-in. The program is gone from there, so the agent is not connected.
path_of() { on sed "s|/usr/libexec/upkeep-agent/upkeep-connect|/usr/bin/upkeep-connect|; ${1:-}" /usr/lib/systemd/system/upkeep-connect.service; }
for own in upkeep-connect.service upkeep-connect.service.d/own.conf; do
	case $own in
	*.conf) text=$(printf '[Service]\nExecStart=\n%s' "$(path_of '/^ExecStart=/!d')") ;;
	*) text=$(path_of) ;;
	esac
	on sh -ec 'mkdir -p /etc/systemd/system/upkeep-connect.service.d; printf "%s\n" "$2" >"/etc/systemd/system/$1"' sh "$own" "$text"
	out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" 2>&1) || fail "installing it again failed: $out"
	says "this agent cannot connect: /etc/systemd/system/$own starts /usr/bin/upkeep-connect" "$out" "installing it with $own"
	! grep -q 'instead of this package' <<<"$out" || fail "it says that $own may stay: $out"
	cut_off "$out" || fail "what the package says to do about $own fails"
	connected "after $own went, as the package said"
done
on rmdir /etc/systemd/system/upkeep-connect.service.d
ok "a unit or a drop-in with upkeep-connect's old path is said"

# The metrics have another address, and nobody has restarted their sockets, so systemd has closed them.
elsewhere() { # elsewhere COMMAND: with each socket's drop-in
	on sh -ec "for u in upkeep-metrics:9140 upkeep-server-metrics:9141; do d=/etc/systemd/system/\${u%:*}.socket.d; $1; done; systemctl daemon-reload"
}
elsewhere 'mkdir $d; printf "[Socket]\nListenStream=\nListenStream=127.0.0.1:%s\n" ${u#*:} >$d/test.conf'
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)" 2>&1) || fail "installing them again failed: $out"
until_ok "after an upgrade, the agent's metrics are not at their new address" 10 metrics_say 9140 '^upkeep_agent_up 1$'
until_ok "after an upgrade, the server's metrics are not at their new address" 10 metrics_say 9141 '^upkeep_server_up 1$'
elsewhere 'rm -r $d'
on systemctl restart upkeep-metrics.socket upkeep-server-metrics.socket
until_ok "the agent is not back" 15 status_says '^Running:  nothing'
ok "an upgrade opens the metrics' ports at an address that nobody had put in use"

# 6. The new version cannot run: the install succeeds, and says why, whether it is the config or not. Each is back once it
# is repaired.
on sh -ec 'cp -p /etc/upkeep/agent.yaml /root/good; cp -p /etc/upkeep/server.yaml /root/good-server; echo "colour: red" | tee -a /etc/upkeep/server.yaml >>/etc/upkeep/agent.yaml'
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)" 2>&1) || fail "a config that cannot be used fails the package: $out"
says "upkeep-agent: the agent does not run" "$out" "with a config that cannot be used"
says "upkeep-server: the Upkeep server does not run" "$out" "with a server.yaml that cannot be used"
[ "$(grep -c colour <<<"$out")" -ge 2 ] || fail "it does not name the key in both configs: $out"
on sh -ec 'cp -p /root/good /etc/upkeep/agent.yaml; cp -p /root/good-server /etc/upkeep/server.yaml
	systemctl stop upkeep-agent upkeep-server; cp -p /var/lib/upkeep/agent.json /root/; echo "not JSON" >/var/lib/upkeep/agent.json
	mv /etc/upkeep/server.key /root/; systemctl start upkeep-server; systemctl start upkeep-agent || :'
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)" 2>&1) || fail "a service that cannot run fails the package: $out"
says "/var/lib/upkeep/agent.json" "$out" "with an agent.json that cannot be read"
says "/etc/upkeep/server.key" "$out" "without the server's key"
on sh -ec 'cp -p /root/agent.json /var/lib/upkeep/; mv /root/server.key /etc/upkeep/'
until_ok "the agent does not come back once it is repaired" 60 status_says '^Server:   connected since '
ok "why a service cannot run is said, and it comes back once that is repaired"

# The people port on 443, as the guide gives the server the right to it, and without that.
guide=$(sed -n '/ id="port-443"/,/<\/div>/p' website/access.html | sed -n '/^<pre><code>upkeep01\$ /,/<\/code>/{p; /<\/code>/q}' | sed 's/<[^>]*>//g; s/^upkeep01\$ //; s/&lt;/</g; s/&gt;/>/g')
right=/etc/systemd/system/upkeep-server.service.d/port.conf
rights() { on sh -c "sed -n 's/^CapBnd:.//p' /proc/$(pid upkeep-server)/status"; }
listen() { on sh -ec "sed -i '/^  listen:/d; s/^people:/&\n  listen: \"$1\"/' /etc/upkeep/server.yaml"; }
[ "$(on sh -c "grep -c '^Cap.*:.*[1-9a-f]' /proc/$(pid upkeep-server)/status")" = 0 ] || fail "the server has a right that it does not need"
listen :443
if out=$(on upkeep-server check-config 2>&1); then fail "check-config takes a port that the server may not open: $out"; fi
says "people.listen: upkeep-server.service has no right to open :443" "$out" "check-config"
out=$(on "${again[@]}" "$(file upkeep-server 0.0.2)" 2>&1) || fail "a port that it may not open fails the package: $out"
says "upkeep-server: the Upkeep server does not run" "$out" "with port 443 and no right to it"
says "people.listen: upkeep-server.service has no right to open :443" "$out" "with port 443 and no right to it"
on test ! -e $right || fail "the package gives a right that the server did not have"
port=
if out=$(ctl agents 2>&1); then fail "it runs on port 443 without a right to it"; fi
says "https://$host has no port, which means 443: the Upkeep server is on 9443 unless people.listen" "$out" "upkeepctl without a port"
for lines in AmbientCapabilities=CAP_NET_RAW AmbientCapabilities=CAP_NET_BIND_SERVICE CapabilityBoundingSet=CAP_NET_BIND_SERVICE; do # another one, and halves of it
	on sh -ec "mkdir -p ${right%/*}; printf '[Service]\n%s\nCapabilityBoundingSet=CAP_NET_RAW\n' $lines >$right; systemctl daemon-reload"
	if out=$(on upkeep-server check-config 2>&1); then fail "check-config takes $lines for the right to port 443: $out"; fi
done
as_root "$guide" >/dev/null || fail "the guide's commands for port 443 fail: $guide"
on upkeep-server check-config >/dev/null 2>&1 || fail "check-config after the guide's commands: $(on upkeep-server check-config 2>&1)"
until_ok "the server does not come back once it has the right" 30 ctl agents
[ "$(rights)" = 0000000000000400 ] || fail "the guide's commands give more than the one right: $(rights)"
[ "$(on journalctl -u upkeep-server -o cat --no-pager | grep -c 'is up, for agents on :8443 and for people on :443')" -ge 1 ] || fail "the server's log does not say its ports"
given=$(on cat $right)
# 0.1.0's unit had that right: an upgrade leaves it to a server that is to use it, running or not, and says where the page is when it moves.
as_before() { on sh -ec "rm $right; sed -i 's/^CapabilityBoundingSet=.*/AmbientCapabilities=CAP_NET_BIND_SERVICE\nCapabilityBoundingSet=CAP_NET_BIND_SERVICE/' /usr/lib/systemd/system/upkeep-server.service
	systemctl daemon-reload; systemctl restart upkeep-server; ${1:-}"; [ "$(on systemctl show -p AmbientCapabilities --value upkeep-server)" = cap_net_bind_service ] || fail "the server's unit is not as 0.1.0's was"; }
without_after=(rpm -U --force --nopost)
[ "$kind" = rpm ] || without_after=(dpkg --unpack)
upgrade() { if [ "$kind:$1" = "deb:had an upgrade that was interrupted" ]; then on dpkg --configure -a; else on "${again[@]}" "$(file upkeep-server 0.0.2)"; fi; }
own=/etc/systemd/system/upkeep-server.service
for state in runs "is stopped" "has a unit of its own" "had a config that the new version refused" "had an upgrade that was interrupted"; do
	case "$state" in
	runs) as_before ;;
	"is stopped") as_before "systemctl stop upkeep-server" ;;
	"has a unit of its own") as_before "cp /usr/lib/systemd/system/upkeep-server.service $own; systemctl daemon-reload" ;;
	"had a config that the new version refused")
		as_before "cp -p /etc/upkeep/server.yaml /root/good-server; echo 'colour: red' >>/etc/upkeep/server.yaml"
		out=$(upgrade "$state" 2>&1) || fail "an upgrade with a server.yaml that cannot be used: $out"
		on test ! -e $right || fail "the package gives a right without knowing that it is needed: $out"
		on cp -p /root/good-server /etc/upkeep/server.yaml ;;
	*) as_before; on "${without_after[@]}" "$(file upkeep-server 0.0.2)" >/dev/null 2>&1 || fail "an upgrade without its last script"
		on sh -ec "systemctl daemon-reload; test -e /var/lib/upkeep-server.had-ports" || fail "after a boot the package does not know any more that the server had the right" ;;
	esac
	out=$(upgrade "$state" 2>&1) || fail "an upgrade with port 443, and the server $state: $out"
	says "The Upkeep server keeps it by $right" "$out" "an upgrade with port 443, and the server $state"
	! grep "people reach it" <<<"$out" || fail "an upgrade that keeps port 443 says that the page moves"
	[ "$(on cat $right)" = "$given" ] || fail "the package gives another right than the guide: $(on cat $right)"
	[ "$state" != "has a unit of its own" ] || on sh -ec "rm $own; systemctl daemon-reload; systemctl restart upkeep-server" # as the package says
	on systemctl start upkeep-server
	until_ok "an upgrade took port 443 from a server that $state" 15 ctl agents
	[ "$(rights)" = 0000000000000400 ] || fail "after the upgrade the server has other rights: $(rights)"
	on test ! -e /var/lib/upkeep-server.had-ports || fail "the package leaves its mark"
done
out=$(on "${again[@]}" "$(file upkeep-server 0.0.2)" 2>&1) || fail "the next upgrade with port 443: $out"
! grep "upkeep-server: " <<<"$out" || fail "the next upgrade says it again"
as_before "sed -i '/^  listen:/d' /etc/upkeep/server.yaml"
out=$(on "${again[@]}" "$(file upkeep-server 0.0.2)" 2>&1) || fail "an upgrade that moves the page: $out"
says "upkeep-server: the Upkeep server has no right to a port below 1024 any more, and people reach it on :9443" "$out" "an upgrade that moves the page"
on test ! -e $right || fail "the package gives a right that nothing needs"
out=$(on "${again[@]}" "$(file upkeep-server 0.0.2)" 2>&1) || fail "the upgrade after the page moved: $out"
! grep "upkeep-server: " <<<"$out" || fail "the upgrade after the page moved says it again"
port=:9443
until_ok "the people port is not 9443 again" 15 ctl agents
until_ok "the agent is not back" 60 status_says '^Server:   connected since '
ok "the people port on 443 by the guide's commands, why it is not without them, and an upgrade that keeps it or says that it moves"

# 7. The settings of 0.1.0: each program says what takes their place, and nothing starts that would do less than before.
on sh -ec 'cp -p /etc/upkeep/server.yaml /root/good-server; cp -p /etc/upkeep/agent.yaml /root/good; printf "agents:\n  - %s\n" upkeep.test.example >>/etc/upkeep/server.yaml
	printf "tls:\n  cert: /etc/upkeep/tls/agent.pem\n" >>/etc/upkeep/agent.yaml'
out=$(on "${again[@]}" "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)" 2>&1) || fail "the settings of 0.1.0 fail the package: $out"
says "agents: .*/etc/upkeep/machines" "$out" "with the list of agents of 0.1.0"
says "unknown key tls; there are no certificates any more" "$out" "with the certificates of 0.1.0"
on sh -ec 'cp -p /root/good-server /etc/upkeep/server.yaml; cp -p /root/good /etc/upkeep/agent.yaml; systemctl restart upkeep-server upkeep-agent'
connected "after the settings of 0.1.0 were taken out"
ok "the settings of 0.1.0 are named, with what takes their place"

# 8. Not removed while a job's command runs. Then removed, and what the packages did not bring stays. Installed again, the
# agent knows its runs.
docker exec -d "$name" upkeep-agent run slow
until_ok "the slow job does not start" 15 status_says '^Running:  slow #1'
if out=$(on upkeep-agent key --new 2>&1); then fail "another key while a job runs: $out"; fi
says "the key stays as it is: slow #1 is running" "$out" "upkeep-agent key --new while a job runs"
if out=$(on "${remove[@]}" upkeep-agent 2>&1); then fail "the agent was removed while a job runs: $out"; fi
says 'not removed, as a job is running: upkeep-slow-1-01.service' "$out" "removing it while a job runs"
until_ok "the job did not go on after its agent was not removed" 40 status_says '^slow  *#1  .*  succeeded'
docker exec -d "$name" upkeep-agent run waits
until_ok "the check of the job that waits does not fail" 15 on sh -c 'ls /var/lib/upkeep/runs/waits-1/*.exit'
if out=$(on "${remove[@]}" upkeep-agent 2>&1); then fail "the agent was removed between two tries of a check: $out"; fi
says "not removed, as a job's run has not ended" "$out" "removing it between two tries of a check"
on touch /root/well
until_ok "the job that waits did not go on" 60 status_says '^waits  *#1  .*  succeeded'
on touch /var/lib/upkeep-server.had-ports
on "${remove[@]}" upkeep-agent upkeep-server >/dev/null 2>&1 || fail "removing them failed"
! on test -e /var/lib/upkeep-server.had-ports || fail "a server that is installed later counts as having had the right to every port"
for u in upkeep-agent upkeep-connect upkeep-server; do
	[ "$(on systemctl is-active $u 2>&1 || true)" = inactive ] || fail "$u still runs"
	! on pgrep -x "$u" >/dev/null || fail "$u still runs"
	! on sh -c "ls /etc/systemd/system/*/$u.service" >/dev/null 2>&1 || fail "$u is still enabled"
	! on test -e "$(program_of $u)" || fail "$(program_of $u) is still there"
done
! on test -e /usr/libexec/upkeep-agent || fail "/usr/libexec/upkeep-agent is still there"
for u in upkeep-metrics upkeep-server-metrics; do
	[ "$(on systemctl is-active $u.socket $u.service 2>&1 | sort -u)" = inactive ] || fail "$u still answers"
	! on test -e /usr/lib/$u || fail "/usr/lib/$u is still there: $(on find /usr/lib/$u)"
done
on sh -c 'ls /etc/upkeep/agent.yaml /etc/upkeep/server.yaml /etc/upkeep/agent.key /etc/upkeep/server.key /etc/upkeep/machines /var/lib/upkeep/agent.json /var/lib/upkeep/runs/upgrade-1 /var/lib/upkeep-server/upkeep.db' \
	>/dev/null || fail "removing them took what is not theirs"
install "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)" >/dev/null
[ "$(on systemctl is-active upkeep-agent 2>&1 || true)" = inactive ] || fail "installed again, the agent was started"
on systemctl enable -q --now upkeep-server upkeep-agent
until_ok "installed again, the agent is not connected" 30 status_says '^Server:   connected since '
status_says '^upgrade  *#1  .*  succeeded' || fail "installed again, the agent does not know its runs"
ok "not removed while a job runs; removed, their config, keys and state stayed; installed again"

# 9. From an install by hand, as the changelog says: programs, services in /etc and users as the guide had them, with an
# older upkeep-connect.service that does not restart with the agent. Then the machine boots.
on "${remove[@]}" upkeep-agent upkeep-server >/dev/null 2>&1 || fail "removing them failed"
on userdel upkeep-connect
for p in upkeep-agent upkeep-connect upkeep-server; do docker cp -q "$work/bin-0.0.1/$p" "$name:/usr/bin/$p"; done
for u in upkeep-agent upkeep-connect upkeep-server; do
	sed '/^PartOf=\|^Wants=upkeep-connect/d; s|/usr/libexec/upkeep-agent/|/usr/bin/|' "dist/systemd/$u.service" | docker exec -i "$name" sh -c "cat >/etc/systemd/system/$u.service"
done
other_needrestart
on sh -ec 'chown root:root /usr/bin/upkeep*
	groupadd -r upkeep-connect 2>/dev/null || getent group upkeep-connect >/dev/null
	useradd -r -g upkeep-connect -s /usr/sbin/nologin -d /nonexistent -M upkeep-connect
	systemctl daemon-reload; systemctl enable -q --now upkeep-server upkeep-agent upkeep-connect'
until_ok "installed by hand, the agent is not connected" 30 status_says '^Server:   connected since '
[ "$(on upkeep-agent version)" = "upkeep-agent 0.0.1" ] || fail "the install by hand is not the old version"
out=$(install "$(file upkeep-agent 0.0.2)" "$(file upkeep-server 0.0.2)")
for u in upkeep-agent upkeep-server; do
	runs_installed $u || fail "$u still runs the program that was installed by hand"
	do=$(hint $u "$out") || fail "the package $u does not say what to do with the units in /etc: $out"
	as_root "$do" || fail "what the package says to do fails: $do"
done
cut_off "$out" || fail "the package does not say what to do with upkeep-connect.service in /etc: $out"
runs_installed upkeep-connect || fail "upkeep-connect still runs the program that was installed by hand"
on rm /usr/bin/upkeep-connect
[ "$kind" = rpm ] || on grep -q override_rc $needrestart || fail "the needrestart file that somebody wrote is still there"
docker restart -t 60 "$name" >/dev/null
booted
until_ok "after the boot, the agent is not connected" 45 status_says '^Server:   connected since '
for u in upkeep-agent upkeep-connect upkeep-server; do
	[ "$(unit_of $u)" = /usr/lib/systemd/system/$u.service ] || fail "$u does not run with the package's unit: $(unit_of $u)"
done
status_says '^upgrade  *#1  .*  succeeded' || fail "the agent does not know its runs any more"
ok "from an install by hand to the packages, and through a boot"
echo "all passed on $base"
