#!/bin/bash
# Reads the profiles profile_pages.py keeps: the share of the alpha's CPU (and of the memory it
# allocated) spent under each part of the engine. Shares overlap: a sample under the GraphQL
# resolver that is reading a posting list counts in both rows.
#   profile_buckets.sh [name=pf] [binary=.spike-cache/bin/dgraph-native]
NAME=${1:-pf}
DIR=/Users/idowuayoola/Documents/jobli/.spike-cache/run/profile-$NAME
BIN=${2:-/Users/idowuayoola/Documents/jobli/.spike-cache/bin/dgraph-native}

buckets=(
  "GraphQL layer (all)|graphql/resolve|graphql/schema"
  "  auth rule rewriting|authRewriter|addAuthQueries|rewriteAuth|RBAC|rbac"
  "  GraphQL rewrite to DQL|resolve.*[Rr]ewrite|dql.*String|dqlStr|writeQuery"
  "  GraphQL answer completion|resolve.complete|resolve.*[Cc]omplet"
  "DQL parse and plan|dql\\.Parse|dql\\.parse|ToSubGraph|treeCopy|newGraph"
  "DQL execution (ProcessGraph)|query\\.ProcessGraph|query.*populateUidValVar|query.*fillVars"
  "  worker task processing|worker\\.processTask|worker.*helpProcessTask|worker.*handleUidPostings|worker.*handleValuePostings"
  "  set operations (algo)|algo\\."
  "  UID list decoding (codec)|codec\\."
  "  posting list read|posting\\.|ReadPostingList|getNew"
  "  badger and caches|badger|ristretto|dgraph-io/ristretto"
  "  sorting and order|processSort|sortWithIndex|sortWithoutIndex|types\\.Sort|multiSort|sort\\."
  "  regexp and filters|regexp\\.|handleRegexFunction|handleCompareFunction|applyFilter|filterOnStandardFn"
  "  count and aggregation|count|aggregat"
  "DQL JSON output|fastJsonNode|encoder\\)|outputnode|ToJson|toFastJSON"
  "partition, ACL, door|partition|acl|edgraph.*[Aa]uthor"
  "protobuf and gRPC|protobuf|proto\\.|grpc"
  "garbage collection|runtime\\.gcBgMarkWorker|runtime\\.gcDrain|runtime\\.scanobject|runtime\\.markroot|runtime\\.gcAssist"
  "allocation|runtime\\.mallocgc"
)

share() { # profile, regex, extra flags
  go tool pprof -top -nodecount=100000 $3 -focus="$2" "$BIN" "$1" 2>/dev/null |
    sed -n 's/.*accounting for [^,]*, \([0-9.]*%\) of \(.*\) total.*/\1/p' | head -1
}

for kind in cpu alloc; do
  if [ $kind = cpu ]; then f="$DIR/cpu.pb.gz"; extra=""; echo "== CPU, share of all samples"
  else f="$DIR/allocs-after.pb.gz"; extra="-sample_index=alloc_space -base=$DIR/allocs-before.pb.gz"; echo; echo "== memory allocated during the page loads, share of bytes"; fi
  go tool pprof -top -nodecount=0 $extra "$BIN" "$f" 2>/dev/null | grep -m1 "Showing nodes\|Total" | sed 's/^/  /'
  for b in "${buckets[@]}"; do
    label=${b%%|*}; rx=${b#*|}
    printf "  %-34s %7s\n" "$label" "$(share "$f" "$rx" "$extra")"
  done
done
echo; echo "== CPU, top functions by own time"
go tool pprof -top -nodecount=30 "$BIN" "$DIR/cpu.pb.gz" 2>/dev/null | tail -31
echo; echo "== CPU, top by time including callees (engine functions only)"
go tool pprof -top -cum -nodecount=200 "$BIN" "$DIR/cpu.pb.gz" 2>/dev/null | grep "dgraph/v25" | head -45
echo; echo "== memory allocated, top functions"
go tool pprof -top -nodecount=25 -sample_index=alloc_space -base="$DIR/allocs-before.pb.gz" "$BIN" "$DIR/allocs-after.pb.gz" 2>/dev/null | tail -26
