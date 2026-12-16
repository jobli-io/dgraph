#!/usr/bin/env bash
# Runs migrate_dev/trash_backfill.py against an environment's alpha, from Cloud Build inside
# the alpha's network. _MODE is report, apply or verify.
set -euo pipefail
: "${_PROJECT:?}" "${_ZONE:?}" "${_CLUSTER:?}" "${_MODE:?}"
case "${_MODE}" in links|attachment-links|report|check|apply|verify) ;; *) echo "ERROR: _MODE is links, attachment-links, report, check, apply or verify"; exit 1 ;; esac
gcloud container clusters get-credentials "${_CLUSTER}" --project="${_PROJECT}" --zone="${_ZONE}" --internal-ip
alpha_ip=$(kubectl -n dgraph get service dgraph-dgraph-alpha -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
[ -n "$alpha_ip" ] || { echo "ERROR: no address for the alpha"; exit 1; }
# the operator's password is read from the cluster, and is in no log
DGRAPH_GROOT_PASSWORD=$(kubectl -n dgraph get secret dgraph-groot -o jsonpath='{.data.password}' | base64 -d)
export DGRAPH_GROOT_PASSWORD
export MIGRATE_ALPHA="http://${alpha_ip}:8080" OUT=/workspace/photo-base64-drop SPIKE_ROOT=/workspace/spike
[ -n "${_STAGES:-}" ] && export STAGES="${_STAGES}"
[ -n "${_ONLY:-}" ] && export ONLY="${_ONLY}"
[ -n "${_PAUSE:-}" ] && export PAUSE="${_PAUSE}"
[ -n "${_BATCH:-}" ] && export BATCH="${_BATCH}"
[ -n "${_CHECK_BASE:-}" ] && export CHECK_BASE="${_CHECK_BASE}"
[ -n "${_CHECK_ALL:-}" ] && export CHECK_ALL="${_CHECK_ALL}"
PY=$(command -v python3 || ls /usr/lib/google-cloud-sdk/platform/bundledpythonunix/bin/python3 2>/dev/null || true)
[ -n "$PY" ] || { echo "ERROR: no Python 3 in this image"; exit 1; }
"$PY" -u migrate_dev/photo_base64_drop.py "${_MODE}"
