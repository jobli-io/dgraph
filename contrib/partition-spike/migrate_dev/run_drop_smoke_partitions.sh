#!/usr/bin/env bash
# Runs migrate_dev/drop_smoke_partitions.py against an environment's alpha, from Cloud Build
# inside the alpha's network.
set -euo pipefail
: "${_PROJECT:?}" "${_ZONE:?}" "${_CLUSTER:?}" "${_NAMES:?name the smoke workspaces}"
gcloud container clusters get-credentials "${_CLUSTER}" --project="${_PROJECT}" --zone="${_ZONE}" --internal-ip
alpha_ip=$(kubectl -n dgraph get service dgraph-dgraph-alpha -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
[ -n "$alpha_ip" ] || { echo "ERROR: no address for the alpha"; exit 1; }
export MIGRATE_ALPHA="http://${alpha_ip}:8080"
DGRAPH_GROOT_PASSWORD=$(kubectl -n dgraph get secret dgraph-groot -o jsonpath='{.data.password}' | base64 -d)
export DGRAPH_GROOT_PASSWORD
PY=$(command -v python3 || ls /usr/lib/google-cloud-sdk/platform/bundledpythonunix/bin/python3 2>/dev/null || true)
[ -n "$PY" ] || { echo "ERROR: no Python 3 in this image"; exit 1; }
# shellcheck disable=SC2086
"$PY" -u migrate_dev/drop_smoke_partitions.py ${_NAMES}
