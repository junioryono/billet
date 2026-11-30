#!/bin/sh
# The runner's job-started hook on a tier that may be attached to: it says in the job's log how to
# open a terminal in this job's VM, then runs whatever hook this one stands in front of.
#
# THE RUNNER RUNS IT BEFORE THE JOB'S FIRST STEP, and what it prints is in the job's log. A runner
# is named after its lease (billet-<lease>). Nothing here may fail the job; the hook it stands in
# front of may, as it could before, so that one's status is the answer.
lease=${RUNNER_NAME#billet-}
if [ -n "$lease" ]; then
	printf '%s\n' "billet: to open a terminal in this job's VM, run on the control plane: billet jobs attach $lease"
	# THE TRIGGERING USER'S WAY IN, on a tier that lets them (#744): the command, and the
	# gateway's host key to check the one their client is shown against. An IPv6 host is NOT
	# bracketed: -p carries the port, and OpenSSH keeps brackets in user@[host] as part of the
	# name it resolves (OpenSSH 10.5, 2026-11-30).
	if [ -n "${BILLET_ATTACH_SSH_HOST:-}" ] && [ -n "${BILLET_ATTACH_SSH_PORT:-}" ] && [ -n "${BILLET_ATTACH_SSH_HOST_KEY:-}" ]; then
		printf '%s\n' "billet: the user who triggered this run can open a terminal here with a key on their GitHub account: ssh -p $BILLET_ATTACH_SSH_PORT $lease@$BILLET_ATTACH_SSH_HOST"
		printf '%s\n' "billet: the gateway's host key is $BILLET_ATTACH_SSH_HOST_KEY"
	fi
	if [ -n "${BILLET_ATTACH_HOLD:-}" ]; then
		printf '%s\n' "billet: if this job fails, its VM is kept for up to $BILLET_ATTACH_HOLD, or until a session's shell has exited and the last session has closed"
	fi
fi
if [ -n "${BILLET_JOB_STARTED_NEXT:-}" ]; then
	exec "$BILLET_JOB_STARTED_NEXT"
fi
exit 0
