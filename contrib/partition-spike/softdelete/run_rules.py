"""The verbs' own rules and an owned record that stops its owner's delete, end to end,
against the throwaway alpha (ports +400). Loads its own schema."""
import json, sys, time, urllib.request
BASE = "http://localhost:8480"
SCHEMA = """
interface Record @softDelete(flag: "deleted", unit: "inDeletion") {
    id: ID!
    deleted: Boolean @search @default(add: {value: "false"})
    inDeletion: Deletion @hasInverse(field: hasRecord) @default(update: {expr: "input.deleted != nil && input.deleted && input.inDeletion == nil ? {} : nil"})
}
type Deletion { id: ID!  hasRecord: [Record] }
enum AdStatus { DRAFT ACTIVE SCHEDULED CLOSED }
type Company implements Record {
    name: String @search(by: [hash])
    hasJob: [Job] @cascadeDelete(soft: true) @hasInverse(field: forCompany)
}
type Job implements Record {
    title: String @search(by: [hash])
    forCompany: Company
    hasAd: [Ad] @cascadeDelete(soft: true, refuseIf: "{ status: { in: [ACTIVE, SCHEDULED] } }", refuseReason: "close its ads first") @hasInverse(field: forJob)
}
type Ad implements Record {
    # @oldValue: a rule is asked about a field only where the record's stored value is read
    title: String @oldValue @validate(update: {expr: "len(after.title) <= 5", reason: "title is too long"})
    status: AdStatus @search @oldValue @validate(trash: {expr: "before.status != 'ACTIVE'", reason: "close it first"})
    forJob: Job
}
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
def refused(label, r, want):
    ok(label, want in json.dumps(r.get("errors") or ""), r)
# what an earlier scenario left in the Trash would be counted below as written by this one
with urllib.request.urlopen(urllib.request.Request(BASE + "/alter", data=b'{"drop_op": "DATA"}'), timeout=60) as _r: _r.read()
r = post("/admin", "mutation($s: String!) { updateGQLSchema(input: {set: {schema: $s}}) { gqlSchema { schema } } }", {"s": SCHEMA})
assert not r.get("errors"), r
for _ in range(90):
    time.sleep(1)
    try:
        names = [f["name"] for f in gql('{ __schema { mutationType { fields { name } } } }')["data"]["__schema"]["mutationType"]["fields"]]
        if "trashAd" in names and "trashApplication" not in names: break
    except Exception: pass
time.sleep(2)
co = data('mutation { addCompany(input: [{name: "rules"}]) { company { id } } }')["addCompany"]["company"][0]["id"]
job = data('mutation($c: ID!) { addJob(input: [{title: "rules", forCompany: {id: $c}}]) { job { id } } }', {"c": co})["addJob"]["job"][0]["id"]
def ad(title, status):
    return data('mutation($j: ID!, $t: String!, $s: AdStatus!) { addAd(input: [{title: $t, status: $s, forJob: {id: $j}}]) { ad { id } } }', {"j": job, "t": title, "s": status})["addAd"]["ad"][0]["id"]
long_draft, active = ad("a title that is too long", "DRAFT"), ad("live", "ACTIVE")
T = 'mutation($a: ID!) { trashAd(filter: {id: [$a]}) { numUids } }'; R = 'mutation($a: ID!) { restoreAd(filter: {id: [$a]}) { numUids } }'

refused("an update of the long-titled ad is held to the rule for an update", gql('mutation($a: ID!) { updateAd(input: {filter: {id: [$a]}, set: {deleted: true}}) { numUids } }', {"a": long_draft}), "title is too long")
r = gql(T, {"a": long_draft}); ok("trashAd is not: the ad goes to the Trash", not r.get("errors") and r["data"]["trashAd"]["numUids"] == 1, r)
r = gql(R, {"a": long_draft}); ok("and restoreAd brings it back", not r.get("errors") and r["data"]["restoreAd"]["numUids"] == 1, r)
refused("trashAd on the active ad is held to the rule for a trash", gql(T, {"a": active}), "close it first")
refused("the job of the active ad cannot be put in the Trash", gql('mutation($j: ID!) { trashJob(filter: {id: [$j]}) { numUids } }', {"j": job}), "Job cannot be deleted while a Ad it owns stops it")
refused("nor the company, two levels up", gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids } }', {"c": co}), "close its ads first")
refused("nor the company in slices", gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}, first: 1) { numUids } }', {"c": co}), "close its ads first")
d = data('{ c: aggregateCompany(filter: {deleted: true}) { count } j: aggregateJob(filter: {deleted: true}) { count } d: aggregateDeletion { count } }')
ok("nothing was written by the refused deletes", (d["c"]["count"], d["j"]["count"]) == (0, 0), d)
data('mutation($a: ID!) { updateAd(input: {filter: {id: [$a]}, set: {status: CLOSED, title: "shut"}}) { numUids } }', {"a": active})
r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids } }', {"c": co})
d = data('{ c: aggregateCompany(filter: {deleted: true}) { count } j: aggregateJob(filter: {deleted: true}) { count } a: aggregateAd(filter: {deleted: true}) { count } }')
ok("once the ad is closed the company goes, with its job and both ads", not r.get("errors") and (d["c"]["count"], d["j"]["count"], d["a"]["count"]) == (1, 1, 2), (r, d))
print("\nALL PASSED" if not fails else "\nFAILED: %d" % len(fails))
sys.exit(1 if fails else 0)
