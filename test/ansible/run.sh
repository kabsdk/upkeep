#!/usr/bin/env bash
# The agent role's test: kabsdk.upkeep.agent run on a machine with systemd (a container, reached with the docker
# connection), as people run it: as a user of its own, deploy, with become through sudo.
#   1. A first run in check mode passes and changes nothing. A first run installs the agent and writes a config the
#      agent accepts, root's and mode 0640, and shows the agent's warnings (the certificates aren't there yet). On
#      Ubuntu, where the test's machine has no D-Bus system bus, it installs one and tells needrestart to leave running
#      commands alone. On AlmaLinux it installs the plugin with which rpm keeps the machine up.
#   2. A second run changes nothing, and needs no package repository.
#   3. A job whose script isn't there fails the run with the agent's own message, at its field, in check mode too, and
#      the installed config stays as it was.
#   4. Settings that would overwrite what the role writes are refused before anything changes.
#   5. A group's job without a closing check is refused, and the old config stays. A new job changes the config, and the
#      agent accepts it. An agent that runs with an older config or service, because
#      a run was cut off before the restart, or that hangs, is restarted by the next one.
#   6. A command argument Ansible's YAML 1.1 turns into a number (22:00 is 1320), a template that gives a number, and
#      a job named on (true in YAML 1.1) are refused, each naming what to quote. So is default(omit) beside a job's steps.
#   7. A directory above a script that became writable by others fails the run, in check mode too, though the config
#      didn't change.
#   8. An agent program that can't run on the machine is refused, and the old one stays. So is one that can't use the
#      config, and the agent isn't restarted. Another program at /usr/bin/upkeep, or a link to one, isn't replaced.
#   9. A new agent program is installed while a job runs: the agent restarts, and the job carries on. The run shows the
#      jobs as that program reads them.
#  10. An agent that can't start fails the run, with what it says itself, or systemd if it was never started.
#  11. With the key of Upkeep's CA, the CA is made only when asked to. The machine makes its keys and gets its
#      certificates, and a second run changes nothing. Its keys are nowhere else. The CA signs no request for another name
#      or another use. Settings for the CA that differ between machines, a revoked name that the CA doesn't know, and a CRL
#      with a conflict from git in it, fail the run before anything changes. A machine that is revoked is left out of the play, and gets no certificate until it
#      has been rebuilt, also for its old keys; the CRL has the old ones from then on. A lost or old copy of the CA's
#      directory is refused, and so are tls settings of its own.
# The agent runs as a service from the first run on. It restarts only when its config, program or service changed.
# Usage: test/ansible/run.sh [IMAGE] (make ansible-test). IMAGE, or BASE_IMAGE, is almalinux:9 unless given, such as
# ubuntu:24.04; KEEP=1 leaves the container running.
set -euo pipefail
cd "$(dirname "$0")/../.."
repo=$PWD
for program in upkeep-agent upkeep-connect upkeep-server; do
	[ -x "bin/$program" ] || { echo "bin/$program is missing: make build first" >&2; exit 1; }
done

[ $# -le 1 ] || { echo "usage: $0 [IMAGE]" >&2; exit 2; }
base=${1:-${BASE_IMAGE:-almalinux:9}}
tag=upkeep-ansible-test:$(echo "$base" | tr ':/' '--')
name=upkeep-ansible-test-$$
work=$(mktemp -d)
cleanup() {
	if [ "${KEEP:-}" = 1 ]; then echo "KEEP=1: container $name and $work are left"; return; fi
	docker rm -f "$name" >/dev/null 2>&1 || true
	rm -rf -- "${work:?}"
}
trap cleanup EXIT
pass=0
ok() { pass=$((pass + 1)); echo "PASS $*"; }
fail() { echo "FAIL $*" >&2; exit 1; }

# A machine with systemd, Python for Ansible and sudo for become, and nothing of Upkeep's. On Ubuntu, as small as it
# gets: without the packages that systemd only recommends, dbus among them.
case "$base" in
ubuntu* | debian*) install='apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -y -q --no-install-recommends systemd systemd-sysv python3 sudo && apt-get clean' ;;
*) install='dnf install -y -q systemd procps-ng python3 sudo && dnf clean all' ;;
esac
printf 'FROM %s\nRUN %s\nRUN echo "Defaults !pam_acct_mgmt" > /etc/sudoers.d/test && chmod 0440 /etc/sudoers.d/test\nRUN useradd -m deploy && echo "deploy ALL=(ALL) NOPASSWD: ALL" > /etc/sudoers.d/deploy && chmod 0440 /etc/sudoers.d/deploy\nSTOPSIGNAL SIGRTMIN+3\nCMD ["/sbin/init"]\n' \
	"$base" "$install" | docker build -q -t "$tag" - >/dev/null
docker rm -f "$name" >/dev/null 2>&1 || true
docker run -d --name "$name" --hostname web01.test.example --privileged --cgroupns=private \
	--tmpfs /run --tmpfs /run/lock --tmpfs /tmp "$tag" >/dev/null
for _ in $(seq 60); do
	case "$(docker exec "$name" systemctl is-system-running 2>/dev/null || true)" in running | degraded) break ;; esac
	sleep 1
done
# node_exporter's directory for textfiles, as Debian's packages leave it: root's, in a directory of another user's.
docker exec "$name" sh -c 'mkdir -p /var/lib/prometheus/node-exporter && chown nobody /var/lib/prometheus'

# The collection as people install it, from this checkout.
mkdir -p "$work/collections/ansible_collections/kabsdk"
ln -s "$repo/ansible" "$work/collections/ansible_collections/kabsdk/upkeep"
export ANSIBLE_COLLECTIONS_PATH="$work/collections:$HOME/.ansible/collections:/usr/share/ansible/collections"
export ANSIBLE_FORCE_COLOR=0 ANSIBLE_NOCOLOR=1 ANSIBLE_HOST_KEY_CHECKING=0 ANSIBLE_RETRY_FILES_ENABLED=0

cat >"$work/inventory.yml" <<EOF
all:
  hosts:
    web01.test.example:
      ansible_connection: community.docker.docker
      ansible_host: $name
      ansible_user: deploy
  vars:
    upkeep_server_name: patch01.test.example
    upkeep_agent_binary: $repo/bin/upkeep-agent
    upkeep_connect_binary: $repo/bin/upkeep-connect
    upkeep_agent_group:
      name: web
      members: [web01.test.example, web02.test.example]
      peer_check:
        - [/usr/libexec/upkeep/checks/tcp, "{peer}:443"]
EOF
cat >"$work/jobs.yml" <<'EOF'
ports: ["127.0.0.1:443", "127.0.0.1:80"]
service_checks: "{{ ['/usr/libexec/upkeep/checks/tcp'] | product(ports) | list }}"
upkeep_agent_jobs:
  find-updates:
    steps:
      - name: list-updates
        run: [/usr/libexec/upkeep/jobs/dnf-check]
        timeout: 5m
  patch:
    remote_limit: {window: "22:00-06:00", min_interval: 16h}
    steps:
      - name: pre-check
        run: "{{ service_checks }}"
      - name: pause
        lease: true
        undo: resume
        run: [/usr/libexec/upkeep/checks/tcp, pause]
      - name: patch
        lease: true
        run: [/usr/libexec/upkeep/jobs/dnf-patch]
      - name: reboot
        lease: true
        reboot: if_requested
      - name: resume
        lease: true
        run: [/usr/libexec/upkeep/checks/tcp, resume]
        timeout: 2m
        retry: {every: 30s, for: 15m}
      - name: post-check
        lease: true
        run: "{{ service_checks }}"
        timeout: 2m
        retry: {every: 30s, for: 1h}
upkeep_agent_settings:
  reboot_limit: {min_uptime: 2h, window: "02:00-05:00"}
  runs: {keep: 14d, max_output: 1MB}
  metrics: {textfile: /var/lib/prometheus/node-exporter/upkeep.prom}
EOF

play() { # play LOG [ansible-playbook args]: run the test playbook, output in LOG
	local log=$1
	shift
	ansible-playbook -i "$work/inventory.yml" test/ansible/site.yml -e "@$work/jobs.yml" "$@" >"$log" 2>&1
}
# The agent's process, and an upkeep command on the machine.
pid() { docker exec "$name" systemctl show -p MainPID --value upkeep-agent; }
cpid() { docker exec "$name" systemctl show -p MainPID --value upkeep-connect; }
upkeep() { docker exec "$name" upkeep "$@" 2>&1; }
changed() { sed -n 's/.*web01.test.example *: .*changed=\([0-9]*\).*/\1/p' "$1"; }
config_sum() { docker exec "$name" sha256sum /etc/upkeep/agent.yaml | cut -d' ' -f1; }

# 1. A first run, in check mode, then for real.
play "$work/0.log" --check || { cat "$work/0.log"; fail "1: the first run in check mode failed"; }
if docker exec "$name" test -e /usr/bin/upkeep-agent; then fail "1: check mode installed the program"; fi
case "$base" in
ubuntu* | debian*)
	if docker exec "$name" test -e /run/dbus/system_bus_socket; then fail "1: the machine has a system bus already"; fi
	grep -q 'A run without --check installs dbus' "$work/0.log" || fail "1: check mode doesn't say that dbus is missing"
	;;
esac
play "$work/1.log" || { cat "$work/1.log"; fail "1: the first run failed"; }
out=$(docker exec "$name" upkeep-agent check-config) || fail "1: the agent refuses the config it was given: $out"
grep -q '^/etc/upkeep/agent.yaml: ok$' <<<"$out" || fail "1: check-config said: $out"
grep -q 'group   web: web01.test.example, web02.test.example; hash ' <<<"$out" || fail "1: no group in: $out"
grep -q 'find-updates  list-updates; never with the lease; the Upkeep server may start it at any time$' <<<"$out" || fail "1: no find-updates in: $out"
patch1='patch         pre-check; with the lease: pause, patch, reboot (if requested), resume, post-check (until well for 1m); point of no return: patch; the Upkeep server may start it 22:00-06:00 at most every 16h'
grep -qF "$patch1" <<<"$out" || fail "1: no patch in: $out"
docker exec "$name" grep -A20 'name: post-check' /etc/upkeep/agent.yaml | grep -q '127.0.0.1:80' || fail "1: the shared list of checks isn't in the config"
grep -qF "$patch1" "$work/1.log" || { cat "$work/1.log"; fail "1: the run doesn't show which steps hold the lease"; }
[ "$(docker exec "$name" stat -c '%U:%G %a' /etc/upkeep/agent.yaml)" = "root:root 640" ] || fail "1: owner or mode"
[ "$(docker exec "$name" stat -c '%U:%G %a' /usr/bin/upkeep-agent)" = "root:root 755" ] || fail "1: the program"
for setting in 'window: 02:00-05:00' 'keep: 14d' 'max_output: 1MB'; do
	docker exec "$name" grep -q "$setting" /etc/upkeep/agent.yaml || fail "1: the setting $setting isn't in the config"
done
grep -q 'warning: tls: there are no certificates yet' "$work/1.log" || { cat "$work/1.log"; fail "1: the agent's warnings aren't shown"; }
[ "$(docker exec "$name" systemctl is-active upkeep-agent)" = active ] && [ "$(docker exec "$name" systemctl is-enabled upkeep-agent)" = enabled ] ||
	{ cat "$work/1.log"; fail "1: the agent doesn't run"; }
[ "$(docker exec "$name" stat -c '%U:%G %a' /etc/systemd/system/upkeep-agent.service)" = "root:root 644" ] || fail "1: the service's file"
# upkeep-connect runs as its own user, and the agent made its socket for it. Without certificates it can't connect, and
# the agent says why.
[ "$(docker exec "$name" systemctl is-active upkeep-connect)" = active ] && [ "$(docker exec "$name" systemctl is-enabled upkeep-connect)" = enabled ] ||
	{ cat "$work/1.log"; fail "1: upkeep-connect doesn't run"; }
[ "$(docker exec "$name" sh -c 'ps -o user= -p "$(systemctl show -p MainPID --value upkeep-connect)"')" = upkeep-connect ] || fail "1: upkeep-connect doesn't run as its own user"
[ "$(docker exec "$name" stat -c '%U:%G %a' /usr/bin/upkeep-connect /run/upkeep/connect.sock)" = "root:root 755
root:upkeep-connect 660" ] || fail "1: upkeep-connect's program, or its socket"
until_ok() { # until_ok WHAT COMMAND...: tries for 20 seconds
	local what=$1 i
	shift
	for i in $(seq 40); do "$@" >/dev/null 2>&1 && return 0; sleep 0.5; done
	fail "$what"
}
until_ok "1: upkeep-connect never connected to the agent" sh -c "docker exec $name journalctl -u upkeep-agent -o cat | grep -q 'upkeep-connect connected to the agent, as PID'"
grep -q "^Server:   not connected since .*: this machine's certificate or key for the connection" <<<"$(upkeep status)" || fail "1: upkeep status said: $(upkeep status)"
if docker exec "$name" test -e /etc/upkeep/agent.yaml.new; then fail "1: the copy of the config is left"; fi
out=$(upkeep run find-updates) || fail "1: the job failed: $out"
grep -q '^find-updates #1 succeeded' <<<"$out" || fail "1: upkeep run said: $out"
# The agent's metrics, in node_exporter's directory, under one of another user's.
prom=/var/lib/prometheus/node-exporter/upkeep.prom
until_ok "1: the agent's metrics don't say that find-updates succeeded" \
	docker exec "$name" grep -q '^upkeep_job_last_success_timestamp_seconds{upkeep_job="find-updates"} [0-9.]*$' "$prom"
[ "$(docker exec "$name" stat -c '%U:%G %a' "$prom")" = "root:root 644" ] || fail "1: the metrics' owner or mode"
out=$(docker exec "$name" cat "$prom")
grep -q '^upkeep_agent_info{agent="web01.test.example",version="[^"]*",server="patch01.test.example",group="web",block="[0-9a-f]\{12\}"} 1$' <<<"$out" &&
	grep -q '^upkeep_connected{server="patch01.test.example"} 0$' <<<"$out" || fail "1: the agent's metrics: $out"
docker exec "$name" busctl --system list >/dev/null || fail "1: there is no D-Bus system bus"
case "$base" in
ubuntu* | debian*)
	# As needrestart reads it: perl, after its own list of exceptions.
	docker exec "$name" perl -e 'our %nrconf = (override_rc => {}); my $f = "/etc/needrestart/conf.d/upkeep.conf";
		eval do { local (@ARGV, $/) = $f; <> }; die $@ if $@;
		my ($re, $restart) = %{$nrconf{override_rc}};
		exit !("upkeep-patch-15-04.service" =~ /$re/ && "upkeep-patch-2-3-100.service" =~ /$re/ && $restart eq "0" && "upkeep-agent.service" !~ /$re/)' ||
		fail "1: needrestart would restart a running command"
	;;
*)
	if docker exec "$name" test -e /etc/needrestart; then fail "1: needrestart's config on $base"; fi
	docker exec "$name" rpm -q --quiet rpm-plugin-systemd-inhibit || fail "1: the agent could reboot the machine while rpm installs something"
	;;
esac
ok "1: the first run, as deploy with sudo, installs the agent and a config it accepts, shows its warnings, and starts it"

# 2. Run again: nothing changes, also with a repository that can't be reached.
case "$base" in
ubuntu* | debian*) ;;
*) printf '[gone]\nname=gone\nbaseurl=http://127.0.0.1:1/\ngpgcheck=0\n' | docker exec -i "$name" tee /etc/yum.repos.d/gone.repo >/dev/null ;;
esac
was=$(pid)
play "$work/2.log" || { cat "$work/2.log"; fail "2: the second run failed"; }
[ "$(changed "$work/2.log")" = 0 ] || { cat "$work/2.log"; fail "2: the second run changed something"; }
if grep -q 'with the lease' "$work/2.log"; then fail "2: the jobs are shown although nothing changed"; fi
[ "$(pid)" = "$was" ] || fail "2: the second run restarted the agent"
play "$work/2c.log" --check || { cat "$work/2c.log"; fail "2: a run in check mode failed"; }
[ "$(changed "$work/2c.log")" = 0 ] || { cat "$work/2c.log"; fail "2: check mode would change something"; }
ok "2: a second run changes nothing, and leaves the agent alone"

# 3. A job whose script isn't there: refused by the agent, and the installed config is left alone.
before=$(config_sum)
jobs3='{"upkeep_agent_jobs": {"patch": {"steps": [{"name": "patch", "lease": true, "run": ["/usr/libexec/upkeep/jobs/apt-patch"]}]}}}'
if play "$work/3c.log" --check -e "$jobs3"; then
	fail "3: check mode passed a job whose script isn't there"
fi
grep -q 'jobs.patch.steps\[patch\].run: /usr/libexec/upkeep/jobs/apt-patch' "$work/3c.log" || { cat "$work/3c.log"; fail "3: no message in check mode"; }
if play "$work/3.log" -e "$jobs3"; then
	fail "3: a job whose script isn't there was installed"
fi
grep -q 'jobs.patch.steps\[patch\].run: /usr/libexec/upkeep/jobs/apt-patch' "$work/3.log" || { cat "$work/3.log"; fail "3: the agent's message isn't shown"; }
if grep -q '\.ansible/tmp[^ ]* belongs to user' "$work/3.log"; then cat "$work/3.log"; fail "3: a warning about Ansible's own temporary directory"; fi
[ "$(config_sum)" = "$before" ] || fail "3: the installed config changed"
[ "$(pid)" = "$was" ] || fail "3: the agent was restarted"
ok "3: a config the agent refuses isn't installed, and the agent's message says why"

# 4. Settings that would overwrite the role's own parts.
if play "$work/4.log" -e '{"upkeep_agent_settings": {"agent_name": "other.test.example"}}'; then
	fail "4: settings overwrote agent_name"
fi
grep -q 'upkeep_agent_settings sets agent_name' "$work/4.log" || { cat "$work/4.log"; fail "4: no clear message"; }
[ "$(config_sum)" = "$before" ] || fail "4: the installed config changed"
ok "4: settings can't overwrite what the role writes"

# 5. A new job. In check mode the run shows that a step lacks the lease, and what the agent warns about.
forgot='{"upkeep_agent_jobs": {"patch": {"steps": [{"name": "patch", "run": ["/usr/libexec/upkeep/jobs/dnf-patch"]}, {"name": "reboot", "lease": true, "reboot": "if_requested"}, {"name": "post-check", "lease": true, "run": ["/usr/libexec/upkeep/checks/tcp", "127.0.0.1:443"], "timeout": "2m", "retry": {"every": "30s", "for": "15m"}}]}}}'
play "$work/5c.log" --check -e "$forgot" || { cat "$work/5c.log"; fail "5: the run in check mode failed"; }
grep -q 'patch  patch; with the lease: reboot (if requested), post-check (until well for 1m)' "$work/5c.log" || { cat "$work/5c.log"; fail "5: check mode doesn't show which steps hold the lease"; }
grep -q 'warning: jobs.patch.steps\[reboot\]: only steps without the lease can ask for this reboot' "$work/5c.log" || { cat "$work/5c.log"; fail "5: check mode doesn't show the agent's warnings"; }
# In a group, nothing would say that the next member may go. Before, the agent only warned about that.
before=$(config_sum)
unchecked='{"upkeep_agent_jobs": {"update": {"steps": [{"name": "patch", "lease": true, "run": ["/usr/libexec/upkeep/jobs/dnf-patch"]}, {"name": "reboot", "lease": true, "reboot": "always"}]}}}'
if play "$work/5n.log" -e "$unchecked"; then
	fail "5: a group's job without a closing check was installed"
fi
grep -q 'jobs.update.steps\[reboot\]: .*A job of a group needs such a check' "$work/5n.log" || { cat "$work/5n.log"; fail "5: no message for a job without a closing check"; }
[ "$(config_sum)" = "$before" ] || fail "5: the installed config changed"
[ "$(pid)" = "$was" ] || fail "5: the agent was restarted"
jobs5='{"upkeep_agent_jobs": {"find-updates": {"steps": [{"name": "list-updates", "run": ["/usr/libexec/upkeep/jobs/dnf-check"]}]}, "update": {"steps": [{"name": "patch", "lease": true, "run": ["/usr/libexec/upkeep/jobs/dnf-patch"]}, {"name": "reboot", "lease": true, "reboot": "always"}, {"name": "post-check", "lease": true, "run": ["/usr/libexec/upkeep/checks/tcp", "127.0.0.1:443"], "timeout": "2m", "retry": {"every": "30s", "for": "15m"}}]}}}'
play "$work/5.log" -e "$jobs5" ||
	{ cat "$work/5.log"; fail "5: the run failed"; }
[ "$(changed "$work/5.log")" = 2 ] || { cat "$work/5.log"; fail "5: want exactly two changes, the config and the restart"; }
[ "$(pid)" != "$was" ] || fail "5: the agent still runs with the old config"
out=$(upkeep run update) && fail "5: a member of a group ran a job that needs the lease: $out"
grep -q "update needs the lease, and this machine has no CA that it can use in /etc/upkeep/tls/ca.pem" <<<"$out" || fail "5: upkeep run said: $out"
docker exec "$name" upkeep-agent check-config | grep -q 'update        with the lease: patch, reboot, post-check (until well for 1m); point of no return: patch; the Upkeep server may start it at any time$' || fail "5: the new job isn't there"
# The same config, and an agent that started with another one, as when a run is cut off before the restart.
docker exec "$name" sh -c 'cd /etc/upkeep && cp -p agent.yaml /root/ && echo "# by hand" >>agent.yaml && systemctl restart upkeep-agent && cp -p /root/agent.yaml .'
grep -q '^Changed:  /etc/upkeep/agent.yaml' <<<"$(upkeep status)" || fail "5: upkeep status said: $(upkeep status)"
play "$work/5r.log" -e "$jobs5" || { cat "$work/5r.log"; fail "5: the run for the restart failed"; }
[ "$(changed "$work/5r.log")" = 1 ] || { cat "$work/5r.log"; fail "5: want exactly one change, the restart"; }
if grep -q '^Changed:' <<<"$(upkeep status)"; then fail "5: the agent wasn't restarted"; fi
# One that hangs, and one that runs with the service before this one: it
# started when the new file was there and systemd hadn't read it yet. Since then systemd has, as it does when any package
# is installed.
docker exec "$name" systemctl kill -s STOP upkeep-agent
out=$(upkeep status) && fail "5: the agent answers while it hangs: $out"
grep -q "the agent runs, but hasn't answered in 30 seconds" <<<"$out" || fail "5: upkeep status said: $out"
play "$work/5s.log" -e "$jobs5" || { cat "$work/5s.log"; fail "5: the run failed with an agent that hangs"; }
[ "$(changed "$work/5s.log")" = 1 ] || { cat "$work/5s.log"; fail "5: want exactly one change, the restart, with an agent that hangs"; }
upkeep status >/dev/null || fail "5: the agent still doesn't answer"
docker exec "$name" sh -c 'cd /etc/systemd/system && cp -p upkeep-agent.service /root/ && echo "Environment=OLD=1" >/root/old && sed -i "/^Type=/r /root/old" upkeep-agent.service &&
	systemctl daemon-reload && cp -p /root/upkeep-agent.service . && touch upkeep-agent.service && systemctl restart upkeep-agent && systemctl daemon-reload'
play "$work/5uc.log" --check -e "$jobs5" || { cat "$work/5uc.log"; fail "5: check mode failed with an older service"; }
[ "$(changed "$work/5uc.log")" = 1 ] || { cat "$work/5uc.log"; fail "5: check mode doesn't say that the agent would restart"; }
docker exec "$name" sh -c 'grep -qz OLD=1 "/proc/$(systemctl show -p MainPID --value upkeep-agent)/environ"' || fail "5: the agent doesn't run with the older service"
play "$work/5u.log" -e "$jobs5" || { cat "$work/5u.log"; fail "5: the run failed with an older service"; }
[ "$(changed "$work/5u.log")" = 1 ] || { cat "$work/5u.log"; fail "5: want exactly one change, the restart, with an older service"; }
if docker exec "$name" sh -c 'grep -qz OLD=1 "/proc/$(systemctl show -p MainPID --value upkeep-agent)/environ"'; then fail "5: the agent still runs with the older service"; fi
ok "5: a new job reaches the config and the agent, also when an earlier run was cut off"

# 6. YAML 1.1: Ansible reads 22:00 as 1320.
before=$(config_sum)
printf 'upkeep_agent_jobs:\n  patch:\n    steps:\n      - name: pre-check\n        run:\n          - [/usr/libexec/upkeep/checks/tcp, 22:00]\n' >"$work/yaml11.yml"
if play "$work/6.log" -e "@$work/yaml11.yml"; then
	fail "6: a command part Ansible turned into a number was installed"
fi
grep -q 'jobs.patch.steps\[pre-check\].run\[0\]\[1\] is the number 1320, not text' "$work/6.log" || { cat "$work/6.log"; fail "6: no message naming the part"; }
[ "$(config_sum)" = "$before" ] || fail "6: the installed config changed"
printf 'ldap_port: 636\nupkeep_agent_jobs:\n  patch:\n    steps:\n      - name: pre-check\n        run: [/usr/libexec/upkeep/checks/tcp, "{{ ldap_port }}"]\n' >"$work/template.yml"
if play "$work/6t.log" -e "@$work/template.yml"; then
	fail "6: a template that gives a number was installed"
fi
grep -q 'jobs.patch.steps\[pre-check\].run\[1\] is the number 636, not text: .* end its template with | string' "$work/6t.log" ||
	{ cat "$work/6t.log"; fail "6: no message for the template"; }
printf 'upkeep_agent_jobs:\n  on:\n    steps:\n      - name: off\n        run: [/usr/libexec/upkeep/jobs/dnf-check]\n' >"$work/on.yml"
if play "$work/6o.log" -e "@$work/on.yml"; then
	fail "6: a job named on was installed as true"
fi
grep -q 'jobs has a job named the boolean true, not text' "$work/6o.log" || { cat "$work/6o.log"; fail "6: no message for the job name"; }
grep -q 'jobs.True.steps\[0\].name is the boolean false, not text' "$work/6o.log" || { cat "$work/6o.log"; fail "6: no message for the step name"; }
printf 'upkeep_agent_jobs:\n  patch:\n    remote: "{{ a_flag | default(omit) }}"\n    remote_limit: {window: "{{ a_window | default(omit) }}"}\n    steps:\n      - name: pre-check\n        run: [/usr/libexec/upkeep/jobs/dnf-check]\n' >"$work/omit.yml"
if play "$work/6d.log" -e "@$work/omit.yml"; then
	fail "6: default(omit) was installed"
fi
for key in remote remote_limit.window; do
	grep -q "jobs.patch.$key is default(omit), which only works in a task's own options" "$work/6d.log" || { cat "$work/6d.log"; fail "6: no message for $key"; }
done
[ "$(config_sum)" = "$before" ] || fail "6: the installed config changed"
ok "6: what Ansible's YAML 1.1 or a template changed is refused, naming what to quote"

# 7. The machine changed under an unchanged config: a directory above a script is now writable by its group. The
# variables are those of 5, so that the config doesn't change and only the check of the installed config can fail.
# The check of the installed config is the one task that runs check-config with no file: validate gives it a copy.
failed_check() { grep -q '^fatal: .*"cmd": \["/usr/bin/upkeep-agent", "check-config"\]' "$1"; }
docker exec "$name" chmod 0775 /usr/libexec
if play "$work/7c.log" --check -e "$jobs5"; then
	docker exec "$name" chmod 0755 /usr/libexec
	fail "7: the run in check mode passed with a script others can replace"
fi
if play "$work/7.log" -e "$jobs5"; then
	docker exec "$name" chmod 0755 /usr/libexec
	fail "7: the run passed with a script others can replace"
fi
docker exec "$name" chmod 0755 /usr/libexec
grep -q 'directory /usr/libexec is writable by its group' "$work/7.log" || { cat "$work/7.log"; fail "7: no message"; }
grep -q 'directory /usr/libexec is writable by its group' "$work/7c.log" || { cat "$work/7c.log"; fail "7: no message in check mode"; }
failed_check "$work/7.log" || { cat "$work/7.log"; fail "7: another task failed"; }
failed_check "$work/7c.log" || { cat "$work/7c.log"; fail "7: another task failed in check mode"; }
ok "7: every run, in check mode too, checks the installed config, and fails when the machine changed under it"

# 8. A program that can't run here, such as a build for another processor, and one that can't use the config.
was=$(pid)
before=$(docker exec "$name" sha256sum /usr/bin/upkeep-agent)
printf '\177ELF not for this machine' >"$work/other"
if play "$work/8.log" -e "$jobs5" -e "upkeep_agent_binary=$work/other"; then
	fail "8: a program that can't run was installed"
fi
grep -q 'Exec format error: .*source' "$work/8.log" && grep -q 'built for another processor' "$work/8.log" ||
	{ cat "$work/8.log"; fail "8: no message"; }
printf '#!/bin/sh\necho "$1 $2: jobs.update: a key that this version does not know" >&2\nexit 1\n' >"$work/newer"
if play "$work/8n.log" -e "$jobs5" -e "upkeep_agent_binary=$work/newer"; then
	fail "8: a program that can't use the config was installed"
fi
grep -q 'check-config /etc/upkeep/agent.yaml.new: jobs.update: a key that this version does not know' "$work/8n.log" || { cat "$work/8n.log"; fail "8: no message for the config"; }
if docker exec "$name" test -e /etc/upkeep/agent.yaml.new; then fail "8: the copy of the config is left"; fi
[ "$(docker exec "$name" sha256sum /usr/bin/upkeep-agent)" = "$before" ] || fail "8: the installed program changed"
[ "$(pid)" = "$was" ] || fail "8: the agent was restarted"
for other in "cp /bin/true" "ln -s /bin/true"; do
	if [ "$other" = "cp /bin/true" ]; then what="a file or directory of its own"; else what="a link to /bin/true"; fi
	docker exec "$name" sh -c "rm /usr/bin/upkeep && $other /usr/bin/upkeep"
	for check in "" --check; do
		if play "$work/8u.log" $check -e "$jobs5" -e "upkeep_agent_binary=$work/newer"; then fail "8: another /usr/bin/upkeep was replaced ($other)"; fi
		grep -q "/usr/bin/upkeep is there already, and isn't the link to upkeep-agent that this role makes, but $what" "$work/8u.log" || { cat "$work/8u.log"; fail "8: no message for another /usr/bin/upkeep ($other)"; }
	done
done
for link in /usr/bin/upkeep-agent ../bin/upkeep-agent; do
	docker exec "$name" ln -sf "$link" /usr/bin/upkeep
	play "$work/8l.log" -e "$jobs5" || { cat "$work/8l.log"; fail "8: the run failed with a link to $link"; }
	[ "$(changed "$work/8l.log")" = 1 ] || { cat "$work/8l.log"; fail "8: want exactly one change, the link to $link"; }
done
# The program may be a link itself: then the role's own link leads somewhere else.
docker exec "$name" sh -c 'mv /usr/bin/upkeep-agent /opt/ && ln -s /opt/upkeep-agent /usr/bin/upkeep-agent'
play "$work/8p.log" -e "$jobs5" || { cat "$work/8p.log"; fail "8: the run refused its own link, because the program is a link"; }
if docker exec "$name" test -L /usr/bin/upkeep-agent; then fail "8: the program is still a link"; fi
ok "8: an agent program that can't run on the machine, or can't use its config, is refused, and the old one stays"

# 9. A new program, and a new job, while a job runs.
slow='{"upkeep_agent_jobs": {"slow": {"steps": [{"name": "wait", "run": ["/usr/libexec/upkeep/jobs/slow"]}]}}}'
play "$work/9a.log" -e "$slow" || { cat "$work/9a.log"; fail "9: the run failed"; }
CGO_ENABLED=0 go build -trimpath -ldflags "-X github.com/kabsdk/upkeep/internal/version.Version=9.9.9" -o "$work/next" ./cmd/upkeep-agent
upkeep run slow >"$work/slow.log" &
for _ in $(seq 100); do if grep -q '^  begins$' "$work/slow.log"; then break; fi; sleep 0.1; done
was=$(pid) cwas=$(cpid)
play "$work/9.log" -e "$slow" -e "upkeep_agent_binary=$work/next" || { cat "$work/9.log"; fail "9: the run with a new program failed"; }
grep -q 'slow *wait; never with the lease; the Upkeep server may start it at any time' "$work/9.log" || { cat "$work/9.log"; fail "9: the run doesn't show how the new program reads the jobs"; }
wait $! && fail "9: upkeep run didn't notice that the agent stopped: $(cat "$work/slow.log")"
grep -q 'the agent has stopped answering, as when it restarts; slow #1 goes on' "$work/slow.log" || fail "9: upkeep run said: $(cat "$work/slow.log")"
[ "$(pid)" != "$was" ] || fail "9: the old program still runs"
[ "$(cpid)" != "$cwas" ] || fail "9: upkeep-connect wasn't restarted with the new agent"
[ "$(docker exec "$name" upkeep version)" = "upkeep 9.9.9" ] || fail "9: the upkeep command isn't the new program"
out=$(upkeep run slow) && fail "9: the agent has forgotten its job: $out"
grep -q 'it is running slow #1' <<<"$out" || fail "9: upkeep run said: $out"
docker exec "$name" touch /run/go-on
for _ in $(seq 100); do
	out=$(docker exec "$name" journalctl -t upkeep-agent _UID=0 UPKEEP_RUN=slow-1 UPKEEP_RESULT=succeeded -o cat)
	if grep -q 'slow-1: succeeded after' <<<"$out"; then break; fi
	sleep 0.1
done
grep -q 'slow-1: succeeded after' <<<"$out" || fail "9: the job that ran meanwhile didn't succeed: $out"
# A new upkeep-connect restarts both too: each refuses what the other's newer version adds.
CGO_ENABLED=0 go build -trimpath -ldflags "-X github.com/kabsdk/upkeep/internal/version.Version=9.9.9" -o "$work/next-connect" ./cmd/upkeep-connect
was=$(pid) cwas=$(cpid)
play "$work/9c.log" -e "$slow" -e "upkeep_agent_binary=$work/next" -e "upkeep_connect_binary=$work/next-connect" ||
	{ cat "$work/9c.log"; fail "9: the run with a new upkeep-connect failed"; }
[ "$(pid)" != "$was" ] && [ "$(cpid)" != "$cwas" ] || { cat "$work/9c.log"; fail "9: a new upkeep-connect didn't restart both"; }
[ "$(docker exec "$name" upkeep-connect version)" = "upkeep-connect 9.9.9" ] || fail "9: upkeep-connect isn't the new program"
# A run that was cut off after it installed upkeep-connect, and before the restarts: the next run restarts both, and
# --check says so.
sleep 2 # the role takes a file changed within a second of the start as older
docker exec "$name" touch /usr/bin/upkeep-connect
was=$(pid) cwas=$(cpid)
both=(-e "$slow" -e "upkeep_agent_binary=$work/next" -e "upkeep_connect_binary=$work/next-connect")
play "$work/9t.log" --check "${both[@]}" || { cat "$work/9t.log"; fail "9: check mode after a cut-off run failed"; }
for unit in 'the agent' upkeep-connect; do
	grep -A1 "TASK \[.*Start $unit" "$work/9t.log" | grep -q '^changed:' || { cat "$work/9t.log"; fail "9: check mode doesn't say that $unit would restart after a cut-off run"; }
done
play "$work/9t.log" "${both[@]}" || { cat "$work/9t.log"; fail "9: the run after a cut-off run failed"; }
[ "$(pid)" != "$was" ] && [ "$(cpid)" != "$cwas" ] || { cat "$work/9t.log"; fail "9: a run after a cut-off one didn't restart both"; }
play "$work/9u.log" "${both[@]}" || { cat "$work/9u.log"; fail "9: the run after that failed"; }
[ "$(changed "$work/9u.log")" = 0 ] || { cat "$work/9u.log"; fail "9: the run after the restarts changed something"; }
ok "9: a new program of either restarts the agent and upkeep-connect, also after a cut-off run, and the job that was running carries on"

# 10. An agent that can't start. The programs stay those of part 9, so that only the agent restarts.
docker exec "$name" sh -c 'systemctl stop upkeep-agent && cp /var/lib/upkeep/agent.json /root/ && echo "{" >/var/lib/upkeep/agent.json'
for n in 1 2; do # the second time systemd is trying again all the while
	if play "$work/10.log" "${both[@]}"; then
		fail "10: run $n passed, and the agent doesn't run"
	fi
	grep -q "The agent doesn't run, or doesn't answer: .*upkeep-agent.service.*agent.json: it is empty or cut off" "$work/10.log" || { cat "$work/10.log"; fail "10: run $n doesn't say why"; }
done
# Repaired, while systemd waits its 30 seconds before it tries again.
docker exec "$name" cp /root/agent.json /var/lib/upkeep/agent.json
play "$work/10r.log" "${both[@]}" || { cat "$work/10r.log"; fail "10: the run failed after the repair"; }
[ "$(changed "$work/10r.log")" = 1 ] || { cat "$work/10r.log"; fail "10: want exactly one change after the repair, the restart"; }
# Its disk can't be mounted, so it isn't even started, and has nothing to say.
docker exec "$name" sh -c 'systemctl stop upkeep-agent && printf "[Mount]\nWhat=none\nWhere=/var/lib/upkeep\nType=nosuchfs\n" >/etc/systemd/system/var-lib-upkeep.mount && systemctl daemon-reload'
if play "$work/10d.log" "${both[@]}"; then fail "10: the run passed without the agent's disk"; fi
grep -q "The agent doesn't run, or doesn't answer: .*Dependency failed for " "$work/10d.log" || { cat "$work/10d.log"; fail "10: the run doesn't say that the disk is missing"; }
ok "10: an agent that can't start fails the run, with why, and one that is repaired is started again at once"

# 11. The CA, with its key as it comes from Vault, and its directory on the controller.
docker exec "$name" sh -c 'rm /etc/systemd/system/var-lib-upkeep.mount && systemctl daemon-reload'
ca="$work/ca"
{ echo "upkeep_ca_key: |" && openssl ecparam -genkey -name prime256v1 -noout | openssl pkcs8 -topk8 -nocrypt | sed 's/^/  /' && echo "upkeep_ca_dir: $ca"; } >"$work/ca.yml"
before=$(docker exec "$name" find /etc/upkeep)
if play "$work/11n.log" -e "@$work/ca.yml"; then fail "11: a CA was made without upkeep_ca_create"; fi
grep -q "There is no $ca/ca.pem. On the first run with upkeep_ca_key, add -e upkeep_ca_create=true once" "$work/11n.log" || { cat "$work/11n.log"; fail "11: no message for a CA that isn't there"; }
play "$work/11c.log" --check -e "@$work/ca.yml" -e upkeep_ca_create=true || { cat "$work/11c.log"; fail "11: the run in check mode failed"; }
grep -q "There is no $ca/ca.pem. A run without --check makes the CA's certificate" "$work/11c.log" || { cat "$work/11c.log"; fail "11: check mode doesn't say that there is no CA yet"; }
if [ -e "$ca" ] || [ "$(docker exec "$name" find /etc/upkeep)" != "$before" ]; then fail "11: check mode, or a run that was refused, made something"; fi
if play "$work/11t.log" -e "@$work/ca.yml" -e upkeep_ca_create=true -e '{"upkeep_agent_settings": {"tls": {"ca": "/etc/pki/upkeep/ca.pem"}}}'; then
	fail "11: tls settings of its own passed with the CA"
fi
grep -q "upkeep_agent_settings sets tls, and upkeep_ca_key is set" "$work/11t.log" || { cat "$work/11t.log"; fail "11: no message for tls settings of its own"; }
play "$work/11.log" -e "@$work/ca.yml" -e upkeep_ca_create=true || { cat "$work/11.log"; fail "11: the run with a CA failed"; }
out=$(docker exec "$name" upkeep-agent certificates 2>&1) || fail "11: the agent can't use its certificates: $out"
[ "$(grep -c ': good until ' <<<"$out")" = 3 ] && grep -q 'what the CA has revoked: 0 certificates' <<<"$out" || fail "11: upkeep-agent certificates said: $out"
if grep -q 'warning: tls' "$work/11.log"; then cat "$work/11.log"; fail "11: the agent still warns about its certificates"; fi
out=$(docker exec "$name" sh -c 'cd /etc/upkeep/tls && stat -c "%n %U:%G %a" *' | tr '\n' ',')
[ "$out" = "agent.key root:root 600,agent.pem root:root 644,ca.pem root:root 644,crl.pem root:root 644,lease.key root:root 600,lease.pem root:root 644," ] ||
	fail "11: the files are $out"
if grep -rq 'PRIVATE KEY' "$ca" "$work"/11*.log; then fail "11: a key is on the controller, or in what Ansible says"; fi
issued=$(find "$ca/issued/web01.test.example" -name '*.pem' | wc -l)
[ "$issued" = 2 ] || fail "11: the controller has $issued certificates of the machine"
for check in "" --check; do
	play "$work/112.log" $check -e "@$work/ca.yml" || { cat "$work/112.log"; fail "11: the second run failed ($check)"; }
	[ "$(changed "$work/112.log")" = 0 ] || { cat "$work/112.log"; fail "11: the second run changed something ($check)"; }
done
# A certificate that is gone: --check says that the run would ask for it and restart the agent, which reads its
# certificates only when it starts. The run does both.
restarts() { grep -A1 'TASK \[.*Start the agent' "$1" | grep -q '^changed:'; }
docker exec "$name" rm /etc/upkeep/tls/agent.pem
was=$(pid)
play "$work/11r.log" --check -e "@$work/ca.yml" || { cat "$work/11r.log"; fail "11: check mode failed without a certificate"; }
restarts "$work/11r.log" || { cat "$work/11r.log"; fail "11: check mode doesn't say that the agent would restart for a new certificate"; }
play "$work/11r.log" -e "@$work/ca.yml" || { cat "$work/11r.log"; fail "11: the run without a certificate failed"; }
restarts "$work/11r.log" && [ "$(pid)" != "$was" ] || { cat "$work/11r.log"; fail "11: the agent wasn't restarted for its new certificate"; }
if grep -q '^Changed:' <<<"$(upkeep status)"; then fail "11: upkeep status still asks for a restart: $(upkeep status)"; fi
# Somebody has the machine, and asks for more than its own.
signed=$(find "$ca/issued" -name '*.pem' | wc -l)
leaf="basicConstraints=critical,CA:FALSE" digital="keyUsage=critical,digitalSignature" lease="extendedKeyUsage=1.3.6.1.5.5.7.3.36" own="subjectAltName=DNS:web01.test.example"
openssl ecparam -genkey -name prime256v1 -noout -out "$work/stolen.key"
asks() { # asks USE SUBJECT EXTENSION...: what the CA does with such a request
	local use=$1 subject=$2 all=() x
	shift 2
	for x; do all+=(-addext "$x"); done
	openssl req -new -key "$work/stolen.key" -subj "/CN=$subject" "${all[@]}" -out "$work/asks.csr"
	ansible-playbook -i "$work/inventory.yml" test/ansible/sign.yml -e "@$work/ca.yml" -e "use=$use csr=$work/asks.csr" >"$work/11a.log" 2>&1
}
refused() { # refused WHAT, and then as for asks
	local what=$1
	shift
	if asks "$@"; then cat "$work/11a.log"; fail "11: the CA signed a request for $what"; fi
	grep -q "web01.test.example asks for a certificate that isn't just its own" "$work/11a.log" || { cat "$work/11a.log"; fail "11: no message for a request for $what"; }
}
refused "another name" lease web01.test.example "subjectAltName=DNS:web02.test.example" "$leaf" "$digital" "$lease"
refused "two names" lease web01.test.example "$own,DNS:web02.test.example" "$leaf" "$digital" "$lease"
refused "another subject" lease web02.test.example "$own" "$leaf" "$digital" "$lease"
refused "two subjects" lease "web02.test.example/CN=web01.test.example" "$own" "$leaf" "$digital" "$lease"
refused "a CA" lease web01.test.example "$own" "basicConstraints=critical,CA:TRUE" "$digital" "$lease"
refused "a key that signs certificates" lease web01.test.example "$own" "$leaf" "keyUsage=critical,digitalSignature,keyCertSign" "$lease"
refused "another use" connection web01.test.example "$own" "$leaf" "$digital" "$lease"
refused "the server's use" lease web01.test.example "$own" "$leaf" "$digital" "extendedKeyUsage=serverAuth"
refused "the server's certificate" server web01.test.example "$own" "$leaf" "$digital" "extendedKeyUsage=serverAuth"
refused "two uses" lease web01.test.example "$own" "$leaf" "$digital" "$lease,clientAuth"
refused "something more" lease web01.test.example "$own" "$leaf" "$digital" "$lease" "nsComment=hello"
refused "a use that there isn't" ../x web01.test.example "$own" "$leaf" "$digital" "$lease"
[ "$(find "$ca/issued" -name '*.pem' | wc -l)" = "$signed" ] || fail "11: the CA has signed something all the same"
asks lease web01.test.example "$own" "$leaf" "$digital" "$lease" || { cat "$work/11a.log"; fail "11: the CA refused a good request"; } # or the others say nothing
# Settings for the CA that differ between machines, and names in upkeep_revoked_agents that the CA doesn't know: on the
# controller alone, for machines that are only names.
cp -r "$ca" "$work/ca-names"
printf 'all:\n  vars: {ansible_connection: local}\n  hosts:\n    a1.test.example:\n    b1.test.example: {upkeep_revoked_agents: [web01.test.example]}\n' >"$work/names.yml"
names() { # names EXPECTED [ARGS]: the run fails, and says EXPECTED
	local want=$1
	shift
	if ansible-playbook -i "$work/names.yml" test/ansible/ca.yml -e "@$work/ca.yml" -e "upkeep_ca_dir=$work/ca-names" "$@" >"$work/11m.log" 2>&1; then
		cat "$work/11m.log"; fail "11: the CA's tasks passed: $*"
	fi
	grep -q "$want" "$work/11m.log" || { cat "$work/11m.log"; fail "11: no message for $*"; }
}
names "upkeep_revoked_agents isn't the same for every machine: b1.test.example has another than a1.test.example"
names "upkeep_revoked_agents names web0l.test.example, and $work/ca-names has no certificate" -e '{"upkeep_revoked_agents": ["web0l.test.example"]}'
names "upkeep_revoked_agents names \.\., and" -e '{"upkeep_revoked_agents": [".."]}'
cp "$work/ca-names/crl.pem" "$work/crl.pem"
{ echo '<<<<<<< HEAD' && cat "$work/crl.pem" && echo '=======' && cat "$work/crl.pem" && echo '>>>>>>> other'; } >"$work/ca-names/crl.pem"
names "$work/ca-names/crl.pem isn't one CRL alone, such as after a conflict in git" -e '{"upkeep_revoked_agents": []}'
cp "$work/crl.pem" "$work/ca-names/crl.pem"
diff -r "$ca" "$work/ca-names" >/dev/null || fail "11: the CA's tasks changed something before they failed"
# Revoked: the play leaves it out, and goes on for the others.
cp -r "$ca" "$work/ca-old"
play "$work/11v.log" -e "@$work/ca.yml" -e '{"upkeep_revoked_agents": ["web01.test.example"]}' || { cat "$work/11v.log"; fail "11: the run with a revoked machine failed"; }
grep -q 'web01.test.example is in upkeep_revoked_agents: its certificates are revoked, and the play leaves it out' "$work/11v.log" || { cat "$work/11v.log"; fail "11: no message for a revoked machine"; }
revoked() { openssl crl -in "$ca/crl.pem" -noout -text | grep -c 'Serial Number: '; }
[ "$(revoked)" = "$(find "$work/ca-old/issued" -name '*.pem' | wc -l)" ] || fail "11: the CRL has $(revoked) certificates, and not each one that was signed"
[ "$(find "$ca/issued" -name '*.pem' | wc -l)" = 0 ] || fail "11: the revoked machine got a certificate"
# Off the list, and not rebuilt: it asks for none, nor does it get one for its old keys.
play "$work/11o.log" -e "@$work/ca.yml" && { cat "$work/11o.log"; fail "11: the machine got new certificates though it wasn't rebuilt"; }
grep -q 'it is revoked. Rebuild the machine' "$work/11o.log" || { cat "$work/11o.log"; fail "11: no message for a machine that wasn't rebuilt"; }
docker exec "$name" rm /etc/upkeep/tls/agent.pem /etc/upkeep/tls/lease.pem
play "$work/11p.log" -e "@$work/ca.yml" && { cat "$work/11p.log"; fail "11: the machine got certificates for its old keys"; }
grep -q 'web01.test.example asks for a certificate for a key that a revoked certificate has' "$work/11p.log" || { cat "$work/11p.log"; fail "11: no message for the old keys"; }
docker exec "$name" rm -r /etc/upkeep/tls
play "$work/11b.log" -e "@$work/ca.yml" || { cat "$work/11b.log"; fail "11: the run on the rebuilt machine failed"; }
docker exec "$name" upkeep-agent certificates >/dev/null || fail "11: the rebuilt machine can't use its certificates"
[ "$(revoked)" = "$(find "$work/ca-old/issued" -name '*.pem' | wc -l)" ] || fail "11: the CRL has $(revoked) certificates after the rebuild"
# An old copy of the CA's directory, and one that was lost and made again: either would take back the revocations.
if play "$work/11s.log" -e "@$work/ca.yml" -e "upkeep_ca_dir=$work/ca-old"; then fail "11: an old CRL was installed"; fi
grep -q "$work/ca-old/crl.pem doesn't revoke the certificates .*, which the CRL on web01.test.example does" "$work/11s.log" || { cat "$work/11s.log"; fail "11: no message for an old CRL"; }
if play "$work/11l.log" -e "@$work/ca.yml" -e "upkeep_ca_dir=$work/ca-lost" -e upkeep_ca_create=true; then fail "11: a CA that was made again was installed"; fi
grep -q "web01.test.example trusts another CA than the one in $work/ca-lost/ca.pem" "$work/11l.log" || { cat "$work/11l.log"; fail "11: no message for a CA that was made again"; }
[ "$(docker exec "$name" upkeep-agent certificates | grep -c ': good until ')" = 3 ] || fail "11: the machine's files changed"
# The key of another CA.
{ echo "upkeep_ca_key: |" && openssl ecparam -genkey -name prime256v1 -noout | openssl pkcs8 -topk8 -nocrypt | sed 's/^/  /' && echo "upkeep_ca_dir: $ca"; } >"$work/ca2.yml"
if play "$work/11k.log" -e "@$work/ca2.yml"; then fail "11: the run passed with another CA's key"; fi
grep -q "upkeep_ca_key isn't the key of $ca/ca.pem" "$work/11k.log" || { cat "$work/11k.log"; fail "11: no message for another CA's key"; }
ok "11: the machine makes its own keys, and the CA signs what is the machine's, and nothing else"

# 12. Metrics turned off: the agent removes the file that it wrote, and the next run changes nothing.
docker exec "$name" test -f "$prom" || fail "12: there were no metrics before"
nometrics='{"upkeep_agent_settings": {"reboot_limit": {"min_uptime": "2h", "window": "02:00-05:00"}, "runs": {"keep": "14d", "max_output": "1MB"}}}'
play "$work/12.log" -e "@$work/ca.yml" -e "$nometrics" || { cat "$work/12.log"; fail "12: the run without metrics failed"; }
if docker exec "$name" grep -q 'metrics' /etc/upkeep/agent.yaml; then fail "12: the setting is still in the config"; fi
until_ok "12: the agent left its metrics file" sh -c "! docker exec $name test -e $prom"
docker exec "$name" journalctl -u upkeep-agent -o cat | grep -q "the agent removed the metrics file that its config doesn't name any more" ||
	fail "12: the journal doesn't say that the agent removed its metrics file"
play "$work/12a.log" -e "@$work/ca.yml" -e "$nometrics" || { cat "$work/12a.log"; fail "12: the second run failed"; }
[ "$(changed "$work/12a.log")" = 0 ] || { cat "$work/12a.log"; fail "12: the second run changed something"; }
ok "12: with metrics turned off, the agent removes the file that it wrote, and a second run changes nothing"

echo "all $pass passed on $base"
