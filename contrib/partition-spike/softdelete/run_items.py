"""Items that several records may hold (@cascadeDelete(soft: true, onlyIfOrphan: true)), end
to end, against the throwaway alpha (ports +400). Loads its own schema and drops the data.

A note is on a company, on a job, or on several records; a file is on a note. An item goes
to the Trash with a record only when no other record out of the Trash holds it, comes back
when one of them does, and is deleted for good with a record only when nothing else holds
it at all."""
import json, sys, time, urllib.request
BASE = "http://localhost:8480"
SCHEMA = """
interface Record @softDelete(flag: "deleted", unit: "inDeletion", picked: "deletedDirectly", required: true, limit: 50, pending: "pending") {
    id: ID!
    deleted: Boolean @search @default(add: {value: "false"})
    deletedDirectly: Boolean
    inDeletion: Deletion @hasInverse(field: hasRecord) @default(update: {expr: "input.deleted != nil && input.deleted && input.inDeletion == nil ? {} : nil"})
}
type Deletion {
    id: ID!
    pending: Boolean @search
    hasRecord: [Record]
}
interface NoteOwner {
    id: ID!
    hasNote: [Note] @cascadeDelete(soft: true, onlyIfOrphan: true) @hasInverse(field: forResource)
}
interface FileOwner {
    id: ID!
    hasFile: [File] @cascadeDelete(soft: true, onlyIfOrphan: true) @hasInverse(field: forResource)
}
type Company implements Record & NoteOwner {
    name: String @search(by: [hash])
    hasJob: [Job] @cascadeDelete(soft: true) @hasInverse(field: forCompany)
}
type Job implements Record & NoteOwner {
    title: String @search(by: [hash])
    forCompany: Company
}
type Note implements Record & FileOwner {
    text: String @search(by: [hash])
    forResource: [NoteOwner]
}
type File implements Record {
    name: String @search(by: [hash])
    forResource: [FileOwner]
}
"""
fails = []
def post(path, q, v=None):
    body = json.dumps({"query": q, "variables": v or {}}).encode()
    req = urllib.request.Request(BASE + path, data=body, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=120) as r:
        return json.loads(r.read())
def gql(q, v=None): return post("/graphql", q, v)
def data(q, v=None):
    r = gql(q, v); assert not r.get("errors"), r["errors"]; return r["data"]
def err(r): return json.dumps(r.get("errors") or "")
def ok(label, cond, detail=""):
    print(("PASS  " if cond else "FAIL  ") + label + ("" if cond else "   " + str(detail)[:600]))
    if not cond: fails.append(label)

with urllib.request.urlopen(urllib.request.Request(BASE + "/alter", data=b'{"drop_op": "DATA"}'), timeout=60) as _r: _r.read()
r = post("/admin", "mutation($s: String!) { updateGQLSchema(input: {set: {schema: $s}}) { gqlSchema { schema } } }", {"s": SCHEMA})
assert not r.get("errors"), r
for _ in range(90):
    time.sleep(1)
    try:
        names = [f["name"] for f in gql('{ __schema { mutationType { fields { name } } } }')["data"]["__schema"]["mutationType"]["fields"]]
        if "trashNote" in names and "trashFile" in names and "deleteStatus" not in names: break
    except Exception: pass
time.sleep(2)

def one(q, v, path):
    d = data(q, v)
    for p in path: d = d[p]
    return d[0]["id"]
def company(name): return one('mutation($n: String!) { addCompany(input: [{name: $n}]) { company { id } } }', {"n": name}, ["addCompany", "company"])
def job(title, co): return one('mutation($t: String!, $c: ID!) { addJob(input: [{title: $t, forCompany: {id: $c}}]) { job { id } } }', {"t": title, "c": co}, ["addJob", "job"])
def note(text, *on): return one('mutation($t: String!, $o: [NoteOwnerRef]) { addNote(input: [{text: $t, forResource: $o}]) { note { id } } }', {"t": text, "o": [{"id": i} for i in on]}, ["addNote", "note"])
def file(name, *on): return one('mutation($n: String!, $o: [FileOwnerRef]) { addFile(input: [{name: $n, forResource: $o}]) { file { id } } }', {"n": name, "o": [{"id": i} for i in on]}, ["addFile", "file"])
def state(ids):
    """id -> 'live', 'trash' or 'gone', read straight from the store."""
    req = urllib.request.Request(BASE + "/query", data=("{ q(func: uid(%s)) { uid t: dgraph.type d: Record.deleted } }" % ", ".join(ids)).encode(), headers={"Content-Type": "application/dql"})
    with urllib.request.urlopen(req, timeout=60) as r: rows = json.loads(r.read())["data"]["q"]
    got = {x["uid"]: ("trash" if x.get("d") else "live") for x in rows if x.get("t")}
    return {i: got.get(i, "gone") for i in ids}
def unit_of(i):
    req = urllib.request.Request(BASE + "/query", data=("{ q(func: uid(%s)) { u: Record.inDeletion { uid } } }" % i).encode(), headers={"Content-Type": "application/dql"})
    with urllib.request.urlopen(req, timeout=60) as r: rows = json.loads(r.read())["data"]["q"]
    return rows[0]["u"]["uid"] if rows and rows[0].get("u") else None
def loop(mutation, u, first=50, limit=40):
    calls = []
    for _ in range(limit):
        r = gql('mutation($u: ID!, $n: Int!) { %s(filter: {id: [$u]}, first: $n) { numUids remaining } }' % mutation, {"u": u, "n": first})
        if r.get("errors"): return calls, r["errors"]
        p = r["data"][mutation]; calls.append((p["numUids"], p["remaining"]))
        if not p["numUids"] or (mutation != "trashDeletion" and not p["remaining"]): break
    return calls, None

def world(tag):
    """A company with two jobs, another company, notes on one or several of them, files on notes."""
    c = company(tag + "-c"); d = company(tag + "-d"); j1 = job(tag + "-j1", c); j2 = job(tag + "-j2", c)
    w = {"c": c, "d": d, "j1": j1, "j2": j2}
    w["n_c"] = note(tag + " on the company only", c)
    w["n_cj"] = note(tag + " on the company and one of its jobs", c, j1)
    w["n_cd"] = note(tag + " on the company and on another company", c, d)
    w["n_j"] = note(tag + " on a job only", j1)
    w["f_n"] = file(tag + " on the company's note only", w["n_c"])
    w["f_shared"] = file(tag + " on the company's note and on the shared note", w["n_c"], w["n_cd"])
    return w
GOES = ["c", "j1", "j2", "n_c", "n_cj", "n_j", "f_n"]; STAYS = ["d", "n_cd", "f_shared"]
def states(w): s = state(list(w.values())); return {k: s[w[k]] for k in w}
def expect(w, trash, live=(), gone=()):
    s = states(w)
    return all(s[k] == "trash" for k in trash) and all(s[k] == "live" for k in live) and all(s[k] == "gone" for k in gone), s

# ---- the whole of it, in one call
w = world("a")
r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids } }', {"c": w["c"]})
good, s = expect(w, GOES, STAYS)
ok("a company goes with its jobs, and with the notes and files nothing else holds that stays", not r.get("errors") and good, (r, s))
ok("a note on the company and on one of its jobs goes: both are going", s["n_cj"] == "trash", s)
ok("a note that another company holds stays, and so does the file it holds", s["n_cd"] == "live" and s["f_shared"] == "live", s)
d = data('query($n: ID!) { getNote(id: $n) { forResource { id } } queryNote(filter: {deleted: false}) { id } }', {"n": w["n_cd"]})
unit = unit_of(w["c"])
ok("everything that went is in the one deletion", all(unit_of(w[k]) == unit for k in GOES) and unit_of(w["n_cd"]) is None, {k: unit_of(w[k]) for k in w})

r = gql('mutation($n: ID!) { restoreNote(filter: {id: [$n]}) { numUids } }', {"n": w["n_c"]})
ok("a note is not restored while every record it is on is in the Trash", "every record it is on" in err(r) and states(w)["n_c"] == "trash", r)
r = gql('mutation($n: ID!) { restoreFile(filter: {id: [$n]}) { numUids } }', {"n": w["f_n"]})
ok("nor a file whose only note is in the Trash", "every record it is on" in err(r), r)

r = gql('mutation($t: String!, $c: ID!) { addNote(input: [{text: $t, forResource: [{id: $c}]}]) { numUids } }', {"t": "late", "c": w["c"]})
ok("a new note cannot be put on a company in the Trash and on nothing else", bool(r.get("errors")), r)
r = gql('mutation($t: String!, $c: ID!, $d: ID!) { addNote(input: [{text: $t, forResource: [{id: $c}, {id: $d}]}]) { note { id } } }', {"t": "late, shared", "c": w["c"], "d": w["d"]})
ok("but can be put on it and on a company that is not", not r.get("errors"), r)

calls, e = loop("restoreDeletion", unit)
good, s = expect(w, [], GOES + STAYS)
ok("restoring the deletion brings all of it back, owners first, and the deletion goes: %s" % calls, e is None and good and unit_of(w["c"]) is None, (calls, e, s))

# ---- the other holder goes too: the shared note follows, and comes back with either
r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids } }', {"c": w["c"]})
r2 = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids } }', {"c": w["d"]})
s = states(w)
ok("when the other company goes as well, the note they shared goes with it, and its file", not r.get("errors") and not r2.get("errors") and s["n_cd"] == "trash" and s["f_shared"] == "trash", (r2, s))
ok("it is in the second deletion", unit_of(w["n_cd"]) == unit_of(w["d"]) != unit_of(w["c"]), (unit_of(w["n_cd"]), unit_of(w["d"]), unit_of(w["c"])))
calls, e = loop("restoreDeletion", unit_of(w["d"]))
s = states(w)
ok("restoring the second company brings the shared note and its file back, though the first is still in the Trash",
   e is None and s["d"] == "live" and s["n_cd"] == "live" and s["f_shared"] == "live" and s["c"] == "trash" and s["n_c"] == "trash", (calls, e, s))

# ---- for good
u = unit_of(w["c"])
calls, e = loop("deleteDeletion", u)
good, s = expect(w, [], STAYS, GOES)
ok("deleting the first company for good removes what went with it and leaves what the other holds: %s" % calls, e is None and good, (calls, e, s))
d = data('query($n: ID!, $f: ID!) { getNote(id: $n) { forResource { id } } getFile(id: $f) { forResource { id } } }', {"n": w["n_cd"], "f": w["f_shared"]})
ok("the note they shared no longer points at the company that is gone, nor its file at the note that is gone",
   [x["id"] for x in d["getNote"]["forResource"]] == [w["d"]] and [x["id"] for x in d["getFile"]["forResource"]] == [w["n_cd"]], d)

# ---- in slices
w = world("b")
r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}, first: 1) { numUids } }', {"c": w["c"]})
s = states(w)
ok("started in slices of 1: the company, one job, one note of its own; the note it shares with a job of its own waits for that job",
   not r.get("errors") and s["c"] == "trash" and [s["j1"], s["j2"]].count("trash") == 1 and s["n_cd"] == "live", (r, s))
calls, e = loop("trashDeletion", unit_of(w["c"]), first=1)
good, s = expect(w, GOES, STAYS)
ok("carried on, a slice a call, it ends where the whole delete ends: %s" % calls, e is None and good, (calls, e, s))
d = data('query($u: ID!) { getDeletion(id: $u) { pending } }', {"u": unit_of(w["c"])})
ok("and the mark is off: a note that stays is not something left to take", d["getDeletion"]["pending"] is False, d)
calls, e = loop("restoreDeletion", unit_of(w["c"]), first=2)
good, s = expect(w, [], GOES + STAYS)
ok("restored in slices of 2, owners before what they hold: %s" % calls, e is None and good, (calls, e, s))

# ---- an item on its own
r = gql('mutation($n: ID!) { trashNote(filter: {id: [$n]}) { numUids } }', {"n": w["n_c"]})
s = states(w)
ok("a note put in the Trash on its own takes the file only it holds, and leaves the one another note holds", not r.get("errors") and s["n_c"] == "trash" and s["f_n"] == "trash" and s["f_shared"] == "live" and s["c"] == "live", (r, s))
r = gql('mutation($n: ID!) { restoreNote(filter: {id: [$n]}) { numUids } }', {"n": w["n_c"]})
ok("and is restored on its own, its company being out of the Trash", not r.get("errors") and r["data"]["restoreNote"]["numUids"] == 1, r)
calls, e = loop("restoreDeletion", unit_of(w["f_n"]) or "0x0") if unit_of(w["f_n"]) else ([], None)
good, s = expect(w, [], GOES + STAYS)
ok("its file comes back with what is left of the deletion", e is None and good, (calls, e, s))

print("\nALL PASSED" if not fails else "\nFAILED: %d" % len(fails))
sys.exit(1 if fails else 0)
