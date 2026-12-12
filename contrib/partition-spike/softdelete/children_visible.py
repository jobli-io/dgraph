"""What a caller who asks for nothing special sees of a record's children once the record
is in the Trash. Puts one company in the Trash and reads everything tied to it, before and
after, as another person with no include-deleted header; then restores it.
usage: SPIKE_CALLERS=<callers.json> SPIKE_WHO=<who.json> children_visible.py <company uid>"""
import json, os, sys
import dq, pg
co = sys.argv[1]
a = json.load(open(os.environ["SPIKE_CALLERS"]))["admin"]; A = (a["sub"], a["email"])
who = json.load(open(os.environ["SPIKE_WHO"]))
o = next(p for p in who["people"] if p["sub"] != a["sub"] and "_ALL" in p["perms"] and not pg.gql("{ queryCompany(first: 1) { id } }", who=(p["sub"], p["email"])).get("errors"))
O = (o["sub"], o["email"])
ns = dq.partition()
d = dq.q("""{ q(func: uid(%s)) {
  job: Company.hasJob { uid ad: Job.hasJobAd { uid } app: Job.hasApplication { uid cand: Application.hasCandidate { uid } pl: Application.hasPlacement { uid } } }
  contact: Company.hasContact { uid } note: NoteOwner.hasNote { uid } task: TaskOwner.hasTask { uid } att: AttachmentOwner.hasAttachment { uid } } }""" % co, ns)[0]["q"][0]
def uids(x): return [i["uid"] for i in (x if isinstance(x, list) else [x] if x else [])]
jobs = d.get("job", [])
ids = {"Job": uids(jobs), "JobAd": [u for j in jobs for u in uids(j.get("ad"))], "Application": [u for j in jobs for u in uids(j.get("app"))],
       "Placement": [u for j in jobs for ap in j.get("app", []) for u in uids(ap.get("pl"))],
       "Contact": uids(d.get("contact")), "Note": uids(d.get("note")), "Task": uids(d.get("task")), "Attachment": uids(d.get("att"))}
cands = sorted({u for j in jobs for ap in j.get("app", []) for u in uids(ap.get("cand"))})
def seen(typ, who_, deleted=False):
    if not ids[typ]: return 0
    r = pg.gql("query($i: [ID!]) { q: query%s(filter: {id: $i}, first: 1000) { id } }" % typ, {"i": ids[typ]}, who=who_, deleted=deleted)
    return "error: " + r["errors"][0]["message"][:70] if r.get("errors") else len(r["data"]["q"])
def one(typ, who_):
    if not ids[typ]: return None
    r = pg.gql("query($i: ID!) { q: get%s(id: $i) { id } }" % typ, {"i": ids[typ][0]}, who=who_)
    return "error" if r.get("errors") else bool(r["data"]["q"])
def count(typ, who_):
    r = pg.gql("{ q: aggregate%s { count } }" % typ, who=who_); return None if r.get("errors") else r["data"]["q"]["count"]
def nested():
    out = {}
    r = pg.gql("query($i: [ID!]) { q: queryCandidate(filter: {id: $i}) { id hasApplication { id } } }", {"i": cands}, who=O)
    out["applications listed under their (live) candidates"] = "error" if r.get("errors") else sum(len([x for x in c.get("hasApplication") or [] if x and x["id"] in ids["Application"]]) for c in r["data"]["q"])
    r = pg.gql("query($i: [ID!]) { q: queryContact(filter: {id: $i}) { id forCompany { id } } }", {"i": ids["Contact"]}, who=O)
    out["the company shown on its (live) contacts"] = ("error: " + r["errors"][0]["message"][:60]) if r.get("errors") else sum(1 for c in r["data"]["q"] if c.get("forCompany") and (c["forCompany"] if isinstance(c["forCompany"], dict) else c["forCompany"][0] if c["forCompany"] else {}).get("id") == co)
    r = pg.gql("query($i: ID!) { q: getCompany(id: $i) { id hasJob { id } } }", {"i": co}, who=O)
    out["the company itself"] = "error" if r.get("errors") else bool(r["data"]["q"])
    return out
# Items (notes, tasks, attachments) go with the company only when nothing holds them that stays:
# what is expected to stay is worked out from the store before the delete.
going = [co] + ids["Job"] + ids["JobAd"] + ids["Application"] + ids["Placement"]
BACK = {"Note": "Note.forResource", "Task": "Task.forResource", "Attachment": "Attachment.forResource"}
def stays(typ):
    if not ids[typ]: return set()
    rows = dq.q("{ q(func: uid(%s)) @filter(eq(Recordable.deleted, false)) { uid h: %s @filter(NOT eq(Recordable.deleted, true) AND NOT uid(%s)) { uid } } }" % (", ".join(ids[typ]), BACK[typ], ", ".join(going)), ns)[0]["q"]
    return {x["uid"] for x in rows if x.get("h")}
def listed(typ, who_):
    if not ids[typ]: return set()
    r = pg.gql("query($i: [ID!]) { q: query%s(filter: {id: $i}, first: 1000) { id } }" % typ, {"i": ids[typ]}, who=who_)
    return {x["id"] for x in (r.get("data") or {}).get("q") or []}
expected = {t: stays(t) for t in BACK}
live_before = {t: listed(t, O) for t in BACK}
kinds = [k for k in ids if ids[k]]
print("tied to the company:", {k: len(ids[k]) for k in kinds}, "| candidates of its applications:", len(cands))
before = {k: (seen(k, O), one(k, O)) for k in kinds}; cb = {k: count(k, O) for k in kinds}; nb = nested()
r = pg.gql('mutation($c: [ID!]) { trashCompany(filter: {id: $c}) { numUids } }', {"c": [co]}, who=A)
print("trashCompany:", r.get("data") or r.get("errors"))
after = {k: (seen(k, O), one(k, O)) for k in kinds}; ca = {k: count(k, O) for k in kinds}; na = nested()
withh = {k: seen(k, O, deleted=True) for k in kinds}
print("%-12s %-22s %-22s %-18s %s" % ("type", "listed by id: before", "after", "get by id: after", "count of the type: before -> after"))
for k in kinds:
    print("%-12s %-22s %-22s %-18s %s -> %s" % (k, before[k][0], after[k][0], after[k][1], cb[k], ca[k]))
print("asking for records in the Trash (Jobli-Include-Deleted):", withh)
for k in nb: print("%s: before %s, after %s" % (k, nb[k], na[k]))
fails = []
for t in BACK:
    now = listed(t, O)
    ok = now == (live_before[t] & expected[t])
    print("%s %s: listed before %d; another record that stays holds %d of them; listed after %d" % ("ok   " if ok else "FAIL ", t, len(live_before[t]), len(live_before[t] & expected[t]), len(now)))
    if not ok: fails.append(t)
unit = dq.q("{ q(func: uid(%s)) { u: Trashable.inDeletion { uid } } }" % co, ns)[0]["q"][0]["u"]["uid"]
for _ in range(20):
    r = pg.gql('mutation($u: [ID!]) { restoreRecordDeletion(filter: {id: $u}, first: 500) { numUids remaining } }', {"u": [unit]}, who=A, deleted=True)
    if r.get("errors") or not r["data"]["restoreRecordDeletion"]["remaining"]: break
back = {t: listed(t, O) == live_before[t] for t in BACK}
print("restored:", r.get("data") or r.get("errors"), "| listed again:", {k: seen(k, O) for k in kinds})
print("%s after the restore the same notes, tasks and attachments are listed as before: %s" % ("ok   " if all(back.values()) else "FAIL ", back))
if not all(back.values()): fails.append("restore")
print("\n" + ("ALL PASSED" if not fails else "FAILED: %s" % fails))
