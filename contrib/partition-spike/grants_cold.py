"""The cost of working a caller's grants out again, in a workspace with many candidates, on
the end-to-end stack left up by `make e2e keep=1` (graph/test/e2e).

  set -a; . graph/test/e2e/.run/stack.env; set +a
  python3 grants_cold.py seed 16000     # a workspace owned by a person, and N candidates in it
  python3 grants_cold.py measure        # a workspace read, cold (grants forgotten) and warm

The grants are forgotten by waiting past partition-grants-ttl (the stack's alpha has 30s).
Prints timings only.
"""
import base64
import json
import os
import sys
import time
import urllib.request

ALPHA = os.environ.get("E2E_ALPHA_URL", "http://localhost:8781")
GATEWAY = os.environ.get("E2E_GATEWAY_URL", "http://localhost:8791")
WS = os.environ.get("GRANTS_WS", "grants-cold")
PERSON = ("grants-person", "grants-person@example.com")
STATE = os.path.join(os.path.dirname(os.path.abspath(__file__)), ".grants_cold.json")


def post(url, body, headers=None, ctype="application/json", raw=False):
    data = body if isinstance(body, bytes) else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, headers={"Content-Type": ctype, **(headers or {})})
    with urllib.request.urlopen(req, timeout=600) as r:
        out = r.read()
    return out if raw else json.loads(out or b"{}")


def b64(raw):
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()


def token(client, person=None):
    """A key of the stand-in gateway: the person's (password grant), or the client's."""
    if person:
        idt = "x.%s.x" % b64(json.dumps({"email": person[1], "user_id": person[0]}).encode())
        body = "grant_type=password&username=%s&password=%s&scope=_all" % (person[0], idt)
    else:
        body = "grant_type=client_credentials&scope=_all"
    basic = "Basic " + base64.b64encode(("%s:x" % client).encode()).decode()
    return post(GATEWAY + "/oauth/token", body.encode(), {"Authorization": basic}, ctype="application/x-www-form-urlencoded")["access_token"]


def gql(key, query, variables=None, ws=WS, extra=None):
    h = {"Authorization": "Bearer " + key, **(extra or {})}
    if ws:
        h["Jobli-Workspace"] = ws
    return post(GATEWAY + "/graphql", {"query": query, "variables": variables or {}}, h)


def operator(ns):
    r = post(ALPHA + "/admin", {"query": 'mutation($u:String!,$p:String!,$n:Int!){login(userId:$u,password:$p,namespace:$n){response{accessJWT}}}',
                                "variables": {"u": "e2e-operator", "p": os.environ["E2E_OPERATOR_PASSWORD"], "n": ns}})
    return r["data"]["login"]["response"]["accessJWT"]


def namespace_of(ws):
    r = post(ALPHA + "/query", {"query": '{ q(func: eq(dgraph.namespace.name, "%s")) { id: dgraph.namespace.id } }' % ws},
             {"X-Dgraph-AccessToken": operator(0)})
    return int(r["data"]["q"][0]["id"])


def seed(n):
    system = token("jobli-system")
    as_person = {"X-User-ID": PERSON[0], "X-User-Email": PERSON[1]}
    r = gql(system, 'mutation($i: CreateWorkspaceInput!) { createWorkspace(input: $i) { id name } }',
            {"i": {"name": WS, "displayName": "Grants cold"}}, ws=None, extra=as_person)
    key = token("integration-test", PERSON)
    if r.get("errors"):
        if "already exists" not in r["errors"][0]["message"]:
            raise SystemExit(r["errors"])
        ws_id = gql(key, 'query($n: String!) { getWorkspace(name: $n) { id } }', {"n": WS})["data"]["getWorkspace"]["id"]
    else:
        ws_id = r["data"]["createWorkspace"]["id"]
    # the quotas of a new workspace are 0: every quota in the partition may be exceeded
    ns = namespace_of(WS)
    tok = operator(ns)
    post(ALPHA + "/mutate?commitNow=true", b'upsert { query { q as var(func: type(QuotaIfc)) } mutation { set { uid(q) <QuotaIfc.allowOverage> "true"^^<xs:boolean> . } } }',
         {"X-Dgraph-AccessToken": tok}, ctype="application/rdf")
    r = gql(key, 'mutation { addCandidate(input: [{firstName: "Template", lastName: "Candidate"}]) { candidate { id } } }')
    assert not r.get("errors"), r["errors"]
    template = r["data"]["addCandidate"]["candidate"][0]["id"]
    # what a candidate made through the API carries: its types and every scalar and edge
    t = post(ALPHA + "/query", {"query": '{ c(func: uid(%s)) { dgraph.type expand(_all_) { uid } } }' % template},
             {"X-Dgraph-AccessToken": tok})["data"]["c"][0]
    types = t["dgraph.type"]
    edges = {k: v for k, v in t.items() if k != "dgraph.type" and isinstance(v, (dict, list))}
    scalars = {k: v for k, v in t.items() if k != "dgraph.type" and not isinstance(v, (dict, list))}
    made, batch = 0, 2000
    while made < n:
        lines = []
        for i in range(made, min(n, made + batch)):
            b = "_:c%d" % i
            lines += ['%s <dgraph.type> "%s" .' % (b, ty) for ty in types]
            for k, v in scalars.items():
                if k in ("Identifiable.sId", "Candidate.xId"):
                    v = "%s-%d" % (v, i)
                lines.append("%s <%s> %s ." % (b, k, json.dumps(v) if not isinstance(v, bool) else '"%s"' % str(v).lower()))
            for k, v in edges.items():
                for e in (v if isinstance(v, list) else [v]):
                    if isinstance(e, dict) and e.get("uid"):
                        lines.append("%s <%s> <%s> ." % (b, k, e["uid"]))
        post(ALPHA + "/mutate?commitNow=true", ("{ set { %s } }" % "\n".join(lines)).encode(), {"X-Dgraph-AccessToken": tok}, ctype="application/rdf")
        made = min(n, made + batch)
    json.dump({"ws_id": ws_id}, open(STATE, "w"))
    print("workspace %s (namespace %d): %d candidates seeded beside the template, types %s, edges %s" % (WS, ns, n, types, sorted(edges)))


def measure(gaps=(40, 40)):
    ws_id = json.load(open(STATE))["ws_id"]
    key = token("integration-test", PERSON)
    q = 'query($w: ID!) { getWorkspace(id: $w) { id } }'

    def once():
        r = gql(key, q, {"w": ws_id})
        if r.get("errors"):
            return "error: %s" % r["errors"][0]["message"][:120]
        return round(r["extensions"]["tracing"]["duration"] / 1e6)
    print("first: %s ms, again %s ms" % (once(), once()), flush=True)
    for gap in gaps:
        time.sleep(gap)
        print("after %d s (grants forgotten): %s ms, again %s ms" % (gap, once(), once()), flush=True)


if __name__ == "__main__":
    if sys.argv[1] == "seed":
        seed(int(sys.argv[2]) if len(sys.argv) > 2 else 16000)
    else:
        measure()
