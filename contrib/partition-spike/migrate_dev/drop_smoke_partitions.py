"""Drops the partitions of smoke-test workspaces named on the command line, as the operator
(groot of the root namespace), from inside the alpha's network (run_drop_smoke_partitions.sh).

  MIGRATE_ALPHA=http://<alpha>:8080 DGRAPH_GROOT_PASSWORD=... python3 drop_smoke_partitions.py <name>...

Only names that start with "smoke-" are taken. For each: whether the registry lists it, then
deleteNamespace, then whether it is still listed. Prints outcomes, never a password or token.
For workspaces a smoke attempt left half-made (createWorkspace stopped before the owner's
binding, so nobody may trash or delete them by the API).
"""
import json
import os
import sys
import urllib.error
import urllib.request

ALPHA = os.environ["MIGRATE_ALPHA"].rstrip("/")


def admin(query, variables=None, token=None):
    req = urllib.request.Request(ALPHA + "/admin", data=json.dumps({"query": query, "variables": variables or {}}).encode(),
                                 headers={"Content-Type": "application/json"})
    if token:
        req.add_header("X-Dgraph-AccessToken", token)
    try:
        with urllib.request.urlopen(req, timeout=300) as r:
            return json.loads(r.read() or b"{}")
    except urllib.error.HTTPError as e:
        return {"errors": [{"message": "HTTP %d" % e.code}]}


def main():
    names = [n for n in sys.argv[1:] if n.startswith("smoke-")]
    refused = [n for n in sys.argv[1:] if not n.startswith("smoke-")]
    if refused:
        print("not smoke workspaces, left alone: %s" % ", ".join(refused))
    res = admin('mutation($p: String!) { login(userId: "groot", password: $p, namespace: 0) { response { accessJWT } } }',
                {"p": os.environ["DGRAPH_GROOT_PASSWORD"]})
    token = ((res.get("data") or {}).get("login") or {}).get("response", {}).get("accessJWT")
    if not token:
        sys.exit("the operator could not log in: %s" % json.dumps(res.get("errors"))[:200])
    failed = 0
    for name in names:
        res = admin('mutation($n: String!) { deleteNamespace(input: { name: $n }) { namespaceId } }', {"n": name}, token)
        if res.get("errors"):
            msg = res["errors"][0].get("message", "")
            print("%s: not dropped: %s" % (name, msg[:200]))
            failed += 0 if "no namespace is registered" in msg else 1
        else:
            print("%s: partition dropped (namespace %s)" % (name, (res["data"]["deleteNamespace"] or {}).get("namespaceId")))
    removals = admin("query { namespaceRemovals { name closed removal } }", token=token)
    left = [r["name"] for r in ((removals.get("data") or {}).get("namespaceRemovals") or []) if r.get("name") in names]
    print("still listed as closed or to be removed: %s" % (", ".join(left) or "none"))
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
