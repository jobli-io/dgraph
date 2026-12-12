"""Defects found by the review of 10 December 2026, each checked on the playground:
a verb's rule is asked of each record; a delete given the id of a record of another type
takes nothing of that record; a dry run of a slice writes nothing; the flag is not taken
off with `remove`. usage: SPIKE_CALLERS=<callers.json> contract_rules.py"""
import json, os, sys
import dq, pg
a = json.load(open(os.environ["SPIKE_CALLERS"]))["admin"]; A = (a["sub"], a["email"])
fails = []
def ok(name, cond, detail=""):
    print(("ok    " if cond else "FAIL  ") + name + ("" if cond else "  <- " + str(detail)[:500]))
    if not cond: fails.append(name)
def err(r): return (r.get("errors") or [{}])[0].get("message", "") if r.get("errors") else ""
def short(r): return json.dumps({k: v for k, v in r.items() if k not in ("ms", "extensions")})[:400]
ns = dq.partition()
def dql(q): return dq.q(q, ns)[0]["q"]
def count(q): return dql(q)[0]["count"]
def gq(q, v=None, who=A): return pg.gql(q, v, who=who, deleted=True)

# 1. the rule on a job ad's status, asked of each ad
live = lambda: count("{ q(func: type(JobAd)) @filter(eq(Recordable.deleted, false)) { count(uid) } }")
active = dql('{ q(func: type(JobAd), first: 1) @filter(eq(JobAd.status, "ACTIVE") AND eq(Recordable.deleted, false)) { uid } }')[0]["uid"]
closed = [x["uid"] for x in dql('{ q(func: type(JobAd), first: 3) @filter(eq(JobAd.status, "CLOSED") AND eq(Recordable.deleted, false)) { uid } }')]
T = 'mutation($a: [ID!]) { trashJobAd(filter: {id: $a}) { numUids } }'
before = live()
r = gq(T, {"a": [active]}); ok("an active ad alone is refused", bool(r.get("errors")) and live() == before, short(r)); print("      told: " + err(r)[:160])
# a closed ad made after the active one, so that merged it would be the one read
for order in ([active] + closed, closed + [active]):
    r = gq(T, {"a": order}); ok("an active ad named with %d closed ones is refused, whichever comes first" % len(closed), bool(r.get("errors")) and live() == before, short(r))
r = pg.gql('mutation { trashJobAd(filter: {}) { numUids } }', who=A)
ok("a filter that names every ad is held to the rule too: refused, nothing taken (%.0f ms for %d ads)" % (r["ms"], before), bool(r.get("errors")) and live() == before, short(r)); print("      told: " + err(r)[:160])
r = gq(T, {"a": closed}); ok("the closed ads alone go", not r.get("errors") and r["data"]["trashJobAd"]["numUids"] == len(closed), short(r))
r = gq('mutation($a: [ID!]) { restoreJobAd(filter: {id: $a}) { numUids } }', {"a": closed}); ok("and come back", not r.get("errors") and r["data"]["restoreJobAd"]["numUids"] == len(closed) and live() == before, short(r))

# 2. deleteJob given the id of a candidate that has notes
cand = dql("{ q(func: type(Candidate), first: 1) @filter(eq(Recordable.deleted, false) AND has(NoteOwner.hasNote)) { uid n: count(NoteOwner.hasNote) } }")[0]
notes = lambda: dql("{ var(func: uid(%s)) { n as NoteOwner.hasNote } q(func: uid(n)) @filter(has(dgraph.type)) { count(uid) } }" % cand["uid"])[0]["count"]
n0 = notes()
for label, who in (("an admin", A), ("the system client", None)):
    r = pg.gql('mutation($c: [ID!]) { deleteJob(filter: {id: $c}) { numUids } }', {"c": [cand["uid"]]}, who=who, deleted=True)
    ok("deleteJob with a candidate's id, by %s: the candidate and its %d notes are untouched" % (label, n0),
       notes() == n0 and bool(dql("{ q(func: uid(%s)) @filter(type(Candidate)) { uid } }" % cand["uid"])) and (r.get("data") or {}).get("deleteJob", {}).get("numUids") in (0, None), short(r))

# 3. a dry run of a slice
c = dql("""{ q(func: type(Company), first: 1) @filter(eq(Recordable.deleted, false) AND NOT has(Company.hasJob) AND NOT has(Company.hasContact) AND NOT has(Trashable.inDeletion) AND NOT has(NoteOwner.hasNote)) { uid } }""")[0]["uid"]
gq('mutation($c: [ID!]) { trashCompany(filter: {id: $c}) { numUids } }', {"c": [c]})
unit = dql("{ q(func: uid(%s)) { u: Trashable.inDeletion { uid } } }" % c)[0]["u"]["uid"]
for verb in ("restore", "delete"):
    r = pg.gql('mutation($u: [ID!]) @dryRun { %sRecordDeletion(filter: {id: $u}, first: 5) { numUids remaining } }' % verb, {"u": [unit]}, deleted=True)
    s = dql("{ q(func: uid(%s)) { d: Recordable.deleted } }" % c)
    ok("a dry run of %sRecordDeletion is refused and writes nothing" % verb, "@dryRun" in err(r) and s and s[0].get("d") is True, short(r))
r = gq('mutation($c: [ID!]) @dryRun { restoreCompany(filter: {id: $c}) { numUids } }', {"c": [c]})
s = dql("{ q(func: uid(%s)) { d: Recordable.deleted } }" % c)
ok("a dry run of restoreCompany answers and writes nothing", not r.get("errors") and s[0].get("d") is True, short(r))

# 4. the flag is not removed
r = gq('mutation($c: [ID!]) { updateCompany(input: {filter: {id: $c}, remove: {deleted: true}}) { numUids } }', {"c": [c]})
s = dql("{ q(func: uid(%s)) { d: Recordable.deleted u: Trashable.inDeletion { uid } } }" % c)
ok("`remove: {deleted: true}` is refused: the record stays in the Trash, in its deletion", bool(r.get("errors")) and s[0].get("d") is True and bool(s[0].get("u")), short(r)); print("      told: " + err(r)[:170])
r = gq('mutation($c: [ID!]) { restoreCompany(filter: {id: $c}) { numUids } }', {"c": [c]})
ok("restoreCompany brings it back, and its deletion is gone", not r.get("errors") and r["data"]["restoreCompany"]["numUids"] == 1 and not dql("{ q(func: uid(%s)) @filter(has(dgraph.type)) { uid } }" % unit), short(r))
# 5. the older spelling of a trash, an update that sets the flag, is held to the trash's rule too
U = 'mutation($a: [ID!]) { updateJobAd(input: {filter: {id: $a}, set: {deleted: true}}) { numUids } }'
before = live()
for order in ([active] + closed, closed + [active]):
    r = gq(U, {"a": order}); ok("updateJobAd(set: {deleted: true}) of an active ad with closed ones is refused, whichever comes first", bool(r.get("errors")) and live() == before, short(r))
print("      told: " + err(r)[:160])

# 6. carrying a delete on is for a caller who could have started it
who = json.load(open(os.environ["SPIKE_WHO"])) if os.environ.get("SPIKE_WHO") else None
# a company that owns a few jobs: what a slice of 1 leaves for a later call to take
co = dql("""{ q(func: type(Company), first: 30) @filter(eq(Recordable.deleted, false) AND gt(count(Company.hasJob), 2) AND lt(count(Company.hasJob), 12)) { uid } }""")
outsider = next((a for a in (who or {}).get("apps", []) if "UPDATE" in a["perms"] and "_ALL" not in a["perms"] and "_COMPANY" not in a["perms"]
                 and not pg.gql("{ queryCompany(first: 1) { id } }", client=a["client"]).get("errors")
                 and not pg.gql("{ queryCompany(first: 1) { id } }", client=a["client"])["data"]["queryCompany"]), None)
started = None
for c in co if outsider else []:
    # one with a live ad is refused at the start: the next is tried
    r = gq('mutation($c: [ID!]) { trashCompany(filter: {id: $c}, first: 1) { numUids } }', {"c": [c["uid"]]})
    if not r.get("errors") and r["data"]["trashCompany"]["numUids"] == 1:
        started = c["uid"]; break
if started:
    import time
    co = started
    unit = dql("{ q(func: uid(%s)) { u: Trashable.inDeletion { uid } } }" % co)[0]["u"]["uid"]
    held = lambda: count("{ var(func: uid(%s)) { r as RecordDeletion.hasRecord } q(func: uid(r)) { count(uid) } }" % unit)
    pending = lambda: bool(dql("{ q(func: uid(%s)) @filter(eq(RecordDeletion.pending, true)) { uid } }" % unit))
    h0 = held(); t = time.time()
    # the delete was started in slices by the admin: lambda carries it on at once, as the admin
    while pending() and time.time() - t < 15: time.sleep(0.05)
    ok("a delete started in slices is carried on right after, as its caller (%.0f ms after it was read as started; %d records more)" % ((time.time() - t) * 1000, held() - h0),
       not pending() and held() > h0, (pending(), h0, held()))
    S = 'mutation($u: [ID!]) { trashRecordDeletion(filter: {id: $u}, first: 2) { numUids remaining } }'
    h1 = held()
    r = pg.gql(S, {"u": [unit]}, client=outsider["client"], deleted=True)
    ok("an app that is let in and reads no company does not carry on a company's delete", bool(r.get("errors")) and held() == h1, short(r)); print("      told: " + err(r)[:170])
    r = gq(S, {"u": [unit]}); ok("the admin who started it may: there is nothing left to take", not r.get("errors") and r["data"]["trashRecordDeletion"] == {"numUids": 0, "remaining": 0}, short(r))
    for _ in range(50):
        r = pg.gql('mutation($u: [ID!]) { restoreRecordDeletion(filter: {id: $u}, first: 500) { numUids remaining } }', {"u": [unit]}, who=A, deleted=True)
        if r.get("errors") or not r["data"]["restoreRecordDeletion"]["remaining"]: break
    ok("and it is all restored, the deletion gone", not r.get("errors") and not dql("{ q(func: uid(%s)) @filter(has(dgraph.type)) { uid } }" % unit), short(r))
else:
    print("skip  carrying on by another caller: no company whose delete could be started in slices, or no such app (SPIKE_WHO)")

# 7. the deployment's limit on what one call takes
limit = int(os.environ.get("SPIKE_MAX_RECORDS") or 0)
if limit:
    contacts = lambda: count("{ q(func: type(Contact)) @filter(eq(Recordable.deleted, false)) { count(uid) } }")
    n0 = contacts()
    for label, who_ in (("an admin", A), ("the system client", None)):
        r = pg.gql('mutation { trashContact(filter: {}) { numUids } }', who=who_)
        ok("trashContact(filter: {}) by %s, %d contacts: refused past %d, nothing taken (%.0f ms)" % (label, n0, limit, r["ms"]),
           "one call takes at most %d" % limit in err(r) and contacts() == n0, short(r))
    print("      told: " + err(r)[:170])
    r = pg.gql('mutation { updateContact(input: {filter: {}, set: {description: "x"}}) { numUids } }', who=A)
    ok("an update that names every contact is refused the same way (%.0f ms)" % r["ms"], "one call takes at most %d" % limit in err(r), short(r))
    some = [x["uid"] for x in dql("{ q(func: type(Contact), first: %d) @filter(eq(Recordable.deleted, false)) { uid } }" % limit)]
    r = gq('mutation($c: [ID!]) { trashContact(filter: {id: $c}) { numUids } }', {"c": some})
    took = (r.get("data") or {}).get("trashContact", {}).get("numUids")
    ok("%d contacts, the limit itself, go in one call (%.0f ms)" % (limit, r["ms"]), not r.get("errors") and took == len(some), short(r))
    unit = dql("{ q(func: uid(%s)) { u: Trashable.inDeletion { uid } } }" % some[0])[0]["u"]["uid"]
    r = pg.gql('mutation($u: [ID!], $n: Int!) { restoreRecordDeletion(filter: {id: $u}, first: $n) { numUids remaining } }', {"u": [unit], "n": limit + 1}, who=A, deleted=True)
    ok("a slice of one more than the limit is refused", "first is at most %d" % limit in err(r), short(r))
    # the contacts come back in the first slice; their notes, tasks and attachments, which went
    # with them, in the next
    steps = []
    for _ in range(10):
        r = pg.gql('mutation($u: [ID!], $n: Int!) { restoreRecordDeletion(filter: {id: $u}, first: $n) { numUids remaining } }', {"u": [unit], "n": limit}, who=A, deleted=True)
        if r.get("errors"): break
        steps.append((r["data"]["restoreRecordDeletion"]["numUids"], r["data"]["restoreRecordDeletion"]["remaining"], round(r["ms"])))
        if not steps[-1][1]: break
    ok("and slices of the limit bring them back, with what went with them: %s" % steps, not r.get("errors") and steps[0][0] == len(some) and steps[-1][1] == 0 and contacts() == n0, short(r))
else:
    print("skip  the limit on what one call takes: the stack was started without SPIKE_MAX_RECORDS")

print("\n" + ("ALL PASSED" if not fails else "%d FAILED: %s" % (len(fails), "; ".join(fails))))
