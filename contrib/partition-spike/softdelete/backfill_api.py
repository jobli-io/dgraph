"""The Trash after migrate_dev/trash_backfill.py, as the API sees it: deletions made from old
deletes are listed, restored, deleted for good and carried on like the ones the engine makes.

Run on the playground after `trash_backfill.py apply`. argv[1]: a file with {"admin": {"sub", "email"}}.
"""
import json, sys, time
import dq, pg

a = json.load(open(sys.argv[1]))["admin"]; A = (a["sub"], a["email"])
ns = dq.partition()
ok = bad = 0
def check(name, cond, detail=""):
    global ok, bad
    ok, bad = ok + (1 if cond else 0), bad + (0 if cond else 1)
    print("%s  %s%s" % ("pass" if cond else "FAIL", name, ("  [%s]" % detail) if detail else ""))
def one(q): return dq.q(q, ns)[0]["q"]
def count(q): return one(q)[0]["count"]
def err(r): return (r.get("errors") or [{}])[0].get("message", "")[:160]
SLICE = 'mutation($u: [ID!], $n: Int!) { %sRecordDeletion(filter: {id: $u}, first: $n) { numUids remaining } }'
def slices(verb, unit, who, n=1000, most=40):
    took, t = 0, time.time()
    for _ in range(most):
        r = pg.gql(SLICE % verb, {"u": [unit], "n": n}, who=who, deleted=True)
        if r.get("errors"): return took, err(r), (time.time() - t) * 1000
        d = r["data"]["%sRecordDeletion" % verb]; took += d["numUids"]
        if d["remaining"] == 0 or d["numUids"] == 0: break
    return took, "", (time.time() - t) * 1000
FLAG = "eq(Recordable.deleted, true)"

units = count('{ q(func: type(RecordDeletion)) { count(uid) } }')
r = pg.gql('{ aggregateRecordDeletion { count } queryRecordDeletion(first: 3, order: {desc: createdAt}) { id createdAt createdBy { id } hasRecordAggregate { count } hasRecord(first: 2) { __typename id } } }', who=A, deleted=True)
check("an admin lists the deletions", not r.get("errors") and r["data"]["aggregateRecordDeletion"]["count"] == units, "%s of %d%s" % ((r.get("data") or {}).get("aggregateRecordDeletion"), units, err(r)))
check("each lists what it holds, by type", not r.get("errors") and all(d["hasRecord"] and d["hasRecord"][0]["__typename"] for d in r["data"]["queryRecordDeletion"]))

# a deletion made from an old delete, with a note that went into it
n = one('{ q(func: type(Note), first: 1) @filter(%s AND has(Trashable.inDeletion) AND NOT has(Trashable.deletedDirectly)) @cascade { uid u: Trashable.inDeletion { uid } h: Note.forResource @filter(%s AND eq(Trashable.deletedDirectly, true)) { uid dgraph.type } } }' % (FLAG, FLAG))
if n:
    note, unit = n[0]["uid"], (n[0]["u"][0] if isinstance(n[0]["u"], list) else n[0]["u"])["uid"]
    holder = n[0]["h"][0]
    typ = [t for t in holder["dgraph.type"] if t in ("Company", "Contact", "Candidate", "Job", "JobAd", "Application", "Placement")][0]
    r = pg.gql('query($u: ID!, $h: [ID!]) { getRecordDeletion(id: $u) { hasRecord { id __typename deletedDirectly } } queryTrashable(filter: {id: $h}) { id __typename } query%s(filter: {id: $h}) { id } }' % typ, {"u": unit, "h": [holder["uid"]]}, who=A, deleted=True)
    held = {x["id"]: x for x in ((r.get("data") or {}).get("getRecordDeletion") or {}).get("hasRecord") or []}
    check("the deletion holds the %s and its note; only the %s is marked as picked" % (typ, typ), held.get(holder["uid"], {}).get("deletedDirectly") is True and note in held and not held[note].get("deletedDirectly"), err(r))
    check("the interface's query finds a record from before the release", [x["id"] for x in (r.get("data") or {}).get("queryTrashable") or []] == [holder["uid"]], err(r))
    r = pg.gql('query($h: [ID!], $n: [ID!]) { query%s(filter: {id: $h}) { id } queryNote(filter: {id: $n}) { id } }' % typ, {"h": [holder["uid"]], "n": [note]}, who=A)
    check("neither is in a regular query", not r.get("errors") and not r["data"]["query%s" % typ] and not r["data"]["queryNote"], err(r))
    took, e, ms = slices("restore", unit, A)
    r = pg.gql('query($h: [ID!], $n: [ID!]) { query%s(filter: {id: $h}) { id } queryNote(filter: {id: $n}) { id } }' % typ, {"h": [holder["uid"]], "n": [note]}, who=A)
    check("restoring the deletion brings both back, and the deletion is gone", not e and len(r["data"]["query%s" % typ]) == 1 and len(r["data"]["queryNote"]) == 1 and not one('{ q(func: uid(%s)) @filter(type(RecordDeletion)) { uid } }' % unit), "%d taken in %.0f ms %s" % (took, ms, e))
    r = pg.gql('mutation($h: [ID!]) { trash%s(filter: {id: $h}) { numUids } }' % typ, {"h": [holder["uid"]]}, who=A, deleted=True)
    back = one('{ q(func: uid(%s)) { d: Recordable.deleted u: Trashable.inDeletion { uid } } }' % note)
    check("trashed again through the API, the note goes with it again", not r.get("errors") and back and back[0].get("d") is True and back[0].get("u"), err(r))
else:
    check("a deletion with a note that joined it exists", False)

# one record out of a deletion of several
g = one('{ q(func: type(RecordDeletion)) @filter(eq(count(RecordDeletion.hasRecord), 3)) @cascade { uid h: RecordDeletion.hasRecord @filter(type(Contact) AND eq(Trashable.deletedDirectly, true)) { uid dgraph.type p: Trashable.deletedDirectly } } }')
if g:
    rec = g[0]["h"][0]
    typ = [t for t in rec["dgraph.type"] if t in ("Company", "Contact", "Candidate", "Job", "JobAd", "Application", "Placement", "Note", "Task", "Attachment")][0]
    r = pg.gql('mutation($h: [ID!]) { restore%s(filter: {id: $h}) { numUids } }' % typ, {"h": [rec["uid"]]}, who=A, deleted=True)
    left = one('{ q(func: uid(%s)) { n: count(RecordDeletion.hasRecord) } }' % g[0]["uid"])
    check("restore%s takes one record out of a deletion of three" % typ, not r.get("errors") and (r["data"]["restore%s" % typ] or {}).get("numUids") == 1 and left and left[0]["n"] == 2, err(r) or str(left))

# deleted for good, by the system
g = one('{ q(func: type(Contact), first: 1) @filter(%s AND eq(Trashable.deletedDirectly, true)) { uid u: Trashable.inDeletion { uid n: count(RecordDeletion.hasRecord) } } }' % FLAG)
if g:
    unit = g[0]["u"]["uid"]
    took, e, ms = slices("delete", unit, None, n=200)
    check("the system deletes one for good: its records and the deletion are gone", not e and took >= g[0]["u"]["n"] and not one('{ q(func: uid(%s, %s)) @filter(has(dgraph.type)) { uid } }' % (unit, g[0]["uid"])), "%d taken in %.0f ms %s" % (took, ms, e))

# the largest, restored in slices by an admin
g = one('{ var(func: type(RecordDeletion)) { n as count(RecordDeletion.hasRecord) } q(func: uid(n), orderdesc: val(n), first: 1) { uid n: val(n) } }')
if g:
    took, e, ms = slices("restore", g[0]["uid"], A)
    check("the largest deletion (%d records) is restored in slices" % g[0]["n"], not e and took == g[0]["n"], "%d taken in %.0f ms %s" % (took, ms, e))

# live records under an owner in the Trash: the deletion takes them when it is carried on
g = one('{ q(func: type(Company)) @filter(%s AND has(Trashable.inDeletion)) @cascade { uid u: Trashable.inDeletion { uid } j: Company.hasJob @filter(NOT %s) { uid } } }' % (FLAG, FLAG))
tried = 0
for c in g[:6]:
    unit = (c["u"][0] if isinstance(c["u"], list) else c["u"])["uid"]
    jobs = [j["uid"] for j in c["j"]]
    took, e, ms = slices("trash", unit, A)
    left = one('{ q(func: uid(%s)) @filter(NOT %s) { uid } }' % (", ".join(jobs), FLAG))
    tried += 1
    if e:
        print("      a company with %d live jobs: carrying on is refused: %s" % (len(jobs), e)); continue
    check("carrying a deletion on takes the live jobs under its company (%d jobs)" % len(jobs), not left, "%d taken in %.0f ms" % (took, ms))
    break
print("%d passed, %d failed" % (ok, bad))
sys.exit(1 if bad else 0)
