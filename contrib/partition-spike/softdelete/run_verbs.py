"""trash{X} and restore{X}, end to end, against the throwaway alpha (ports +400).
Run after run_it.py: it uses the schema that script loads."""
import json, sys, urllib.request
BASE = "http://localhost:8480"
fails = []
def gql(q, v=None):
    body = json.dumps({"query": q, "variables": v or {}}).encode()
    req = urllib.request.Request(BASE + "/graphql", data=body, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=60) as r:
        return json.loads(r.read())
def ok(label, cond, detail=""):
    print(("PASS  " if cond else "FAIL  ") + label + ("" if cond else "   " + str(detail)[:300]))
    if not cond: fails.append(label)
def data(q, v=None):
    r = gql(q, v)
    assert not r.get("errors"), r["errors"]
    return r["data"]
def refused(label, q, v, want):
    r = gql(q, v)
    msg = json.dumps(r.get("errors") or "")
    ok(label, want in msg, msg or r)

s = gql('{ __schema { mutationType { fields { name args { name type { name kind ofType { name } } } type { name } } } } }')["data"]["__schema"]["mutationType"]["fields"]
names = {f["name"]: f for f in s}
ok("trashCompany and restoreCompany are in the schema", "trashCompany" in names and "restoreCompany" in names)
ok("on the unit's type the verbs are the slice mutations", names["trashDeletion"]["type"]["name"] == "DeletionSlicePayload" and names["restoreDeletion"]["type"]["name"] == "DeletionSlicePayload", names.get("trashDeletion"))
ok("trashCompany takes a filter, a unit and a slice size, and answers as the update does",
   [a["name"] for a in names["trashCompany"]["args"]] == ["filter", "inDeletion", "first"] and names["trashCompany"]["type"]["name"] == "UpdateCompanyPayload", names.get("trashCompany"))
ok("restoreCompany takes a filter only", [a["name"] for a in names["restoreCompany"]["args"]] == ["filter"])

co = data('mutation { addCompany(input: [{name: "verbs"}]) { company { id } } }')["addCompany"]["company"][0]["id"]
jobs = [j["id"] for j in data('mutation($c: ID!) { addJob(input: [{title: "j1", forCompany: {id: $c}}, {title: "j2", forCompany: {id: $c}}]) { job { id } } }', {"c": co})["addJob"]["job"]]
cand = data('mutation { addCandidate(input: [{name: "verbs"}]) { candidate { id } } }')["addCandidate"]["candidate"][0]["id"]
app = data('mutation($j: ID!, $c: ID!) { addApplication(input: [{note: "a", forJob: {id: $j}, hasCandidate: {id: $c}}]) { application { id } } }', {"j": jobs[0], "c": cand})["addApplication"]["application"][0]["id"]
contact = data('mutation { addContact(input: [{name: "verbs"}]) { contact { id } } }')["addContact"]["contact"][0]["id"]

r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids company { id deleted deletedAt deletedDirectly inDeletion { id } } } }', {"c": co})
ok("trashCompany runs", not r.get("errors"), r.get("errors"))
unit = r["data"]["trashCompany"]["company"][0]["inDeletion"]["id"] if not r.get("errors") else None
st = data('query($j: [ID!], $a: [ID!]) { queryJob(filter: {id: $j}) { deleted inDeletion { id } deletedDirectly } queryApplication(filter: {id: $a}) { deleted inDeletion { id } deletedDirectly } }', {"j": jobs, "a": [app]})
ok("its jobs and their application went with it, into the same unit",
   all(x["deleted"] and x["inDeletion"]["id"] == unit and x["deletedDirectly"] is None for x in st["queryJob"] + st["queryApplication"]), st)
ok("the company is marked as the one picked", r["data"]["trashCompany"]["company"][0]["deletedDirectly"] is True, r)

r = gql('mutation($c: ID!, $u: ID) { trashContact(filter: {id: [$c]}, inDeletion: $u) { contact { inDeletion { id } deletedDirectly } } }', {"c": contact, "u": unit})
ok("trashContact into the same unit, picked too", not r.get("errors") and r["data"]["trashContact"]["contact"][0]["inDeletion"]["id"] == unit and r["data"]["trashContact"]["contact"][0]["deletedDirectly"] is True, r)

r = gql('mutation($c: ID!) { trashCompany(filter: {id: [$c]}) { numUids } }', {"c": co})
ok("a second trash of the company takes nothing, with no error", not r.get("errors") and r["data"]["trashCompany"]["numUids"] == 0, r)
refused("restoring a job while its company is in the Trash is refused", 'mutation($j: ID!) { restoreJob(filter: {id: [$j]}) { numUids } }', {"j": jobs[0]}, "Company")
refused("deleteCandidate on a live candidate is refused", 'mutation($c: ID!) { deleteCandidate(filter: {id: [$c]}) { numUids } }', {"c": cand}, "deleted")

r = gql('mutation($c: ID!) { restoreCompany(filter: {id: [$c]}) { company { deleted deletedAt deletedDirectly inDeletion { id } } } }', {"c": co})
c = (r.get("data") or {}).get("restoreCompany", {}).get("company", [{}])[0]
ok("restoreCompany brings the company back and takes its stamps off", not r.get("errors") and c.get("deleted") is False and c.get("deletedAt") is None and c.get("inDeletion") is None and c.get("deletedDirectly") is None, r)
r = gql('mutation($j: [ID!]) { restoreJob(filter: {id: $j}) { numUids job { deleted deletedDirectly } } }', {"j": jobs})
ok("then its jobs", not r.get("errors") and all(j["deleted"] is False and j["deletedDirectly"] is None for j in r["data"]["restoreJob"]["job"]), r)
r = gql('mutation($a: ID!) { restoreApplication(filter: {id: [$a]}) { application { deleted } } }', {"a": app})
ok("then the application", not r.get("errors") and r["data"]["restoreApplication"]["application"][0]["deleted"] is False, r)

r = gql('mutation($c: ID!) { updateCompany(input: {filter: {id: [$c]}, set: {deleted: true}}) { company { deleted } } }', {"c": co})
ok("the update of the flag still works beside the verbs", not r.get("errors") and r["data"]["updateCompany"]["company"][0]["deleted"] is True, r)
print("\nALL PASSED" if not fails else "\nFAILED: %d" % len(fails))
sys.exit(1 if fails else 0)
