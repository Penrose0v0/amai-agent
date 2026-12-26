#!/bin/sh
# Watches a running `amai-agent serve` for days: memory, CPU, disk, leftover
# processes, restarts, whether every job ran once and on time, failures of the
# backends, and whether Amai can be reached. It only reads, and it neither keeps
# nor shows prompts, answers, job names or error texts.
#
#   scripts/observe.sh start     sample every 5 minutes from now on (launchd, macOS)
#   scripts/observe.sh report    summarise what was seen so far
#   scripts/observe.sh stop      stop sampling; the samples are kept
#
# AMAI_AGENT_HOME selects the data root (default ~/.amai-agent). Samples are in
# run/observe.csv there, which is not part of backups.
set -eu
root=${AMAI_AGENT_HOME:-$HOME/.amai-agent}
root=$(cd "$root" && pwd -P)
csv=$root/run/observe.csv
db=$root/state/agent.db
label=com.amai.agent.observe.$(printf %s "$root" | cksum | cut -d' ' -f1)
plist=$HOME/Library/LaunchAgents/$label.plist
every=300

# Not -readonly: SQLite then cannot open the database while serve is stopped.
sql() { sqlite3 -cmd '.timeout 5000' -cmd 'PRAGMA query_only=1' "$db" "$1"; }

sample() {
	[ -f "$csv" ] || echo "time,boot,pid,rss_kb,cpu_s,all_processes,all_rss_kb,disk_kb,runs,amai" >"$csv"
	boot=$(sysctl -n kern.boottime | sed 's/.* sec = \([0-9]*\).*/\1/')
	pid=$(lsof -t "$root/run/serve.lock" 2>/dev/null | head -1 || true)
	rss=0 cpu=0
	if [ -n "$pid" ]; then
		set -- $(ps -o rss=,time= -p "$pid")
		rss=${1:-0} cpu=$(echo "${2:-0}" | awk -F: '{s=0; for(i=1;i<=NF;i++) s=s*60+$i; print s}')
	fi
	# Everything started from this data root, such as backends that should have ended.
	all=$(ps -axo pid=,rss=,command= | awk -v root="$root/" -v serve="${pid:-0}" \
		'$1==serve || index($0,root) && !/awk|observe.sh/ {n++; s+=$2} END {print n+0 "," s+0}')
	disk=$(du -sk "$root" | cut -f1)
	# 1: Amai answered, 0: configured but out of reach, empty: not configured.
	amai=
	if [ -n "$pid" ]; then
		amai=$("$(ps -o comm= -p "$pid")" --home "$root" doctor 2>/dev/null | awk '$2=="amai" {print ($1=="✓") ? 1 : 0}' || true)
	fi
	echo "$(date +%s),$boot,${pid:-0},$rss,$cpu,$all,$disk,$(sql 'SELECT COUNT(*) FROM job_runs'),$amai" >>"$csv"
}

start() {
	mkdir -p "$(dirname "$plist")"
	script=$(cd "$(dirname "$0")" && pwd -P)/$(basename "$0")
	cat >"$plist" <<-EOF
		<?xml version="1.0" encoding="UTF-8"?>
		<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
		<plist version="1.0"><dict>
		<key>Label</key><string>$label</string>
		<key>ProgramArguments</key><array><string>/bin/sh</string><string>$script</string><string>sample</string></array>
		<key>EnvironmentVariables</key><dict><key>AMAI_AGENT_HOME</key><string>$root</string></dict>
		<key>StartInterval</key><integer>$every</integer>
		<key>RunAtLoad</key><true/>
		</dict></plist>
	EOF
	launchctl bootstrap "gui/$(id -u)" "$plist"
	echo "sampling every $every s into $csv"
}

report() {
	awk -F, -v every=$every '
		function day(t) { return t / 86400 }
		BEGIN { reach = 1 }
		NR == 1 { next }
		!n { first = $1; disk0 = $8 }
		n && $1 - last > 2 * every { gaps++; gap += $1 - last }
		n && $2 - boot > 60 { boots++ }            # the boot time drifts by a second or so
		$3 && pid && $3 != pid { restarts++ }
		!$3 { down++ }
		$3 { if ($3 == pid && $5 >= cpu) used += $5 - cpu; pid = $3; cpu = $5
		     up++; rss += $4; if ($4 > max) max = $4; v[up] = $4 }
		$6 > 1 { others++ }
		$10 != "" { asked++; if (!$10) { away++; if (reach != 0) losses++ } reach = $10 }
		{ n++; last = $1; boot = $2; disk = $8 }
		END {
			if (n < 2) { print "not enough samples yet"; exit }
			q = int(up / 4); for (i = 1; i <= q; i++) { a += v[i]; b += v[up - q + i] }
			printf "observed          %.1f days, %d samples\n", day(last - first), n
			printf "not sampled       %d gaps, %.1f hours (asleep or switched off)\n", gaps, gap / 3600
			printf "restarts          %d of the machine, %d of serve; serve absent in %d samples\n", boots, restarts, down
			if (up) printf "memory of serve   mean %.1f MB, max %.1f MB", rss / up / 1024, max / 1024
			if (q) printf "; first quarter %.1f MB, last quarter %.1f MB", a / q / 1024, b / q / 1024
			printf "\ncpu of serve      %.2f s per hour\n", used / ((last - first) / 3600)
			printf "disk              %.1f MB, %+.2f MB per day\n", disk / 1024, (disk - disk0) / 1024 / day(last - first)
			printf "backends running  in %d samples\n", others
			if (asked) printf "amai              out of reach in %d of %d samples, lost %d times\n", away, asked, losses
		}' "$csv"
	log=$root/run/serve.log
	if [ -f "$log" ]; then # a clean stop leaves a line, a crash or a power cut does not
		awk '/msg="scheduler running"/ {if (open) lost++; open=1; n++} /msg=stopped/ {open=0}
			END {printf "starts of serve   %d, %d of them after it ended without a clean stop\n", n, lost}' "$log"
	fi
	since=$(sed -n '2s/,.*//p' "$csv")
	kind="CASE WHEN detail LIKE '%not logged in%' THEN 'not logged in' WHEN detail LIKE '%timed out%' THEN 'timed out'
		WHEN detail LIKE '%not installed%' THEN 'not installed' ELSE 'other' END"
	r="(SELECT * FROM job_runs WHERE started_at >= $since)"
	sql "SELECT 'runs              ' || COUNT(*) || ' total, ' || COALESCE(SUM(status='ok'),0) || ' ok, ' || COALESCE(SUM(status='failed'),0) || ' failed, ' ||
		COALESCE(SUM(status='interrupted'),0) || ' interrupted, ' || COALESCE(SUM(status='running'),0) || ' running' FROM $r;
		SELECT 'started late      ' || COUNT(*) || ' by more than 60 s, at most ' || (COALESCE(MAX(started_at-scheduled_for),0)/60) || ' min' FROM $r WHERE started_at-scheduled_for > 60;
		SELECT 'ran twice         ' || COUNT(*) FROM (SELECT 1 FROM $r GROUP BY job_id, scheduled_for HAVING COUNT(*) > 1);
		SELECT 'overdue now       ' || COUNT(*) FROM jobs WHERE enabled AND next_run > 0 AND next_run < unixepoch() - 60;
		SELECT 'failed runs       ' || COUNT(*) || ' ' || $kind || ', last ' || datetime(MAX(started_at),'unixepoch','localtime') FROM $r WHERE status='failed' GROUP BY $kind;
		SELECT 'turns             ' || COUNT(*) || ' total, ' || COALESCE(SUM(status='failed'),0) || ' failed, ' || COALESCE(SUM(status='interrupted'),0) || ' interrupted' FROM messages WHERE role='user' AND created_at >= $since;"
}

case ${1:-} in
start) start ;;
sample) sample ;;
report) report ;;
stop) launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true; rm -f "$plist"; echo stopped ;;
*) sed -n "2,14p" "$0"; exit 2 ;;
esac
