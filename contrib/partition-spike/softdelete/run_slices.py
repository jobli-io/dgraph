"""Soft delete in slices, end to end, against the throwaway alpha (ports +400). Loads its own schema."""
import json, sys, time, urllib.request
BASE = "http://localhost:8480"
SCHEMA = """
interface Record @softDelete(flag: "deleted", at: "deletedAt") {
    id: ID!
    deleted: Boolean @search @default(add: {value: "false"})
    deletedAt: DateTime @default(update: {expr: "input.deleted != nil && input.deleted ? now() : nil"})
}
interface Binned @softDelete(unit: "inDeletion", picked: "deletedDirectly", required: true, limit: 5) {
    id: ID!
    inDeletion: Deletion @hasInverse(field: hasRecord) @default(update: {expr: "input.deleted != nil && input.deleted && input.inDeletion == nil ? {} : nil"})
    deletedDirectly: Boolean
}
type Deletion { id: ID!  hasRecord: [Binned] @restrictDelete }
type Company implements Record & Binned {
    name: String @search(by: [hash])
    hasJob: [Job] @cascadeDelete(soft: true) @hasInverse(field: forCompany)
}
type Job implements Record & Binned {
    title: String @search(by: [hash])
    forCompany: Company
    hasApplication: [Application] @cascadeDelete(soft: true) @hasInverse(field: forJob)
}
type Candidate implements Record & Binned {
    name: String @search(by: [hash])
    hasApplication: [Application] @cascadeDelete(soft: true)
}
type Application implements Record & Binned {
    note: String @search(by: [hash])
    forJob: Job
    hasCandidate: Candidate @hasInverse(field: hasApplication)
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
def ok(label, cond, detail=""):
    print(("PASS  " if cond else "FAIL  ") + label + ("" if cond else "   " + str(detail)[:500]))
    if not cond: fails.append(label)
r = post("/admin", "mutation($s: String!) { updateGQLSchema(input: {set: {schema: $s}}) { gqlSchema { schema } } }", {"s": SCHEMA})
assert not r.get("errors"), r
for _ in range(90):
    time.sleep(1)
    try:
        fields = {f["name"]: f for f in gql('{ __schema { mutationType { fields { name args { name } type { name } } } } }')["data"]["__schema"]["mutationType"]["fields"]}
        if "trashDeletion" in fields and "deleteStatus" not in fields: break
    except Exception: pass
time.sleep(2)

ok("the unit's type has the three slice mutations",
   [a["name"] for a in fields["trashDeletion"]["args"]] == ["filter", "first"] and fields["trashDeletion"]["type"]["name"] == "DeletionSlicePayload"
   and [a["name"] for a in fields["restoreDeletion"]["args"]] == ["filter", "first"]
   and [a["name"] for a in fields["deleteDeletion"]["args"]] == ["filter", "first"], {k: fields[k] for k in ("trashDeletion", "restoreDeletion", "deleteDeletion")})
ok("trashCompany takes a slice size", [a["name"] for a in fields["trashCompany"]["args"]] == ["filter", "inDeletion", "first"], fields["trashCompany"])

def build(name, jobs, apps):
    c = data('mutation($n: String!) { addCompany(input: [{name: $n}]) { company { id } } }', {"n": name})["addCompany"]["company"][0]["id"]
    js = [j["id"] for j in data('mutation($i: [AddJobInput!]!) { addJob(input: $i) { job { id } } }', {"i": [{"title": name, "forCompany": {"id": c}} for _ in range(jobs)]})["addJob"]["job"]]
    data('mutation($i: [AddApplicationInput!]!) { addApplication(input: $i) { numUids } }', {"i": [{"note": name, "forJob": {"id": j}} for j in js for _ in range(apps)]})
    return c, js
def counts(name):
    d = data('''query($n: String!) {
        c: aggregateCompany(filter: {name: {eq: $n}}) { count }  cd: aggregateCompany(filter: {name: {eq: $n}, deleted: true}) { count }
        j: aggregateJob(filter: {title: {eq: $n}}) { count }     jd: aggregateJob(filter: {title: {eq: $n}, deleted: true}) { count }
        a: aggregateApplication(filter: {note: {eq: $n}}) { count } ad: aggregateApplication(filter: {note: {eq: $n}, deleted: true}) { count } }''', {"n": name})
    return {k: v["count"] for k, v in d.items()}
def held(u):
    d = data('query($u: ID!) { getDeletion(id: $u) { hasRecord { id } } }', {"u": u})["getDeletion"]
    return None if d is None else len(d["hasRecord"])
def loop(mutation, u, first, limit=40):
    calls = []
    for _ in range(limit):
        r = gql('mutation($u: ID!, $n: Int!) { %s(filter: {id: [$u]}, first: $n) { numUids remaining } }' % mutation, {"u": u, "n": first})
        if r.get("errors"): return calls, r["errors"]
        p = r["data"][mutation]; calls.append((p["numUids"], p["remaining"]))
        # A restore and a delete are done when nothing remains: the call that takes the last
        # record removes the deletion, and one more call would find none. A trash goes down
        # a level a call, and its `remaining` is of that level: it is done when a call takes
        # nothing. Any of them that takes nothing has nothing it can take now.
        if not p["numUids"] or (mutation != "trashDeletion" and not p["remaining"]): break
    return calls, None

# ---- a delete that is too big for one step
co, jobs = build("big", 3, 4)
r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids } }', {"c": co})
ok("in one step it is refused, and nothing is written", "limit is 5" in json.dumps(r.get("errors") or "") and counts("big")["cd"] == 0, r)
r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}, first: 9) { numUids } }', {"c": co})
ok("a slice bigger than the limit is refused", "slices of 9: the limit is 5" in json.dumps(r.get("errors") or ""), r)

r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}, first: 2) { company { deletedDirectly inDeletion { id } } } }', {"c": co})
ok("trashCompany(first: 2) starts it", not r.get("errors"), r)
unit = r["data"]["trashCompany"]["company"][0]["inDeletion"]["id"]
c = counts("big")
ok("the company and two of its jobs are in the Trash, no application yet", (c["cd"], c["jd"], c["ad"]) == (1, 2, 0) and held(unit) == 3, (c, held(unit)))
r = gql('mutation($c: ID!) { addJob(input: [{title: "late", forCompany: {id: $c}}]) { numUids } }', {"c": co})
ok("nothing new can be put under the company meanwhile", r.get("errors"), r)

calls, err = loop("trashDeletion", unit, 2)
c = counts("big")
ok("trashDeletion carries it on until nothing is left", err is None and (c["cd"], c["jd"], c["ad"]) == (1, 3, 12) and held(unit) == 16, (calls, err, c, held(unit)))
ok("each slice took at most two of each kind", all(n <= 4 for n, _ in calls) and calls[-1] == (0, 0), calls)
st = data('query($n: String!) { queryJob(filter: {title: {eq: $n}}) { deletedDirectly deletedAt inDeletion { id } } queryApplication(filter: {note: {eq: $n}}) { deletedDirectly deletedAt inDeletion { id } } }', {"n": "big"})
ok("every record carries the unit and a time, and only the company is marked as picked",
   all(x["inDeletion"]["id"] == unit and x["deletedAt"] and x["deletedDirectly"] is None for x in st["queryJob"] + st["queryApplication"]), st)
r = gql('mutation($a: ID!, $b: ID!) { trashDeletion(filter: {id: [$a, $b]}, first: 2) { numUids } }', {"a": unit, "b": "0x1"})

# ---- an application that also belongs to a candidate deleted on its own
cand = data('mutation { addCandidate(input: [{name: "k"}]) { candidate { id } } }')["addCandidate"]["candidate"][0]["id"]
co2, jobs2 = build("two", 1, 1)
app2 = data('mutation($j: ID!, $c: ID!) { addApplication(input: [{note: "shared", forJob: {id: $j}, hasCandidate: {id: $c}}]) { application { id } } }', {"j": jobs2[0], "c": cand})["addApplication"]["application"][0]["id"]
u_cand = data('mutation($c: ID!) { trashCandidate(filter: {id: [$c]}) { candidate { inDeletion { id } } } }', {"c": cand})["trashCandidate"]["candidate"][0]["inDeletion"]["id"]
u_two = data('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { company { inDeletion { id } } } }', {"c": co2})["trashCompany"]["company"][0]["inDeletion"]["id"]
calls, err = loop("restoreDeletion", u_cand, 5, limit=3)
ok("restoring the candidate's deletion brings the candidate back, and the application that waits is told, not 0 done and 1 left",
   calls == [(1, 1)] and "took nothing, and 1 records are left" in json.dumps(err or ""), (calls, err))

# ---- restore, owners first
calls, err = loop("restoreDeletion", unit, 4)
c = counts("big")
ok("restoreDeletion brings everything back, and the deletion goes with its last record", err is None and (c["cd"], c["jd"], c["ad"]) == (0, 0, 0) and held(unit) is None, (calls, err, c, held(unit)))
ok("owners first: the company, then its jobs, then their applications", [n for n, _ in calls][:2] == [1, 3] and calls[-1][1] == 0, calls)
calls, err = loop("restoreDeletion", u_two, 5)
calls2, err2 = loop("restoreDeletion", u_cand, 5)
ok("once the job is back the waiting application is restored", err is None and err2 is None and calls2[0][0] == 1 and calls2[-1][1] == 0, (calls, calls2, err, err2))

# ---- delete for good, leaves first
r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}, first: 5) { company { inDeletion { id } } } }', {"c": co})
unit3 = r["data"]["trashCompany"]["company"][0]["inDeletion"]["id"]
calls, err = loop("trashDeletion", unit3, 5)
ok("the company is in the Trash again, whole", err is None and held(unit3) == 16, (calls, err, held(unit3)))
r = gql('mutation($u: ID!) { deleteDeletion(filter: {id: [$u]}) { numUids } }', {"u": unit3})
ok("a deletion that holds records is not deleted in one step", "cannot be deleted while" in json.dumps(r.get("errors") or "") and held(unit3) == 16, r)
steps = []
for _ in range(20):
    r = gql('mutation($u: ID!) { deleteDeletion(filter: {id: [$u]}, first: 5) { numUids remaining } }', {"u": unit3})
    if r.get("errors"): steps.append(r["errors"]); break
    steps.append((r["data"]["deleteDeletion"]["numUids"], r["data"]["deleteDeletion"]["remaining"]))
    if held(unit3) is None: break
ok("the other deletions went with their last record: none is left empty", held(unit) is None and held(u_cand) is None and held(u_two) is None, (held(unit), held(u_cand), held(u_two)))
r = gql('mutation($u: ID!) { restoreDeletion(filter: {id: [$u]}, first: 5) { numUids remaining } }', {"u": unit})
ok("a call on a deletion that is gone is told so, not 0 done and 0 left", "did nothing" in json.dumps(r.get("errors") or ""), r)
r = gql('mutation @dryRun { deleteDeletion(filter: {id: ["%s"]}, first: 5) { numUids remaining } }' % unit3)
ok("a dry run of a slice is refused", "@dryRun" in json.dumps(r.get("errors") or ""), r)
c = counts("big")
ok("deleteDeletion removes everything for good, then the deletion", held(unit3) is None and (c["c"], c["j"], c["a"]) == (0, 0, 0), (steps, c, held(unit3)))
left = [r for _, r in steps]
ok("leaves first, a slice at a time: what is left only goes down, and the call that takes the last record removes the deletion",
   # the first slice is five applications. After it a job may or may not have lost all of its own,
   # by the order the records were made in, so a later slice is five applications with or without a job
   steps[0] == (5, 11) and left == sorted(left, reverse=True) and left[-1] == 0
   and all(n <= 10 for n, _ in steps[:-1]) and steps[-1][0] >= 2 and sum(n for n, _ in steps) == 17, steps)
print("\nALL PASSED" if not fails else "\nFAILED: %d" % len(fails))
sys.exit(1 if fails else 0)
