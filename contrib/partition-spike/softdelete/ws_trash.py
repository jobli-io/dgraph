"""A workspace in the Trash, and its removal, on the playground: who is let in at each step.
The data it is run on is closed for good by the last steps. usage: ws_trash.py [drop]"""
import json, os, sys, time
import dq, pg
a = json.load(open(os.environ["SPIKE_CALLERS"]))["admin"]; ADMIN = (a["sub"], a["email"])
fails = []
def ok(name, cond, detail=""):
    print(("ok    " if cond else "FAIL  ") + name + ("" if cond else "  <- " + str(detail)[:500]))
    if not cond: fails.append(name)
def root(q):
    dq.login(0); r = dq.post("/query", q, 0); return (r.get("data") or {}).get("q") or []
def registry():
    e = root("{ q(func: type(dgraph.namespace)) { id: dgraph.namespace.id closed: dgraph.namespace.closed removal: dgraph.namespace.removal } }")
    return e[0] if e else None
ns = dq.partition()
ws = dq.q("{ q(func: type(Workspace)) { n: Workspace.name } }", ns)[0]["q"][0]["n"]
users = dq.q("{ q(func: type(User)) @filter(has(User.userId)) { id: User.userId em: User.email } }", ns)[0]["q"]
people = {}
for u in users: people.setdefault(u["id"], u.get("em") or "")
people = [(k, v) for k, v in sorted(people.items()) if k != ADMIN[0]]
def err(r): return (r.get("errors") or [{}])[0].get("message", "") if r.get("errors") else ""
def fresh(): pg._keys.clear()
def reads(who):
    r = pg.gql('{ queryCandidate(first: 1) { id } }', who=who); return not r.get("errors") and bool(r["data"]["queryCandidate"]), err(r)
def sees_ws(who):
    r = pg.gql('{ queryWorkspace { id name deleted } }', who=who, deleted=True); return not r.get("errors") and bool(r["data"]["queryWorkspace"]), err(r)

def as_system(q, person=None):
    """The system client, as itself or acting for a person (as the gateway lets a trusted client)."""
    h = {"Authorization": "Bearer " + pg.key("jobli-system"), "Content-Type": "application/json", "Jobli-Workspace": pg.WS, "Jobli-Include-Deleted": "true"}
    if person: h["X-User-ID"], h["X-User-Email"] = person[0], person[1]
    return pg._post(pg.GATEWAY + "/graphql", json.dumps({"query": q}).encode(), h)
CANDS, WSQ = '{ queryCandidate(first: 1) { id } }', '{ queryWorkspace { id name deleted } }'
def got(r, name): return not r.get("errors") and bool((r.get("data") or {}).get(name))

fresh(); base = {p[0]: reads(p)[0] for p in people}
members = [p for p in people if base[p[0]]]
print("people beside the admin: %d, of whom %d read the workspace's candidates today" % (len(people), len(members)))
ok("the admin reads candidates and the workspace", reads(ADMIN)[0] and sees_ws(ADMIN)[0])

r = pg.gql('mutation($n: String!) { deleteWorkspace(filter: {name: {eq: $n}}) { numUids msg } }', {"n": ws}, who=ADMIN, deleted=True)
ok("a live workspace is not deleted for good", "call trashWorkspace first" in err(r) and registry().get("removal") is None, r)

t = time.time(); r = pg.gql('mutation($n: String!) { trashWorkspace(filter: {name: {eq: $n}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True); ms = (time.time() - t) * 1000
ok("the admin puts the workspace in the Trash (%.0f ms)" % ms, not r.get("errors") and r["data"]["trashWorkspace"]["numUids"] == 1, r)
ok("the registry says since when", (registry() or {}).get("closed") is not None, registry())
# the tokens in hand are the ones used before: no new sign-in
after = {p[0]: reads(p) for p in members}
ok("every other member is turned away at once, on the token they hold", all(not v[0] for v in after.values()), {k[-4:]: v[1][:90] for k, v in after.items() if v[0]})
print("      said to them:", sorted({v[1][:110] for v in after.values()}))
r = pg.gql('{ queryCandidate(first: 1) { id } }', who=ADMIN)
ok("the admin reads no records either", "is in the Trash" in err(r), r)
ok("the admin still reads the workspace itself", sees_ws(ADMIN)[0], sees_ws(ADMIN)[1])
r = pg.gql('mutation($n: String!) { updateWorkspace(input: {filter: {name: {eq: $n}}, set: {description: "x"}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True)
ok("and changes nothing in it", "is in the Trash" in err(r), r)
# a person who acts through the system client is held to the Trash as with a token of their own
r = as_system(CANDS, ADMIN)
ok("the system client acting for the admin reads no records either", "is in the Trash" in err(r), r)
ok("and reads the workspace record", got(as_system(WSQ, ADMIN), "queryWorkspace"), as_system(WSQ, ADMIN))
# Through the gateway the system client carries a signed token like anyone's, so the door
# asks about it. It may restore (the rule on the workspace lets the system client), whoever
# it acts for, and so is let in, to the workspace record and nothing else.
others = [p for p in members if not sees_ws(p)[0]]
if others:
    r = as_system(CANDS, others[0])
    ok("acting for a member who may not restore it, it reads no records either", "is in the Trash" in err(r), r)
ok("nor as itself: what removes the workspace is the purge, under the service's own identity", "is in the Trash" in err(as_system(CANDS)), as_system(CANDS))
# only the workspace record's own values: nothing it holds is read through it
for label, q in (("a selection into what the workspace holds", '{ queryWorkspace { id name hasGroup { id name } } }'),
                 ("the same in a fragment", '{ queryWorkspace { ...W } } fragment W on Workspace { id hasUser { id email } }')):
    r = pg.gql(q, who=ADMIN, deleted=True)
    ok(label + " is refused", "only its own values are read" in err(r) and not (r.get("data") or {}).get("queryWorkspace"), r)
print("      said:", err(r)[:150])
# a dry run of the delete for good writes nothing: the request cannot be taken back
r = pg.gql('mutation($n: String!) @dryRun { deleteWorkspace(filter: {name: {eq: $n}}) { numUids msg } }', {"n": ws}, who=ADMIN, deleted=True)
ok("a dry run of deleteWorkspace asks for nothing", not r.get("errors") and "Dry run" in ((r.get("data") or {}).get("deleteWorkspace") or {}).get("msg", "") and registry().get("removal") is None and sees_ws(ADMIN)[0], r)
fresh(); again = {p[0]: reads(p) for p in members}
ok("a new sign-in is turned away too", all(not v[0] for v in again.values()), {k[-4:]: v[1][:90] for k, v in again.items() if v[0]})
restorers = [p for p in members if sees_ws(p)[0]]
print("      of the %d members, %d may restore it (they read the workspace record)" % (len(members), len(restorers)))

r = pg.gql('mutation($n: String!) { restoreWorkspace(filter: {name: {eq: $n}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True)
ok("the admin restores it", not r.get("errors") and r["data"]["restoreWorkspace"]["numUids"] == 1, r)
ok("the registry no longer says closed", (registry() or {}).get("closed") is None, registry())
back = {p[0]: reads(p) for p in members}
ok("every member is back in, on the token they hold", all(v[0] for v in back.values()), {k[-4:]: v[1][:90] for k, v in back.items() if not v[0]})

# the flag set by an update closes the workspace as the verb does, and the registry is told
r = pg.gql('mutation($n: String!) { updateWorkspace(input: {filter: {name: {eq: $n}}, set: {deleted: true}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True)
shut = {p[0]: reads(p) for p in members}
ok("an update that sets the flag closes it too, and the registry says closed", not r.get("errors") and (registry() or {}).get("closed") is not None and all(not v[0] for v in shut.values()), (r, registry()))
r = pg.gql('mutation($n: String!) { restoreWorkspace(filter: {name: {eq: $n}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True)
ok("restoreWorkspace opens it again", not r.get("errors") and (registry() or {}).get("closed") is None and all(reads(p)[0] for p in members), (r, registry()))
# a second trash, and a restore of a live workspace, change nothing and say so
r = pg.gql('mutation($n: String!) { restoreWorkspace(filter: {name: {eq: $n}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True)
ok("a restore of a live workspace takes nothing", not r.get("errors") and r["data"]["restoreWorkspace"]["numUids"] == 0 and (registry() or {}).get("closed") is None, r)

pg.gql('mutation($n: String!) { trashWorkspace(filter: {name: {eq: $n}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True)
since = (registry() or {}).get("closed")
r = pg.gql('mutation($n: String!) { trashWorkspace(filter: {name: {eq: $n}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True)
ok("a second trash is refused inside a closed workspace, and the registry keeps the time of the first", bool(err(r)) and (registry() or {}).get("closed") == since, (r, registry()))
nodes = dq.q("{ q(func: type(Candidate)) { count(uid) } }", dq.partition())[0]["q"][0]["count"]
t = time.time(); r = pg.gql('mutation($n: String!) { deleteWorkspace(filter: {name: {eq: $n}}) { numUids msg } }', {"n": ws}, who=ADMIN, deleted=True); ms = (time.time() - t) * 1000
ok("the admin deletes it for good: its removal is asked for (%.0f ms)" % ms, not r.get("errors") and r["data"]["deleteWorkspace"]["numUids"] == 1 and "Removal requested" in r["data"]["deleteWorkspace"]["msg"], r)
print("      answer:", (r.get("data") or {}).get("deleteWorkspace"))
ok("the registry says when", (registry() or {}).get("removal") is not None, registry())
ok("nothing in the partition was removed", dq.q("{ q(func: type(Candidate)) { count(uid) } }", dq.partition())[0]["q"][0]["count"] == nodes)
r1 = sees_ws(ADMIN); fresh(); r2 = sees_ws(ADMIN)
ok("the admin is no longer let in, on the token in hand or a new one, and is told no more than a stranger is", not r1[0] and not r2[0] and "is not open to the caller" in r2[1], (r1, r2))
print("      said to the admin:", r2[1][:140])
r = pg.gql('mutation($n: String!) { restoreWorkspace(filter: {name: {eq: $n}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True)
ok("and cannot restore it", bool(err(r)), r)
r = as_system(WSQ, ADMIN)
ok("nor through the system client", "is not open to the caller" in err(r), r)
r = as_system('mutation { restoreWorkspace(filter: {name: {eq: "%s"}}) { numUids } }' % ws)
ok("the system client as itself is turned away too, and the request stands", "is not open to the caller" in err(r) and (registry() or {}).get("removal") is not None, r)

if "drop" in sys.argv:
    dq.login(0); t = time.time()
    r = dq.post("/admin", json.dumps({"query": 'mutation($n: String!) { deleteNamespace(input: {name: $n}) { namespaceId message } }', "variables": {"n": ws}}), ctype="application/json"); ms = (time.time() - t) * 1000
    ok("an operator drops the partition by its name (%.0f ms)" % ms, not r.get("errors"), r)
    ok("the registry has no entry for it", registry() is None, registry())
    fresh(); r = sees_ws(ADMIN)
    ok("and a token for it leads nowhere", not r[0], r)
    print("      said:", r[1][:140])
print("\nALL PASSED" if not fails else "\nFAILED: %d" % len(fails))
