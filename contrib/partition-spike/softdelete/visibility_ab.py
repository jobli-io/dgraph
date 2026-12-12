"""What each kind of caller is shown, with and without the records in the Trash, kept to a file:
run on one engine and schema, then on another over the same data, and compared.

  SPIKE_WHO=<who.json> visibility_ab.py run <out.json> [directive]   # `directive`: also ask with @includeDeleted
  visibility_ab.py compare <a.json> <b.json>

Reads only. Each answer is kept as its rows in the order given, and the time as the median of 7.
"""
import hashlib, json, os, statistics, sys
import dq, pg

def canon(x): return json.dumps(x, sort_keys=True)

NEST = {
 "Company": "id deleted name hasJob { id deleted hasJobAd { id deleted } hasApplication { id deleted } } hasNote(first: 5) { id deleted } hasContact { id deleted } hasJobAggregate { count } createdBy { id }",
 "Contact": "id deleted hasNote(first: 5) { id deleted } hasTask { id } forCompany { id deleted }",
 "Candidate": "id deleted hasApplication { id deleted forJob { id deleted } hasPlacement { id deleted } } hasNote(first: 5) { id } hasAttachment { id deleted } hasApplicationAggregate { count }",
 "Job": "id deleted title forCompany { id deleted name } hasJobAd { id deleted } hasApplication { id deleted } hasJobAdAggregate { count }",
 "JobAd": "id deleted title forJob { id deleted forCompany { id deleted } }",
 "Application": "id deleted forJob { id deleted } hasPlacement { id deleted }",
 "Placement": "id deleted forApplication { id deleted }",
 "Note": "id deleted forResource { __typename ... on Company { id deleted } ... on Job { id deleted } ... on Candidate { id deleted } ... on Contact { id deleted } }",
 "Task": "id deleted",
 "Attachment": "id deleted",
}

def queries(ns):
    qs = []
    for t, body in NEST.items():
        qs.append(("%s: a page, newest first" % t, "{ q: query%s(first: 50, order: {desc: createdAt}) { %s } }" % (t, body)))
        qs.append(("%s: a page in id order" % t, "{ q: query%s(first: 200) { id deleted } }" % t))
        qs.append(("%s: the count" % t, "{ q: aggregate%s { count } }" % t))
        qs.append(("%s: asked for by the flag" % t, "{ q: query%s(filter: {deleted: true}, first: 200) { id deleted } }" % t))
    def some(q): return [r["uid"] for r in dq.q(q, ns)[0]["q"]]
    T = "eq(Recordable.deleted, true)"
    cos = some("{ q(func: type(Company), first: 5) @filter(%s AND has(Company.hasJob)) { uid } }" % T)
    jobs = some("{ var(func: type(Company)) @filter(%s) { j as Company.hasJob @filter(NOT %s) } q(func: uid(j), first: 20) { uid } }" % (T, T))
    cands = some("{ q(func: type(Candidate), first: 5) @filter(%s) { uid } }" % T)
    for c in cos:
        qs.append(("one company in the Trash", '{ q: getCompany(id: "%s") { %s } }' % (c, NEST["Company"])))
    for c in cands[:2]:
        qs.append(("one candidate in the Trash", '{ q: getCandidate(id: "%s") { %s } }' % (c, NEST["Candidate"])))
    qs.append(("live jobs under companies in the Trash", "query($u: [ID!]) { q: queryJob(filter: {id: $u}) { id deleted forCompany { id deleted name } } }", {"u": jobs}))
    qs.append(("companies in the Trash by id", "query($u: [ID!]) { q: queryCompany(filter: {id: $u}) { id deleted hasJob { id deleted } } }", {"u": cos}))
    qs.append(("every record, through the interface", "{ q: queryRecordable(first: 300) { id deleted __typename } }"))
    qs.append(("chat participants", "{ q: queryConversationParticipant(first: 100) { id deleted } }"))
    qs.append(("messages", "{ q: queryMessage(first: 100) { id deleted hasAttachment { id deleted } } }"))
    qs.append(("users", "{ q: queryUser(first: 100) { id deleted } }"))
    qs.append(("groups", "{ q: queryGroup(first: 100) { id deleted hasCompanyAggregate { count } } }"))
    return qs

def callers(who):
    def person(p): return {"who": (p["sub"], p["email"])}
    def let_in(kw):
        r = pg.gql("{ queryCompany(first: 1) { id } }", **kw)
        return not r.get("errors") and bool(r["data"]["queryCompany"])
    def has(x, *perms): return any(p in x["perms"] for p in perms)
    out = [("system client", {})]
    admin = next((p for p in who["people"] if "_ALL" in p["perms"] and let_in(person(p))), None)
    editor = next((p for p in who["people"] if "_ALL" not in p["perms"] and "UPDATE" in p["perms"] and let_in(person(p))), None)
    if admin: out.append(("admin", person(admin)))
    if editor: out.append(("editor", person(editor)))
    if who["norole"]: out.append(("member with no role", person(who["norole"][0])))
    a = next((a for a in who["apps"] if not has(a, "_ALL", "UPDATE", "UPDATE_COMPANY", "_COMPANY", "CREATE", "CREATE_COMPANY")), None)
    if a: out.append(("app that only reads", {"client": a["client"]}))
    return out

def run(out, directive):
    who = json.load(open(os.environ["SPIKE_WHO"]))
    ns = dq.partition()
    res = {}
    qs = queries(ns)
    modes = [("default", False, ""), ("header", True, "")]
    if directive:
        modes += [("directive", False, "@includeDeleted"), ("directive off, header on", True, "@includeDeleted(enabled: false)")]
    for label, kw in callers(who):
        for q in qs:
            name, text, vars_ = q[0], q[1], (q[2] if len(q) > 2 else None)
            for mode, header, d in modes:
                t = text if text.startswith("query") else "query " + text
                if d: t = t.replace("query", "query " + d, 1) if not t.startswith("query(") else t.replace(") {", ") " + d + " {", 1)
                ms, r = [], None
                for _ in range(7):
                    r = pg.gql(t, vars_, deleted=header, **kw); ms.append(r["ms"])
                key = "%s | %s #%d | %s" % (label, name, qs.index(q), mode)
                rows = (r.get("data") or {}).get("q")
                res[key] = {"error": (r.get("errors") or [{}])[0].get("message", "")[:200] if r.get("errors") else "",
                            "rows": rows if isinstance(rows, list) else ([rows] if rows is not None else []),
                            "ms": statistics.median(ms)}
    json.dump(res, open(out, "w"))
    print("kept %d answers in %s" % (len(res), out))

def rekeyed(R):
    """Answers kept before a query's place in the list was part of its name: named by their order for each caller and way of asking."""
    import re
    seen, out = {}, {}
    for k, v in R.items():
        label, name, mode = k.split(" | ")
        name = re.sub(r" (\(\d+\)|#\d+)$", "", name)
        n = seen[(label, mode)] = seen.get((label, mode), -1) + 1
        out["%s | %s #%d | %s" % (label, name, n, mode)] = v
    return out

def compare(a, b):
    A, B = rekeyed(json.load(open(a))), rekeyed(json.load(open(b)))
    same = order = differ = 0
    bad = []
    for k in A:
        if k not in B: continue
        x, y = A[k], B[k]
        if x["error"] != y["error"]:
            differ += 1; bad.append((k, "error: %r against %r" % (x["error"][:90], y["error"][:90]))); continue
        if canon(x["rows"]) == canon(y["rows"]): same += 1; continue
        if sorted(canon(r) for r in x["rows"]) == sorted(canon(r) for r in y["rows"]): order += 1; continue
        differ += 1
        xs, ys = {canon(r) for r in x["rows"]}, {canon(r) for r in y["rows"]}
        bad.append((k, "%d rows against %d; %d only in the first, %d only in the second" % (len(x["rows"]), len(y["rows"]), len(xs - ys), len(ys - xs))))
    print("%d answers in both: %d the same, %d the same rows in another order, %d differ" % (same + order + differ, same, order, differ))
    for k, why in bad[:40]: print("  DIFFERS  %s: %s" % (k, why))
    # the directive against the header, and the directive turned off against the default, within the second
    pairs = [("directive", "header"), ("directive off, header on", "default")]
    for d, base in pairs:
        n = ok = 0
        for k in B:
            if not k.endswith(" | " + d): continue
            kb = k[:-len(d)] + base
            if kb in B:
                n += 1
                if B[k]["error"] == B[kb]["error"] and sorted(canon(r) for r in B[k]["rows"]) == sorted(canon(r) for r in B[kb]["rows"]): ok += 1
                else: print("  DIFFERS  %s against %s" % (k, base))
        if n: print("in the second, '%s' answers as '%s' does: %d of %d" % (d, base, ok, n))
    def total(R, mode): return sum(v["ms"] for k, v in R.items() if k.endswith(" | " + mode) and k in A and k in B)
    for mode in ("default", "header"):
        print("time for all %s answers: %.0f ms against %.0f ms" % (mode, total(A, mode), total(B, mode)))
    slow = sorted(((A[k]["ms"] - B[k]["ms"], k) for k in A if k in B), reverse=True)
    for d, k in slow[:6]: print("  saved %.0f ms (%.0f -> %.0f): %s" % (d, A[k]["ms"], B[k]["ms"], k))
    for d, k in slow[-4:]: print("  cost %.0f ms (%.0f -> %.0f): %s" % (-d, A[k]["ms"], B[k]["ms"], k))
    return differ

if __name__ == "__main__":
    if sys.argv[1] == "run": run(sys.argv[2], len(sys.argv) > 3 and sys.argv[3] == "directive")
    else: sys.exit(1 if compare(sys.argv[2], sys.argv[3]) else 0)
