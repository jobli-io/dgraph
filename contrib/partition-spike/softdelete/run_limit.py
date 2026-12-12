"""The size limit, end to end, against the throwaway alpha (ports +400). Loads its own schema."""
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
type Deletion { id: ID!  hasRecord: [Binned] }
type Company implements Record & Binned {
    name: String @search(by: [hash])
    hasJob: [Job] @cascadeDelete(soft: true) @hasInverse(field: forCompany)
}
type Job implements Record & Binned {
    title: String @search(by: [hash])
    forCompany: Company
    hasApplication: [Application] @cascadeDelete(soft: true) @hasInverse(field: forJob)
}
type Application implements Record & Binned { note: String  forJob: Job }
"""
fails = []
def post(path, q, v=None):
    body = json.dumps({"query": q, "variables": v or {}}).encode()
    req = urllib.request.Request(BASE + path, data=body, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=60) as r:
        return json.loads(r.read())
def gql(q, v=None): return post("/graphql", q, v)
def data(q, v=None):
    r = gql(q, v); assert not r.get("errors"), r["errors"]; return r["data"]
def ok(label, cond, detail=""):
    print(("PASS  " if cond else "FAIL  ") + label + ("" if cond else "   " + str(detail)[:400]))
    if not cond: fails.append(label)
r = post("/admin", "mutation($s: String!) { updateGQLSchema(input: {set: {schema: $s}}) { gqlSchema { schema } } }", {"s": SCHEMA})
assert not r.get("errors"), r
for _ in range(60):
    time.sleep(1)
    names = [f["name"] for f in (gql('{ __schema { mutationType { fields { name } } } }').get("data") or {}).get("__schema", {}).get("mutationType", {}).get("fields", [])]
    if "trashApplication" in names and "trashContact" not in names: break
time.sleep(2)
def company(name, jobs, apps):
    c = data('mutation($n: String!) { addCompany(input: [{name: $n}]) { company { id } } }', {"n": name})["addCompany"]["company"][0]["id"]
    js = [j["id"] for j in data('mutation($i: [AddJobInput!]!) { addJob(input: $i) { job { id } } }', {"i": [{"title": name, "forCompany": {"id": c}} for _ in range(jobs)]})["addJob"]["job"]]
    if apps:
        data('mutation($i: [AddApplicationInput!]!) { addApplication(input: $i) { numUids } }', {"i": [{"note": name, "forJob": {"id": j}} for j in js for _ in range(apps)]})
    return c
def flagged(name):
    d = data('query($n: String!) { c: aggregateCompany(filter: {name: {eq: $n}, deleted: true}) { count } j: aggregateJob(filter: {title: {eq: $n}, deleted: true}) { count } d: aggregateDeletion { count } }', {"n": name})
    return d["c"]["count"], d["j"]["count"], d["d"]["count"]
TRASH = 'mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids } }'

within = company("within", 4, 0)
before = flagged("within")[2]
r = gql(TRASH, {"c": within})
ok("four owned records, limit five: it goes", not r.get("errors") and flagged("within")[:2] == (1, 4), (r, flagged("within")))
ok("and one unit was made", flagged("within")[2] == before + 1)

far = company("far", 8, 0)
before = flagged("far")[2]
r = gql(TRASH, {"c": far})
msg = json.dumps(r.get("errors") or "")
ok("eight owned records of one kind: refused", "more than 5 records would go with it, and the limit is 5" in msg, msg or r)
ok("nothing was flagged and no unit was made", flagged("far") == (0, 0, before), flagged("far"))

spread = company("spread", 3, 1)          # three jobs and three applications: six, no kind over five
before = flagged("spread")[2]
r = gql(TRASH, {"c": spread})
msg = json.dumps(r.get("errors") or "")
ok("six owned records over two kinds: refused with the count", "6 records would go with it, and the limit is 5" in msg, msg or r)
ok("nothing is left flagged and no unit is left", flagged("spread") == (0, 0, before), flagged("spread"))

r = gql(TRASH, {"c": far})
ok("the refused company can still be refused again, not half deleted", "limit is 5" in json.dumps(r.get("errors") or ""), r)
print("\nALL PASSED" if not fails else "\nFAILED: %d" % len(fails))
sys.exit(1 if fails else 0)
