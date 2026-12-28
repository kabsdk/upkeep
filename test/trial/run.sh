#!/usr/bin/env bash
# The container trial: the Upkeep server and three agents of one group, each a container with systemd, installed from the
# packages as the guide installs them. The server's machine is an agent too, a single. Each member serves a page, which the
# group's job takes down: its step stop stops the service, and its last step, check, asks it again. The trial kills members,
# shuts them down, restores them from older copies of their disks, cuts them off from the server and from each other,
# and kills their agents and the server. After each of those it reads the witness: a file outside every machine, where
# the job's scripts write when a member goes down and when it is up again, and each machine when it boots and when it
# shuts down in order. test/trial/witness.awk has its rules, the first two of which matter most:
#   - no member goes down while another is down, from its step stop until its step check passed;
#   - no machine shuts down by itself unless it is down: the agent reboots only with the lease.
# The parts:
#   0. All four are installed from the packages, with a key each and the lists of machines. Each agent is connected.
#   1. Each case that the spec names, once, and what must follow.
#   2. All of them at random, for TRIAL_MINUTES (15), from TRIAL_SEED (random, and printed). Each tick draws its numbers
#      from the seed and the tick's number. What they lead to depends on the machines too, such as whether one has booted
#      yet, so a seed repeats a run as far as the machines are in the same state at each tick.
#   3. At the end the group gets quiet, nobody is down, each machine can still use its config, key and list, and
#      each member's run ends well.
# What the trial never does, because the lease relies on it (What it relies on, in docs/architecture.md):
#   - restore a second member before the group has been quiet since the first was restored;
#   - restore a copy before it is older than boot_timeout, as it may be of the moment that the agent rebooted it;
#   - boot a machine without a boot ID of its own, or change members.
# A member that is blocked is resumed at once, as the person who looks would: the function resume.
# The peer check asks a second service that the job never stops, so that it does not hold back a member that the lease
# lets go by mistake.
# Usage: test/trial/run.sh (make trial). A failure keeps the witness and each machine's journal in the folder that it
# names. KEEP=1 leaves the containers, their copies and their networks as well, and says how to remove them.
set -euo pipefail
cd "$(dirname "$0")/../.."
repo=$PWD
packages=(bin/packages/upkeep-agent-*.x86_64.rpm bin/packages/upkeep-server-*.x86_64.rpm bin/packages/upkeepctl-*.x86_64.rpm)
for p in "${packages[@]}"; do
	[ -f "$p" ] || { echo "$p is missing: make packages first" >&2; exit 1; }
done
[ ${#packages[@]} = 3 ] || { echo "bin/packages has more than one version: make packages again" >&2; exit 1; }
[ $# = 0 ] || { echo "usage: $0" >&2; exit 2; }

minutes=${TRIAL_MINUTES:-15}
seed=${TRIAL_SEED:-$(((RANDOM << 15) | RANDOM))}
[[ $minutes =~ ^[1-9][0-9]{0,3}$ ]] || { echo "TRIAL_MINUTES=$minutes: give a whole number of minutes, such as 15" >&2; exit 2; }
[[ $seed =~ ^[0-9]{1,10}$ ]] || { echo "TRIAL_SEED=$seed: give a whole number, as a trial prints it" >&2; exit 2; }
echo "TRIAL_SEED=$seed TRIAL_MINUTES=$minutes"
tag=upkeep-trial:almalinux-9
net=upkeep-trial-$$
work=$(mktemp -d)
members=(web01 web02 web03)
machines=(upkeep "${members[@]}")
# Each member has a network of its own to the server, and the members have one between them. A container's name and
# hostname are known on every network it is on, so on a network of all four, a member cut off from the others would
# still reach them.
nets=(peers to-web01 to-web02 to-web03)
witness=$work/witness/log
boot_timeout=30 # seconds: reboot_limit.boot_timeout in the inventory
installed=""    # once the trial's units are installed
failed=""       # the folder that keeps what explains a failure
mkdir "$work/witness"
: >"$witness"
cleanup() {
	if [ "${KEEP:-}" = 1 ]; then
		echo "KEEP=1: the containers, their copies, their networks and $work are left. To remove them:"
		echo "  docker rm -f$(printf " $net-%s" "${machines[@]}")"
		echo "  docker image ls -q $net-copy | sort -u | xargs -r docker rmi -f"
		echo "  docker network rm$(printf " $net-%s" "${nets[@]}")"
		echo "  rm -rf $work"
		return
	fi
	for m in "${machines[@]}"; do docker rm -f "$net-$m" >/dev/null 2>&1 || true; done
	docker image ls -q "$net-copy" | sort -u | xargs -r docker rmi -f >/dev/null 2>&1 || true
	for n in "${nets[@]}"; do docker network rm "$net-$n" >/dev/null 2>&1 || true; done
	if [ -n "$failed" ]; then
		rm -rf -- "$work"/root-*
		echo "What explains the failure is in $failed" >&2
		return
	fi
	rm -rf -- "${work:?}"
}
trap cleanup EXIT
pass=0
ok() { pass=$((pass + 1)); echo "PASS $*"; }
on() { local m=$1; shift; docker exec "$net-$m" "$@"; }
fail() {
	echo "FAIL $*" >&2
	failed=$work/failed
	mkdir -p "$failed"
	cp "$witness" "$failed/witness"
	cp "$work"/*.log "$work/witness/resumes" "$failed/" 2>/dev/null || true
	echo "--- The witness, its last 40 lines:" >&2
	tail -n 40 "$witness" >&2
	for m in "${machines[@]}"; do
		echo "--- upkeep-agent status on $m:" >&2
		on "$m" upkeep-agent status >&2 2>&1 || true
		on "$m" journalctl -o short-precise --no-pager >"$failed/$m.journal" 2>&1 || true
	done
	echo "TRIAL_SEED=$seed" >&2
	exit 1
}
dk() { docker "$@" >/dev/null 2>"$work/docker.err" || fail "docker $1 failed: $(cat "$work/docker.err")"; } # must work
say() { echo "$(date +%T) $*"; }
when() { date +%T.%3N; }

# The witness's checker first: it takes a good witness, and catches each rule broken.
checks() { # checks WANT WITNESS [END]: the checker passes or fails it, as WANT says
	if awk -v end="${3:-0}" -f test/trial/witness.awk <<<"$2" >/dev/null; then [ "$1" = passes ]; else [ "$1" = fails ]; fi ||
		{ echo "FAIL the witness's checker $([ "$1" = passes ] && echo refuses || echo takes): ${2//$'\n'/; }" >&2; exit 1; }
}
checks passes $'web01 boot 1\nweb01 down\nweb01 up\nweb02 down\nweb02 halt\nweb02 boot 2\nweb02 up\nweb03 by-trial shutdown\nweb03 halt\nweb03 by-trial start\nweb03 boot 3' end
checks passes $'web01 down 1:00\nweb01 down\nweb01 up\nweb02 by-trial kill\nweb02 by-trial start\nweb02 boot 4\nweb02 up'
checks passes $'web01 by-trial copy c\nweb01 down\nweb01 up\nweb01 by-trial restore c\nweb01 boot 5\nweb02 down\nweb02 up' end
checks fails $'web01 down\nweb02 down'
checks fails $'web01 down\nweb01 up\nweb02 down\nweb03 down'
checks fails $'web01 halt'
checks fails $'web01 by-trial kill\nweb01 boot 6\nweb01 halt'
checks fails $'web01 boot 7\nweb01 by-trial start'
checks fails $'web01 boot 8\nweb01 by-trial kill\nweb01 by-trial start\nweb01 boot 8'
checks fails $'web01 down\nweb01 by-trial copy c\nweb01 up\nweb01 by-trial restore c\nweb02 down'
checks fails $'web01 down' end
checks fails $'web01 what'

# The group test's machine, with a journal that a boot keeps.
printf 'FROM almalinux:9\nRUN dnf install -y -q systemd procps-ng python3 tar rpm-plugin-systemd-inhibit && dnf clean all\nRUN mkdir -p /var/log/journal\nSTOPSIGNAL SIGRTMIN+3\nCMD ["/sbin/init"]\n' |
	docker build -q -t "$tag" - >/dev/null
# 14 addresses for each network, from a range that is only for tests (RFC 2544). Docker's own choice can be the range that this
# computer reaches others in, once several trials run. Another trial can have the same: then the next one.
range=$(($$ % 4096))
for n in "${nets[@]}"; do
	for _ in $(seq 50); do
		range=$(((range + 1) % 4096))
		docker network create --subnet "198.19.$((range / 16)).$((range % 16 * 16))/28" "$net-$n" >/dev/null 2>"$work/docker.err" && continue 2
	done
	fail "docker network create failed: $(cat "$work/docker.err")"
done

# What the trial does to a machine. Each is in the witness first, with the time last.
act() { echo "$1 by-trial ${*:2} $(when)" >>"$witness"; }
create() { # create MACHINE [IMAGE]: its container, from the image or from a copy of its disk, on its networks
	local m=$1 image=${2:-$tag} o first=to-$1
	[ "$m" != upkeep ] || first=to-${members[0]}
	dk run -d --name "$net-$m" --hostname "$m.test.example" --network "$net-$first" --network-alias "$m.test.example" \
		--privileged --cgroupns=private --tmpfs /run --tmpfs /run/lock --tmpfs /tmp -v "$work/witness:/witness" "$image"
	if [ "$m" != upkeep ]; then
		dk network connect --alias "$m.test.example" "$net-peers" "$net-$m"
		return
	fi
	for o in "${members[@]:1}"; do dk network connect --alias "$m.test.example" "$net-to-$o" "$net-$m"; done
}
running() { [ "$(docker inspect -f '{{.State.Running}}' "$net-$1" 2>/dev/null)" = true ]; }
stopped() { ! running "$1"; }
booted() { # booted MACHINE: wait until systemd has booted in it, and, once installed, given it a boot ID of its own
	for _ in $(seq 120); do
		case "$(on "$1" systemctl is-system-running 2>/dev/null || true)" in
		running | degraded)
			[ -z "$installed" ] || on "$1" systemctl is-active -q trial-machine.service ||
				fail "$1 booted without its own boot ID: trial-machine.service is not active"
			return 0
			;;
		esac
		sleep 0.5
	done
	fail "$1 does not boot"
}
power_cut() { act "$1" kill; dk kill "$net-$1"; }
power_on() { act "$1" start; dk start "$net-$1"; booted "$1"; }
shut_down() { act "$1" shutdown; dk stop -t 60 "$net-$1"; }
declare -A copied=()
copy() { # copy MEMBER NAME: its disk as it is now, as a backup taken while it runs. Paused, so that the witness agrees.
	dk pause "$net-$1"
	act "$1" copy "$2"
	# Docker's store has failed a commit now and then ("content digest … not found"): the member is still paused, so once more
	docker commit --pause=false "$net-$1" "$net-copy:$2" >/dev/null 2>&1 || { sleep 2; dk commit --pause=false "$net-$1" "$net-copy:$2"; }
	dk unpause "$net-$1"
	copied[$2]=$SECONDS
}
restore() { # restore MEMBER NAME: the member from that copy of its disk, once the copy is older than boot_timeout
	local age=$((SECONDS - copied[$2]))
	[ "$age" -gt "$boot_timeout" ] || sleep $((boot_timeout + 1 - age))
	act "$1" restore "$2"
	dk rm -f "$net-$1"
	create "$1" "$net-copy:$2"
	booted "$1"
}
way() { if [ "$2" = server ]; then echo "$net-to-$1"; else echo "$net-peers"; fi; } # way MEMBER server|peers: its network
cut_off() { act "$1" cut "$2"; dk network disconnect "$(way "$1" "$2")" "$net-$1"; } # cut_off MEMBER server|peers
join() { act "$1" join "$2"; dk network connect --alias "$1.test.example" "$(way "$1" "$2")" "$net-$1"; } # join MEMBER server|peers
hold() { on "$1" mkdir -p /run/trial; on "$1" touch /run/trial/hold; } # the member's step stop waits until let_go
let_go() { on "$1" rm -f /run/trial/hold; }
plain() { on "$1" rm -f /run/trial/hold /run/trial/pause /run/trial/reboot; } # its next run neither waits nor reboots
start_run() { # start_run MEMBER: its job, in the background; what upkeep-agent run says is in /tmp/run.out there
	docker exec -d "$net-$1" sh -c 'rm -f /tmp/run.code; upkeep-agent run patch >/tmp/run.out 2>&1; echo $? >/tmp/run.code'
}
# What the person who looks at a blocked member does. Its job goes on from the step where it stopped. If nobody knows which,
# the person has all of it run again. And if not every other member says yes, as when each of two says that it had the lease,
# the person repairs this one by hand, and has only the last step run.
resumes='
	out=$(upkeep-agent resume 2>&1) && exit 0
	case $out in *"resume --from-step STEP"*) out=$(upkeep-agent resume --from-step stop 2>&1) && exit 0 ;; esac
	case $out in *"resume --from-step check"*)
		systemctl start trial-web.service
		out=$(upkeep-agent resume --from-step check 2>&1) && exit 0 ;;
	esac
	echo "$(hostname -s) $(date +%T): $out" | tee -a /witness/resumes
	exit 1'
resume() { act "$1" resume; on "$1" sh -c "$resumes"; }

# What the trial reads.
mark() { wc -l <"$witness"; }
went() { tail -n +"$(($1 + 1))" "$witness" | grep -qE -- "^$2( |\$)"; } # went MARK WORDS: a line since the mark begins so
witness_ok() { # witness_ok WHEN [END]: the witness breaks no rule, and with END nobody is down
	local out
	out=$(awk -v end="${2:-0}" -f test/trial/witness.awk "$witness") || fail "$1: $out"
}
until_ok() { # until_ok WHAT SECONDS COMMAND...
	local what=$1 seconds=$2
	shift 2
	for _ in $(seq $((seconds * 2))); do "$@" && return 0; sleep 0.5; done
	fail "$what"
}
until_says() { # until_says MACHINE SECONDS PATTERN WHAT: wait until upkeep-agent status says it
	local m=$1 seconds=$2 want=$3 what=$4 out=""
	for _ in $(seq $((seconds * 2))); do
		out=$(on "$m" upkeep-agent status 2>&1 || true)
		grep -q -- "$want" <<<"$out" && return 0
		sleep 0.5
	done
	fail "$what: upkeep-agent status on $m says:
$out"
}
ended() { # ended MEMBER MARK WHAT: its last step has passed since the mark, and then its run ended well
	until_ok "$3: $1 is not up again" 180 went "$2" "$1 up"
	until_says "$1" 60 '^Running:  nothing' "$3: a run is still going on on $1"
	until_says "$1" 5 '^patch  *#[0-9]*  .*  succeeded' "$3: $1's last run did not end well"
}
refused() { # refused MEMBER PATTERN WHAT: its run does not end well, and says why so
	local out
	if out=$(on "$1" upkeep-agent run patch 2>&1); then fail "$3: $1's run ended well: $out"; fi
	grep -qE -- "$2" <<<"$out" || fail "$3: $1's run did not end well, but does not say /$2/: $out"
}
runs_well() { # runs_well MEMBER SECONDS WHAT: its job, again until it ends well. It may do a reboot that an earlier run could not.
	local m=$1 end=$((SECONDS + $2)) what=$3 out
	until out=$(on "$m" upkeep-agent run patch 2>&1); do
		[ "$SECONDS" -lt "$end" ] || fail "$what: $m's run does not end well: $out"
		running "$m" || power_on "$m"
		sleep 2
	done
}
quiet() { # quiet MEMBER: nothing runs, it is not blocked, and it neither has nor wants the lease, nor knows of another's
	local out
	out=$(on "$1" upkeep-agent status 2>&1) || return 1
	grep -q '^Running:  nothing' <<<"$out" && grep -q '^Blocked:  no' <<<"$out" || return 1
	out=$(on "$1" upkeep-agent lease 2>&1) || return 1
	[ "$out" = "This machine does not have the lease of group web" ]
}
all_quiet() { for m in "${members[@]}"; do running "$m" && quiet "$m" || return 1; done; }

for m in "${machines[@]}"; do act "$m" create; create "$m"; done
for m in "${machines[@]}"; do booted "$m"; done

# What each machine is given beside its packages, as files: its config, and the trial's units and scripts.
agent_yaml() { # agent_yaml MACHINE
	echo "version: 1"
	echo "agent_name: $1.test.example"
	echo "upkeep_server: {name: upkeep.test.example}"
	echo "jobs:"
	echo "  patch:"
	echo "    steps:"
	if [ "$1" = upkeep ]; then
		echo '      - {name: check, lease: false, run: [/usr/bin/curl, -sf, -o, /dev/null, --max-time, "2", "http://localhost:8080/"]}'
	else
		echo "      - {name: stop, lease: true, run: [/usr/libexec/trial/stop]}"
		echo "      - {name: reboot, lease: true, reboot: if_requested}"
		echo "      - {name: start, lease: true, run: [/usr/bin/systemctl, start, trial-web.service]}"
		echo "      - {name: check, lease: true, run: [/usr/libexec/trial/check], retry: {every: 1s, for: 30s, stable: 0s}}"
		echo "group:"
		echo "  name: web"
		echo "  members: [web01.test.example, web02.test.example, web03.test.example]"
		echo "  peer_check:"
		echo '    - [/usr/bin/curl, -sf, -o, /dev/null, --max-time, "2", "http://{peer}:8081/"]'
	fi
	echo "reboot_limit: {min_uptime: 0s, boot_timeout: ${boot_timeout}s}"
	echo "connection: {reconnect_max: 5s}"
}
stage() { # stage MACHINE: its files, in $work/root-MACHINE, root's
	local d=$work/root-$1
	mkdir -p "$d/usr/libexec/trial" "$d/usr/share/trial-web" "$d/etc/systemd/system" "$d/etc/upkeep"
	agent_yaml "$1" >"$d/etc/upkeep/agent.yaml"
	chmod 0640 "$d/etc/upkeep/agent.yaml"
	if [ "$1" = upkeep ]; then
		printf 'version: 1\nname: upkeep.test.example\n' >"$d/etc/upkeep/server.yaml"
	fi
	cp test/trial/files/boot test/trial/files/halt test/trial/files/stop test/trial/files/check "$d/usr/libexec/trial/"
	cp test/trial/files/*.service "$d/etc/systemd/system/"
	echo up >"$d/usr/share/trial-web/index.html"
	find "$d" -type d -exec chmod 0755 {} +
	chmod 0755 "$d"/usr/libexec/trial/*
}
install() { # install MACHINE: as the guide does it, up to its key, whose line is in $work/lines then
	local m=$1 out p=("${packages[0]}")
	[ "$m" != upkeep ] || p=("${packages[@]}")
	for out in "${p[@]}"; do dk cp -q "$out" "$net-$m:/root/"; done
	out=$(on "$m" rpm -i "${p[@]/#*\//\/root/}" 2>&1) || fail "0: $m: its packages cannot be installed: $out"
	stage "$m"
	tar -C "$work/root-$m" --owner=0 --group=0 --numeric-owner -cf - etc usr | docker exec -i "$net-$m" tar -C / -xf - --no-overwrite-dir ||
		fail "0: $m: its files cannot be copied"
	out=$(on "$m" upkeep-agent check-config 2>&1) || fail "0: $m: its config cannot be used: $out"
	on "$m" upkeep-agent key >>"$work/lines" 2>"$work/key.err" || fail "0: $m: it cannot make its key: $(cat "$work/key.err")"
	if [ "$m" = upkeep ]; then
		out=$(on "$m" upkeep-server check-config 2>&1) || fail "0: $m: the server's config cannot be used: $out"
		on "$m" upkeep-server key >>"$work/lines" 2>"$work/key.err" || fail "0: $m: the server cannot make its key: $(cat "$work/key.err")"
	fi
}
start() { # start MACHINE: it gets everybody's line, and its services start
	local m=$1 out
	out=$(docker exec -i "$net-$m" upkeep-agent add <"$work/lines" 2>&1) || fail "0: $m: upkeep-agent add failed: $out"
	[ "$m" != upkeep ] || out=$(docker exec -i "$net-$m" upkeep-server add <"$work/lines" 2>&1) || fail "0: $m: upkeep-server add failed: $out"
	out=$(on "$m" upkeep-agent check-config 2>&1) || fail "0: $m: its config cannot be used: $out"
	! grep '^warning: .*/etc/upkeep/' <<<"$out" || fail "0: $m: its key or its list is not right"
	on "$m" systemctl daemon-reload
	on "$m" systemctl enable -q --now trial-machine.service trial-web.service trial-peer.service
	on "$m" systemctl enable -q --now upkeep-agent.service
	[ "$m" != upkeep ] || on "$m" systemctl enable -q --now upkeep-server.service
}

# 0. The install.
for m in "${members[@]}" upkeep; do install "$m"; done
for m in "${members[@]}" upkeep; do start "$m"; done
installed=1
for m in "${machines[@]}"; do until_says "$m" 90 '^Server:   connected since ' "0: $m is not connected"; done
out=$(on upkeep upkeep-agent run patch 2>&1) || fail "0: the server's own job did not end well: $out"
witness_ok "0"
# The server's metrics, in the directory that its unit makes, for upkeep-server-metrics, which is not its user.
out=$(on upkeep stat -c '%U %a' /run/upkeep-server /run/upkeep-server/upkeep-server.prom 2>&1 | tr '\n' ' ')
[ "$out" = "upkeep-server 755 upkeep-server 644 " ] || fail "0: the server's metrics file and its directory: $out"
on upkeep grep -q '^upkeep_server_written_timestamp_seconds{server=' /run/upkeep-server/upkeep-server.prom ||
	fail "0: the server's metrics do not say when it wrote them"
ok "0: the server, which is an agent too, and the three members are installed from the packages, with a key each and the same list"

# 1. Each case once.
m=$(mark)
hold web01
start_run web01
until_ok "1: web01 does not go down" 60 went "$m" "web01 down"
power_cut web01
refused web02 "web01.test.example did not answer" "1, while web01 is off"
power_on web01
until_says web01 60 '^Blocked:  since ' "1: web01 is not blocked after the boot"
refused web02 "web01.test.example has it since" "1, while web01 is blocked"
witness_ok "1"
resume web01 || fail "1: web01's job does not go on"
went "$m" "web01 up" || fail "1: web01's job went on, but not to its end"
runs_well web02 120 "1"
witness_ok "1"
ok "1: a member killed in its step stop is blocked after the boot, and nobody goes down until its job has gone on to its end"

m=$(mark)
on web01 mkdir -p /run/trial
on web01 touch /run/trial/reboot /run/trial/hold
start_run web01
until_ok "2: web01 does not go down" 60 went "$m" "web01 down"
cut_off web03 server
let_go web01
until_ok "2: web01 does not reboot" 60 stopped web01
power_on web01
ended web01 "$m" "2"
went "$m" "web01 halt" || fail "2: web01 did not reboot in order"
witness_ok "2"
join web03 server
until_says web03 60 '^Server:   connected since ' "2: web03 does not connect again"
runs_well web03 120 "2"
witness_ok "2"
ok "2: a member that reboots for its job, while another is cut off, goes on after a minute, and the other goes once it is back"

m=$(mark)
hold web02
start_run web02
until_ok "3: web02 does not go down" 60 went "$m" "web02 down"
copy web02 3
let_go web02
ended web02 "$m" "3"
m=$(mark)
hold web01
start_run web01
until_ok "3: web01 does not go down" 60 went "$m" "web01 down"
restore web02 3
until_says web02 90 '^Blocked:  since ' "3: web02 is not blocked after the restore"
until_says web02 90 'web01.test.example has it since' "3: web02 does not say that web01 has the lease"
witness_ok "3"
let_go web01
ended web01 "$m" "3"
resume web02 || fail "3: web02's job does not go on"
runs_well web03 120 "3"
witness_ok "3"
ok "3: a member restored from a copy of when it had the lease, while another has it, is blocked and says who has it"

until_ok "4: the group does not get quiet" 120 all_quiet
copy web03 4
m=$(mark)
hold web03
start_run web03
until_ok "4: web03 does not go down" 60 went "$m" "web03 down"
restore web03 4
until_says web03 90 '^Server:   connected since ' "4: web03 does not connect after the restore"
refused web01 "web03.test.example has it since|lease that web03.test.example got" "4, while web03 has forgotten its lease"
until_says web03 90 '^Blocked:  since ' "4: web03 does not hear that it had the lease"
witness_ok "4"
resume web03 || fail "4: web03's job does not go on"
runs_well web01 120 "4"
witness_ok "4"
ok "4: a member restored from a copy of before it asked, while it has the lease, hears of it, and nobody goes down meanwhile"

m=$(mark)
hold web01
start_run web01
until_ok "5: web01 does not go down" 60 went "$m" "web01 down"
act web01 kill-agent
on web01 systemctl kill -s KILL upkeep-agent.service
let_go web01
ended web01 "$m" "5"
witness_ok "5"
ok "5: an agent killed in a step goes on with its run once systemd has started it again"

m=$(mark)
hold web02
start_run web02
until_ok "6: web02 does not go down" 60 went "$m" "web02 down"
power_cut upkeep
let_go web02
ended web02 "$m" "6"
until_says web01 60 '^Server:   not connected since ' "6: web01 does not see that the server is down"
refused web01 "is not connected to the Upkeep server" "6, without the server"
power_on upkeep
until_says web01 90 '^Server:   connected since ' "6: web01 does not connect again"
runs_well web01 120 "6"
witness_ok "6"
ok "6: with the server killed, a run goes on to its end, and nobody gets the next lease until the server is back"

m=$(mark)
hold web03
start_run web03
until_ok "7: web03 does not go down" 60 went "$m" "web03 down"
cut_off web03 server
let_go web03
ended web03 "$m" "7"
refused web02 "web03.test.example did not answer" "7, while web03 is cut off"
witness_ok "7"
join web03 server
until_says web03 60 '^Server:   connected since ' "7: web03 does not connect again"
runs_well web02 120 "7"
witness_ok "7"
ok "7: a member cut off from the server with the lease ends its run, and the others go once it is back"

m=$(mark)
cut_off web01 peers
refused web01 'the peer check of web0[23].test.example' "8, while web01 is cut off from the others"
! went "$m" "web01 down" || fail "8: web01 went down without its peer checks"
join web01 peers
runs_well web01 120 "8"
witness_ok "8"
ok "8: a member cut off from the others only is deferred by its peer checks, and goes once it is back"

power_cut web02
refused web01 "web02.test.example did not answer" "9, while web02 is off"
power_on web02
runs_well web01 120 "9"
witness_ok "9"
ok "9: while a member is off, the others' runs are deferred, and say who did not answer"

# upkeep-connect must be the agent's version: the units stop, start and restart it with the agent.
connect_pid() { on "$1" systemctl show -P MainPID upkeep-connect.service; }
pid=$(connect_pid web02)
act web02 restart-agent
on web02 systemctl restart upkeep-agent.service
until_says web02 60 '^Server:   connected since ' "10: web02 does not connect again after its agent restarted"
[ "$(connect_pid web02)" != "$pid" ] || fail "10: upkeep-connect did not restart with the agent"
act web02 stop-agent
on web02 systemctl stop upkeep-agent.service
[ "$(on web02 systemctl is-active upkeep-connect.service || true)" != active ] || fail "10: upkeep-connect did not stop with the agent"
act web02 start-agent
on web02 systemctl start upkeep-agent.service
until_says web02 60 '^Server:   connected since ' "10: web02 does not connect again after its agent started"
runs_well web02 120 "10"
witness_ok "10"
ok "10: upkeep-connect stops, starts and restarts with the agent, so an upgraded agent never talks to an older one"

# 2. At random. Each tick draws its numbers, heals what is due, resumes a blocked member, may start runs, and may do one
# thing to a machine. Every few minutes the trial lets the group get quiet, so that another member may be restored.
declare -A back=() rejoin=() count=()
restored="" calm=1 copies=0 tick=0 r=()
draw() { # the tick's numbers, from the seed and the tick alone
	local i
	RANDOM=$((seed + tick))
	r=()
	for i in $(seq 16); do r+=("$RANDOM"); done
}
heal() {
	local m n out
	for m in "${machines[@]}"; do
		if stopped "$m" && [ "${back[$m]:-0}" -le "$SECONDS" ]; then
			power_on "$m"
			back[$m]=0
		fi
	done
	for m in "${members[@]}"; do
		for n in server peers; do
			if [ "${rejoin[$m-$n]:-0}" -gt 0 ] && [ "${rejoin[$m-$n]}" -le "$SECONDS" ]; then
				join "$m" "$n"
				rejoin[$m-$n]=0
			fi
		done
		if running "$m" && out=$(on "$m" upkeep-agent status 2>&1) && grep -q '^Blocked:  since ' <<<"$out" && grep -q '^Running:  nothing' <<<"$out"; then
			say "part 2, tick $tick: resume $m"
			count[resume]=$((${count[resume]:-0} + 1))
			act "$m" resume
			docker exec -d "$net-$m" sh -c "$resumes" # not waited for: the job may reboot the machine
		fi
	done
	witness_ok "2, tick $tick, healing"
}
some_runs() { # r[0] to r[8]
	local i m
	for i in 0 1 2; do
		m=${members[i]}
		[ $((r[3 * i] % 2)) = 0 ] && running "$m" || continue
		on "$m" sh -c "mkdir -p /run/trial && echo $((r[3 * i + 1] % 6)) >/run/trial/pause" || continue
		if [ $((r[3 * i + 2] % 6)) = 0 ]; then on "$m" touch /run/trial/reboot || continue; fi
		start_run "$m" || true
	done
}
something() { # r[10] to r[12]
	local m=${members[r[10] % 3]} n name=""
	local acts=(kill kill-long shutdown agent connect off-server off-peers off-both server copy restore)
	local what=${acts[r[11] % ${#acts[@]}]}
	running "$m" || return 0
	case $what in
	kill) power_cut "$m"; back[$m]=$((SECONDS + r[12] % 20)) ;;
	kill-long) power_cut "$m"; back[$m]=$((SECONDS + 60 + r[12] % 60)) ;;
	shutdown) shut_down "$m"; back[$m]=$((SECONDS + r[12] % 20)) ;;
	agent) act "$m" kill-agent; on "$m" systemctl kill -s KILL upkeep-agent.service || true ;;
	connect) act "$m" kill-connect; on "$m" systemctl kill -s KILL upkeep-connect.service || true ;;
	off-server | off-peers | off-both)
		for n in server peers; do
			[ "$what" = off-both ] || [ "$what" = "off-$n" ] || continue
			[ "${rejoin[$m-$n]:-0}" = 0 ] || continue
			cut_off "$m" "$n"
			rejoin[$m-$n]=$((SECONDS + 5 + r[12] % 115))
		done ;;
	server) running upkeep || return 0; power_cut upkeep; back[upkeep]=$((SECONDS + r[12] % 30)) ;;
	copy)
		copies=$((copies + 1))
		copy "$m" "$m-$copies" ;;
	restore)
		if [ "$m" != "$restored" ] && [ "$calm" = 0 ]; then return 0; fi
		for n in "${!copied[@]}"; do
			[[ $n == "$m-"* ]] && [ $((SECONDS - copied[$n])) -gt "$boot_timeout" ] && name=$n
		done
		[ -n "$name" ] || return 0
		restore "$m" "$name"
		for n in server peers; do rejoin[$m-$n]=0; done
		restored=$m calm=0 ;;
	esac
	say "part 2, tick $tick: $what $m"
	count[$what]=$((${count[$what]:-0} + 1))
	witness_ok "2, tick $tick, after $what $m"
}
settle() { # settle WHAT: no new runs, and nothing done to the machines, until the group is quiet
	local end=$((SECONDS + 300)) m k out
	for k in "${!back[@]}"; do back[$k]=0; done
	for k in "${!rejoin[@]}"; do [ "${rejoin[$k]}" = 0 ] || rejoin[$k]=1; done
	heal # also when the group is quiet already: a member that is cut off can be
	until all_quiet; do
		[ "$SECONDS" -lt "$end" ] || fail "$1: the group does not get quiet within 5 minutes of the last thing done to it"
		heal
		# A member that has noted a lease of another asks about it when it wants the lease, or after five minutes.
		for m in "${members[@]}"; do
			if running "$m" && out=$(on "$m" upkeep-agent lease 2>&1) && grep -q '^Another member may have it' <<<"$out" &&
				on "$m" upkeep-agent status 2>/dev/null | grep -q '^Running:  nothing'; then
				plain "$m"
				start_run "$m"
				break
			fi
		done
		sleep 2
	done
	for m in "${members[@]}"; do plain "$m"; done
	calm=1
	witness_ok "$1"
}
downs() { awk '$2 == "down"' "$witness" | wc -l; }
end=$((SECONDS + minutes * 60))
draw
still=$((SECONDS + 120 + r[15] % 120))
before=$(downs)
while [ "$SECONDS" -lt "$end" ]; do
	tick=$((tick + 1))
	draw
	heal
	some_runs
	if [ $((r[9] % 3)) = 0 ]; then something; fi
	if [ "$SECONDS" -ge "$still" ]; then
		say "part 2, tick $tick: the group gets quiet"
		settle "2, tick $tick, quiet"
		still=$((SECONDS + 120 + r[15] % 120))
	fi
	sleep $((1 + r[13] % 3))
done
settle "2, at the end"
summary=""
for what in "${!count[@]}"; do summary+=" $what ${count[$what]},"; done
ok "2: $minutes minutes at random, $tick ticks: members went down $(($(downs) - before)) times, one at a time; done:${summary%,}"

# 3. The end.
witness_ok "3" end
for m in "${machines[@]}"; do
	out=$(on "$m" upkeep-agent check-config 2>&1) || fail "3: $m's config cannot be used: $out"
	! grep '^warning: .*/etc/upkeep/' <<<"$out" || fail "3: $m's key or its list is not right"
done
for m in "${members[@]}"; do runs_well "$m" 120 "3"; done
witness_ok "3" end
ok "3: the group is quiet, nobody is down, each machine can use its config, key and list, and each member's run ends well"
echo "all $pass passed, TRIAL_SEED=$seed"
