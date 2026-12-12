#!/bin/bash
# Two engine binaries on the playground copy `pf`, alternated (a b a b ...), each arm a fresh
# start of the playground and a profile_pages.py run: latency, page-load bursts, and the
# memory the alpha allocated during the bursts (from its allocation profiles).
#   engine_ab.sh <binary a> <binary b> [rounds=2]
cd "$(dirname "$0")"
A=$1; B=$2; ROUNDS=${3:-2}
RUN=/Users/idowuayoola/Documents/jobli/.spike-cache/run

stop_stack() {
  for p in $(pgrep -f "web_stack.py up") $(pgrep -f "$(basename $A) (alpha|zero)") $(pgrep -f "$(basename $B) (alpha|zero)"); do
    kill $p; for i in $(seq 1 40); do kill -0 $p 2>/dev/null || break; sleep 1; done
  done
}

for r in $(seq 1 $ROUNDS); do
  for arm in a b; do
    bin=$A; [ $arm = b ] && bin=$B
    name=$(basename $bin)-$r
    stop_stack
    out=$RUN/web-stack-pf-$name.out
    SPIKE_PLAYGROUND=pf SPIKE_BIN=$bin python3 -u web_stack.py up > $out 2>&1 &
    for i in $(seq 1 600); do grep -q "Ctrl-C here stops it\|Traceback" $out 2>/dev/null && break; sleep 1; done
    echo "=== $name"
    python3 -u profile_pages.py pf-$name 12 30 | grep -v "^profiles in"
    echo "  allocated during the bursts: $(go tool pprof -top -nodecount=1 -sample_index=alloc_space \
      -base=$RUN/profile-pf-$name/allocs-before.pb.gz $bin $RUN/profile-pf-$name/allocs-after.pb.gz 2>/dev/null \
      | grep -o 'of [0-9.]*[KMG]B total' | head -1)"
  done
done
stop_stack
echo "=== done"
