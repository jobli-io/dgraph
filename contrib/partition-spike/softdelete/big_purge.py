"""Trashes a large company and deletes its deletion for good in slices while a list page is read in a loop."""
import json, os, sys, threading, time
import dq, pg
co, first = sys.argv[1], int(sys.argv[2])
a = json.load(open(os.environ["SPIKE_CALLERS"]))["admin"]  # {"admin": {"sub": ..., "email": ...}}, kept outside the repo; ME = (a["sub"], a["email"])
ns = dq.partition()
PAGE = '{ queryCandidate(first: 25, order: {desc: updatedAt}) { id firstName lastName } }'
class Probe(threading.Thread):
    def __init__(s): super().__init__(daemon=True); s.lat = []; s.stop = False
    def run(s):
        while not s.stop:
            s.lat.append(pg.gql(PAGE, who=ME)["ms"]); time.sleep(0.03)
idle = sorted(pg.gql(PAGE, who=ME)["ms"] for _ in range(40))
r = pg.gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids company { inDeletion { id } } } }', {"c": co}, who=ME, deleted=True)
if r.get("errors"): raise SystemExit("trash refused: " + json.dumps(r["errors"])[:400])
unit = r["data"]["trashCompany"]["company"][0]["inDeletion"]["id"]
held = dq.q("{ var(func: uid(%s)) { r as RecordDeletion.hasRecord } q(func: uid(r)) { count(uid) } }" % unit, ns)[0]["q"][0]["count"]
print("trashed in %.0f ms; the deletion holds %d records" % (r["ms"], held))
p = Probe(); p.start(); steps = []; t0 = time.time()
for _ in range(200):
    r = pg.gql('mutation($u: ID!, $n: Int!) { deleteRecordDeletion(filter: {id: [$u]}, first: $n) { numUids remaining } }', {"u": unit, "n": first}, deleted=True)
    if r.get("errors"): steps.append(("error", json.dumps(r["errors"])[:400])); break
    d = r["data"]["deleteRecordDeletion"]; steps.append((d["numUids"], d["remaining"], round(r["ms"])))
    if not d["remaining"]: break
total = time.time() - t0; p.stop = True; time.sleep(0.2); lat = sorted(p.lat)
print("steps (removed, remaining, ms):", steps)
print("%d calls, %.1f s in all, slowest call %d ms" % (len(steps), total, max(s[2] for s in steps if s[0] != "error")))
print("list page idle: median %.0f ms, slowest %.0f ms; during the purge (%d reads): median %.0f ms, p95 %.0f ms, slowest %.0f ms" % (
    idle[len(idle)//2], idle[-1], len(lat), lat[len(lat)//2], lat[int(len(lat)*0.95)], lat[-1]))
print("the deletion now:", dq.q("{ q(func: uid(%s)) { dgraph.type } }" % unit, ns)[0]["q"])
