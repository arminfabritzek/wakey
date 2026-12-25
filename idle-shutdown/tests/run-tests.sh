#!/usr/bin/env bash
# Plain-bash tests for wod-idle-check, wod-stay-awake, install.sh and
# uninstall.sh. No dependencies beyond bash and coreutils.
#
# Every external command the scripts use (curl, loginctl, nvidia-smi, ss,
# systemctl) is a mock from tests/mocks. PATH contains only the mocks and symlinks to
# a fixed list of harmless coreutils, so the real systemctl cannot be
# reached even on a machine that has one.

set -u

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SRC=$(cd "$HERE/.." && pwd)
MOCKS="$HERE/mocks"

TMP=$(mktemp -d "${TMPDIR:-/tmp}/wakey-tests.XXXXXX")
trap 'rm -rf "$TMP"' EXIT

# ---------- sandbox PATH ----------

SANDBOX_BIN="$TMP/bin"
mkdir -p "$SANDBOX_BIN"
for tool in bash cat cut date dirname grep id install mkdir mv rm tr chmod; do
	real=$(type -P "$tool") || {
		echo "required tool missing: $tool" >&2
		exit 1
	}
	ln -s "$real" "$SANDBOX_BIN/$tool"
done
NO_GPU_MOCKS="$TMP/mocks-without-nvidia-smi"
mkdir -p "$NO_GPU_MOCKS"
for m in curl loginctl ss systemctl; do ln -s "$MOCKS/$m" "$NO_GPU_MOCKS/$m"; done
NO_LOGINCTL_MOCKS="$TMP/mocks-without-loginctl"
mkdir -p "$NO_LOGINCTL_MOCKS"
for m in curl nvidia-smi ss systemctl; do ln -s "$MOCKS/$m" "$NO_LOGINCTL_MOCKS/$m"; done

SANDBOX_PATH="$MOCKS:$SANDBOX_BIN"
if [ "$(PATH=$SANDBOX_PATH type -P systemctl)" != "$MOCKS/systemctl" ]; then
	echo "refusing to run: systemctl in the sandbox PATH is not the mock" >&2
	exit 1
fi

# ---------- tiny test framework ----------

PASS=0
FAIL=0
CURRENT=""
OUT=""
RC=0

fail() {
	FAIL=$((FAIL + 1))
	printf 'FAIL: %s: %s\n' "$CURRENT" "$*"
	if [ -n "$OUT" ]; then printf '      output: %s\n' "$OUT" | head -20; fi
}

assert_rc() { [ "$RC" -eq "$1" ] || fail "exit code $RC, want $1"; }
assert_out() { case $OUT in *"$1"*) ;; *) fail "output lacks '$1'" ;; esac; }
assert_not_out() { case $OUT in *"$1"*) fail "output contains '$1'" ;; *) ;; esac; }
assert_counter() {
	local got
	got=$(cat "$STATE/idle-count" 2>/dev/null || echo missing)
	[ "$got" = "$1" ] || fail "counter $got, want $1"
}
assert_no_systemctl() { [ ! -s "$CALLS" ] || fail "systemctl was called: $(cat "$CALLS")"; }
assert_systemctl() {
	local got
	got=$(cat "$CALLS" 2>/dev/null)
	[ "$got" = "$1" ] || fail "systemctl calls '$got', want '$1'"
}

# setup: a fresh, idle-looking world for each test.
setup() {
	CURRENT=$1
	local d="$TMP/case-$PASS-$FAIL-$RANDOM"
	mkdir -p "$d/etc" "$d/run"
	CONF="$d/etc/idle.conf"
	FLAG="$d/etc/stay-awake"
	STATE="$d/run/wakey"
	CALLS="$d/systemctl-calls"
	: >"$CALLS"
	echo "3600.42 7000.00" >"$d/uptime"
	UPTIME="$d/uptime"
	cp "$SRC/idle.conf" "$CONF"
	PROC_STAT="$d/stat"
	CPU_LOAD=0 # percent of one core between two checks
	CPU_BUSY=100000
	CPU_IDLE=9000000
	mkdir -p "$STATE"
	echo "$CPU_BUSY $((CPU_BUSY + CPU_IDLE))" >"$STATE/cpu-sample"
	TEST_PATH=$SANDBOX_PATH
	export MOCK_OLLAMA_PS='{"models":[]}'
	export MOCK_GPU_UTIL='0\n'
	export MOCK_GPU_APPS=''
	export MOCK_SS=''
	export MOCK_CURL_FAIL=0 MOCK_NVSMI_FAIL=0
	export MOCK_SESSIONS='' MOCK_LOGINCTL_FAIL=0 MOCK_SESSION_FAIL='' MOCK_SESSION_GONE=''
	export MOCK_CALLS="$CALLS"
	OUT=""
	RC=0
}

conf() { # conf KEY VALUE: replace or append a setting
	local tmp="$CONF.tmp"
	grep -v "^$1=" "$CONF" >"$tmp" || true
	printf '%s=%s\n' "$1" "$2" >>"$tmp"
	mv "$tmp" "$CONF"
}

# advance_cpu: 5 minutes pass on a 4-core machine (100 ticks per second and
# core) with CPU_LOAD percent of one core busy, half of it as "nice" time.
advance_cpu() {
	local busy=$((300 * CPU_LOAD)) nice
	CPU_BUSY=$((CPU_BUSY + busy))
	CPU_IDLE=$((CPU_IDLE + 4 * 30000 - busy))
	nice=$((CPU_BUSY / 2))
	{
		echo "cpu  $((CPU_BUSY - nice)) $nice 0 $((CPU_IDLE - 500)) 500 0 0 0 0 0"
		for _ in 0 1 2 3; do echo "cpu$_ 1 1 1 1 1 1 1 0 0 0"; done
		echo "intr 12345 0 0"
	} >"$PROC_STAT"
}

run_check() {
	advance_cpu
	run_check_same_stat
}

run_check_same_stat() {
	OUT=$(env -i PATH="$TEST_PATH" HOME="$TMP" \
		WAKEY_IDLE_CONF="$CONF" WAKEY_STAY_AWAKE_FLAG="$FLAG" \
		WAKEY_STATE_DIR="$STATE" WAKEY_UPTIME_FILE="$UPTIME" \
		MOCK_OLLAMA_PS="$MOCK_OLLAMA_PS" MOCK_GPU_UTIL="$MOCK_GPU_UTIL" \
		MOCK_GPU_APPS="$MOCK_GPU_APPS" MOCK_SS="$MOCK_SS" \
		MOCK_CURL_FAIL="$MOCK_CURL_FAIL" MOCK_NVSMI_FAIL="$MOCK_NVSMI_FAIL" \
		WAKEY_PROC_STAT="$PROC_STAT" MOCK_SESSIONS="$MOCK_SESSIONS" \
		MOCK_LOGINCTL_FAIL="$MOCK_LOGINCTL_FAIL" \
		MOCK_SESSION_FAIL="$MOCK_SESSION_FAIL" MOCK_SESSION_GONE="$MOCK_SESSION_GONE" \
		MOCK_CALLS="$CALLS" ${JOURNAL_STREAM:+JOURNAL_STREAM=$JOURNAL_STREAM} \
		bash "$SRC/wod-idle-check" 2>&1)
	RC=$?
}

done_test() {
	local before=$1
	if [ "$FAIL" -eq "$before" ]; then
		PASS=$((PASS + 1))
		printf 'ok:   %s\n' "$CURRENT"
	fi
}

t() { # t "name" function
	local before=$FAIL
	setup "$1"
	"$2"
	done_test "$before"
}

# ---------- wod-idle-check: idle path ----------

test_idle_increments_counter() {
	run_check
	assert_rc 0
	assert_out "idle (1/6)"
	assert_counter 1
	run_check
	assert_out "idle (2/6)"
	assert_counter 2
	assert_no_systemctl
}

test_dry_run_never_acts() {
	for _ in 1 2 3 4 5 6; do run_check; done
	assert_rc 0
	assert_out "DRY_RUN: idle for 6 consecutive checks, would run 'systemctl poweroff'"
	assert_counter 0
	assert_no_systemctl
}

test_poweroff_when_enabled() {
	conf DRY_RUN 0
	conf IDLE_CHECKS 2
	run_check
	assert_no_systemctl
	run_check
	assert_rc 0
	assert_out "running 'systemctl poweroff'"
	assert_systemctl "poweroff"
	assert_counter 0
}

test_suspend_action() {
	conf DRY_RUN 0
	conf IDLE_CHECKS 1
	conf ACTION suspend
	run_check
	assert_systemctl "suspend"
	assert_counter 0
}

test_corrupt_counter_starts_over() {
	mkdir -p "$STATE"
	echo "garbage" >"$STATE/idle-count"
	run_check
	assert_out "idle (1/6)"
	assert_counter 1
}

test_odd_counter_values_start_over() {
	local v
	for v in 08 99999999999999999999 -3; do
		setup "$CURRENT ($v)"
		mkdir -p "$STATE"
		echo "$v" >"$STATE/idle-count"
		conf DRY_RUN 0
		conf IDLE_CHECKS 3
		run_check
		assert_rc 0
		assert_out "idle (1/3)"
		assert_no_systemctl
	done
}

# ---------- wod-idle-check: each condition keeps it awake ----------

prime_counter() {
	mkdir -p "$STATE"
	echo 5 >"$STATE/idle-count"
}

test_loaded_model_keeps_awake() {
	prime_counter
	conf DRY_RUN 0
	export MOCK_OLLAMA_PS='{"models":[{"name":"llama3:8b","model":"llama3:8b","size":5137025024}]}'
	run_check
	assert_rc 0
	assert_out "not idle: Ollama has loaded models: llama3:8b"
	assert_counter 0
	assert_no_systemctl
}

test_pretty_printed_empty_ps_is_idle() {
	export MOCK_OLLAMA_PS='{
  "models": [ ]
}'
	run_check
	assert_out "idle (1/6)"
}

test_ollama_unreachable_is_not_idle() {
	prime_counter
	conf DRY_RUN 0
	export MOCK_CURL_FAIL=1
	run_check
	assert_rc 0
	assert_out "check failed, treating as NOT idle: Ollama not reachable"
	assert_counter 0
	assert_no_systemctl
}

test_ollama_garbage_is_not_idle() {
	prime_counter
	export MOCK_OLLAMA_PS='<html>502 Bad Gateway</html>'
	run_check
	assert_out "unexpected response"
	assert_counter 0
}

test_ssh_session_keeps_awake() {
	prime_counter
	export MOCK_SS='0      0      192.0.2.20:22      192.0.2.10:51234\n'
	run_check
	assert_out "not idle: established connection on port 22 from 192.0.2.10:51234"
	assert_counter 0
}

test_nomachine_ipv6_with_state_column_keeps_awake() {
	export MOCK_SS='ESTAB 0 0 [::ffff:192.0.2.20]:4000 [::ffff:192.0.2.10]:40000\n'
	run_check
	assert_out "established connection on port 4000"
}

test_outbound_ssh_does_not_keep_awake() {
	# Local port is ephemeral, the remote port is 22: that is an outbound
	# connection from this machine and must not count.
	export MOCK_SS='0 0 192.0.2.20:51234 192.0.2.30:22\n0 0 127.0.0.1:11434 127.0.0.1:40404\n'
	run_check
	assert_out "idle (1/6)"
}

test_empty_keepawake_ports_ignores_ss() {
	conf KEEPAWAKE_PORTS '""'
	export MOCK_SS='0 0 192.0.2.20:22 192.0.2.10:51234\n'
	run_check
	assert_out "idle (1/6)"
}

test_gpu_busy_keeps_awake() {
	prime_counter
	export MOCK_GPU_UTIL='37\n'
	run_check
	assert_out "not idle: GPU 0 utilisation 37% is not below GPU_UTIL_MAX=5%"
	assert_counter 0
}

test_gpu_threshold_is_exclusive() {
	export MOCK_GPU_UTIL='5\n'
	run_check
	assert_out "not idle: GPU 0 utilisation 5%"
	setup "$CURRENT (4%)"
	export MOCK_GPU_UTIL='4\n'
	run_check
	assert_out "idle (1/6)"
}

test_second_gpu_busy_keeps_awake() {
	export MOCK_GPU_UTIL='0\n 12\n'
	run_check
	assert_out "GPU 1 utilisation 12%"
}

test_gpu_huge_utilisation_is_not_idle() {
	export MOCK_GPU_UTIL='99999999999999999999\n'
	run_check
	assert_out "check failed, treating as NOT idle: GPU 0 utilisation is '99999999999999999999'"
	assert_counter 0
}

test_gpu_na_is_not_idle() {
	prime_counter
	export MOCK_GPU_UTIL='[N/A]\n'
	run_check
	assert_out "check failed, treating as NOT idle: GPU 0 utilisation is '[N/A]'"
	assert_counter 0
}

test_gpu_compute_process_keeps_awake() {
	prime_counter
	export MOCK_GPU_APPS='4242, /usr/local/bin/ollama\n'
	run_check
	assert_out "not idle: GPU compute process running: 4242, /usr/local/bin/ollama"
	assert_counter 0
}

test_nvidia_smi_missing_is_not_idle() {
	prime_counter
	TEST_PATH="$NO_GPU_MOCKS:$SANDBOX_BIN"
	run_check
	assert_out "check failed, treating as NOT idle: 'nvidia-smi' not found"
	assert_counter 0
}

test_nvidia_smi_failure_is_not_idle() {
	export MOCK_NVSMI_FAIL=1
	run_check
	assert_out "nvidia-smi failed: NVIDIA-SMI has failed"
	assert_counter 0
}

test_stay_awake_flag_keeps_awake() {
	prime_counter
	conf DRY_RUN 0
	conf IDLE_CHECKS 1
	touch "$FLAG"
	run_check
	assert_out "not idle: stay-awake flag"
	assert_counter 0
	assert_no_systemctl
}

test_low_uptime_keeps_awake() {
	echo "300.10 100.00" >"$UPTIME"
	run_check
	assert_out "not idle: uptime 5 min is below MIN_UPTIME_MIN=10"
}

test_unreadable_uptime_is_not_idle() {
	UPTIME="$TMP/does-not-exist"
	run_check
	assert_out "cannot read"
}

# ---------- wod-idle-check: logged-in sessions ----------

# expect_awake SESSIONS TEXT: with these sessions the machine must stay on.
expect_awake() {
	prime_counter
	conf DRY_RUN 0
	conf IDLE_CHECKS 1
	export MOCK_SESSIONS="$1"
	run_check
	assert_rc 0
	assert_out "$2"
	assert_counter 0
	assert_no_systemctl
}

# expect_idle SESSIONS: these sessions must not keep the machine on.
expect_idle() {
	export MOCK_SESSIONS="$1"
	run_check
	assert_rc 0
	assert_out "idle (1/6)"
	assert_not_out "not idle"
	assert_not_out "check failed"
}

test_desktop_without_connection_keeps_awake() {
	# As on 2026-12-25: NoMachine window closed, no connection, no load.
	expect_awake '4 user active gdm-password x11 alice' \
		"not idle: logged-in session: 4 (user alice, gdm-password, x11, active)"
}

test_wayland_or_inactive_desktop_keeps_awake() {
	expect_awake '4 user online gdm-password wayland alice' "logged-in session: 4 "
	setup "$CURRENT (autologin)"
	expect_awake '2 user active gdm-autologin x11 alice' "logged-in session: 2 "
}

test_ssh_login_session_keeps_awake() {
	expect_awake '8 user active sshd tty alice' \
		"not idle: logged-in session: 8 (user alice, sshd, tty, active)"
}

test_session_starting_up_keeps_awake() {
	expect_awake '8 user opening sshd tty alice' "logged-in session: 8 "
}

test_login_screen_is_idle() {
	expect_idle 'c1 greeter active gdm-launch-environment x11 gdm'
}

test_cron_and_background_sessions_are_idle() {
	expect_idle '3 background active cron unspecified alice\n5 background-light active - unspecified bob\n6 manager active systemd-user unspecified alice'
}

test_closing_session_is_idle() {
	expect_idle '35 user closing sshd tty alice\n36 user closing gdm-password x11 alice'
}

test_nomachine_helper_session_is_idle() {
	expect_idle 'c2 user active nx tty alice'
}

test_nomachine_virtual_desktop_keeps_awake() {
	expect_awake 'c2 user active nx x11 alice' "logged-in session: c2 "
}

test_all_user_sessions_are_listed() {
	expect_awake 'c1 greeter online gdm-launch-environment x11 gdm\n4 user active gdm-password x11 alice\n7 user closing sshd tty alice\n8 user active sshd tty bob' \
		"logged-in session: 4 (user alice, gdm-password, x11, active), 8 (user bob, sshd, tty, active)"
}

test_logout_makes_it_idle_again() {
	export MOCK_SESSIONS='4 user active gdm-password x11 alice'
	run_check
	assert_out "not idle: logged-in session"
	export MOCK_SESSIONS='c3 greeter active gdm-launch-environment x11 gdm'
	run_check
	assert_out "idle (1/6)"
}

test_session_without_user_service_or_class_is_not_idle() {
	expect_awake '4 user active - tty alice' "4 (user alice, unknown service, tty, active)"
	setup "$CURRENT (class)"
	expect_awake '4 - active x tty alice' "check failed, treating as NOT idle: session 4 has unexpected class ''"
	setup "$CURRENT (new class)"
	expect_awake '4 novel active x tty alice' "session 4 has unexpected class 'novel'"
	setup "$CURRENT (state)"
	expect_awake '4 user novel x tty alice' "session 4 has unexpected state 'novel'"
}

test_logind_failure_is_not_idle() {
	export MOCK_LOGINCTL_FAIL=1
	expect_awake '' "check failed, treating as NOT idle: 'loginctl list-sessions' failed: Failed to connect to bus"
}

test_loginctl_missing_is_not_idle() {
	TEST_PATH="$NO_LOGINCTL_MOCKS:$SANDBOX_BIN"
	expect_awake '' "check failed, treating as NOT idle: 'loginctl' not found"
}

test_unreadable_session_is_not_idle() {
	export MOCK_SESSION_FAIL=9
	expect_awake '9 user active sshd tty alice' "check failed, treating as NOT idle: 'loginctl show-session 9' failed"
}

test_session_that_just_ended_is_skipped() {
	export MOCK_SESSION_GONE=9
	expect_idle '9 user active sshd tty alice'
}

# ---------- wod-idle-check: CPU load ----------

test_cpu_job_without_connection_keeps_awake() {
	prime_counter
	conf DRY_RUN 0
	conf IDLE_CHECKS 1
	CPU_LOAD=100 # one core, e.g. a single detached test process
	run_check
	assert_rc 0
	assert_out "not idle: CPU load 100% of one core since the previous check is not below CPU_BUSY_MAX=50%"
	assert_counter 0
	assert_no_systemctl
	CPU_LOAD=0 # job finished
	run_check
	assert_out "running 'systemctl poweroff'"
}

test_cpu_load_of_closed_ssh_session_keeps_awake() {
	export MOCK_SESSIONS='35 user closing sshd tty alice'
	CPU_LOAD=400
	run_check
	assert_out "not idle: CPU load 400% of one core"
	assert_not_out "logged-in session"
}

test_cpu_threshold_is_exclusive_and_configurable() {
	CPU_LOAD=50
	run_check
	assert_out "not idle: CPU load 50%"
	CPU_LOAD=49
	run_check
	assert_out "idle (1/6), CPU load 49% of one core"
	conf CPU_BUSY_MAX 200
	CPU_LOAD=199
	run_check
	assert_out "idle (2/6), CPU load 199% of one core"
	CPU_LOAD=200
	run_check
	assert_out "not idle: CPU load 200%"
}

test_first_cpu_sample_is_not_idle() {
	prime_counter
	rm -f "$STATE/cpu-sample"
	run_check
	assert_rc 0
	assert_out "check failed, treating as NOT idle: no earlier CPU sample"
	assert_counter 0
	run_check
	assert_out "idle (1/6)"
}

test_cpu_sample_is_renewed_while_kept_awake() {
	# The load must be measured since the last check, not since the last
	# idle one: 5 busy minutes under the flag must not count afterwards.
	touch "$FLAG"
	CPU_LOAD=400
	run_check
	rm -f "$FLAG"
	CPU_LOAD=0
	run_check
	assert_out "idle (1/6), CPU load 0%"
}

test_bad_cpu_counters_are_not_idle() {
	prime_counter
	run_check
	run_check_same_stat
	assert_out "check failed, treating as NOT idle: CPU counters did not advance"
	assert_counter 0
	echo "99999999999 999999999999" >"$STATE/cpu-sample"
	run_check
	assert_out "CPU counters did not advance"
	echo "garbage" >"$STATE/cpu-sample"
	run_check
	assert_out "no earlier CPU sample"
	echo "cpu  1 2 x 4 5 6 7 8 0 0" >"$PROC_STAT"
	run_check_same_stat
	assert_out "check failed, treating as NOT idle: unexpected content in $PROC_STAT"
	echo "intr 1" >"$PROC_STAT"
	run_check_same_stat
	assert_out "cannot read CPU counters from $PROC_STAT"
	rm -f "$PROC_STAT"
	run_check_same_stat
	assert_out "cannot read CPU counters from $PROC_STAT"
	assert_counter 0
}

# ---------- wod-idle-check: log and configuration ----------

test_every_reason_is_logged() {
	touch "$FLAG"
	export MOCK_SESSIONS='4 user active gdm-password x11 alice'
	CPU_LOAD=300
	run_check
	assert_out "not idle: stay-awake flag"
	assert_out "not idle: logged-in session: 4 "
	assert_out "not idle: CPU load 300%"
}

test_old_config_without_cpu_setting_works() {
	conf CPU_BUSY_MAX 1
	grep -v '^CPU_BUSY_MAX=' "$CONF" >"$CONF.old"
	mv "$CONF.old" "$CONF"
	CPU_LOAD=49
	run_check
	assert_rc 0
	assert_out "idle (1/6)"
	assert_not_out "unknown setting"
	CPU_LOAD=50
	run_check
	assert_out "not below CPU_BUSY_MAX=50%"
}

test_invalid_config_never_acts() {
	prime_counter
	conf DRY_RUN 0
	conf IDLE_CHECKS abc
	run_check
	assert_rc 1
	assert_out "IDLE_CHECKS must be a positive integer"
	assert_out "treating machine as NOT idle"
	assert_counter 0
	assert_no_systemctl
}

test_unknown_action_rejected() {
	conf DRY_RUN 0
	conf IDLE_CHECKS 1
	conf ACTION reboot
	run_check
	assert_rc 1
	assert_out "ACTION must be 'poweroff' or 'suspend'"
	assert_no_systemctl
}

test_huge_or_octal_numbers_never_act() {
	# Values that overflow or look octal must be rejected, not slip past
	# a failing numeric comparison.
	local kv
	for kv in IDLE_CHECKS=99999999999999999999 GPU_UTIL_MAX=99999999999999999999 \
		MIN_UPTIME_MIN=99999999999999999999 MIN_UPTIME_MIN=08 IDLE_CHECKS=010 \
		CPU_BUSY_MAX=99999999999999999999 CPU_BUSY_MAX=050 CPU_BUSY_MAX=0 CPU_BUSY_MAX=x \
		KEEPAWAKE_PORTS=99999999999999999999; do
		setup "$CURRENT ($kv)"
		conf DRY_RUN 0
		conf IDLE_CHECKS 1
		conf "${kv%%=*}" "${kv#*=}"
		run_check # in an otherwise idle world
		assert_rc 1
		assert_out "treating machine as NOT idle"
		assert_no_systemctl
	done
}

test_trailing_comment_is_invalid_not_ignored() {
	conf IDLE_CHECKS '6 # half an hour'
	run_check
	assert_rc 1
	assert_out "IDLE_CHECKS must be a positive integer"
}

test_dry_run_other_values_stay_dry() {
	local v
	for v in yes no false '' ' 0'; do
		setup "$CURRENT ($v)"
		conf DRY_RUN "$v"
		conf IDLE_CHECKS 1
		run_check
		assert_no_systemctl
		assert_out "DRY_RUN: idle for 1 consecutive checks"
	done
}

test_missing_config_uses_safe_defaults() {
	rm -f "$CONF"
	echo "99999 1" >"$UPTIME"
	run_check
	assert_rc 0
	assert_out "not found, using built-in defaults (DRY_RUN=1)"
	assert_out "idle (1/6)"
}

test_config_quotes_crlf_and_unknown_keys() {
	printf 'IDLE_CHECKS="2"\r\n# comment\r\n  KEEPAWAKE_PORTS='"'"'22 8022'"'"'\r\nFOO=bar\r\nDRY_RUN=0\r\n' >"$CONF"
	export MOCK_SS='0 0 192.0.2.20:8022 192.0.2.10:5000\n'
	run_check
	assert_out "unknown setting FOO ignored"
	assert_out "established connection on port 8022"
}

test_config_is_never_executed() {
	local marker="$TMP/pwned-$RANDOM"
	{
		echo "DRY_RUN=\$(touch $marker)"
		echo "touch $marker"
		echo "IDLE_CHECKS=\`touch $marker\`"
	} >"$CONF"
	run_check
	[ ! -e "$marker" ] || fail "config content was executed"
	assert_no_systemctl
}

test_journald_priority_prefix() {
	JOURNAL_STREAM="8:12345"
	run_check
	JOURNAL_STREAM=""
	assert_out "<6>idle (1/6)"
}

test_unwritable_state_dir_is_reported() {
	local ro="$TMP/readonly-$RANDOM"
	mkdir -p "$ro"
	chmod 0555 "$ro"
	STATE="$ro/wakey"
	if [ "$(id -u)" -eq 0 ]; then
		return 0 # root ignores permissions; nothing to test
	fi
	run_check
	assert_rc 1
	assert_out "cannot write"
	chmod 0755 "$ro"
}

# ---------- wod-stay-awake ----------

run_stay() {
	OUT=$(env -i PATH="$SANDBOX_PATH" WAKEY_STAY_AWAKE_FLAG="$FLAG" USER=tester \
		bash "$SRC/wod-stay-awake" "$@" 2>&1)
	RC=$?
}

test_stay_awake_cycle() {
	run_stay status
	assert_rc 0
	assert_out "stay-awake: off"
	run_stay on
	assert_rc 0
	[ -e "$FLAG" ] || fail "flag not created"
	run_stay on # idempotent
	assert_rc 0
	run_stay status
	assert_out "stay-awake: on (set by tester at"
	run_stay off
	assert_rc 0
	[ ! -e "$FLAG" ] || fail "flag not removed"
	run_stay off # idempotent
	assert_rc 0
	assert_out "stay-awake: off"
}

test_stay_awake_usage() {
	run_stay
	assert_rc 2
	assert_out "usage:"
	run_stay maybe
	assert_rc 2
	run_stay on off
	assert_rc 2
}

test_stay_awake_without_permission() {
	[ "$(id -u)" -ne 0 ] || return 0
	local ro="$TMP/ro-etc-$RANDOM"
	mkdir -p "$ro"
	chmod 0555 "$ro"
	FLAG="$ro/stay-awake"
	run_stay on
	assert_rc 1
	assert_out "try: sudo wod-stay-awake on"
	chmod 0755 "$ro"
}

# ---------- install.sh / uninstall.sh ----------

run_installer() { # run_installer script [args]
	local script=$1
	shift
	OUT=$(env -i PATH="$SANDBOX_PATH" DESTDIR="$DEST" MOCK_CALLS="$CALLS" \
		bash "$SRC/$script" "$@" 2>&1)
	RC=$?
}

test_install_is_idempotent_and_keeps_config() {
	DEST="$TMP/root-$RANDOM"
	run_installer install.sh
	assert_rc 0
	assert_out "install $DEST/usr/local/bin/wod-idle-check"
	local f
	for f in usr/local/bin/wod-idle-check usr/local/bin/wod-stay-awake \
		etc/wakey/idle.conf etc/systemd/system/wod-idle.service etc/systemd/system/wod-idle.timer; do
		[ -f "$DEST/$f" ] || fail "missing $f"
	done
	[ -x "$DEST/usr/local/bin/wod-idle-check" ] || fail "wod-idle-check not executable"

	echo "IDLE_CHECKS=12" >"$DEST/etc/wakey/idle.conf"
	run_installer install.sh
	assert_rc 0
	assert_out "keep existing"
	[ "$(cat "$DEST/etc/wakey/idle.conf")" = "IDLE_CHECKS=12" ] || fail "existing config overwritten"
	assert_no_systemctl
}

test_uninstall_is_idempotent() {
	DEST="$TMP/root-$RANDOM"
	run_installer install.sh
	mkdir -p "$DEST/run/wakey"
	echo 3 >"$DEST/run/wakey/idle-count"
	run_installer uninstall.sh
	assert_rc 0
	assert_out "remove $DEST/usr/local/bin/wod-idle-check"
	[ ! -e "$DEST/usr/local/bin/wod-idle-check" ] || fail "script left behind"
	[ ! -e "$DEST/etc/systemd/system/wod-idle.timer" ] || fail "timer left behind"
	[ ! -e "$DEST/run/wakey" ] || fail "state left behind"
	[ -f "$DEST/etc/wakey/idle.conf" ] || fail "config removed without --purge"

	run_installer uninstall.sh
	assert_rc 0
	assert_out "already absent"

	run_installer uninstall.sh --purge
	assert_rc 0
	[ ! -e "$DEST/etc/wakey" ] || fail "--purge left /etc/wakey"

	run_installer uninstall.sh --bogus
	assert_rc 2
	assert_no_systemctl
}

test_installers_require_root() {
	[ "$(id -u)" -ne 0 ] || return 0
	local s
	for s in install.sh uninstall.sh; do
		OUT=$(env -i PATH="$SANDBOX_PATH" MOCK_CALLS="$CALLS" bash "$SRC/$s" 2>&1)
		RC=$?
		assert_rc 1
		assert_out "must run as root"
	done
	assert_no_systemctl
}

# ---------- run ----------

for fn in $(declare -F | cut -d' ' -f3 | grep '^test_'); do
	t "${fn#test_}" "$fn"
done

echo
echo "$PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
