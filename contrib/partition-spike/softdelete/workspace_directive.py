"""The workspace an operation names itself (@workspace), and an audit record for each record of
a bulk update, on the playground.

usage: SPIKE_CALLERS=<callers.json> workspace_directive.py
A token "for no workspace" is one whose claim is "*": the stand-in gateway writes the header as the claim.
"""
import json, os, sys
import dq, pg

a = json.load(open(os.environ["SPIKE_CALLERS"]))["admin"]; A = (a["sub"], a["email"])
ns = dq.partition()
fails = []
def ok(name, cond, detail=""):
    if not cond: fails.append(name)
    print("%s  %s%s" % ("ok  " if cond else "FAIL", name, ("  <- " + str(detail)[:260]) if (detail and not cond) else ""))
def err(r): return (r.get("errors") or [{}])[0].get("message", "") if r.get("errors") else ""
def rows(r, k="queryCompany"): return (r.get("data") or {}).get(k) or []
NAME = pg.WS
ws_uid = dq.q("{ q(func: type(Workspace)) { uid } }", ns)[0]["q"][0]["uid"]
Q = "{ queryCompany(first: 2) { id } }"

print("== naming the workspace ==")
r = pg.gql(Q, who=A, ws="*")
ok("a token for no workspace, and no directive: no workspace's records", not rows(r), r)
r = pg.gql('query @workspace(id: "%s") %s' % (NAME, Q), who=A, ws="*")
ok("by name", len(rows(r)) == 2, r)
by_name = rows(r)
r = pg.gql('query @workspace(id: "%s") %s' % (ws_uid, Q), who=A, ws="*")
ok("by the ID of its record: the same records", rows(r) == by_name, r)
r = pg.gql('query($w: String) @workspace(id: $w) %s' % Q, {"w": ws_uid}, who=A, ws="*")
ok("in a variable", rows(r) == by_name, r)
r = pg.gql('query($w: String) @workspace(id: $w) %s' % Q, {"w": None}, who=A, ws="*")
ok("a variable left out names none", not rows(r), r)
r = pg.gql('query @workspace(id: "%s") { queryWorkspace { name } }' % ws_uid, who=A, ws="*")
ok("the rules read the claim as the name", [w["name"] for w in rows(r, "queryWorkspace")] == [NAME], r)

print("== beside a token that names one ==")
r = pg.gql('query @workspace(id: "%s") %s' % (ws_uid, Q), who=A)
ok("the same workspace, by ID: answered", rows(r) == by_name, r)
r = pg.gql('query @workspace(id: "some-other") %s' % Q, who=A)
ok("another: refused, and told why", "the token it came with is for" in err(r) and not rows(r), r)
r = pg.gql(Q, who=A, ws=ws_uid)
ok("a token that names it by ID", rows(r) == by_name, r)

print("== who is let in ==")
r = pg.gql('query @workspace(id: "no-such-workspace") %s' % Q, who=A, ws="*")
ok("a name that is not a workspace: the one refusal", 'workspace "no-such-workspace" is not open to the caller' in err(r), r)
r = pg.gql('query @workspace(id: "0xfffffff1") %s' % Q, who=A, ws="*")
ok("an ID that is not a workspace: the one refusal, in the caller's words", 'workspace "0xfffffff1" is not open to the caller' in err(r), r)
out = ("nobody-%d" % os.getpid(), "nobody@example.invalid")
r = pg.gql('query @workspace(id: "%s") %s' % (ws_uid, Q), who=out, ws="*")
ok("a person outside it, naming it by ID: refused, and not told its name", "is not open to the caller" in err(r) and NAME not in err(r) and ws_uid in err(r), r)
r = pg.gql('query @workspace(id: "%s") %s' % (NAME, Q), ws="*")
ok("the system client", len(rows(r)) == 2, r)

print("== writing, and the Trash, with the two directives ==")
co = dq.q('{ q(func: type(Company), first: 1) @filter(eq(Recordable.deleted, false) AND NOT has(Company.hasJob) AND NOT has(NoteOwner.hasNote) AND NOT has(Company.hasContact)) { uid } }', ns)[0]["q"][0]["uid"]
r = pg.gql('mutation($w: String, $u: [ID!]) @workspace(id: $w) @includeDeleted { trashCompany(filter: {id: $u}) { numUids company { id deleted } } }', {"w": ws_uid, "u": [co]}, who=A, ws="*")
ok("a trash names its workspace and answers with the record", (r.get("data") or {}).get("trashCompany", {}).get("company") == [{"id": co, "deleted": True}], r)
r = pg.gql('query($w: String, $d: Boolean, $u: [ID!]) @workspace(id: $w) @includeDeleted(enabled: $d) { queryCompany(filter: {id: $u}) { id } }', {"w": NAME, "d": False, "u": [co]}, who=A, ws="*")
ok("left out of a query", not rows(r), r)
r = pg.gql('query($w: String, $d: Boolean, $u: [ID!]) @workspace(id: $w) @includeDeleted(enabled: $d) { queryCompany(filter: {id: $u}) { id } }', {"w": NAME, "d": True, "u": [co]}, who=A, ws="*")
ok("shown with @includeDeleted", len(rows(r)) == 1, r)
r = pg.gql('mutation($w: String, $u: [ID!]) @workspace(id: $w) { restoreCompany(filter: {id: $u}) { numUids } }', {"w": NAME, "u": [co]}, who=A, ws="*")
ok("restored", (r.get("data") or {}).get("restoreCompany", {}).get("numUids") == 1, r)

print("== an audit record for each record of a bulk update ==")
cos = [c["uid"] for c in dq.q('{ q(func: type(Company), first: 4) @filter(eq(Recordable.deleted, false) AND NOT has(Company.hasJob) AND NOT has(NoteOwner.hasNote) AND NOT has(Company.hasContact) AND NOT uid(%s)) { uid } }' % co, ns)[0]["q"]]
def audit(us):
    d = dq.q('{ q(func: uid(%s)) { uid a: Recordable.hasUpdateRecord (orderdesc: UpdateRecord.updatedAt, first: 1) { uid of: UpdateRecord.forResource { uid } p: UpdateRecord.setPatch } } }' % ", ".join(us), ns)[0]["q"]
    return {x["uid"]: (x.get("a") or [{}])[0] for x in d}
r = pg.gql('mutation($u: [ID!]) { updateCompany(input: {filter: {id: $u}, set: {description: "audit apiece"}}) { numUids } }', {"u": cos}, who=A)
ok("four companies updated in one mutation", (r.get("data") or {}).get("updateCompany", {}).get("numUids") == 4, r)
au = audit(cos)
ok("each has an audit record of its own", len({v.get("uid") for v in au.values()}) == 4 and all("audit apiece" in (v.get("p") or "") for v in au.values()), {k: v.get("uid") for k, v in au.items()})
ok("each audit record is of its own company", all(((v.get("of") or {}).get("uid") if isinstance(v.get("of"), dict) else (v.get("of") or [{}])[0].get("uid")) == k for k, v in au.items()), au)
r = pg.gql('mutation($u: [ID!]) { trashCompany(filter: {id: $u}) { numUids } }', {"u": cos[:1]}, who=A)
r = pg.gql('mutation($u: [ID!]) { deleteCompany(filter: {id: $u}) { numUids } }', {"u": cos[:1]}, who=A, deleted=True)
ok("one of them deleted for good", (r.get("data") or {}).get("deleteCompany", {}).get("numUids") == 1, r)
left = audit(cos[1:])
ok("the other three keep their audit records", all(left[u].get("uid") == au[u]["uid"] and "audit apiece" in (left[u].get("p") or "") for u in cos[1:]), left)
gone = dq.q('{ q(func: uid(%s)) @filter(has(dgraph.type)) { uid } }' % au[cos[0]]["uid"], ns)[0]["q"]
ok("and its own went with it", not gone, gone)
r = pg.gql('mutation($u: [ID!]) { updateCompany(input: {filter: {id: $u}, set: {description: "one"}}) { numUids } }', {"u": cos[1:2]}, who=A)
ok("an update of one record still writes its one", "\"one\"" in (audit(cos[1:2])[cos[1]].get("p") or ""), r)

print("\n%s" % ("ALL PASSED" if not fails else "%d FAILED: %s" % (len(fails), "; ".join(fails))))
sys.exit(1 if fails else 0)
