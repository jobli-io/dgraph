"""Attachments that several records hold, on the playground: one goes to the Trash with a
record only when nothing else holds it that stays, and comes back with the restore.
usage: SPIKE_CALLERS=<callers.json> shared_items.py [samples]"""
import json, os, sys
import dq, pg
a = json.load(open(os.environ["SPIKE_CALLERS"]))["admin"]; A = (a["sub"], a["email"])
N = int(sys.argv[1]) if len(sys.argv) > 1 else 6
ns = dq.partition()
def dql(q): return dq.q(q, ns)[0]["q"]
KINDS = ("Candidate", "Application", "Job", "JobAd", "Company", "Contact", "Placement", "Note")
rows = dql("""{ q(func: type(Attachment), first: 400) @filter(eq(Recordable.deleted, false) AND gt(count(Attachment.forResource), 1)) {
  uid h: Attachment.forResource @filter(NOT eq(Recordable.deleted, true)) { uid dgraph.type } } }""")
fails = []; done = 0; kept = went = 0
for row in rows:
    holders = [(h["uid"], next((k for k in KINDS if k in h.get("dgraph.type", [])), None)) for h in row.get("h", [])]
    if len(holders) < 2 or not holders[0][1] or done >= N: continue
    att, (x, kind) = row["uid"], holders[0]
    r = pg.gql("mutation($i: [ID!]) { t: trash%s(filter: {id: $i}) { numUids } }" % kind, {"i": [x]}, who=A)
    if r.get("errors") or r["data"]["t"]["numUids"] != 1: continue   # e.g. a job with a live ad: another sample
    done += 1
    live = dql("{ q(func: uid(%s)) { h: Attachment.forResource @filter(NOT eq(Recordable.deleted, true)) { uid } } }" % att)
    has_live = bool(live and live[0].get("h"))
    listed = bool(pg.gql("query($i: ID!) { getAttachment(id: $i) { id } }", {"i": att}, who=A)["data"]["getAttachment"])
    good = listed == has_live
    kept += listed; went += not listed
    unit = dql("{ q(func: uid(%s)) { u: Trashable.inDeletion { uid } } }" % x)[0]["u"]["uid"]
    for _ in range(30):
        rr = pg.gql('mutation($u: [ID!]) { restoreRecordDeletion(filter: {id: $u}, first: 500) { numUids remaining } }', {"u": [unit]}, who=A, deleted=True)
        if rr.get("errors") or not rr["data"]["restoreRecordDeletion"]["remaining"]: break
    back = bool(pg.gql("query($i: ID!) { getAttachment(id: $i) { id } }", {"i": att}, who=A)["data"]["getAttachment"])
    # A restore may end with records left that wait on something else (an application whose
    # job was already in the Trash before this run): that is not about the attachment.
    waits = "took nothing" in json.dumps(rr.get("errors") or "")
    ok = good and back and (not rr.get("errors") or waits)
    print("%s an attachment on %d records, after its %s went to the Trash: %s; after the restore: %s" % (
        "ok   " if ok else "FAIL ", len(holders), kind,
        "still listed, another record that is not in the Trash holds it" if listed else "gone with it, nothing else held it that stayed",
        "listed" if back else "NOT listed"), "" if ok else (has_live, json.dumps(rr.get("errors"))[:200]))
    if not ok: fails.append(att)
print("%d samples: %d stayed, %d went" % (done, kept, went))
print("ALL PASSED" if not fails and done else "FAILED: %d" % len(fails))
