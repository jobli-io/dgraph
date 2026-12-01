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

echo "== cluster ${_CLUSTER} (${_PROJECT}), run ${_RUN}"
gcloud container clusters get-credentials "${_CLUSTER}" --project="${_PROJECT}" --zone="${_ZONE}" --internal-ip

# Only an alpha in migrate mode is migrated: partitions named by a header, ACL off. An
# export alone (to try the way there) may run in any mode.
flags=$(kubectl -n dgraph get statefulset dgraph-dgraph-alpha \
  -o jsonpath='{range .spec.template.spec.containers[0].env[?(@.name=="DGRAPH_ALPHA_FEATURE_FLAGS")]}{.value}{end}')
if [ "$*" != "export" ]; then
  case "$flags" in
    *partition-resolver=header*) echo "the alpha is in migrate mode" ;;
    *) echo "ERROR: the alpha is not in migrate mode (dgraph_partition_mode = \"migrate\"): refusing to migrate"; exit 1 ;;
  esac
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
# the alpha writes its export to the bucket as it writes its backups (the same credentials)
export MIGRATE_EXPORT_DEST="s3://storage.googleapis.com/${_BUCKET}/${EXPORT}?secure=true"
export MIGRATE_EXPORT_FETCH="gs://${_BUCKET}/${EXPORT}"
# the scripts' shared module asks for a signing key at import; the migration signs nothing
export SPIKE_JWT_SECRET="not-used-by-the-migration"
export SPIKE_ROOT="/workspace/spike"

# The Cloud SDK image keeps its Python with gcloud, off the PATH; the migration needs only
# the standard library
PY=$(command -v python3 || ls /usr/lib/google-cloud-sdk/platform/bundledpythonunix/bin/python3 2>/dev/null || true)
[ -n "$PY" ] || { echo "ERROR: no Python 3 in this image"; exit 1; }
"$PY" -u web_migrate.py "$@"
