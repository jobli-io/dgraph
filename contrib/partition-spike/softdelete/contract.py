"""The delete API as each kind of caller sees it, on the playground: who may do what, what a
refused caller is told, and what bad input, repeats and calls at once do.

usage: SPIKE_WHO=<who.json> contract.py [matrix] [inputs] [repeats] [together]

who.json: {"people": [{sub, email, roles, perms}], "norole": [{sub, email}], "apps": [{client, roles, perms}]}
Each run uses companies that have no job and no contact, and leaves them as it found them
except the ones it deletes for good on purpose (one for each caller allowed to)."""
import concurrent.futures, json, os, sys, time, urllib.request, urllib.error
import dq, pg

who = json.load(open(os.environ["SPIKE_WHO"]))
parts = set(sys.argv[1:]) or {"matrix", "inputs", "repeats", "together"}
fails, notes = [], []
def ok(name, cond, detail=""):
    print(("ok    " if cond else "FAIL  ") + name + ("" if cond else "  <- " + str(detail)[:400]))
    if not cond: fails.append(name)
def note(text):
    print("note  " + text); notes.append(text)
def err(r): return (r.get("errors") or [{}])[0].get("message", "") if r.get("errors") else ""
def short(r): return json.dumps({k: v for k, v in r.items() if k != "ms"})[:300]

ns = dq.partition()
def dql(q): return dq.q(q, ns)[0]["q"]
def count(q): return dql(q)[0]["count"]

def person(p): return {"who": (p["sub"], p["email"])}
def app(a): return {"client": a["client"]}
def has(x, *perms): return any(p in x["perms"] for p in perms)
def let_in(kw):
    r = pg.gql("{ queryCompany(first: 1) { id } }", **kw)
    return not r.get("errors") and bool(r["data"]["queryCompany"])
# a binding may be on a profile that is no longer active: take people the door lets in
admin = next(p for p in who["people"] if "_ALL" in p["perms"] and let_in(person(p)))
editor = next((p for p in who["people"] if "_ALL" not in p["perms"] and "UPDATE" in p["perms"] and let_in(person(p))), None)
callers = [("admin", person(admin), True, True), ("system client", {}, True, True)]
if editor: callers.append(("editor", person(editor), True, False))
if who["norole"]: callers.append(("member with no role", person(who["norole"][0]), False, False))
callers.append(("person outside the workspace", {"who": ("nobody-%d" % os.getpid(), "nobody@example.invalid")}, False, False))
for label, want in (("app that only reads", lambda a: not has(a, "_ALL", "UPDATE", "UPDATE_COMPANY", "_COMPANY", "CREATE", "CREATE_COMPANY")),
                    ("app that may update", lambda a: has(a, "UPDATE") and not has(a, "_ALL", "_COMPANY")),
                    ("app that owns companies", lambda a: has(a, "_COMPANY") and not has(a, "_ALL"))):
    a = next((a for a in who["apps"] if want(a)), None)
    # an app's role may be on some groups only: it is expected to write a company only if it reads companies
    if a: callers.append((label, app(a), let_in(app(a)) and has(a, "UPDATE", "UPDATE_COMPANY", "_COMPANY", "CREATE", "CREATE_COMPANY"), let_in(app(a)) and has(a, "_COMPANY")))

def spare(n):
    """n live companies that own nothing a delete would take."""
    got = dql("""{ q(func: type(Company), first: %d) @filter(eq(Recordable.deleted, false) AND NOT has(Company.hasJob)
        AND NOT has(Company.hasContact) AND NOT has(Trashable.inDeletion) AND NOT has(NoteOwner.hasNote)) { uid } }""" % n)
    if len(got) < n: raise SystemExit("only %d spare companies" % len(got))
    return [c["uid"] for c in got]
def state(c):
    r = dql("{ q(func: uid(%s)) { t: dgraph.type d: Recordable.deleted u: Trashable.inDeletion { uid } } }" % c)
    if not r or not r[0].get("t"): return "gone"
    return "trash" if r[0].get("d") else "live"
def call(m, c, kw, extra=""):
    q = {"trash": "trashCompany", "restore": "restoreCompany", "delete": "deleteCompany"}[m]
    r = pg.gql("mutation($c: [ID!]) { %s(filter: {id: $c}%s) { numUids } }" % (q, extra), {"c": c if isinstance(c, list) else [c]}, deleted=True, **kw)
    return (r["data"][q]["numUids"] if not r.get("errors") and r.get("data") and r["data"].get(q) else None), r
A = person(admin)

if "matrix" in parts:
    print("\n== who may do what (a company of their own each) ==")
    cos = spare(len(callers))
    for (label, kw, may_trash, may_delete), c in zip(callers, cos):
        r = pg.gql("query($c: ID!) { getCompany(id: $c) { id } }", {"c": c}, **kw)
        reads = bool(not r.get("errors") and r["data"]["getCompany"])
        n, r = call("delete", c, kw)
        ok("%s: delete of a live company removes nothing" % label, state(c) == "live", short(r))
        live_delete = "refused: " + err(r)[:90] if r.get("errors") else "numUids %s" % n
        n, r = call("trash", c, kw); s = state(c)
        ok("%s: trash %s" % (label, "takes it" if may_trash else "is not taken"), (s == "trash") == may_trash and (n == 1) == may_trash, short(r))
        trash_answer = "refused: " + err(r)[:90] if r.get("errors") else "numUids %s" % n
        if s != "trash": call("trash", c, A)
        n, r = call("restore", c, kw); s = state(c)
        ok("%s: restore %s" % (label, "brings it back" if may_trash else "is not taken"), (s == "live") == may_trash, short(r))
        if s == "live": call("trash", c, A)
        n, r = call("delete", c, kw); s = state(c)
        ok("%s: delete from the Trash %s" % (label, "removes it" if may_delete else "is not taken"), (s == "gone") == may_delete and (n == 1 if may_delete else n in (0, None)), short(r))
        delete_answer = "refused: " + err(r)[:90] if r.get("errors") else "numUids %s" % n
        if s == "trash": call("restore", c, A)
        print("      %s: reads it %s | delete live: %s | trash: %s | delete: %s" % (label, reads, live_delete, trash_answer, delete_answer))
    # no token at all, and a token for a workspace that does not exist
    c = cos[0] if state(cos[0]) != "gone" else spare(1)[0]
    req = urllib.request.Request(pg.GATEWAY + "/graphql", data=json.dumps({"query": 'mutation { trashCompany(filter: {id: ["%s"]}) { numUids } }' % c}).encode(),
                                 headers={"Content-Type": "application/json", "Jobli-Workspace": pg.WS}, method="POST")
    try: body = urllib.request.urlopen(req, timeout=30).read().decode()
    except urllib.error.HTTPError as e: body = "HTTP %s %s" % (e.code, e.read().decode("utf-8", "replace"))
    ok("no token: nothing is taken", state(c) == "live", body[:200]); print("      no token is told: " + body[:160].replace("\n", " "))
    n, r = call("trash", c, dict(A, ws="no-such-workspace-%d" % os.getpid()))
    ok("a token for a workspace that is not there: nothing is taken", state(c) == "live" and bool(r.get("errors")), short(r)); print("      it is told: " + err(r)[:160])

if "inputs" in parts:
    print("\n== input a careless or hostile caller sends (as the admin) ==")
    companies = lambda: count("{ q(func: type(Company)) @filter(eq(Recordable.deleted, false)) { count(uid) } }")
    def gq(q, v=None, **kw): return pg.gql(q, v, deleted=True, **(kw or A))
    T = 'mutation($c: [ID!]%s) { trashCompany(filter: {id: $c}%s) { numUids } }'
    job = dql("{ q(func: type(Job), first: 1) @filter(eq(Recordable.deleted, false)) { uid } }")[0]["uid"]
    c1, c2 = spare(2)
    for label, q, v, refused in [
        ("an id that is not an id", T % ("", ""), {"c": ["not-an-id"]}, False),
        ("an id that carries a query", T % ("", ""), {"c": ['0x1)) { uid } all(func: has(dgraph.type)) { expand(_all_) } q(func: uid(0x1']}, False),
        ("an id no record has", T % ("", ""), {"c": ["0xfffffffffff"]}, False),
        ("the id of a record of another type", T % ("", ""), {"c": [job]}, False),
        ("first: 0", T % ("", ", first: 0"), {"c": [c1]}, True),
        ("first: -1", T % ("", ", first: -1"), {"c": [c1]}, True),
        ("inDeletion that is not a deletion", T % (", $u: ID!", ", inDeletion: $u"), {"c": [c1], "u": c2}, True),
        ("inDeletion no record has", T % (", $u: ID!", ", inDeletion: $u"), {"c": [c1], "u": "0xfffffffffff"}, True),
        ("a name of 1 MB in a filter", 'mutation($n: String!) { trashCompany(filter: {name: {eq: $n}}) { numUids } }', {"n": "x" * 1000000}, False),
        ("20,000 ids no record has", T % ("", ""), {"c": ["0x%x" % (0xfffff000000 + i) for i in range(20000)]}, False),
    ]:
        before = companies(); r = gq(q, v)
        jd = dql("{ q(func: uid(%s)) { d: Recordable.deleted } }" % job)[0].get("d")
        took = (r.get("data") or {}).get("trashCompany") or {}
        ok("%s: nothing is taken, %s (%.0f ms)" % (label, "and the caller is told why" if refused else "the answer is a count of 0", r["ms"]),
           companies() == before and not jd and state(c1) == "live" and (bool(r.get("errors")) if refused else took.get("numUids") == 0 and not r.get("errors")), short(r))
        if r.get("errors"): print("      told: " + err(r)[:150])
    r = gq(T % ("", ""), {"c": [c1] * 5000})
    ok("one id sent 5,000 times takes one record (%.0f ms)" % r["ms"], not r.get("errors") and r["data"]["trashCompany"]["numUids"] == 1 and state(c1) == "trash", short(r))
    # the verbs on the deletion, as the system client: bad slice sizes
    unit = dql("{ q(func: uid(%s)) { u: Trashable.inDeletion { uid } } }" % c1)[0]["u"]["uid"]
    S = 'mutation($u: [ID!], $n: Int!) { %sRecordDeletion(filter: {id: $u}, first: $n) { numUids remaining } }'
    for verb in ("trash", "restore", "delete"):
        for first in (0, -1):
            r = pg.gql(S % verb, {"u": [unit], "n": first}, deleted=True)
            ok("%sRecordDeletion first: %d is refused" % (verb, first), bool(r.get("errors")) and state(c1) == "trash", short(r))
    # a caller who may not work on it, and a deletion that is not there: told so, not "0 done, 0 left"
    for label, kw in [("the admin", A)] + ([("the editor", person(editor))] if editor else []):
        r = pg.gql(S % "delete", {"u": [unit], "n": 50}, deleted=True, **kw)
        ok("deleteRecordDeletion by %s, who may not: told so, nothing removed" % label, bool(r.get("errors")) and state(c1) == "trash", short(r))
        print("      told: " + err(r)[:170])
    for verb in ("trash", "restore", "delete"):
        r = pg.gql(S % verb, {"u": ["0xfffffffffff"], "n": 50}, deleted=True)
        ok("%sRecordDeletion of a deletion that is not there: told so" % verb, bool(r.get("errors")), short(r))
    r = pg.gql('mutation { restoreRecordDeletion(filter: {}, first: 5) { numUids remaining } }', deleted=True)
    ok("a filter that matches every deletion is refused", "one RecordDeletion a call" in err(r), short(r))
    call("restore", c1, A)

if "repeats" in parts:
    print("\n== the same call twice ==")
    c, = spare(1)
    units = lambda: count("{ q(func: type(RecordDeletion)) { count(uid) } }")
    empty = lambda: count("{ q(func: type(RecordDeletion)) @filter(NOT has(RecordDeletion.hasRecord)) { count(uid) } }")
    u0, e0 = units(), empty()
    n1, r1 = call("trash", c, A); n2, r2 = call("trash", c, A)
    ok("trash twice: the second takes nothing, with no error, and makes no second deletion", n1 == 1 and n2 == 0 and not r2.get("errors") and units() == u0 + 1, (short(r1), short(r2), units() - u0))
    n1, r1 = call("restore", c, A); n2, r2 = call("restore", c, A)
    ok("restore twice: the second takes nothing, with no error", n1 == 1 and n2 == 0 and not r2.get("errors") and state(c) == "live", (short(r1), short(r2)))
    n3, r3 = call("restore", c, A)
    ok("restore of a record that was never in the Trash takes nothing", n3 == 0 and not r3.get("errors"), short(r3))
    left_by_restore = empty() - e0
    call("trash", c, A); n1, r1 = call("delete", c, A); n2, r2 = call("delete", c, A)
    ok("delete twice: the second takes nothing, with no error", n1 == 1 and n2 == 0 and not r2.get("errors"), (short(r1), short(r2)))
    if left_by_restore or empty() - e0:
        note("OPEN: a restore or a delete for good of the last record of a deletion leaves the empty deletion (%d left by this part; %d empty of %d in all)" % (empty() - e0, empty(), units()))

if "together" in parts:
    print("\n== calls at once ==")
    units = lambda: count("{ q(func: type(RecordDeletion)) { count(uid) } }")
    def at_once(jobs):
        with concurrent.futures.ThreadPoolExecutor(len(jobs)) as ex: return [f.result() for f in [ex.submit(j) for j in jobs]]
    c, = spare(1); u0 = units()
    res = at_once([lambda: call("trash", c, A)] * 8)
    took = [n for n, r in res]; errs = [err(r)[:80] for n, r in res if r.get("errors")]
    ok("8 trashes of one company at once: one takes it, one deletion is made", took.count(1) == 1 and units() == u0 + 1 and state(c) == "trash", (took, errs, units() - u0))
    print("      answers: %s; errors: %s" % (took, sorted(set(errs))))
    res = at_once([lambda: call("restore", c, A)] * 4 + [lambda: call("trash", c, A)] * 4)
    s = state(c); u = dql("{ q(func: uid(%s)) { u: Trashable.inDeletion { uid } } }" % c)
    held = bool(u and u[0].get("u"))
    ok("4 restores and 4 trashes at once: the record ends in one state, with a deletion only if in the Trash", (s == "trash") == held, (s, held, [n for n, r in res]))
    print("      ended %s; answers %s; errors %s" % (s, [n for n, r in res], sorted(set(err(r)[:80] for n, r in res if r.get("errors")))))
    if s == "trash": call("restore", c, A)
    if units() != u0: note("OPEN: %d empty deletion(s) left by the restores" % (units() - u0))
    c, = spare(1); call("trash", c, A)
    res = at_once([lambda: call("delete", c, A)] * 6)
    took = [n for n, r in res]
    ok("6 deletes for good at once: one removes it", took.count(1) == 1 and state(c) == "gone", (took, [err(r)[:80] for n, r in res if r.get("errors")]))
    print("      answers: %s; errors: %s" % (took, sorted(set(err(r)[:80] for n, r in res if r.get("errors")))))
    if units() != u0: note("OPEN: %d empty deletion(s) left in all by this part" % (units() - u0))

for n in notes: print("note  " + n)
print("\n" + ("ALL PASSED" if not fails else "%d FAILED: %s" % (len(fails), "; ".join(fails))))
