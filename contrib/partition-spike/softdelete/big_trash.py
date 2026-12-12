"""A delete past the limit, on the playground: it is started in slices, its deletion is
marked pending, and the system's carryOnDeletions finishes it. Restores what it took.
usage: SPIKE_CALLERS=<callers.json> big_trash.py"""
import json, os, sys, time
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
cs = dql("""{ q(func: type(Company)) @filter(eq(Recordable.deleted, false) AND gt(count(Company.hasJob), 150)) {
  uid Company.hasJob @filter(eq(Recordable.deleted, false)) { ads: count(Job.hasJobAd @filter(eq(Recordable.deleted, false))) live: count(Job.hasJobAd @filter(eq(JobAd.status, "ACTIVE") OR eq(JobAd.status, "SCHEDULED"))) } } }""")
big = sorted(((sum(j.get("ads", 0) for j in c.get("Company.hasJob", [])), len(c.get("Company.hasJob", [])), c["uid"]) for c in cs
              if not any(j.get("live") for j in c.get("Company.hasJob", []))), reverse=True)
big = [b for b in big if b[0] > 1000]
if len(big) < 2: raise SystemExit("no two companies past the limit with no live ad")
(ads, jobs, co), (ads2, jobs2, co2) = big[0], big[1]
def live_under(c):
    r = dq.q("""{ var(func: uid(%s)) { Company.hasJob { j as uid a as Job.hasJobAd } }
      jobs(func: uid(j)) @filter(eq(Recordable.deleted, false)) { count(uid) } ads(func: uid(a)) @filter(eq(Recordable.deleted, false)) { count(uid) } }""" % c, ns)[0]
    return r["jobs"][0]["count"], r["ads"][0]["count"]
def unit_of(c):
    u = dql("{ q(func: uid(%s)) { d: Recordable.deleted u: Trashable.inDeletion { uid p: RecordDeletion.pending n: count(RecordDeletion.hasRecord) } } }" % c)[0]
    return u.get("d"), (u.get("u") or {})
print("the company: %d jobs, %d job ads; the limit is 1,000 of a kind" % (jobs, ads))

r = pg.gql('mutation($c: [ID!]) { updateCompany(input: {filter: {id: $c}, set: {deleted: true}}) { numUids } }', {"c": [co2]}, who=A)
ok("the older spelling, updateCompany(set: {deleted: true}), of a company past the limit is refused, nothing taken", bool(err(r)) and not unit_of(co2)[0], short(r)); print("      told: " + err(r)[:200])

r = pg.gql('mutation($c: [ID!]) { trashCompany(filter: {id: $c}) { numUids } }', {"c": [co]}, who=A)
d, u = unit_of(co); lj, la = live_under(co)
ok("trashCompany of it is taken (%.0f ms): it is in the Trash, started in slices" % r["ms"], not r.get("errors") and r["data"]["trashCompany"]["numUids"] == 1 and d is True and bool(u.get("uid")), (short(r), u))
r = pg.gql('query($u: ID!) { getRecordDeletion(id: $u) { id pending } }', {"u": u["uid"]}, who=A)
ok("a caller can read whether it is still pending", not r.get("errors") and "pending" in (r["data"]["getRecordDeletion"] or {}), short(r))

# lambda carries it on at once, as the admin who started it: no schedule is waited for
t = time.time()
while (live_under(co) != (0, 0) or unit_of(co)[1].get("p")) and time.time() - t < 20: time.sleep(0.05)
d, u = unit_of(co); lj, la = live_under(co)
ok("it is carried on right after, as its caller: everything the company owns is in the Trash %.0f ms later, and the mark is off" % ((time.time() - t) * 1000),
   (lj, la) == (0, 0) and u.get("p") is False, (u, lj, la))
print("      the deletion holds %d records" % u.get("n", 0))

r = pg.gql('mutation { carryOnDeletions { pending finished records waiting failed } }', who=A)
ok("carryOnDeletions by a person is refused", "only jobli-system" in err(r), short(r))
r = pg.gql('mutation { carryOnDeletions { pending finished records waiting failed } }')
ok("the scheduled run by the system finds nothing pending", (r.get("data") or {}).get("carryOnDeletions", {}).get("pending") == 0, short(r))
# a deletion left marked (the follow-up was cut off): the scheduled run finishes it
dq.post("/mutate?commitNow=true", '{ set { <%s> <RecordDeletion.pending> "true" . } }' % u["uid"], ns, ctype="application/rdf")
r = pg.gql('mutation { carryOnDeletions { pending finished records waiting failed } }')
rep = (r.get("data") or {}).get("carryOnDeletions") or {}
ok("a deletion left marked is found and finished by the scheduled run: %s" % rep, rep.get("pending") == 1 and rep.get("finished") == 1 and not rep.get("failed") and unit_of(co)[1].get("p") is False, short(r))

calls = []; t = time.time()
while len(calls) < 60:
    r = pg.gql('mutation($u: [ID!]) { restoreRecordDeletion(filter: {id: $u}, first: 1000) { numUids remaining } }', {"u": [u["uid"]]}, who=A, deleted=True)
    if r.get("errors"): calls.append(err(r)[:160]); break
    p = r["data"]["restoreRecordDeletion"]; calls.append((p["numUids"], p["remaining"]))
    if not p["remaining"]: break
lj, la = live_under(co)
ok("restored in %d slices (%.1f s): everything is live again and the deletion is gone" % (len(calls), time.time() - t), (lj, la) == (jobs, ads) and not unit_of(co)[0] and not dql("{ q(func: uid(%s)) @filter(has(dgraph.type)) { uid } }" % u["uid"]), (calls[-3:], lj, la))
print("\n" + ("ALL PASSED" if not fails else "%d FAILED: %s" % (len(fails), "; ".join(fails))))
