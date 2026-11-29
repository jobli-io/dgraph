"""Dropping one workspace's partition, by its name, on a running cluster (spike probe:
it prints and asserts nothing).

Today a test run starts with `drop_op: DATA`, which empties the database. With a
workspace in its own partition the same is `deleteNamespace(input: {name: ...})`: that
workspace's data goes, every other workspace and the control plane stay.

  python3 probe_drop_partition.py
"""
import json
import time

import proof_resolver as R
from probe_discovery import SCHEMA, ask, short, token
from spikelib import Cluster

DELETE = "mutation($n: String) { deleteNamespace(input: {name: $n}) { namespaceId message } }"
COUNT = "{ queryWorkspace { name } aggregateMember { count } queryNote { text } }"


def main():
    flags = "partition-namespaces=true; partition-resolver=jwt; partition-dir-ttl=30s; partition-discovery=open; partition-discovery-ttl=5s"
    with Cluster("dp", 590, flags=flags) as c:
        r = c.admin("mutation($s: String!) { updateGQLSchema(input: { set: { schema: $s } }) { gqlSchema { id } } }",
                    variables={"s": SCHEMA}, check=False)
        if r.get("errors"):
            raise SystemExit("the schema was refused: %s" % r["errors"][0]["message"][:400])

        def make(ws, people):
            members = ", ".join('{email: "%s@example.test", userId: "id-%s", status: "ACTIVE", role: "owner"}' % (p, p) for p in people)
            d, _ = ask(c, token(ws, people[0]), 'mutation { addWorkspace(input: [{name: "%s", title: "%s Ltd", members: [%s]}]) { numUids } }' % (
                ws, ws.title(), members))
            ask(c, token(ws, people[0]), 'mutation { addNote(input: [{text: "a note of %s", inWorkspace: {name: "%s"}}]) { numUids } }' % (ws, ws))
            return short(d)

        ids = {ws: c.add_partition(ws) for ws in ("acme", "globex")}
        time.sleep(3)
        print("made: acme %s, globex %s; namespaces %s" % (make("acme", ["ann", "bob"]), make("globex", ["gina", "ann"]), ids))
        for ws, who in (("acme", "ann"), ("globex", "gina")):
            print("  before, %s as %s: %s" % (ws, who, short(ask(c, token(ws, who), COUNT)[0])))
        print("  before, ann naming no workspace: %s" % short(ask(c, token("*", "ann"), "{ queryWorkspace { name } }")[0]))

        t = time.perf_counter()
        r = c.admin(DELETE, variables={"n": "acme"}, check=False)
        print("\ndeleteNamespace(name: acme): %s  (%.0f ms)" % (json.dumps(r.get("data") or r.get("errors"))[:200], (time.perf_counter() - t) * 1000))
        print("  at once, acme as ann:    %s" % short(ask(c, token("acme", "ann"), COUNT)[0]))
        print("  at once, globex as gina: %s" % short(ask(c, token("globex", "gina"), COUNT)[0]))
        print("  the registry: %s" % [(e.get("name"), e.get("id")) for e in c.registry()])
        time.sleep(6)
        print("  ann naming no workspace, after: %s" % short(ask(c, token("*", "ann"), "{ queryWorkspace { name } }")[0]))
        r = c.admin(DELETE, variables={"n": "acme"}, check=False)
        print("  deleting it again: %s" % json.dumps(r.get("errors") or r.get("data"))[:160])
        r = c.admin("mutation { deleteNamespace(input: {}) { namespaceId } }", check=False)
        print("  deleting with neither ID nor name: %s" % json.dumps(r.get("errors") or r.get("data"))[:160])
        r = c.admin("mutation($n: String) { deleteNamespace(input: {name: $n, namespaceId: 1}) { namespaceId } }", variables={"n": "globex"}, check=False)
        print("  a name and an ID that do not agree: %s" % json.dumps(r.get("errors") or r.get("data"))[:160])

        again = c.add_partition("acme")
        print("\nacme made again: namespace %d (it was %d)" % (again, ids["acme"]))
        print("  at once, acme as ann, before anything is added: %s" % short(ask(c, token("acme", "ann"), COUNT)[0]))
        print("  made: %s" % make("acme", ["ann"]))
        print("  acme as ann:    %s" % short(ask(c, token("acme", "ann"), COUNT)[0]))
        print("  globex as gina: %s" % short(ask(c, token("globex", "gina"), COUNT)[0]))


if __name__ == "__main__":
    main()
