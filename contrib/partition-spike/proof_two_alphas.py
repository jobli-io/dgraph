"""What one alpha remembers, and a write made through another (proof: it asserts).

An alpha remembers, for a while, what a partition's rules say about a caller, whether a
caller is let in at the door, where a caller is found, and which namespace a workspace's
name leads to; and it holds the subscriptions opened on it. Each of these has to be put
right by a write that reaches another alpha. This runs a cluster of three alphas with
every such memory set to last two minutes, makes each write through alpha 0, and asks
alpha 1 at once: an answer that is right can only have come from alpha 0 telling it.

It also shows the other direction: a write that cannot matter does not make alpha 1
forget (the engine's log says whether it asked the partition again).

The cluster runs with ACL on, so what the alphas tell one another is signed.

  python3 proof_two_alphas.py
"""
import json
import os
import secrets
import sys
import threading
import time
import urllib.request

import proof_resolver as R
from spikelib import Checks, Cluster

TTL = "120s"
FLAGS = ("partition-namespaces=true; partition-resolver=jwt; partition-claim=ws; partition-dir-ttl=%s; "
         "partition-fast-path=true; partition-grants-ttl=%s; partition-group-grants=true; partition-tenant-rules=true; "
         "partition-door=true; partition-door-ttl=%s; partition-discovery=declared; partition-discovery-ttl=%s; "
         "subscription-scope-routing=true; subscription-change-narrowing=true" % (TTL, TTL, TTL, TTL))

MEMBER = ('{ rule: "query($sub: String!) { query%s { inWorkspace { members(filter: '
          '{userId: {eq: $sub}, status: {eq: \\"ACTIVE\\"}}) { userId } } } }" }')
SCHEMA = '''
type Workspace @tenant(claim: "ws", name: "name", discovery: ["*"]) @auth(query:
  { rule: "query($sub: String!) { queryWorkspace { members(filter: {userId: {eq: $sub}, status: {eq: \\"ACTIVE\\"}}) { userId } } }" }
) {
  id: ID!
  name: String! @id
  title: String
  members: [Member] @hasInverse(field: inWorkspace)
}

type Member @auth(query: %s) {
  id: ID!
  userId: String @search(by: [hash]) @foundBy(claim: "sub")
  email: String! @search(by: [hash]) @foundBy(claim: "email")
  status: String @search(by: [hash])
  inWorkspace: Workspace!
}

type Note @auth(query: %s) @withSubscription {
  id: ID!
  text: String! @search(by: [term])
  colour: String
  inWorkspace: Workspace!
}

type DiscoveredWorkspace @remote { name: String! title: String }

type Query {
  discoverWorkspaces: [DiscoveredWorkspace] @discovery(query: """
    query ($sub: String!) {
      queryWorkspace @cascade(fields: ["members"]) {
        name title
        members(filter: { userId: { eq: $sub }, status: { eq: "ACTIVE" } }) { userId }
      }
    }""")
}

# Dgraph.Authorization {"VerificationKey":"%s","Header":"%s","Algo":"HS256","Namespace":"%s","Audience":["%s"]}
''' % (MEMBER % "Member", MEMBER % "Note", R.SECRET, R.HEADER, R.CLAIMS_NS, R.AUDIENCE)

WRITER, READER = 0, 1     # the alpha every write goes through, and the alpha that is asked


def token(ws, who):
    claims = {"sub": "id-" + who, "email": who + "@example.test"}
    if ws is not None:
        claims["ws"] = ws
    return R.token(None, sub="id-" + who, extra={R.CLAIMS_NS: claims})


class Stack:
    def __init__(self, c):
        self.c = c
        self.groot = {}

    def gql(self, i, tok, query, variables=None):
        t = time.perf_counter()
        r = self.c.post("/graphql", json.dumps({"query": query, "variables": variables or {}}), headers=R.auth(tok), i=i)
        return r, (time.perf_counter() - t) * 1000

    def notes(self, i, ws, who):
        r, ms = self.gql(i, token(ws, who), "{ queryNote { text } }")
        if r.get("errors"):
            return "refused: " + r["errors"][0]["message"][:60], ms
        return sorted(n["text"] for n in r["data"]["queryNote"]), ms

    def places(self, i, who):
        r, ms = self.gql(i, token("*", who), "{ discoverWorkspaces { name } }")
        if r.get("errors"):
            return "error: " + r["errors"][0]["message"][:60], ms
        return sorted(w["name"] for w in r["data"]["discoverWorkspaces"]), ms

    def operator(self, ns):
        """groot of a partition: who a hand-written DQL mutation is made as."""
        if ns not in self.groot:
            r = self.c.post("/admin", json.dumps({"query": 'mutation { login(userId: "groot", password: "password", '
                                                           "namespace: %d) { response { accessJWT } } }" % ns}), i=WRITER)
            self.groot[ns] = r["data"]["login"]["response"]["accessJWT"]
        return {"X-Dgraph-AccessToken": self.groot[ns]}

    def dql(self, ns, query):
        return self.c.post("/query", query, ctype="application/dql", headers=self.operator(ns), i=WRITER)["data"]

    def dql_set(self, ns, rdf, delete=False):
        r = self.c.post("/mutate?commitNow=true", "{ %s {\n%s\n} }" % ("delete" if delete else "set", rdf),
                        ctype="application/rdf", headers=self.operator(ns), i=WRITER)
        if r.get("errors"):
            raise SystemExit("DQL write refused: %s" % r["errors"][0]["message"][:200])
        return r

    def asked(self, i):
        """How many times alpha i has put a question to a partition about a caller."""
        return sum(1 for line in open(os.path.join(self.c.dir, "alpha%d.log" % i), errors="replace")
                   if "partition grants: asked namespace" in line or "partition grants: read " in line)


def listen(c, i, tok, query, into):
    body = json.dumps({"query": query}).encode()
    req = urllib.request.Request(c.alpha_http(i) + "/graphql", data=body, headers=dict(
        {"Content-Type": "application/json", "Accept": "text/event-stream"}, **R.auth(tok)))
    try:
        with urllib.request.urlopen(req, timeout=90) as resp:
            for raw in resp:
                line = raw.decode().strip()
                if line.startswith("data:") and len(line) > 6:
                    into.append((time.perf_counter(), line[5:]))
    except Exception:  # the run ends by closing or timing out
        pass


def heard(events, since, needle, within=4.0):
    end = time.perf_counter() + within
    while time.perf_counter() < end:
        for at, text in events:
            if at >= since and needle in text:
                return (at - since) * 1000
        time.sleep(0.01)
    return None


def main():
    p = Checks()
    secret = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "..", ".spike-cache", "run", "two-acl-secret")
    os.makedirs(os.path.dirname(secret), exist_ok=True)
    if not os.path.exists(secret):
        open(secret, "w").write(secrets.token_hex(16))
    c = Cluster("two", 640, alphas=3, flags=FLAGS, extra_alpha_args=["--acl", "secret-file=%s" % secret])
    try:
        # with ACL on nothing is answered without a credential: log in before waiting for DQL
        c.start(wait=False)
        for i in range(3):
            c.wait_healthy(i)
        c.login_acl()
        for i in range(3):
            c.wait_ready(i)
        run(c, p)
    finally:
        c.stop()
    sys.exit(p.done())


def run(c, p):
    if True:
        r = c.admin("mutation($s: String!) { updateGQLSchema(input: { set: { schema: $s } }) { gqlSchema { id } } }",
                    variables={"s": SCHEMA}, check=False)
        if r.get("errors"):
            raise SystemExit("the schema was refused: %s" % r["errors"][0]["message"][:400])
        ns = {ws: c.add_partition(ws) for ws in ("acme", "globex")}
        time.sleep(3)
        s = Stack(c)
        # the first records of a workspace are written by its operator: nobody is a member yet
        for ws, people in (("acme", ["ann", "bob"]), ("globex", ["gina"])):
            rdf = ['_:w <dgraph.type> "Workspace" .', '_:w <Workspace.name> "%s" .' % ws, '_:w <Workspace.title> "%s Ltd" .' % ws.title(),
                   '_:n <dgraph.type> "Note" .', '_:n <Note.text> "a note of %s" .' % ws, "_:n <Note.inWorkspace> _:w ."]
            for who in people:
                rdf += ['_:%s <dgraph.type> "Member" .' % who, '_:%s <Member.userId> "id-%s" .' % (who, who),
                        '_:%s <Member.email> "%s@example.test" .' % (who, who), '_:%s <Member.status> "ACTIVE" .' % who,
                        "_:%s <Member.inWorkspace> _:w ." % who, "_:w <Workspace.members> _:%s ." % who]
            s.dql_set(ns[ws], "\n".join(rdf))
        uid = lambda ws, who: s.dql(ns[ws], '{ q(func: eq(Member.userId, "id-%s")) { uid } }' % who)["q"][0]["uid"]
        ws_uid = lambda ws: s.dql(ns[ws], '{ q(func: eq(Workspace.name, "%s")) { uid } }' % ws)["q"][0]["uid"]
        note_uid = s.dql(ns["acme"], "{ q(func: has(Note.text)) { uid } }")["q"][0]["uid"]
        bob = uid("acme", "bob")
        time.sleep(1)

        print("\nwhat the rules say about a caller (remembered for %s on each alpha)" % TTL)
        first, _ = s.notes(READER, "acme", "bob")
        p.check("bob, a member, reads acme's note through alpha 1", first == ["a note of acme"], str(first))
        before = s.asked(READER)
        again, ms = s.notes(READER, "acme", "bob")
        p.check("asked again, alpha 1 answers from what it remembers", again == first and s.asked(READER) == before,
                "%.1f ms, %d questions put" % (ms, s.asked(READER) - before))

        s.dql_set(ns["acme"], '<%s> <Note.colour> "blue" .' % note_uid)
        time.sleep(0.3)
        before = s.asked(READER)
        same, _ = s.notes(READER, "acme", "bob")
        p.check("a write through alpha 0 to something no rule reads: alpha 1 still remembers",
                same == first and s.asked(READER) == before, "%d questions put" % (s.asked(READER) - before))

        t = time.perf_counter()
        s.dql_set(ns["acme"], '<%s> <Member.status> "INACTIVE" .' % bob)
        got, since = None, 0
        while time.perf_counter() - t < 5:
            got, _ = s.notes(READER, "acme", "bob")
            since = (time.perf_counter() - t) * 1000
            if got != first:
                break
            time.sleep(0.02)
        p.check("bob made inactive by DQL through alpha 0: alpha 1 stops showing him the note, long before the ttl",
                got != first, "%s, %.0f ms after the write" % (got, since))

        r, _ = s.gql(WRITER, token("acme", "ann"), 'mutation { updateMember(input: {filter: {userId: {eq: "id-bob"}}, '
                                                    'set: {status: "ACTIVE"}}) { numUids } }')
        t = time.perf_counter()
        got = None
        while time.perf_counter() - t < 5:
            got, _ = s.notes(READER, "acme", "bob")
            if got == first:
                break
            time.sleep(0.02)
        p.check("made active again by a GraphQL mutation through alpha 0: alpha 1 shows it again",
                got == first, "%s, %.0f ms after; mutation: %s" % (got, (time.perf_counter() - t) * 1000,
                                                                    (r.get("errors") or [{}])[0].get("message", "ok")[:80]))

        print("\nthe door (an answer is remembered for %s)" % TTL)
        refused, _ = s.notes(READER, "acme", "carl")
        p.check("carl, who holds nothing in acme, is refused at alpha 1", str(refused).startswith("refused"), str(refused))
        s.dql_set(ns["acme"], "\n".join([
            '_:c <dgraph.type> "Member" .', '_:c <Member.userId> "id-carl" .', '_:c <Member.email> "carl@example.test" .',
            '_:c <Member.status> "ACTIVE" .', "_:c <Member.inWorkspace> <%s> ." % ws_uid("acme"),
            "<%s> <Workspace.members> _:c ." % ws_uid("acme")]))
        t = time.perf_counter()
        got = None
        while time.perf_counter() - t < 5:
            got, _ = s.notes(READER, "acme", "carl")
            if got == first:
                break
            time.sleep(0.02)
        p.check("carl made a member by DQL through alpha 0: alpha 1 lets him in at once", got == first,
                "%s, %.0f ms after the write" % (got, (time.perf_counter() - t) * 1000))

        print("\nwhere a caller is found (remembered for %s)" % TTL)
        places, _ = s.places(READER, "dana")
        p.check("dana, in no workspace, asks alpha 1 for her workspaces", places == [], str(places))
        s.dql_set(ns["globex"], "\n".join([
            '_:d <dgraph.type> "Member" .', '_:d <Member.userId> "id-dana" .', '_:d <Member.email> "dana@example.test" .',
            '_:d <Member.status> "ACTIVE" .', "_:d <Member.inWorkspace> <%s> ." % ws_uid("globex"),
            "<%s> <Workspace.members> _:d ." % ws_uid("globex")]))
        t = time.perf_counter()
        got = None
        while time.perf_counter() - t < 5:
            got, _ = s.places(READER, "dana")
            if got == ["globex"]:
                break
            time.sleep(0.02)
        p.check("dana made a member of globex by DQL through alpha 0: alpha 1 finds her there at once", got == ["globex"],
                "%s, %.0f ms after the write" % (got, (time.perf_counter() - t) * 1000))

        print("\nsubscriptions (opened on alpha 1)")
        events = []
        threading.Thread(target=listen, args=(c, READER, token("acme", "ann"), "subscription { queryNote { id text } }", events),
                         daemon=True).start()
        time.sleep(2)
        p.check("ann's subscription to acme's notes is open on alpha 1", len(events) >= 1, "%d event(s)" % len(events))
        t = time.perf_counter()
        s.dql_set(ns["acme"], '<%s> <Note.text> "changed by DQL" .' % note_uid)
        ms = heard(events, t, "changed by DQL")
        p.check("the note changed by DQL through alpha 0 reaches the subscriber on alpha 1", ms is not None,
                "%.0f ms" % ms if ms is not None else "not received in 4 s")
        t = time.perf_counter()
        s.gql(WRITER, token("acme", "ann"), 'mutation { updateNote(input: {filter: {text: {anyofterms: "changed"}}, '
                                            'set: {text: "changed by GraphQL"}}) { numUids } }')
        ms = heard(events, t, "changed by GraphQL")
        p.check("the note changed by a GraphQL mutation through alpha 0 reaches the subscriber on alpha 1", ms is not None,
                "%.0f ms" % ms if ms is not None else "not received in 4 s")
        n = len(events)
        s.dql_set(ns["globex"], '_:n <dgraph.type> "Note" .\n_:n <Note.text> "another workspace" .\n_:n <Note.inWorkspace> <%s> .' % ws_uid("globex"))
        time.sleep(1.5)
        p.check("a note written in globex does not run acme's subscription", len(events) == n, "%d more event(s)" % (len(events) - n))

        print("\nwhich namespace a workspace's name leads to (remembered for %s)" % TTL)
        seen, _ = s.notes(READER, "globex", "gina")
        p.check("gina reads globex through alpha 1", seen == ["a note of globex", "another workspace"], str(seen))
        c.admin("mutation { deleteNamespace(input: {name: \"globex\"}) { namespaceId } }", i=WRITER)
        t = time.perf_counter()
        got = None
        while time.perf_counter() - t < 5:
            got, _ = s.notes(READER, "globex", "gina")
            if str(got).startswith("refused"):
                break
            time.sleep(0.05)
        p.check("globex deleted through alpha 0: alpha 1 refuses its name at once, not after the ttl",
                str(got).startswith("refused"), "%s, %.0f ms after" % (got, (time.perf_counter() - t) * 1000))

        # the name given again, to a new and different namespace: alpha 1 must follow the
        # name to the new one, not to the namespace it remembers the name led to
        new = c.add_partition("globex")
        time.sleep(2.5)   # an alpha that was told "no such name" believes it for a moment
        s.groot.pop(new, None)
        s.dql_set(new, "\n".join([
            '_:w <dgraph.type> "Workspace" .', '_:w <Workspace.name> "globex" .',
            '_:g <dgraph.type> "Member" .', '_:g <Member.userId> "id-gina" .', '_:g <Member.email> "gina@example.test" .',
            '_:g <Member.status> "ACTIVE" .', "_:g <Member.inWorkspace> _:w .", "_:w <Workspace.members> _:g .",
            '_:n <dgraph.type> "Note" .', '_:n <Note.text> "the new globex" .', "_:n <Note.inWorkspace> _:w ."]))
        t = time.perf_counter()
        got = None
        while time.perf_counter() - t < 6:
            got, _ = s.notes(READER, "globex", "gina")
            if got == ["the new globex"]:
                break
            time.sleep(0.05)
        p.check("globex made again as a new namespace through alpha 0: alpha 1 follows the name to the new one",
                got == ["the new globex"], "%s, %.0f ms after (namespace %d, was %d)" % (got, (time.perf_counter() - t) * 1000, new, ns["globex"]))

        unsigned = urllib.request.Request(c.alpha_http(READER) + "/admin/subscription/invalidate", method="POST",
                                          data=json.dumps({"namespace": ns["acme"], "has_namespace": True,
                                                           "writes": {"all": True}}).encode())
        try:
            urllib.request.urlopen(unsigned, timeout=10)
            code = 200
        except urllib.error.HTTPError as e:
            code = e.code
        p.check("a message to alpha 1 that no alpha signed is not taken", code == 401, "HTTP %d" % code)


if __name__ == "__main__":
    main()
