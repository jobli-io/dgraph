"""@restrictDelete, end to end, against the throwaway alpha (ports +400). Loads its own schema."""
import json, sys, time, urllib.request
BASE = "http://localhost:8480"
SCHEMA = """
type Folder { id: ID!  name: String  hasStatus: [Status] @cascadeDelete }
type Status {
    id: ID!
    name: String @search(by: [hash])
    usedBy: [Ticket] @restrictDelete @hasInverse(field: status)
}
type Ticket { id: ID!  title: String @search(by: [hash])  status: Status }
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
for _ in range(90):
    time.sleep(1)
    try:
        names = [f["name"] for f in gql('{ __schema { mutationType { fields { name } } } }')["data"]["__schema"]["mutationType"]["fields"]]
        if "deleteStatus" in names and "trashCompany" not in names: break
    except Exception: pass
time.sleep(2)
def count(name):
    return data('query($n: String!) { aggregateStatus(filter: {name: {eq: $n}}) { count } }', {"n": name})["aggregateStatus"]["count"]
DEL = 'mutation($s: ID!) { deleteStatus(filter: {id: [$s]}) { numUids } }'

used = data('mutation { addStatus(input: [{name: "used"}]) { status { id } } }')["addStatus"]["status"][0]["id"]
free = data('mutation { addStatus(input: [{name: "free"}]) { status { id } } }')["addStatus"]["status"][0]["id"]
ticket = data('mutation($s: ID!) { addTicket(input: [{title: "t", status: {id: $s}}]) { ticket { id } } }', {"s": used})["addTicket"]["ticket"][0]["id"]

r = gql(DEL, {"s": free})
ok("a status nothing refers to is deleted", not r.get("errors") and count("free") == 0, r)
r = gql(DEL, {"s": used})
msg = json.dumps(r.get("errors") or "")
ok("a status a ticket refers to is refused", "cannot be deleted while a Ticket refers to it (usedBy)" in msg, msg or r)
ok("and it is still there, with its ticket", count("used") == 1 and
   data('query($t: ID!) { getTicket(id: $t) { status { name } } }', {"t": ticket})["getTicket"]["status"]["name"] == "used")

r = gql('mutation($a: ID!, $b: ID!) { deleteStatus(filter: {id: [$a, $b]}) { numUids } }', {"a": used, "b": data('mutation { addStatus(input: [{name: "also"}]) { status { id } } }')["addStatus"]["status"][0]["id"]})
ok("a delete of two, one of them referred to, removes neither", "cannot be deleted" in json.dumps(r.get("errors") or "") and count("used") == 1 and count("also") == 1, r)

other = data('mutation { addStatus(input: [{name: "other"}]) { status { id } } }')["addStatus"]["status"][0]["id"]
data('mutation($t: ID!, $s: ID!) { updateTicket(input: {filter: {id: [$t]}, set: {status: {id: $s}}}) { numUids } }', {"t": ticket, "s": other})
r = gql(DEL, {"s": used})
ok("once the ticket is moved off, the status is deleted", not r.get("errors") and count("used") == 0, r)

folder = data('mutation($s: ID!) { addFolder(input: [{name: "f", hasStatus: [{id: $s}]}]) { folder { id } } }', {"s": other})["addFolder"]["folder"][0]["id"]
r = gql('mutation($f: ID!) { deleteFolder(filter: {id: [$f]}) { numUids } }', {"f": folder})
ok("a status removed with its owner goes, whatever refers to it", not r.get("errors") and count("other") == 0, (r, count("other")))
print("\nALL PASSED" if not fails else "\nFAILED: %d" % len(fails))
sys.exit(1 if fails else 0)
