"""DQL straight to the playground's alpha, in the workspace's partition."""
import json, sys, time, urllib.request, urllib.error
ALPHA = "http://localhost:8780"
_tok = [None]
def post(path, body, ns=None, ctype="application/dql"):
    req = urllib.request.Request(ALPHA + path, data=body.encode(), method="POST")
    req.add_header("Content-Type", ctype)
    if ns is not None: req.add_header("x-dgraph-partition-ns", str(ns))
    if _tok[0]: req.add_header("X-Dgraph-AccessToken", _tok[0])
    t = time.time()
    try:
        with urllib.request.urlopen(req, timeout=900) as r:
            out = json.loads(r.read() or b"{}")
    except urllib.error.HTTPError as e:
        out = json.loads(e.read() or b"{}")
    out["ms"] = (time.time() - t) * 1000
    return out
def login(ns=0):
    _tok[0] = None
    r = post("/admin", json.dumps({"query": 'mutation { login(userId: "groot", password: "password", namespace: %d) { response { accessJWT } } }' % ns}), ctype="application/json")
    # an open playground (SPIKE_OPEN=1) has no ACL: the partition header is enough
    _tok[0] = ((r.get("data") or {}).get("login") or {}).get("response", {}).get("accessJWT")
def partition(prefix="dc98a028"):
    """Logs in to the workspace's own partition: a root login reads the root copies whatever header is sent."""
    login(0); ns = ns_of(prefix); login(ns); return ns
def ns_of(prefix):
    r = post("/query", "{ q(func: type(dgraph.namespace)) { id: dgraph.namespace.id name: dgraph.namespace.name } }", 0)
    for x in r["data"]["q"]:
        if str(x.get("name", "")).startswith(prefix): return x["id"]
def q(query, ns):
    r = post("/query", query, ns)
    if r.get("errors"): raise RuntimeError(json.dumps(r["errors"])[:500])
    return r["data"], r["ms"]
if __name__ == "__main__":
    ns = partition(); print("partition", ns)
    for name, query in [
        ("NoteOwner nodes", "{ q(func: type(NoteOwner)) { count(uid) } }"),
        ("TaskOwner nodes", "{ q(func: type(TaskOwner)) { count(uid) } }"),
        ("AttachmentOwner nodes", "{ q(func: type(AttachmentOwner)) { count(uid) } }"),
        ("notes", "{ q(func: type(Note)) { count(uid) } }"),
        ("tasks", "{ q(func: type(Task)) { count(uid) } }"),
        ("attachments", "{ q(func: type(Attachment)) { count(uid) } }"),
        ("jobs with a note", "{ q(func: type(Job)) @filter(has(NoteOwner.hasNote)) { count(uid) } }"),
        ("jobs with a task", "{ q(func: type(Job)) @filter(has(TaskOwner.hasTask)) { count(uid) } }"),
        ("jobs with an attachment", "{ q(func: type(Job)) @filter(has(AttachmentOwner.hasAttachment)) { count(uid) } }"),
    ]:
        d, ms = q(query, ns); print("%-26s %s  %.0f ms" % (name, d["q"], ms))
