"""Who gets in, with ACL on, the door on and no request taken without a credential
(spike probe: it prints and asserts nothing).

Two kinds of caller, and nothing else:

  an end user     vouched for by the gateway's signed token. Not an ACL user. Reaches the
                  partition the token names, if the partition's door lets them in, and
                  there the schema's rules decide. No admin API, no DQL in the root.
  an operator     a named ACL user: a guardian of the root namespace, who may log in to a
                  partition under their own name. Recorded by name in the audit log.

And one of the second kind that acts for the first: the deployment's own service, an ACL
guardian under its own name, which states the claims a rule asks for (an unsigned token)
where it used to sign a token with the gateway's key. A workspace's first records are
written that way: nobody holds anything in an empty partition, so its door lets nobody in.

A fresh small cluster: --acl, --security "anonymous=none", partition-resolver=jwt,
partition-door=true. Two workspaces, seeded by the operator:

  acme      ann owns it; bob is a reader
  globex    gina owns it

  python3 probe_identity.py
"""
import glob
import gzip
import json
import os
import time
import urllib.error
import urllib.request

import proof_resolver as R
from probe_discovery import token
from spikelib import ROOT, Cluster

# A workspace and what is in it are seen by its active members, and by nobody else.
MEMBER = ('{ rule: "query($sub: String!) { query%s { inWorkspace { members(filter: {userId: {eq: $sub}, '
          'status: {eq: \\"ACTIVE\\"}}) { userId } } } }" }')
SCHEMA = '''
type Workspace @tenant(claim: "ws", name: "name", discovery: ["*"]) @auth(query:
  { rule: "query($sub: String!) { queryWorkspace { members(filter: {userId: {eq: $sub}, status: {eq: \\"ACTIVE\\"}}) { userId } } }" },
  # as Jobli has it: a workspace is added by the system client, for the caller, who is in it
  add: { and: [
    { rule: "{$azp: { eq: \\"the-system\\" } }" },
    { rule: "query($sub: String!) { queryWorkspace { members(filter: {userId: {eq: $sub}}) { userId } } }" } ] }) {
  id: ID!
  name: String! @id
  title: String
  owner: Member
  members: [Member] @hasInverse(field: inWorkspace)
}

type Member @auth(query: %s) {
  id: ID!
  userId: String @search(by: [hash]) @foundBy(claim: "sub")
  email: String! @search(by: [hash]) @foundBy(claim: "email")
  status: String @search(by: [hash])
  role: String
  inWorkspace: Workspace!
}

type Note @auth(query: %s, add: %s) {
  id: ID!
  text: String!
  inWorkspace: Workspace!
}

# Dgraph.Authorization {"VerificationKey":"%s","Header":"%s","Algo":"HS256","Namespace":"%s","Audience":["%s"]}
''' % (MEMBER % "Member", MEMBER % "Note", MEMBER % "Note", R.SECRET, R.HEADER, R.CLAIMS_NS, R.AUDIENCE)

FLAGS = ("partition-namespaces=true; partition-resolver=jwt; partition-dir-ttl=30s; partition-door=true; "
         "partition-door-ttl=30s; partition-discovery=open; partition-discovery-ttl=2s; "
         "partition-service-group=services")
ACL = "X-Dgraph-AccessToken"


def call(c, path, body, ctype="application/json", headers=None):
    req = urllib.request.Request(c.alpha_http(0) + path, data=body.encode(), method="POST")
    req.add_header("Content-Type", ctype)
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        with urllib.request.urlopen(req, timeout=120) as r:
            return json.loads(r.read() or b"{}")
    except urllib.error.HTTPError as e:
        raw = e.read() or b"{}"
        try:
            return json.loads(raw)
        except ValueError:
            return {"errors": [{"message": "http %d %s" % (e.code, raw[:160].decode("utf-8", "replace"))}]}


def admin(c, query, acl=None, variables=None):
    return call(c, "/admin", json.dumps({"query": query, "variables": variables or {}}), headers={ACL: acl} if acl else None)


def login(c, user, ns=0, password="password"):
    r = admin(c, 'mutation { login(userId: "%s", password: "%s", namespace: %d) { response { accessJWT } } }' % (user, password, ns))
    tok = (((r.get("data") or {}).get("login") or {}).get("response") or {}).get("accessJWT")
    return tok, None if tok else (r.get("errors") or [{}])[0].get("message", "")[:120]


def short(r, n=110):
    if r.get("errors"):
        return "REFUSED: " + r["errors"][0].get("message", "")[:n]
    d = r.get("data")
    return "ok " + json.dumps(d)[:n] if d is not None else "ok " + json.dumps({k: v for k, v in r.items() if k != "extensions"})[:n]


def stated(ws, who, azp="the-system"):
    """Claims as a service states them: a token of the usual shape, unsigned."""
    claims = {"sub": "id-" + who, "email": who + "@example.test", "azp": azp, "ws": ws}
    return R.token(None, alg="none", sub="id-" + who, extra={R.CLAIMS_NS: claims})


def seed(ws, people):
    lines = ['_:w <dgraph.type> "Workspace" .', '_:w <Workspace.name> "%s" .' % ws, '_:w <Workspace.title> "%s Ltd" .' % ws.title(),
             '_:n <dgraph.type> "Note" .', '_:n <Note.text> "a note of %s" .' % ws, "_:n <Note.inWorkspace> _:w ."]
    for i, (who, role) in enumerate(people):
        m = "_:m%d" % i
        lines += ['%s <dgraph.type> "Member" .' % m, '%s <Member.userId> "id-%s" .' % (m, who), '%s <Member.email> "%s@example.test" .' % (m, who),
                  '%s <Member.status> "ACTIVE" .' % m, '%s <Member.role> "%s" .' % (m, role), "%s <Member.inWorkspace> _:w ." % m,
                  "_:w <Workspace.members> %s ." % m]
        if i == 0:
            lines.append("_:w <Workspace.owner> %s ." % m)
    return "{ set {\n%s\n} }" % "\n".join(lines)


def system(c, groot, alice_in_acme, acme_id):
    """The deployment's service, as itself: it makes a workspace nobody is in yet."""
    print("\n\nthe service that acts as the system")
    # not a guardian: a member of the group the alpha was told its services are in
    admin(c, 'mutation { addGroup(input: [{name: "services"}]) { group { name } } }', groot)
    admin(c, 'mutation { addUser(input: [{name: "svc-system", password: "password12", groups: [{name: "services"}]}]) { user { name } } }', groot)
    admin(c, 'mutation { addUser(input: [{name: "carol", password: "password12"}]) { user { name } } }', groot)
    time.sleep(3)
    svc, why = login(c, "svc-system", 0, "password12")
    carol, _ = login(c, "carol", 0, "password12")
    print("  svc-system, in the services group, logs in to root:   %s" % ("a token" if svc else "REFUSED: %s" % why))
    r = admin(c, "mutation($n: String) { addNamespace(input: {name: $n}) { namespaceId } }", svc, {"n": "newco"})
    print("  it makes the partition newco:                         %s" % short(r, 60))
    time.sleep(1)

    ADD = json.dumps({"query": 'mutation { addWorkspace(input: [{name: "newco", title: "Newco Ltd", '
                               'members: [{userId: "id-ann", email: "ann@example.test", status: "ACTIVE", role: "owner"}]}]) { workspace { id members { id } } } }'})
    OWN = 'mutation($w: ID!, $m: ID!) { updateWorkspace(input: {filter: {id: [$w]}, set: {owner: {id: $m}}}) { numUids } }'
    READ = json.dumps({"query": "{ queryWorkspace { name owner { email } } aggregateMember { count } }"})
    claims = stated("newco", "ann")

    print("\n  ann makes newco herself, with her own signed token naming it:")
    print("      %s" % short(call(c, "/graphql", ADD, headers=R.auth(token("newco", "ann")))))
    print("  the stated claims with no ACL token at all:")
    print("      %s" % short(call(c, "/graphql", ADD, headers=R.auth(claims))))
    print("  the stated claims with the ACL token of carol, a root user who is no guardian:")
    print("      %s" % short(call(c, "/graphql", ADD, headers=dict(R.auth(claims), **{ACL: carol}))))
    print("  the stated claims with the ACL token alice holds for the partition acme:")
    print("      %s" % short(call(c, "/graphql", ADD, headers=dict(R.auth(claims), **{ACL: alice_in_acme}))))
    print("  svc-system stating that it is the web app's client, not the system client:")
    print("      %s" % short(call(c, "/graphql", ADD, headers=dict(R.auth(stated("newco", "ann", azp="web-app")), **{ACL: svc}))))
    print("  svc-system stating the system client, for ann, in newco:")
    as_system = dict(R.auth(claims), **{ACL: svc})
    r = call(c, "/graphql", ADD, headers=as_system)
    print("      %s" % short(r))
    made = (((r.get("data") or {}).get("addWorkspace") or {}).get("workspace") or [None])[0]
    if made:
        r = call(c, "/graphql", json.dumps({"query": OWN, "variables": {"w": made["id"], "m": made["members"][0]["id"]}}), headers=as_system)
        print("  ... and makes ann its owner:                          %s" % short(r, 50))
    print("  svc-system stating the system client for gina, who is not in what is being added:")
    print("      %s" % short(call(c, "/graphql", ADD.replace("newco", "other"), headers=dict(R.auth(stated("newco", "gina")), **{ACL: svc}))))
    print("  svc-system, the same way, by DQL in newco:")
    print("      %s" % short(call(c, "/query", "{ q(func: has(Workspace.name)) { n: Workspace.name } }", "application/dql", as_system)))
    time.sleep(3)
    print("  ann, with her own signed token naming newco, afterwards:")
    print("      %s" % short(call(c, "/graphql", READ, headers=R.auth(token("newco", "ann")))))
    print("  gina, with her own signed token naming newco:")
    print("      %s" % short(call(c, "/graphql", READ, headers=R.auth(token("newco", "gina")))))

    print("\n  the service passing on a caller's own signed token, with its ACL token beside it:")
    Q = json.dumps({"query": "{ queryWorkspace { name } aggregateMember { count } }"})
    print("      ann in acme:            %s" % short(call(c, "/graphql", Q, headers=dict(R.auth(token("acme", "ann")), **{ACL: svc}))))
    print("      gina in acme (no member): %s" % short(call(c, "/graphql", Q, headers=dict(R.auth(token("acme", "gina")), **{ACL: svc}))))
    print("      ann in acme, by DQL:    %s" % short(call(c, "/query", "{ q(func: has(Note.text)) { count(uid) } }", "application/dql",
                                                         dict(R.auth(token("acme", "ann")), **{ACL: svc}))))
    r = call(c, "/mutate?commitNow=true", '{ set { _:x <Note.text> "by the service, as ann" . } }', "application/rdf",
             dict(R.auth(token("acme", "ann")), **{ACL: svc}))
    print("      ann in acme, a DQL write: %s" % short(r, 60))

    print("\n  what the service is not: an administrator. With its ACL token, and the claims stated for newco:")
    gq = lambda q, v=None: admin(c, q, svc, v)
    raw = lambda path, body, ctype: call(c, path, body, ctype, as_system)
    _, why = login(c, "svc-system", acme_id, "password12")
    refusals = [
        ("log in to the partition acme", {"errors": [{"message": why}]} if why else {"data": "A TOKEN"}),
        ("alter the schema", raw("/alter", "probe_svc_pred: string .", "text/plain")),
        ("drop the data", raw("/alter", json.dumps({"drop_op": "DATA"}), "application/json")),
        ("write the GraphQL schema by DQL", raw("/mutate?commitNow=true", '{ set { _:x <dgraph.graphql.schema> "type T { a: String }" . } }', "application/rdf")),
        ("write an ACL user by DQL", raw("/mutate?commitNow=true", '{ set {\n _:x <dgraph.xid> "mallory" .\n _:x <dgraph.type> "dgraph.type.User" .\n} }', "application/rdf")),
        ("load a GraphQL schema", gq("mutation($s: String!) { updateGQLSchema(input: { set: { schema: $s } }) { gqlSchema { id } } }", {"s": "type T { a: String }"})),
        ("add an ACL user", gq('mutation { addUser(input: [{name: "mallory", password: "password12", groups: [{name: "guardians"}]}]) { user { name } } }')),
        ("delete the namespace newco", gq('mutation { deleteNamespace(input: {name: "newco"}) { namespaceId } }')),
        ("rename a namespace", gq('mutation($id: Int!) { nameNamespace(input: {namespaceId: $id, name: "theirs"}) { namespaceId } }', {"id": int(acme_id)})),
        ("export the database", gq('mutation { export(input: {format: "json"}) { response { code } } }')),
        ("read the cluster's settings", gq("{ config { cacheMb } }")),
    ]
    for label, r in refusals:
        print("      %-32s %s" % (label, short(r, 150).replace("\n", " ")))
    print("  what it reads of the engine's own records, by DQL in the root namespace (kept from it, so nothing):")
    for label, q in (("ACL users", "{ q(func: has(dgraph.xid)) { dgraph.xid dgraph.password } }"),
                     ("the GraphQL schema and its key", "{ q(func: has(dgraph.graphql.schema)) { dgraph.graphql.schema } }"),
                     ("the registry of namespaces", "{ q(func: has(dgraph.namespace.name)) { dgraph.namespace.name } }")):
        print("      %-32s %s" % (label, short(call(c, "/query", q, "application/dql", {ACL: svc}), 105)))
    still = call(c, "/graphql", json.dumps({"query": "{ queryWorkspace { name } aggregateMember { count } }"}), headers=as_system)
    print("  newco afterwards, read by the service:  %s" % short(still))


def door_follows_writes(c):
    """An answer of the door is kept for a while (here 30 seconds, to show it is not the
    clock that ends it). A write that changes what the rules read ends it at once."""
    print("\n\nthe door after a change of who is in (its answers are kept for 30 seconds here)")
    Q = json.dumps({"query": "{ queryWorkspace { name } }"})
    hal = R.auth(token("acme", "hal"))
    ann = R.auth(token("acme", "ann"))
    print("  hal, not in acme, asks:                      %s" % short(call(c, "/graphql", Q, headers=hal), 70))
    r = call(c, "/graphql", json.dumps({"query": 'mutation { addMember(input: [{userId: "id-hal", email: "hal@example.test", '
                                                 'status: "ACTIVE", role: "reader", inWorkspace: {name: "acme"}}]) { member { id } } }'}), headers=ann)
    added = (((r.get("data") or {}).get("addMember") or {}).get("member") or [{}])[0].get("id")
    print("  ann adds hal to acme:                        %s" % short(r, 50))
    t = time.perf_counter()
    r = call(c, "/graphql", Q, headers=hal)
    print("  hal asks again, %3.0f ms after:               %s" % ((time.perf_counter() - t) * 1000, short(r, 70)))
    r = call(c, "/graphql", json.dumps({"query": "mutation($id: [ID!]) { deleteMember(filter: {id: $id}) { numUids } }",
                                        "variables": {"id": [added]}}), headers=ann)
    print("  ann removes hal:                             %s" % short(r, 50))
    print("  hal asks again at once:                      %s" % short(call(c, "/graphql", Q, headers=hal), 70))
    print("  ann, throughout:                             %s" % short(call(c, "/graphql", Q, headers=ann), 70))


def peers(c, secret):
    """What one alpha tells another about subscriptions is signed with the cluster's secret."""
    import hashlib
    import hmac
    print("\n\na message between alphas (/admin/subscription/invalidate)")
    body = json.dumps({"namespace": 1, "types": ["Note"]})

    def post(headers):
        req = urllib.request.Request(c.alpha_http(0) + "/admin/subscription/invalidate", data=body.encode(), method="POST",
                                     headers=dict({"Content-Type": "application/json"}, **headers))
        try:
            with urllib.request.urlopen(req, timeout=30) as r:
                return "%d %s" % (r.status, r.read()[:60].decode())
        except urllib.error.HTTPError as e:
            return "REFUSED: %d %s" % (e.code, e.read()[:70].decode().strip())
    good = hmac.new(secret.encode(), body.encode(), hashlib.sha256).hexdigest()
    print("  with no signature:                           %s" % post({}))
    print("  with a signature under another secret:       %s" % post(
        {"X-Dgraph-Peer-Signature": hmac.new(b"another-secret", body.encode(), hashlib.sha256).hexdigest()}))
    print("  signed with the cluster's secret:            %s" % post({"X-Dgraph-Peer-Signature": good}))


def main():
    secret, audit = os.path.join(ROOT, "run", "id-secret"), os.path.join(ROOT, "run", "id-audit")
    open(secret, "w").write("0123456789abcdef0123456789abcdef")
    for f in glob.glob(os.path.join(audit, "*")):
        os.remove(f)
    c = Cluster("id", 610, flags=FLAGS, extra_alpha_args=["--acl", "secret-file=%s" % secret, "--audit", "output=%s" % audit])
    c.security = "whitelist=127.0.0.1; anonymous=none"
    c.start(wait=False)
    try:
        end = time.time() + 180
        groot = None
        while time.time() < end and not groot:
            time.sleep(2)
            try:
                groot, _ = login(c, "groot")
            except (urllib.error.URLError, ConnectionError, OSError):
                pass
        if not groot:
            raise SystemExit("the root guardian could not log in")
        r = admin(c, "mutation($s: String!) { updateGQLSchema(input: { set: { schema: $s } }) { gqlSchema { id } } }", groot, {"s": SCHEMA})
        print("the root guardian loads the schema:        %s" % short(r, 60))
        time.sleep(3)
        ids = {}
        for ws in ("acme", "globex"):
            r = admin(c, "mutation($n: String) { addNamespace(input: {name: $n}) { namespaceId } }", groot, {"n": ws})
            ids[ws] = ((r.get("data") or {}).get("addNamespace") or {}).get("namespaceId")
        print("the root guardian makes two partitions:    %s" % ids)
        admin(c, 'mutation { addUser(input: [{name: "alice", password: "password12", groups: [{name: "guardians"}]}]) { user { name } } }', groot)
        time.sleep(3)
        alice, why = login(c, "alice", ids["acme"], "password12")
        print("alice, a guardian, logs in to acme:        %s" % ("a token" if alice else "REFUSED: %s" % why))
        r = call(c, "/mutate?commitNow=true", seed("acme", [("ann", "owner"), ("bob", "reader")]), "application/rdf", {ACL: alice})
        print("alice seeds acme by DQL:                   %s" % short(r, 40))
        alice_g, _ = login(c, "alice", ids["globex"], "password12")
        r = call(c, "/mutate?commitNow=true", seed("globex", [("gina", "owner")]), "application/rdf", {ACL: alice_g})
        print("alice seeds globex by DQL:                 %s" % short(r, 40))
        time.sleep(3)

        Q = json.dumps({"query": "{ queryWorkspace { name } aggregateMember { count } queryNote { text } }"})
        M = json.dumps({"query": 'mutation($ws: String!) { addNote(input: [{text: "added", inWorkspace: {name: $ws}}]) { numUids } }',
                        "variables": {"ws": "acme"}})
        bad = token("acme", "ann")[:-6] + "AAAAAA"
        callers = [
            ("no credential at all", {}),
            ("ann's token, naming acme (she owns it)", R.auth(token("acme", "ann"))),
            ("bob's token, naming acme (a reader)", R.auth(token("acme", "bob"))),
            ("gina's token, naming acme (not a member)", R.auth(token("acme", "gina"))),
            ("ann's token, naming globex (not a member)", R.auth(token("globex", "ann"))),
            ("ann's token, naming no workspace", R.auth(token("*", "ann"))),
            ("a token with a bad signature", R.auth(bad)),
            ("alice, an operator logged in to acme", {ACL: alice}),
            ("the root guardian (root namespace)", {ACL: groot}),
        ]
        ops = [
            ("GraphQL read", lambda h: call(c, "/graphql", Q, headers=h)),
            ("GraphQL write", lambda h: call(c, "/graphql", M, headers=h)),
            ("DQL read", lambda h: call(c, "/query", "{ q(func: has(Note.text)) { t: Note.text } }", "application/dql", h)),
            ("DQL write", lambda h: call(c, "/mutate?commitNow=true", '{ set { _:x <Note.text> "by dql" . } }', "application/rdf", h)),
            ("alter the schema", lambda h: call(c, "/alter", "probe_pred: string .", "text/plain", h)),
            ("make a namespace", lambda h: call(c, "/admin", json.dumps({"query": "mutation { addNamespace { namespaceId } }"}), headers=h)),
            ("read the registry", lambda h: call(c, "/query", "{ q(func: type(dgraph.namespace)) { n: dgraph.namespace.name } }", "application/dql", h)),
        ]
        for label, headers in callers:
            print("\n%s" % label)
            for name, op in ops:
                print("    %-18s %s" % (name, short(op(headers))))

        system(c, groot, alice, ids["acme"])
        door_follows_writes(c)
        peers(c, open(secret).read())
    finally:
        c.stop()
    print("\nthe audit log, by caller:")
    seen = {}
    for path in sorted(glob.glob(os.path.join(audit, "*"))):
        opener = gzip.open if path.endswith(".gz") else open
        with opener(path, "rt", errors="replace") as f:
            for line in f:
                try:
                    e = json.loads(line)
                except ValueError:
                    continue
                key = (e.get("user"), e.get("namespace"), e.get("endpoint"))
                seen[key] = seen.get(key, 0) + 1
    for (user, ns, endpoint), n in sorted(seen.items(), key=lambda kv: (str(kv[0][0]), str(kv[0][1]), str(kv[0][2]))):
        print("    user %-22s namespace %-3s %-22s %d" % (user, ns, endpoint, n))


if __name__ == "__main__":
    main()
