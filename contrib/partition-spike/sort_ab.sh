#!/bin/bash
# A/B of the experiment engine (worktree with EXP_SORT_INDEX_ONLY and EXP_BADGER_METRICS_OFF)
# on the playground copy `pf`: one arm per environment, same binary, same data. Each arm
# restarts the playground, runs sort_micro.py and profile_pages.py, then stops it.
#   sort_ab.sh [arm ...]     arms: today norace norace-nometrics nometrics
cd "$(dirname "$0")"
BIN=/Users/idowuayoola/Documents/jobli/.spike-cache/bin/dgraph-sortexp
RUN=/Users/idowuayoola/Documents/jobli/.spike-cache/run

stop_stack() {
  for pat in "web_stack.py up" "dgraph-sortexp alpha" "dgraph-sortexp zero" "dgraph-native alpha" "dgraph-native zero"; do
    for p in $(pgrep -f "$pat"); do kill $p; for i in $(seq 1 40); do kill -0 $p 2>/dev/null || break; sleep 1; done; done
  done
}

for arm in "${@:-today norace norace-nometrics}"; do
  for a in $arm; do
    env=()
    case $a in
      today) ;;
      norace) env=(EXP_SORT_INDEX_ONLY=1) ;;
      nometrics) env=(EXP_BADGER_METRICS_OFF=1) ;;
      norace-nometrics) env=(EXP_SORT_INDEX_ONLY=1 EXP_BADGER_METRICS_OFF=1) ;;
    esac
    stop_stack
    out=$RUN/web-stack-pf-$a.out
    env "${env[@]}" SPIKE_PLAYGROUND=pf SPIKE_BIN=$BIN python3 -u web_stack.py up > $out 2>&1 &
    for i in $(seq 1 300); do grep -q "Ctrl-C here stops it\|Traceback" $out 2>/dev/null && break; sleep 1; done
    echo "=== arm $a (${env[*]:-no switches})"
    python3 -u sort_micro.py
    python3 -u profile_pages.py pf-$a 12 30 | grep -v "^profiles in"
  done
done
stop_stack
echo "=== done"
