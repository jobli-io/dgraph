#!/usr/bin/env bash
# Applies migrate_dev/catalogue.rdf (catalogue_fix.py build) to an environment's alpha, from
# Cloud Build inside the alpha's network. _DRY_RUN=1 only logs in and counts.
set -euo pipefail
: "${_PROJECT:?}" "${_ZONE:?}" "${_CLUSTER:?}"
gcloud container clusters get-credentials "${_CLUSTER}" --project="${_PROJECT}" --zone="${_ZONE}" --internal-ip
alpha_ip=$(kubectl -n dgraph get service dgraph-dgraph-alpha -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
[ -n "$alpha_ip" ] || { echo "ERROR: no address for the alpha"; exit 1; }
# ACL is on once partitions serve: groot's password is read from the cluster, and is in no log
if kubectl -n dgraph get secret dgraph-groot >/dev/null 2>&1; then
  DGRAPH_GROOT_PASSWORD=$(kubectl -n dgraph get secret dgraph-groot -o jsonpath='{.data.password}' | base64 -d)
  export DGRAPH_GROOT_PASSWORD
fi
export MIGRATE_ALPHA="http://${alpha_ip}:8080" MIGRATE_WORK=/workspace/catalogue SPIKE_ROOT=/workspace/spike
[ "${_DRY_RUN:-}" = "1" ] && export DRY_RUN=1
PY=$(command -v python3 || ls /usr/lib/google-cloud-sdk/platform/bundledpythonunix/bin/python3 2>/dev/null || true)
[ -n "$PY" ] || { echo "ERROR: no Python 3 in this image"; exit 1; }
"$PY" -u migrate_dev/catalogue_fix.py apply migrate_dev/catalogue.rdf
