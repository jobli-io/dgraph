#!/usr/bin/env bash
# The migration of an environment's alpha, run from Cloud Build (cloudbuild.yaml), inside
# the network the alpha is on: the private worker pool reaches the alpha's internal address,
# as the graph build does for the schema. See README.md.
#
# Arguments: the stages to run (none: every stage not yet done, in order).
set -euo pipefail

: "${_PROJECT:?}" "${_ZONE:?}" "${_CLUSTER:?}" "${_BUCKET:?}" "${_RUN:?}"

WORK=/workspace/migrate
KEPT="gs://${_BUCKET}/migration/${_RUN}/work"
EXPORT="migration/${_RUN}/export"

# _START_AT: a clock time (seconds since 1970) before which nothing is done: a run handed
# in during the day for a window at night. The build only waits; its own limit is 24 hours.
if [ -n "${_START_AT:-}" ]; then
  wait_s=$(( _START_AT - $(date +%s) ))
  if [ "$wait_s" -gt 0 ]; then
    echo "== waiting $(( wait_s / 60 )) minutes, until $(date -u -d "@${_START_AT}" '+%Y-%m-%d %H:%M UTC')"
    sleep "$wait_s"
  fi
fi

echo "== cluster ${_CLUSTER} (${_PROJECT}), run ${_RUN}"
gcloud container clusters get-credentials "${_CLUSTER}" --project="${_PROJECT}" --zone="${_ZONE}" --internal-ip

# Only an alpha in migrate mode is migrated: partitions named by a header, ACL off. It is
# asked of what the running alpha says at its start, not of its configuration: on 1 Dec
# the setting was configured and never reached the engine. An export alone (to try the
# way there) may run in any mode, and so may an export with its split (neither writes to the
# alpha): the pre-flight of an environment too large to be surprised by in its window.
if [ "$*" = "clean --live" ] || [ "$*" = "vectors --live" ]; then
  # The removal from the root namespace after the alpha has begun to serve: ACL is on, so
  # the operator's password is read from the cluster's secret into the environment (it is
  # never printed), and the alpha must say it serves.
  said=$(kubectl -n dgraph logs dgraph-dgraph-alpha-0 --tail=-1 2>/dev/null \
      | grep -c 'the namespace comes from the "ws" claim' || true)
  if [ "${said:-0}" -eq 0 ]; then
    echo "ERROR: the running alpha does not say it serves partitions: --live is for after go-live"
    exit 1
  fi
  DGRAPH_GROOT_PASSWORD=$(kubectl -n dgraph get secret dgraph-groot -o jsonpath='{.data.password}' | base64 -d)
  export DGRAPH_GROOT_PASSWORD
  [ -n "$DGRAPH_GROOT_PASSWORD" ] || { echo "ERROR: the operator's password could not be read"; exit 1; }
  echo "the alpha serves partitions; the operator's password is read from the cluster"
elif [ "$*" != "export" ] && [ "$*" != "export split" ]; then
  # counted, not grep -q: with pipefail, grep leaving early can fail the pipe
  said=$(kubectl -n dgraph logs dgraph-dgraph-alpha-0 --tail=-1 2>/dev/null \
      | grep -c 'partition namespaces run UNSAFE (header)' || true)
  if [ "${said:-0}" -gt 0 ]; then
    echo "the alpha is in migrate mode (its start says partitions are on, named by a header)"
  else
    echo "ERROR: the running alpha does not say it is in migrate mode (dgraph_partition_mode = \"migrate\"): refusing to migrate"
    exit 1
  fi
fi
alpha_ip=$(kubectl -n dgraph get service dgraph-dgraph-alpha -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
[ -n "$alpha_ip" ] || { echo "ERROR: no address for the alpha"; exit 1; }

# What an earlier run of the same _RUN kept: its state, the export it fetched, the split
# files and the removal batches already done. Once records have been removed from the root
# namespace a run must go on from these, never start again from a new export.
mkdir -p "$WORK"
if gcloud storage ls "${KEPT}/" >/dev/null 2>&1; then
  echo "== going on from what an earlier run kept in ${KEPT}"
  gcloud storage rsync -r -q "${KEPT}" "$WORK"
fi
keep() { gcloud storage rsync -r -q "$WORK" "${KEPT}" || echo "could not keep the work folder (will try again)"; }
( while sleep 120; do keep; done ) &
keeper=$!
trap 'kill $keeper 2>/dev/null || true; keep' EXIT

export MIGRATE_ALPHA="http://${alpha_ip}:8080"
export MIGRATE_WORK="$WORK"
# an empty MIGRATE_DEFER_VECTORS is the same as unset; the threads only if given
[ -n "${MIGRATE_DEFER_VECTORS:-}" ] || unset MIGRATE_DEFER_VECTORS
[ -z "${_LOAD_THREADS:-}" ] || export MIGRATE_LOAD_THREADS="${_LOAD_THREADS}"
[ -z "${_VECTOR_ORDER:-}" ] || export MIGRATE_VECTOR_ORDER="${_VECTOR_ORDER}"
[ -z "${_VECTOR_BATCH:-}" ] || export MIGRATE_VECTOR_BATCH="${_VECTOR_BATCH}"
[ -z "${_VECTOR_PREDS:-}" ] || export MIGRATE_VECTOR_PREDS="${_VECTOR_PREDS}"
[ -z "${_VECTOR_SKIP:-}" ] || export MIGRATE_VECTOR_SKIP="${_VECTOR_SKIP}"
[ -z "${_VECTOR_REINDEX:-}" ] || export MIGRATE_VECTOR_REINDEX="${_VECTOR_REINDEX}"
[ -z "${_CLEAN_THREADS:-}" ] || export MIGRATE_CLEAN_THREADS="${_CLEAN_THREADS}"
[ -z "${_CLEAN_BATCH:-}" ] || export MIGRATE_CLEAN_BATCH="${_CLEAN_BATCH}"
[ -z "${_CLEAN_PAUSE:-}" ] || export MIGRATE_CLEAN_PAUSE="${_CLEAN_PAUSE}"
[ -z "${_CLEAN_SECONDS:-}" ] || export MIGRATE_CLEAN_SECONDS="${_CLEAN_SECONDS}"
[ -z "${_CLEAN_UNTIL:-}" ] || export MIGRATE_CLEAN_UNTIL="${_CLEAN_UNTIL}"
# the alpha writes its export to the bucket as it writes its backups (the same credentials)
export MIGRATE_EXPORT_DEST="s3://storage.googleapis.com/${_BUCKET}/${EXPORT}?secure=true"
export MIGRATE_EXPORT_FETCH="gs://${_BUCKET}/${EXPORT}"
# the scripts' shared module asks for a signing key at import; the migration signs nothing
export SPIKE_JWT_SECRET="not-used-by-the-migration"
export SPIKE_ROOT="/workspace/spike"
# the release's schema, sent with the run (README.md): `dangling` reads its rules from it
export SPIKE_GRAPHQL="/workspace/migrate_dev/release.graphql"

# The Cloud SDK image keeps its Python with gcloud, off the PATH; the migration needs only
# the standard library
PY=$(command -v python3 || ls /usr/lib/google-cloud-sdk/platform/bundledpythonunix/bin/python3 2>/dev/null || true)
[ -n "$PY" ] || { echo "ERROR: no Python 3 in this image"; exit 1; }
"$PY" -u web_migrate.py "$@"
