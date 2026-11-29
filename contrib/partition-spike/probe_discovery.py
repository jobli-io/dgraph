"""Discovery: a query of workspace records by a caller whose token names no workspace
(spike probe, not a proof: it prints and asserts nothing).

Nothing about who belongs where is kept in the root namespace. A caller is
found by the fields the schema marks @foundBy: here a member's user ID (the token's `sub`) and a
member's email (the token's `email`, which is all an invited person has there yet).

A fresh small cluster under the claim-based resolver, with three workspaces that hold
people and many that hold nobody:

  acme      ann owns it; bob is a reader
  globex    ann is a reader; gina owns it
  initech   ann is invited, by email, and has not accepted; ivan owns it

  python3 probe_discovery.py              # 300 empty workspaces beside the three
  EMPTY=3000 python3 probe_discovery.py
"""
import json
import os
import re
import time

import proof_resolver as R
from spikelib import Cluster

EMPTY = int(os.environ.get("EMPTY", "300"))
IN = '{ rule: "query($ws: String) { query%s { inWorkspace(filter: {name: {eq: $ws}}) { name } } }" }'
SCHEMA = '''
type Workspace @tenant(claim: "ws", name: "name", discovery: ["*"]) @auth(query: { or: [
  { rule: "query($ws: String) { queryWorkspace(filter: {name: {eq: $ws}}) { name } }" },
  { rule: "query($sub: String!) { queryWorkspace { members(filter: {userId: {eq: $sub}, status: {eq: \\"ACTIVE\\"}}) { userId } } }" },
  { rule: "query($email: String!) { queryWorkspace { members(filter: {email: {eq: $email}}) { email } } }" }
] }) {
  id: ID!
  name: String! @id
  title: String
  owner: Member
  members: [Member] @hasInverse(field: inWorkspace)
}

type Member @auth(query: { or: [
  %s,
  { rule: "query($sub: String!) { queryMember(filter: {userId: {eq: $sub}}) { userId } }" },
  { rule: "query($email: String!) { queryMember(filter: {email: {eq: $email}}) { email } }" }
] }) {
  id: ID!
  userId: String @search(by: [hash]) @foundBy(claim: "sub")
  email: String! @search(by: [hash]) @foundBy(claim: "email")
  status: String @search(by: [hash])
  role: String
  inWorkspace: Workspace!
}

type Note @auth(query: %s) {
  id: ID!
  text: String!
  inWorkspace: Workspace!
}

# What a person may read with no workspace named: these two queries, and nothing else
# when discovery is "declared". Each is run in the workspaces the caller is found in.
type DiscoveredWorkspace @remote { name: String! title: String owner: DiscoveredMember members: [DiscoveredMember] }
type DiscoveredMember @remote { email: String status: String role: String }
type DiscoveredInvitation @remote { email: String status: String inWorkspace: DiscoveredWorkspaceName }
type DiscoveredWorkspaceName @remote { name: String title: String }
# What one of the deployment's own clients reads of every workspace: a job that goes over
# all of them, such as a billing run. It is in no workspace, so it is not found anywhere.
type SystemWorkspace @remote { name: String! title: String owner: DiscoveredMember }

type Query {
  discoverWorkspaces: [DiscoveredWorkspace] @discovery(query: """
    query ($email: String!) {
      queryWorkspace @cascade(fields: ["members"]) {
        name title
        owner { email status role }
        members(filter: { email: { eq: $email }, status: { eq: "ACTIVE" } }) { email status role }
      }
    }""")
  discoverInvitations(status: String): [DiscoveredInvitation] @discovery(query: """
    query ($email: String!, $status: String) {
      queryMember(filter: { email: { eq: $email }, status: { eq: $status } }) {
        email status
        inWorkspace { name title }
      }
    }""")
  allWorkspaces: [SystemWorkspace] @discovery(claim: "azp", everywhere: ["the-system"], query: """
    query { queryWorkspace { name title owner { email status role } } }""")
}

# Dgraph.Authorization {"VerificationKey":"%s","Header":"%s","Algo":"HS256","Namespace":"%s","Audience":["%s"]}
''' % (IN % "Member", IN % "Note", R.SECRET, R.HEADER, R.CLAIMS_NS, R.AUDIENCE)

PEOPLE = {
    "acme": [("ann", "ACTIVE", "owner"), ("bob", "ACTIVE", "reader")],
    "globex": [("gina", "ACTIVE", "owner"), ("ann", "ACTIVE", "reader")],
    "initech": [("ivan", "ACTIVE", "owner"), ("ann", "INVITED", "reader")],
}
DECLARED = ('{ discoverWorkspaces { name owner { email } members { status role } } '
            'discoverInvitations(status: "INVITED") { status inWorkspace { name title } } }')
LIST = ('{ queryWorkspace { name title owner { email } members(filter: {email: {eq: "%s@example.test"}}) { status role } } }')
INVITES = '{ queryMember(filter: {status: {eq: "INVITED"}}) { email status inWorkspace { name title } } }'


def token(ws, who, azp=None):
    """A token of who for the workspace ws (or "*", or None for no claim at all)."""
    claims = {"sub": "id-" + who, "email": who + "@example.test"}
    if azp:
        claims["azp"] = azp
    if ws is not None:
        claims["ws"] = ws
    return R.token(None, sub="id-" + who, extra={R.CLAIMS_NS: claims})


def ask(c, tok, query):
    t = time.perf_counter()
    r = c.post("/graphql", json.dumps({"query": query}), headers=R.auth(tok))
    ms = (time.perf_counter() - t) * 1000
    if r.get("errors"):
        return "error: %s" % r["errors"][0].get("message", "")[:140], ms
    return r.get("data"), ms


def short(v, n=330):
    return v if isinstance(v, str) else json.dumps(v)[:n]


def run(label, flags):
    print("\n%s" % label)
    with Cluster("dv", 580, flags=flags) as c:
        r = c.admin("mutation($s: String!) { updateGQLSchema(input: { set: { schema: $s } }) { gqlSchema { id } } }",
                    variables={"s": SCHEMA}, check=False)
        if r.get("errors"):
            raise SystemExit("the schema was refused: %s" % r["errors"][0]["message"][:400])
        for ws in PEOPLE:
            c.add_partition(ws)
        t = time.perf_counter()
        for i in range(EMPTY):
            c.add_partition("empty-%d" % i)
        print("  %d workspaces, %d of them with nobody in them (made in %.1f s)" % (len(PEOPLE) + EMPTY, EMPTY, time.perf_counter() - t))
        time.sleep(3)
        for ws, people in PEOPLE.items():
            owner = people[0][0]
            members = ", ".join('{email: "%s@example.test", %sstatus: "%s", role: "%s"}' % (
                who, "" if status == "INVITED" else 'userId: "id-%s", ' % who, status, role) for who, status, role in people)
            d, _ = ask(c, token(ws, owner), 'mutation { addWorkspace(input: [{name: "%s", title: "%s Ltd", members: [%s]}]) '
                                            "{ workspace { id members { id email } } } }" % (ws, ws.title(), members))
            made = d["addWorkspace"]["workspace"][0] if isinstance(d, dict) else None
            if not made:
                raise SystemExit("could not make %s: %s" % (ws, short(d)))
            first = next(m["id"] for m in made["members"] if m["email"] == owner + "@example.test")
            ask(c, token(ws, owner), 'mutation { updateWorkspace(input: {filter: {name: {eq: "%s"}}, set: {owner: {id: "%s"}}}) { numUids } }' % (ws, first))
            ask(c, token(ws, owner), 'mutation { addNote(input: [{text: "a note of %s", inWorkspace: {name: "%s"}}]) { numUids } }' % (ws, ws))

        for who, what in (("ann", "in two workspaces and invited to a third"), ("bob", "in one"), ("carl", "in none")):
            d, cold = ask(c, token("*", who), LIST % who)
            _, warm = ask(c, token("*", who), LIST % who)
            print("\n  %s, %s, naming no workspace:" % (who, what))
            print("    its workspaces, with the owner and its own standing: %s" % short(d.get("queryWorkspace") if isinstance(d, dict) else d))
            print("      first time %.0f ms, again %.1f ms" % (cold, warm))
            d, _ = ask(c, token("*", who), INVITES)
            print("    its invitations, with the workspace:  %s" % short(d.get("queryMember") if isinstance(d, dict) else d))
            d, _ = ask(c, token("*", who), "{ aggregateMember { count } queryNote { text } }")
            print("    member records it may read, and notes: %s" % short(d))
        print("\n  the declared queries:")
        for who in ("ann", "bob", "carl"):
            d, cold = ask(c, token("*", who), DECLARED)
            _, warm = ask(c, token("*", who), DECLARED)
            print("    %s, naming no workspace: %s" % (who, short(d, 560)))
            print("      first time %.0f ms, again %.1f ms" % (cold, warm))
        d, _ = ask(c, token("acme", "ann"), DECLARED)
        print("    ann, naming acme: %s" % ("the same as with none named" if d == ask(c, token("*", "ann"), DECLARED)[0] else short(d, 400)))
        d, _ = ask(c, token("*", "ann"), '{ a: discoverWorkspaces { n: name __typename } }')
        print("    ann, taking only the name, under another name: %s" % short(d))

        print("\n  the query declared for the system client, run in every workspace:")
        ALL = "{ allWorkspaces { name owner { email } } }"
        system = token("*", "a-job", azp="the-system")
        d, cold = ask(c, system, ALL)
        _, warm = ask(c, system, ALL)
        rows = d.get("allWorkspaces") if isinstance(d, dict) else d
        print("    the system client, naming no workspace: %s" % (short(rows) if not isinstance(rows, list) else
              "%d workspaces: %s" % (len(rows), short(sorted(rows, key=lambda w: w["name"]), 260))))
        print("      first time %.0f ms, again %.0f ms, over %d workspaces" % (cold, warm, len(PEOPLE) + EMPTY))
        d, _ = ask(c, token("acme", "a-job", azp="the-system"), ALL)
        print("    the system client, naming acme: %s" % ("the same" if (d.get("allWorkspaces") if isinstance(d, dict) else d) == rows else short(d, 300)))
        for label, tok in (("ann, a person in two workspaces", token("*", "ann")),
                           ("ann, from inside acme", token("acme", "ann")),
                           ("another client, the web app's", token("*", "a-job", azp="web-app")),
                           ("a person whose email is the system client's name", token("*", "the-system"))):
            d, _ = ask(c, tok, ALL)
            print("    %s: %s" % (label, short(d)))
        d, _ = ask(c, system, "{ queryWorkspace { name } }")
        print("    the system client's ordinary read of workspaces, naming none: %s" % short(d))

        d, _ = ask(c, token("*", "ann"), '{ a: getWorkspace(name: "globex") { name title } b: getWorkspace(name: "initech") { name } }')
        print("\n  ann asks for globex and for initech by name, naming no workspace: %s" % short(d))
        d, _ = ask(c, token(None, "ann"), "{ queryWorkspace { name } }")
        print("  ann with no workspace claim at all: %s" % short(d))
        d, _ = ask(c, token("acme", "ann"), "{ queryWorkspace { name } queryMember { email } queryNote { text } }")
        print("  ann naming acme: %s" % short(d))
        r = c.post("/query", "{ q(func: has(Member.email)) { e: Member.email } }", ctype="application/dql", headers=R.auth(token("*", "ann")))
        print("  hand-written DQL as ann, naming no workspace: %s" % short((r.get("data") or {}).get("q") or r.get("errors")))
        r = c.post("/query", "{ q(func: has(dgraph.type)) @filter(NOT type(dgraph.namespace) AND NOT type(dgraph.graphql)) { count(uid) } }",
                   ctype="application/dql")
        print("  records in the root namespace other than the registry and the schema: %s" % short((r.get("data") or {}).get("q")))
        looks = [l for l in open(os.path.join(c.dir, "alpha0.log"), errors="replace") if "partition discovery: asked" in l]
        for l in looks[:4]:
            print("  the engine: %s" % re.sub(r"^.*partition discovery: ", "", l.strip()))
        if len(looks) > 4:
            print("  the engine: ... %d looks in all" % len(looks))


def main():
    base = "partition-namespaces=true; partition-resolver=jwt; partition-dir-ttl=30s"
    run("partition-discovery unset: a read with no workspace named stays in the root namespace", base + "; partition-discovery-ttl=30s")
    run("partition-discovery=open: any read with no workspace named is run where the caller is found",
        base + "; partition-discovery=open; partition-discovery-ttl=30s")
    run("partition-discovery=declared: only the declared queries reach the workspaces",
        base + "; partition-discovery=declared; partition-discovery-ttl=30s")


if __name__ == "__main__":
    main()
