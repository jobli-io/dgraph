"""The workspace purge on the playground. usage: ws_purge.py first|second"""
import json, os, sys, time, datetime
import dq, pg
a = json.load(open(os.environ["SPIKE_CALLERS"]))["admin"]; ADMIN = (a["sub"], a["email"])
step = sys.argv[1]
def root(q):
    dq.login(0); r = dq.post("/query", q, 0); return (r.get("data") or {}).get("q") or []
def registry():
    return [{k: v for k, v in e.items() if k != "name"} for e in root("{ q(func: type(dgraph.namespace)) { id: dgraph.namespace.id name: dgraph.namespace.name closed: dgraph.namespace.closed removal: dgraph.namespace.removal } }")]
def purge():
    r = pg.gql('mutation { purgeWorkspaces { inTrash requested dropped waiting failed } }', ws="*"); r.pop("extensions", None)
    return r
if step == "first":
    ns = dq.partition(); ws = dq.q("{ q(func: type(Workspace)) { n: Workspace.name } }", ns)[0]["q"][0]["n"]
    print("nothing in the Trash:", json.dumps(purge())[:300])
    r = pg.gql('mutation($n: String!) { trashWorkspace(filter: {name: {eq: $n}}) { numUids } }', {"n": ws}, who=ADMIN, deleted=True)
    print("trash:", (r.get("data") or {}), (r.get("errors") or [{}])[0].get("message", ""))
    print("just in the Trash:", json.dumps(purge())[:300]); print("registry:", registry())
    r = pg.gql('mutation { purgeWorkspaces { inTrash } }', who=ADMIN, ws="*"); print("as a person:", (r.get("errors") or [{}])[0].get("message", "")[:160])
    # 31 days ago, written straight to the record, as an operator
    ns = dq.partition(); then = (datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(days=31)).strftime("%Y-%m-%dT%H:%M:%SZ")
    w = dq.q("{ q(func: type(Workspace)) { uid at: Recordable.deletedAt } }", ns)[0]["q"][0]; print("in the Trash since:", w.get("at"))
    r = dq.post("/mutate?commitNow=true", '{ set { <%s> <Recordable.deletedAt> "%s"^^<xs:dateTime> . } }' % (w["uid"], then), ns, "application/rdf"); print("set back 31 days:", r.get("errors") or "done")
    t = time.time(); r = purge(); print("after 31 days, dropping off (%.0f ms):" % ((time.time() - t) * 1000), json.dumps(r)[:400]); print("registry:", registry())
    print("again:", json.dumps(purge())[:300])
else:
    print("registry:", registry())
    t = time.time(); r = purge(); print("dropping on (%.0f ms):" % ((time.time() - t) * 1000), json.dumps(r)[:400]); print("registry:", registry())
    print("again:", json.dumps(purge())[:300])
