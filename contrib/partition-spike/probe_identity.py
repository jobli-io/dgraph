"""Who gets in, with ACL on, the door on and no request taken without a credential
(spike probe: it prints and asserts nothing).

Two kinds of caller, and nothing else:

  an end user     vouched for by the gateway's signed token. Not an ACL user. Reaches the
                  partition the token names, if the partition's door lets them in, and
                  there the schema's rules decide. No admin API, no DQL in the root.
  an operator     a named ACL user: a guardian of the root namespace, who may log in to a
                  partition under their own name. Recorded by name in the audit log.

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
  { rule: "query($sub: String!) { queryWorkspace { members(filter: {userId: {eq: $sub}, status: {eq: \\"ACTIVE\\"}}) { userId } } }" }) {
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
         "partition-door-ttl=2s; partition-discovery=open; partition-discovery-ttl=2s")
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
