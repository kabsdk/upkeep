#!/usr/bin/env bash
# The group's test: the Upkeep server and two agents of one group, each a container with systemd on one network, all
# installed by the play with Upkeep's CA, as people install them. The server's machine is an agent too, a single.
#   1. The first run installs all three. The server runs as its own user with a certificate for its name, and takes the
#      three agents in the inventory group upkeep_agents, itself too. Each agent's upkeep-connect connects it.
#   2. A job of the group on web01 takes the lease with web02's yes, through the server. While it runs, web02's run of
#      the same job can't have the lease, and is deferred. Once web01's is over, web02's next run takes it.
#   3. A second run changes nothing, on any of the three.
#   4. A new list of agents or a setting restarts the server, --check says so first, and so does a run after one that
#      was cut off before the restart. The settings can't set what the role writes, and the server's agent can't have
#      another name.
#   5. A revoked agent: the play leaves it out, and the server ends its stream without a restart.
#   6. A revoked server: both plays leave it out, and ask it for nothing, also once its files are gone. The agents
#      take it as the server no more.
# Usage: test/ansible/group.sh (make ansible-test). KEEP=1 leaves the containers running.
set -euo pipefail
cd "$(dirname "$0")/../.."
repo=$PWD
for program in upkeep-agent upkeep-connect upkeep-server; do
	[ -x "bin/$program" ] || { echo "bin/$program is missing: make build first" >&2; exit 1; }
done
[ $# = 0 ] || { echo "usage: $0" >&2; exit 2; }

tag=upkeep-ansible-test:almalinux-9
net=upkeep-group-test-$$
work=$(mktemp -d)
machines=(upkeep web01 web02)
cleanup() {
	if [ "${KEEP:-}" = 1 ]; then echo "KEEP=1: the containers $net-* and $work are left"; return; fi
	for m in "${machines[@]}"; do docker rm -f "$net-$m" >/dev/null 2>&1 || true; done
	docker network rm "$net" >/dev/null 2>&1 || true
	rm -rf -- "${work:?}"
}
trap cleanup EXIT
pass=0
ok() { pass=$((pass + 1)); echo "PASS $*"; }
fail() { echo "FAIL $*" >&2; exit 1; }

# The same machine as the agent role's test.
printf 'FROM almalinux:9\nRUN dnf install -y -q systemd procps-ng python3 sudo && dnf clean all\nRUN echo "Defaults !pam_acct_mgmt" > /etc/sudoers.d/test && chmod 0440 /etc/sudoers.d/test\nRUN useradd -m deploy && echo "deploy ALL=(ALL) NOPASSWD: ALL" > /etc/sudoers.d/deploy && chmod 0440 /etc/sudoers.d/deploy\nSTOPSIGNAL SIGRTMIN+3\nCMD ["/sbin/init"]\n' |
	docker build -q -t "$tag" - >/dev/null
docker network create "$net" >/dev/null
for m in "${machines[@]}"; do
	docker run -d --name "$net-$m" --hostname "$m.test.example" --network "$net" --network-alias "$m.test.example" \
		--privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock --tmpfs /tmp "$tag" >/dev/null
done
for m in "${machines[@]}"; do
	for _ in $(seq 60); do
		case "$(docker exec "$net-$m" systemctl is-system-running 2>/dev/null || true)" in running | degraded) break ;; esac
		sleep 1
	done
done

mkdir -p "$work/collections/ansible_collections/kabsdk"
ln -s "$repo/ansible" "$work/collections/ansible_collections/kabsdk/upkeep"
export ANSIBLE_COLLECTIONS_PATH="$work/collections:$HOME/.ansible/collections:/usr/share/ansible/collections"
export ANSIBLE_FORCE_COLOR=0 ANSIBLE_NOCOLOR=1 ANSIBLE_HOST_KEY_CHECKING=0 ANSIBLE_RETRY_FILES_ENABLED=0
{
	echo "upkeep_ca_key: |"
	openssl ecparam -genkey -name prime256v1 -noout | openssl pkcs8 -topk8 -nocrypt | sed 's/^/  /'
	echo "upkeep_ca_dir: $work/ca"
} >"$work/ca.yml"
cat >"$work/inventory.yml" <<EOI
all:
  vars:
    ansible_connection: community.docker.docker
    ansible_user: deploy
    upkeep_server_name: upkeep.test.example
  children:
    upkeep_servers:
      hosts:
        upkeep.test.example: {ansible_host: $net-upkeep}
      vars:
        upkeep_server_binary: $repo/bin/upkeep-server
    upkeep_agents:
      hosts:
        upkeep.test.example:
          ansible_host: $net-upkeep
          upkeep_agent_jobs:
            patch:
              steps:
                - {name: check, run: [/usr/libexec/upkeep/checks/ok]}
      vars:
        upkeep_agent_binary: $repo/bin/upkeep-agent
        upkeep_connect_binary: $repo/bin/upkeep-connect
      children:
        web:
          hosts:
            web01.test.example: {ansible_host: $net-web01}
            web02.test.example: {ansible_host: $net-web02}
          vars:
            upkeep_agent_group:
              name: web
              members: [web01.test.example, web02.test.example]
              peer_check: []
            upkeep_agent_jobs:
              patch:
                steps:
                  - {name: patch, lease: true, run: [/usr/libexec/upkeep/jobs/slow]}
                  - {name: post-check, lease: true, run: [/usr/libexec/upkeep/checks/ok], retry: {every: 1s, for: 1m, stable: 0s}}
EOI
play() { # play LOG [ansible-playbook args]
	local log=$1
	shift
	ansible-playbook -i "$work/inventory.yml" test/ansible/group.yml -e "@$work/ca.yml" "$@" >"$log" 2>&1
}
changed() { sed -n "s/^$1 *: .*changed=\([0-9]*\).*/\1/p" "$2"; }
on() { local m=$1; shift; docker exec "$net-$m" "$@"; }
until_ok() { # until_ok WHAT SECONDS COMMAND...: and if it doesn't come to pass, what the command says then
	local what=$1 seconds=$2 i
	shift 2
	for i in $(seq $((seconds * 2))); do "$@" >/dev/null 2>&1 && return 0; sleep 0.5; done
	fail "$what: $("$@" 2>&1)"
}
says() { # says MACHINE WANT: upkeep status says it; if not, what it says, and what the test's run printed
	local m=$1 want=$2 out
	out=$(on "$m" upkeep status 2>&1)
	grep -q -- "$want" <<<"$out" && return 0
	echo "$out"
	on "$m" sh -c 'cat /tmp/run.out 2>/dev/null'
	return 1
}
lacks() { # lacks MACHINE TEXT: upkeep status doesn't say it; if it does, what it says
	local out
	out=$(on "$1" upkeep status 2>&1)
	grep -q -- "$2" <<<"$out" || return 0
	echo "$out"
	return 1
}

# 1. The first run.
play "$work/1.log" -e upkeep_ca_create=true || { cat "$work/1.log"; fail "1: the first run failed"; }
[ "$(on upkeep sh -c 'ps -o user= -p "$(systemctl show -p MainPID --value upkeep-server)"')" = upkeep-server ] || fail "1: the server doesn't run as its own user"
modes=$(on upkeep stat -c '%U:%G %a' /etc/upkeep/tls/server.key /etc/upkeep/tls/server.pem /etc/upkeep/server.yaml)
[ "$modes" = "upkeep-server:root 600
root:root 644
root:root 644" ] || fail "1: the server's key, certificate or config: $modes"
out=$(on upkeep upkeep-server check-config) || fail "1: the server's check-config said: $out"
grep -q '^  agents  3$' <<<"$out" || fail "1: the server's check-config said: $out"
out=$(on upkeep upkeep-server certificates) || fail "1: upkeep-server certificates said: $out"
grep -q 'server.pem, for the Upkeep server: good until ' <<<"$out" || fail "1: upkeep-server certificates said: $out"
if grep -rq 'PRIVATE KEY' "$work/ca" "$work/1.log"; then fail "1: a key is on the controller, or in what Ansible says"; fi
for m in web01 web02 upkeep; do
	# The agents' play comes first, so upkeep-connect may wait up to reconnect_max, 60s, before it tries again.
	until_ok "1: $m isn't connected" 90 says "$m" '^Server:   connected since '
done
out=$(on upkeep upkeep run patch 2>&1) || fail "1: the server's own job didn't end well: $out"
ok "1: the play installs the server, which is an agent too, and two agents, and each agent is connected to the server"

# 2. The lease, through the server.
on web01 sh -c 'upkeep run patch >/tmp/run.out 2>&1; echo $? >/tmp/run.code' &
until_ok "2: web01 doesn't get the lease" 30 says web01 '^Lease:    this machine has the lease of group web since '
# Meanwhile web02's run can't have it, and is deferred at once.
if on web02 upkeep run patch >"$work/2d.out" 2>&1; then fail "2: web02's run went well while web01 had the lease: $(cat "$work/2d.out")"; fi
grep -q '^patch #1 deferred after .*: step patch needs the lease, and web01.test.example has it since ' "$work/2d.out" ||
	fail "2: web02's run while web01 had the lease: $(cat "$work/2d.out")"
out=$(says web02 'another member may have it: web01.test.example') || fail "2: web02 doesn't know that web01 has it: $out"
if says web02 '^Lease:    this machine has the lease' >/dev/null; then fail "2: both have the lease"; fi
on web01 touch /run/go-on
wait
[ "$(on web01 cat /tmp/run.code)" = 0 ] && on web01 grep -q '^patch #1 succeeded' /tmp/run.out || fail "2: web01's run: $(on web01 cat /tmp/run.out)"
# Once web01 has said that its lease is over, web02 gets it.
until_ok "2: web02 hasn't heard that web01's lease is over" 30 lacks web02 'another member may have it'
on web02 touch /run/go-on
on web02 upkeep run patch >"$work/2s.out" 2>&1 && grep -q '^patch #2 succeeded' "$work/2s.out" || fail "2: web02's run after web01's: $(cat "$work/2s.out")"
# Each had it in turn, and each said yes to the other, through the server.
at() { on "$1" journalctl -o short-iso-precise _UID=0 SYSLOG_IDENTIFIER=upkeep-agent | grep -m1 "$2" | cut -d' ' -f1; }
first=$(at web01 'this machine has the lease for patch #1')
ended=$(at web01 "this machine's lease for patch #1 is over")
second=$(at web02 'this machine has the lease for patch #2')
[ -n "$(at web02 'said yes: web01.test.example may have the lease for patch #1')" ] || fail "2: web02 didn't say yes to web01"
[ -n "$(at web01 'said yes: web02.test.example may have the lease for patch #2')" ] || fail "2: web01 didn't say yes to web02"
[ -n "$first" ] && [ -n "$second" ] && [ -n "$ended" ] && [[ "$ended" < "$second" ]] ||
	fail "2: web01 had the lease from $first to $ended, and web02 from $second"
ok "2: a job of the group takes the lease with the other member's yes, through the server, one member at a time"

# 3. Nothing changes the second time.
play "$work/3.log" || { cat "$work/3.log"; fail "3: the second run failed"; }
for host in upkeep.test.example web01.test.example web02.test.example; do
	[ "$(changed "$host" "$work/3.log")" = 0 ] || { cat "$work/3.log"; fail "3: the second run changed something on $host"; }
done
play "$work/3c.log" --check || { cat "$work/3c.log"; fail "3: the second run in check mode failed"; }
for host in upkeep.test.example web01.test.example web02.test.example; do
	[ "$(changed "$host" "$work/3c.log")" = 0 ] || { cat "$work/3c.log"; fail "3: check mode would change something on $host"; }
done
ok "3: a second run changes nothing, in check mode neither"

# 4. The server reads its list when it starts.
spid() { on upkeep systemctl show -p MainPID --value upkeep-server; }
restarts() { grep -A1 "TASK \[.*Start the server" "$1" | grep -q '^changed:'; }
printf 'upkeep_agents:\n  hosts:\n    web03.test.example:\n' >"$work/more.yml"
was=$(spid)
play "$work/4c.log" -i "$work/more.yml" --limit upkeep.test.example --check || { cat "$work/4c.log"; fail "4: check mode with a new list failed"; }
restarts "$work/4c.log" || { cat "$work/4c.log"; fail "4: check mode doesn't say that the server would restart for a new list"; }
[ "$(spid)" = "$was" ] || fail "4: check mode restarted the server"
play "$work/4.log" -i "$work/more.yml" --limit upkeep.test.example || { cat "$work/4.log"; fail "4: the run with a new list failed"; }
restarts "$work/4.log" && [ "$(spid)" != "$was" ] || { cat "$work/4.log"; fail "4: the server wasn't restarted for its new list"; }
on upkeep upkeep-server check-config | grep -q '^  agents  4$' || fail "4: the new list isn't in server.yaml"
# The settings set the rest of server.yaml, and the port check follows listen. Not what the role writes itself.
was=$(spid)
play "$work/4l.log" -i "$work/more.yml" --limit upkeep.test.example -e '{"upkeep_server_settings": {"listen": "0.0.0.0:8443"}}' ||
	{ cat "$work/4l.log"; fail "4: the run with listen failed"; }
[ "$(spid)" != "$was" ] && on upkeep upkeep-server check-config | grep -q '^  server  upkeep.test.example, on 0.0.0.0:8443$' ||
	{ cat "$work/4l.log"; fail "4: listen isn't in server.yaml, or didn't restart the server"; }
for bad in '{"name": "other.test.example"}::upkeep_server_settings sets name' '{"tls": {"key": "/k"}}::upkeep_server_settings sets tls, and upkeep_ca_key is set'; do
	if play "$work/4b.log" --limit upkeep.test.example --check -e "{\"upkeep_server_settings\": ${bad%%::*}}"; then fail "4: settings passed: ${bad%%::*}"; fi
	grep -q "${bad##*::}" "$work/4b.log" || { cat "$work/4b.log"; fail "4: no message for settings ${bad%%::*}"; }
done
# The server's agent has the server's name, so that revoking it revokes all. The agents' play refuses another first, and
# the server's role too, in a playbook that runs it alone.
other='{"upkeep_agent_name": "other.test.example"}'
if play "$work/4n.log" --limit upkeep.test.example --check -e "$other"; then fail "4: the server's agent took another name"; fi
grep -q "upkeep.test.example is the Upkeep server, and its agent's name would be other.test.example" "$work/4n.log" ||
	{ cat "$work/4n.log"; fail "4: no message from the agent role for the server's agent under another name"; }
printf -- '- hosts: upkeep_servers\n  become: true\n  gather_facts: false\n  roles: [kabsdk.upkeep.server]\n' >"$work/server.yml"
if ansible-playbook -i "$work/inventory.yml" "$work/server.yml" -e "@$work/ca.yml" --check -e "$other" >"$work/4n.log" 2>&1; then
	fail "4: the server's role took its agent under another name"
fi
grep -q "upkeep.test.example is the Upkeep server and an agent too, and its agent's name is other.test.example" "$work/4n.log" ||
	{ cat "$work/4n.log"; fail "4: no message from the server role for its agent under another name"; }
# A run that was cut off after it wrote the list and settings back, and before the restart: the next one restarts the
# server all the same.
was=$(spid)
sleep 2 # the role takes a file changed within a second of the start as older
on upkeep sed -i '/web03/d; /^listen:/d' /etc/upkeep/server.yaml
play "$work/4r.log" --limit upkeep.test.example --check || { cat "$work/4r.log"; fail "4: check mode after a cut-off run failed"; }
restarts "$work/4r.log" || { cat "$work/4r.log"; fail "4: check mode doesn't say that the server would restart after a cut-off run"; }
play "$work/4r.log" --limit upkeep.test.example || { cat "$work/4r.log"; fail "4: the run after a cut-off run failed"; }
restarts "$work/4r.log" && [ "$(spid)" != "$was" ] && [ "$(changed upkeep.test.example "$work/4r.log")" = 1 ] ||
	{ cat "$work/4r.log"; fail "4: the server wasn't restarted after a cut-off run, or more changed"; }
play "$work/4s.log" || { cat "$work/4s.log"; fail "4: the run after that failed"; }
for host in upkeep.test.example web01.test.example web02.test.example; do
	[ "$(changed "$host" "$work/4s.log")" = 0 ] || { cat "$work/4s.log"; fail "4: the run after the restart changed something on $host"; }
done
ok "4: a new list or setting restarts the server, --check says so, and so does a run after one that was cut off"

# 5. A revoked agent. The CA's settings are the same in both plays.
was=$(spid)
revoked='{"upkeep_revoked_agents": ["web02.test.example"]}'
play "$work/5.log" -e "$revoked" || { cat "$work/5.log"; fail "5: the run that revokes web02 failed"; }
grep -q 'web02.test.example is in upkeep_revoked_agents: its certificates are revoked, and the play leaves it out' "$work/5.log" ||
	{ cat "$work/5.log"; fail "5: no message for the revoked agent"; }
[ "$(spid)" = "$was" ] || fail "5: the server was restarted for a new CRL"
until_ok "5: web02 is still connected" 90 lacks web02 '^Server:   connected since '
until_ok "5: web01 isn't connected" 90 says web01 '^Server:   connected since '
until_ok "5: the server's agent isn't connected" 90 says upkeep '^Server:   connected since '
ok "5: a revoked agent is left out, and the server ends its stream without a restart"

# 6. A revoked server.
revoked='{"upkeep_revoked_agents": ["web02.test.example", "upkeep.test.example"]}'
play "$work/6.log" -e "$revoked" || { cat "$work/6.log"; fail "6: the run that revokes the server failed"; }
grep -q 'upkeep.test.example is in upkeep_revoked_agents: its certificate is revoked, and the play leaves it out' "$work/6.log" ||
	{ cat "$work/6.log"; fail "6: no message for the revoked server"; }
grep -q 'upkeep.test.example is in upkeep_revoked_agents: its certificates are revoked, and the play leaves it out' "$work/6.log" ||
	{ cat "$work/6.log"; fail "6: no message for the revoked server's agent"; }
until_ok "6: web01 still takes upkeep.test.example as the server" 90 lacks web01 '^Server:   connected since '
# Whoever has the machine deletes its files, so that it would ask for new ones.
on upkeep rm /etc/upkeep/tls/server.pem /etc/upkeep/tls/server.key /etc/upkeep/tls/agent.pem /etc/upkeep/tls/agent.key \
	/etc/upkeep/tls/lease.pem /etc/upkeep/tls/lease.key
play "$work/6b.log" -e "$revoked" || { cat "$work/6b.log"; fail "6: the run without the server's files failed"; }
signed=$(find "$work/ca/issued/upkeep.test.example" -name '*.pem' 2>/dev/null | wc -l)
[ "$signed" = 0 ] || fail "6: the CA signed $signed certificates for the revoked server"
for key in server agent lease; do
	on upkeep test ! -e "/etc/upkeep/tls/$key.key" || fail "6: the play asked the revoked server for a key: $key.key"
done
ok "6: a revoked server and its agent are left out, get nothing, and the agents take it as the server no more"
echo "all $pass passed"
