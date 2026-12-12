"""Trashes one company, then deletes its deletion for good in slices, timing every call.
usage: unit_purge.py <label> <company uid> [slice]"""
import json, os, sys, time
import dq, pg
label, co, first = sys.argv[1], sys.argv[2], int(sys.argv[3]) if len(sys.argv) > 3 else 200
a = json.load(open(os.environ["SPIKE_CALLERS"]))["admin"]  # {"admin": {"sub": ..., "email": ...}}, kept outside the repo; who = (a["sub"], a["email"])
ns = dq.partition()
def count(q): return dq.q(q, ns)[0]["q"][0]["count"]
notes_before = count("{ q(func: type(Note)) { count(uid) } }")
u = dq.q("{ q(func: uid(%s)) { u: Trashable.inDeletion { uid } } }" % co, ns)[0]["q"]
if u and u[0].get("u"):
    unit, ms = u[0]["u"]["uid"], 0
else:
    r = pg.gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids company { inDeletion { id } } } }', {"c": co}, who=who, deleted=True)
    if r.get("errors"): raise SystemExit("trash refused: " + json.dumps(r["errors"])[:400])
    unit, ms = r["data"]["trashCompany"]["company"][0]["inDeletion"]["id"], r["ms"]
held = count("{ var(func: uid(%s)) { r as RecordDeletion.hasRecord } q(func: uid(r)) { count(uid) } }" % unit)
print("%s: company %s trashed in %.0f ms; its deletion holds %d records" % (label, co, ms, held))
calls = []; started = time.time()
while True:
    r = pg.gql('mutation($u: ID!, $n: Int!) { deleteRecordDeletion(filter: {id: [$u]}, first: $n) { numUids remaining } }', {"u": unit, "n": first}, deleted=True)
    if r.get("errors"): print("  refused:", json.dumps(r["errors"])[:400]); break
    p = r["data"]["deleteRecordDeletion"]; calls.append((p["numUids"], p["remaining"], round(r["ms"])))
    if not p["remaining"] or len(calls) > 200: break
total = (time.time() - started) * 1000
print("  calls (removed, remaining, ms):", calls)
print("  %s: %d calls, %.0f ms in all, slowest call %d ms; notes removed %d; deletion left: %s" % (
    label, len(calls), total, max(c[2] for c in calls) if calls else 0, notes_before - count("{ q(func: type(Note)) { count(uid) } }"),
    dq.q("{ q(func: uid(%s)) { dgraph.type } }" % unit, ns)[0]["q"]))
