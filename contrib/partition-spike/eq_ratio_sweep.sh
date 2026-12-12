#!/bin/bash
# The eq-filter planner's ratio (worker/task.go planForEqFilter: an eq filter reads the index
# when the UID list is at least estimate/ratio), swept on the playground copy `pf` with the
# experiment engine (EXP_EQ_RATIO). Each arm restarts the playground and runs profile_pages.py.
#   eq_ratio_sweep.sh [ratio ...]      default: 10 100 1000 100000
cd "$(dirname "$0")"
BIN=${SWEEP_BIN:-/Users/idowuayoola/Documents/jobli/.spike-cache/bin/dgraph-sortexp}
RUN=/Users/idowuayoola/Documents/jobli/.spike-cache/run

stop_stack() {
  for pat in "web_stack.py up" "dgraph-sortexp alpha" "dgraph-sortexp zero" "dgraph-native alpha" "dgraph-native zero" "dgraph-eqplan alpha" "dgraph-eqplan zero"; do
    for p in $(pgrep -f "$pat"); do kill $p; for i in $(seq 1 40); do kill -0 $p 2>/dev/null || break; sleep 1; done; done
  done
}

for r in ${@:-10 100 1000 100000}; do
  stop_stack
  out=$RUN/web-stack-pf-eq$r.out
  EXP_EQ_RATIO=$r SPIKE_PLAYGROUND=pf SPIKE_BIN=$BIN python3 -u web_stack.py up > $out 2>&1 &
  for i in $(seq 1 300); do grep -q "Ctrl-C here stops it\|Traceback" $out 2>/dev/null && break; sleep 1; done
  echo "=== ratio $r"
  python3 -u profile_pages.py pf-eq$r 12 30 | grep -v "^profiles in"
done
stop_stack
echo "=== done"
