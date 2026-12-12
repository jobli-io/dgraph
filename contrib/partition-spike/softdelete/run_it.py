"""End-to-end run of soft delete against a throwaway alpha (ports +400)."""
import json
import sys
import time
import urllib.request

BASE = "http://localhost:8480"

SCHEMA = '''
interface Record @softDelete(flag: "deleted", at: "deletedAt") {
    id: ID!
    deleted: Boolean @search @default(add: {value: "false"})
    deletedAt: DateTime @default(update: {expr: "input.deleted != nil && input.deleted ? now() : nil"})
}
interface Binned @softDelete(unit: "inDeletion", picked: "deletedDirectly", required: true) {
    id: ID!
    inDeletion: Deletion @hasInverse(field: hasRecord) @default(update: {expr: "input.deleted != nil && input.deleted && input.inDeletion == nil ? {} : nil"})
    deletedDirectly: Boolean
}
type Deletion {
    id: ID!
    note: String @default(add: {value: "made by the delete"})
    hasRecord: [Binned]
}
type Company implements Record & Binned {
    name: String @search(by: [hash])
    hasJob: [Job] @cascadeDelete(soft: true, authMode: "enforce") @hasInverse(field: forCompany)
    hasContact: [Contact] @hasInverse(field: forCompany)
}
type Job implements Record & Binned {
    title: String
    forCompany: Company
    hasApplication: [Application] @cascadeDelete(soft: true) @hasInverse(field: forJob)
}
type Candidate implements Record & Binned {
    name: String
    hasApplication: [Application] @cascadeDelete(soft: true)
}
type Application implements Record & Binned {
    note: String
    forJob: Job
    hasCandidate: Candidate! @hasInverse(field: hasApplication)
}
type Contact implements Record & Binned {
    name: String
    forCompany: [Company]
}
type Note implements Record {
    text: String
}
'''

failures = []


def post(path, query, variables=None):
    body = json.dumps({"query": query, "variables": variables or {}}).encode()
    req = urllib.request.Request(BASE + path, data=body, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=60) as r:
        return json.loads(r.read())


def gql(query, variables=None):
    return post("/graphql", query, variables)


def ok(query, variables=None):
    r = gql(query, variables)
    if r.get("errors"):
        raise SystemExit(f"UNEXPECTED ERROR for {query[:90]}...\n{json.dumps(r['errors'], indent=1)[:1500]}")
    return r["data"]


def refused(label, query, want):
    r = gql(query)
    msg = " | ".join(e.get("message", "") for e in r.get("errors") or [])
    check(label, want in msg, f"wanted refusal containing {want!r}, got: {msg or r.get('data')}")


def check(label, cond, detail=""):
    print(("PASS  " if cond else "FAIL  ") + label + ("" if cond else f"\n        {detail}"))
    if not cond:
        failures.append(label)


def state(ids):
    q = "query($ids: [ID!]) { queryBinned(filter: {id: $ids}) { id __typename ... on Record { deleted deletedAt } deletedDirectly inDeletion { id } } }"
    return {n["id"]: n for n in ok(q, {"ids": ids})["queryBinned"]}


def main():
    req = urllib.request.Request(BASE + "/alter", data=b'{"drop_op": "DATA"}')
    urllib.request.urlopen(req, timeout=60).read()
    r = post("/admin", "mutation($s: String!) { updateGQLSchema(input: {set: {schema: $s}}) { gqlSchema { schema } } }", {"s": SCHEMA})
    if r.get("errors"):
        raise SystemExit("schema refused: " + json.dumps(r["errors"])[:1500])
    # the alpha serves the new schema a moment after it has stored it: wait for it, as the
    # other scenarios do, where a fixed pause was not always long enough
    for _ in range(90):
        time.sleep(1)
        try:
            names = [f["name"] for f in post("/graphql", '{ __schema { mutationType { fields { name } } } }')["data"]["__schema"]["mutationType"]["fields"]]
            if "addCandidate" in names and "trashCompany" in names and "deleteStatus" not in names: break
        except Exception: pass
    time.sleep(2)

    d = ok('''mutation {
      addCompany(input: [{name: "Acme", hasJob: [{title: "J1"}, {title: "J2"}], hasContact: [{name: "T1"}]}]) {
        company { id hasJob(order: {asc: title}) { id title } hasContact { id } }
      }
      addCandidate(input: [{name: "K1"}]) { candidate { id } }
    }''')
    c1 = d["addCompany"]["company"][0]
    C1, J1, J2, T1 = c1["id"], c1["hasJob"][0]["id"], c1["hasJob"][1]["id"], c1["hasContact"][0]["id"]
    K1 = d["addCandidate"]["candidate"][0]["id"]
    d = ok('''mutation($j1: ID!, $j2: ID!, $k: ID!) {
      addApplication(input: [
        {note: "A1", forJob: {id: $j1}, hasCandidate: {id: $k}},
        {note: "A2", forJob: {id: $j2}, hasCandidate: {id: $k}}]) { application(order: {asc: note}) { id } }
    }''', {"j1": J1, "j2": J2, "k": K1})
    A1, A2 = [a["id"] for a in d["addApplication"]["application"]]
    everything = [C1, J1, J2, T1, K1, A1, A2]

    # 1. a soft delete takes what is owned
    d = ok("mutation($id: [ID!]) { updateCompany(input: {filter: {id: $id}, set: {deleted: true}}) { numUids } }", {"id": [C1]})
    check("soft delete of the company runs", d["updateCompany"]["numUids"] == 1, str(d))
    s = state(everything)
    gone = [C1, J1, J2, A1, A2]
    check("the company, its jobs and their applications are flagged", all(s[i]["deleted"] is True for i in gone), str(s))
    check("the candidate and the contact are untouched", s[K1]["deleted"] is False and s[T1]["deleted"] is False and s[K1]["inDeletion"] is None, str(s))
    units = {s[i]["inDeletion"]["id"] if s[i]["inDeletion"] else None for i in gone}
    check("all five carry one unit", len(units) == 1 and None not in units, str(units))
    U1 = units.pop()
    check("all five carry one time", len({s[i]["deletedAt"] for i in gone}) == 1 and s[C1]["deletedAt"], str(s))
    check("only the record that was picked is marked so",
          s[C1]["deletedDirectly"] is True and all(s[i]["deletedDirectly"] is None for i in [J1, J2, A1, A2]), str(s))
    d = ok("query($id: ID!) { getDeletion(id: $id) { note hasRecord { id } } }", {"id": U1})
    check("the unit holds the five", sorted(x["id"] for x in d["getDeletion"]["hasRecord"]) == sorted(gone), str(d))
    check("the unit was made by the schema's own defaults", d["getDeletion"]["note"] == "made by the delete", str(d))

    # 2. refusals
    refused("a second delete is refused",
            f'mutation {{ updateCompany(input: {{filter: {{id: ["{C1}"]}}, set: {{deleted: true}}}}) {{ numUids }} }}', "is already deleted")
    refused("an application is not restored under a deleted job",
            f'mutation {{ updateApplication(input: {{filter: {{id: ["{A1}"]}}, set: {{deleted: false}}}}) {{ numUids }} }}', "cannot be restored while its forJob is deleted")
    refused("an application is not added to a deleted job",
            f'mutation {{ addApplication(input: [{{note: "A3", forJob: {{id: "{J1}"}}, hasCandidate: {{id: "{K1}"}}}}]) {{ numUids }} }}', "cannot be tied to a deleted Job")
    d = ok('query { queryApplication(filter: {note: {eq: "A3"}}) { id } }') if False else None
    refused("a job is not added to a deleted company from the company's side",
            f'mutation {{ updateCompany(input: {{filter: {{id: ["{C1}"]}}, set: {{hasJob: [{{title: "J9"}}]}}}}) {{ numUids }} }}', "is deleted: a Job cannot be added to it")
    refused("a live company is not deleted for good",
            'mutation { addCompany(input: [{name: "Live"}]) { numUids } deleteCompany(filter: {name: {eq: "Live"}}) { numUids } }',
            "cannot be deleted for good while it is not deleted")
    d = ok('query { queryCompany(filter: {name: {eq: "Live"}}) { id } }')
    check("and it is still there", len(d["queryCompany"]) == 1, str(d))

    # 3. the candidate goes in a delete of its own; its applications stay where they are
    ok("mutation($id: [ID!]) { updateCandidate(input: {filter: {id: $id}, set: {deleted: true}}) { numUids } }", {"id": [K1]})
    s = state(everything)
    U2 = s[K1]["inDeletion"]["id"]
    check("the candidate has a unit of its own", U2 != U1, f"{U1} {U2}")
    check("its applications stay in the company's unit", s[A1]["inDeletion"]["id"] == U1 and s[A2]["inDeletion"]["id"] == U1, str(s))

    # 4. restore, from the top
    ok("mutation($id: [ID!]) { updateCompany(input: {filter: {id: $id}, set: {deleted: false}}) { numUids } }", {"id": [C1]})
    s = state(everything)
    check("the company is back, with its stamps off",
          s[C1]["deleted"] is False and s[C1]["deletedAt"] is None and s[C1]["inDeletion"] is None, str(s[C1]))
    check("what it owns waits to be restored", all(s[i]["deleted"] is True for i in [J1, J2, A1, A2]), str(s))
    ok("mutation($id: [ID!]) { updateJob(input: {filter: {id: $id}, set: {deleted: false}}) { numUids } }", {"id": [J1, J2]})
    refused("an application is not restored while its candidate is deleted",
            f'mutation {{ updateApplication(input: {{filter: {{id: ["{A1}", "{A2}"]}}, set: {{deleted: false}}}}) {{ numUids }} }}',
            "cannot be restored while its hasCandidate is deleted")
    ok("mutation($id: [ID!]) { updateCandidate(input: {filter: {id: $id}, set: {deleted: false}}) { numUids } }", {"id": [K1]})
    ok("mutation($id: [ID!]) { updateApplication(input: {filter: {id: $id}, set: {deleted: false}}) { numUids } }", {"id": [A1, A2]})
    s = state(everything)
    check("everything is back with no stamp left",
          all(s[i]["deleted"] is False and s[i]["deletedAt"] is None and s[i]["inDeletion"] is None and s[i]["deletedDirectly"] is None
              for i in everything), str(s))
    d = ok("query($a: ID!, $b: ID!) { a: getDeletion(id: $a) { hasRecord { id } } b: getDeletion(id: $b) { hasRecord { id } } }", {"a": U1, "b": U2})
    check("both units are empty", d["a"]["hasRecord"] == [] and d["b"]["hasRecord"] == [], str(d))

    # 5. a note has a flag and no unit: flagged and unflagged as before, with the time taken off
    d = ok('mutation { addNote(input: [{text: "n"}]) { note { id } } }')
    N1 = d["addNote"]["note"][0]["id"]
    ok("mutation($id: [ID!]) { updateNote(input: {filter: {id: $id}, set: {deleted: true}}) { numUids } }", {"id": [N1]})
    ok("mutation($id: [ID!]) { updateNote(input: {filter: {id: $id}, set: {deleted: true}}) { numUids } }", {"id": [N1]})
    ok("mutation($id: [ID!]) { updateNote(input: {filter: {id: $id}, set: {deleted: false}}) { numUids } }", {"id": [N1]})
    d = ok("query($id: ID!) { getNote(id: $id) { deleted deletedAt } }", {"id": N1})
    check("a type with a flag only is flagged twice without complaint and restored clean",
          d["getNote"] == {"deleted": False, "deletedAt": None}, str(d))

    # 6. delete for good: the company goes with what it owns, and the candidate lets go
    ok("mutation($id: [ID!]) { updateCompany(input: {filter: {id: $id}, set: {deleted: true}}) { numUids } }", {"id": [C1]})
    U3 = state([C1])[C1]["inDeletion"]["id"]
    d = ok("mutation($id: [ID!]) { deleteCompany(filter: {id: $id}) { numUids } }", {"id": [C1]})
    s = state(everything)
    check("the company, its jobs and their applications are gone", sorted(s) == sorted([K1, T1]), str(sorted(s)))
    d = ok("query($k: ID!, $t: ID!, $u: ID!) { getCandidate(id: $k) { hasApplication { id } } getContact(id: $t) { forCompany { id } } getDeletion(id: $u) { hasRecord { id } } }",
           {"k": K1, "t": T1, "u": U3})
    check("the candidate no longer points at the applications", d["getCandidate"]["hasApplication"] == [], str(d))
    check("the contact no longer points at the company", d["getContact"]["forCompany"] == [], str(d))
    check("the unit went with its last record", d["getDeletion"] is None, str(d))
    dq = post("/query", None) if False else None
    req = urllib.request.Request(BASE + "/query", data=("{ q(func: uid(%s)) { uid c: count(Candidate.hasApplication) } u(func: uid(%s)) { c: count(Deletion.hasRecord) } }" % (K1, U3)).encode(),
                                 headers={"Content-Type": "application/dql"})
    with urllib.request.urlopen(req, timeout=60) as r:
        raw = json.loads(r.read())["data"]
    check("no dangling edge is left on the candidate or the unit (DQL count)",
          all(n.get("c", 0) == 0 for n in raw.get("q", []) + raw.get("u", [])), str(raw))

    req = urllib.request.Request(BASE + "/query", data=b"{ q(func: has(Record.deleted)) @filter(NOT has(dgraph.type)) { uid } u(func: has(Binned.inDeletion)) @filter(NOT has(dgraph.type)) { uid } }",
                                 headers={"Content-Type": "application/dql"})
    with urllib.request.urlopen(req, timeout=60) as r:
        raw = json.loads(r.read())["data"]
    check("no node was made for an owned edge that found nothing", raw.get("q", []) == [] and raw.get("u", []) == [], str(raw))

    print()
    if failures:
        print(f"{len(failures)} FAILED: " + "; ".join(failures))
        sys.exit(1)
    print("ALL PASSED")


if __name__ == "__main__":
    main()
