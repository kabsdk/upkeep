# Reads the trial's witness, and says where it breaks a rule. Each line is MACHINE WHAT, then more for some, and the time
# last, which the rules do not read:
#   down, up        the group's job took the member down, and its closing check passed;
#   boot ID, halt   the machine booted with that boot ID, and shut down in order: a power cut writes nothing;
#   by-trial X      the trial did X to the machine: kill, shutdown, start, copy NAME, restore NAME, and others.
# The rules:
#   - no member goes down while another is down;
#   - no machine shuts down by itself unless it is down, as when the agent reboots it;
#   - the trial starts only a machine that it stopped, or that shut down in order;
#   - each boot has a boot ID of its own;
#   - a member restored from a copy of its disk that was taken while it was down is down again, until its closing check
#     passes.
# With -v end=1 nobody may be down at the end either. Exits 1 at the first line that breaks a rule.
function broke(why) {
	printf "line %d of the witness, \"%s\": %s\n", NR, $0, why
	bad = 1
	exit 1
}
function goes_down(m) {
	if (!down[m]) since[m] = NR
	down[m] = 1
}
NF < 2 { broke("what is this?") }
$2 == "down" {
	for (o in down)
		if (o != $1 && down[o]) broke($1 " went down while " o " was down, since line " since[o])
	goes_down($1)
	next
}
$2 == "up" { down[$1] = 0; next }
$2 == "boot" {
	if ($3 in booted) broke("the boot ID of line " booted[$3] " again: each boot must have one of its own")
	booted[$3] = NR
	asked[$1] = off[$1] = 0
	next
}
$2 == "halt" {
	if (!asked[$1] && !down[$1]) broke($1 " shut down while it was not down, and the trial did not shut it down")
	asked[$1] = 0
	off[$1] = 1
	next
}
$2 != "by-trial" { broke("what is this?") }
$3 == "shutdown" { asked[$1] = off[$1] = 1; next }
$3 == "kill" { off[$1] = 1; next }
$3 == "start" {
	if (!off[$1]) broke($1 " stopped without a shutdown in order, and the trial did not stop it")
	next
}
$3 == "copy" { was[$4] = down[$1]; next }
$3 == "restore" {
	if (was[$4]) goes_down($1)
	next
}
{ next }
END {
	if (bad) exit 1
	if (end)
		for (o in down)
			if (down[o]) {
				printf "%s is still down at the end, since line %d of the witness\n", o, since[o]
				exit 1
			}
}
