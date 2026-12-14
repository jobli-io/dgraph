"""The list pages' guard filters (the web app's useCollectionQuery: placements whose
application has a job with a company, applications with a job and a live candidate and no
draft status, jobs with a title and a named class or none), as a member of the playground's
workspace, against the running playground (web_stack.py up). For each page: the rows and
count it answers, a hash of the whole answer, and the median / slowest time of 10. Written
to a JSON file named by the first argument, so two engines' answers can be compared.

  python3 guard_filters_ab.py <label>            # e.g. before / after
  python3 guard_filters_ab.py --compare a b      # same answers? and the times side by side

Nobody's ID or email is printed.
"""
import hashlib
import json
import os
import statistics
import sys

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "softdelete"))
import pg  # noqa: E402
import proof_real as P  # noqa: E402
from spikelib import ROOT  # noqa: E402

ORDER = {"desc": "updatedAt", "then": {"desc": "createdAt", "then": {"asc": "xId"}}}
GUARDS = {
    "placement": ("api/placement.ts", "QUERY_PLACEMENT_FOR_LIST",
                  [{"forApplication": {"and": [{"has": "forJob"}, {"forJob": {"has": "forCompany"}}]}}]),
    "application": ("api/application.ts", "QUERY_APPLICATION_FOR_LIST",
                    [{"has": ["forJob", "hasCandidate"]}, {"hasCandidate": {"deleted": False}},
                     {"hasStatus": {"not": {"name": {"alloftext": "Draft"}}}}]),
    "job": ("api/job.ts", "QUERY_JOB_FOR_LIST",
            [{"has": ["title"]}, {"or": [{"not": {"has": "class"}}, {"class": {"has": "name"}}]}]),
}


def out(label):
    return os.path.join(ROOT, "run", "guard-filters-%s.json" % label)


def run(label):
    users = (pg.gql("{ queryUser(first: 500) { userId email status } }").get("data") or {}).get("queryUser") or []
    who = next((u["userId"], u["email"]) for u in users
               if u and u.get("userId") and u.get("email") and u.get("status") == "ACTIVE")
    res = {}
    for page, (path, name, guard) in GUARDS.items():
        # the client's own fields (`imageSmall @client`): Apollo leaves them out of the request
        q = "\n".join(l for l in P.app_query(path, name).splitlines() if "@client" not in l)
        for variant, extra in (("guarded", guard), ("unguarded", [])):
            v = {"offset": 0, "first": 50, "order": ORDER,
                 "filter": {"and": [{"and": [{"deleted": False}] + extra}]}}
            r = pg.gql(q, v, who=who)
            if r.get("data") is None:
                print("  %-12s %-9s ERROR %s" % (page, variant, json.dumps(r.get("errors"))[:200]), flush=True)
                continue
            pg.gql(q, v, who=who)
            ms = [pg.gql(q, v, who=who)["ms"] for _ in range(10)]
            count = ((r["data"].get("count") or {}).get("count"))
            row = {"rows": len(r["data"].get("data") or []), "count": count,
                   "sha": hashlib.sha256(P.answer(r).encode()).hexdigest()[:16],
                   "p50": statistics.median(ms), "max": max(ms)}
            res["%s/%s" % (page, variant)] = row
            print("  %-12s %-9s rows %3d  count %6s  %7.0f ms (slowest %.0f)  %s" % (
                page, variant, row["rows"], count, row["p50"], row["max"], row["sha"]), flush=True)
    with open(out(label), "w") as f:
        json.dump(res, f, indent=1)
    print("written %s" % out(label))


def compare(a, b):
    A, B = json.load(open(out(a))), json.load(open(out(b)))
    print("%-24s %-6s %9s %9s  %s" % ("", "same", a, b, "count"))
    for k in sorted(set(A) | set(B)):
        x, y = A.get(k), B.get(k)
        if not x or not y:
            print("%-24s missing in %s" % (k, a if not x else b))
            continue
        print("%-24s %-6s %7.0f ms %7.0f ms  %s / %s" % (k, x["sha"] == y["sha"], x["p50"], y["p50"], x["count"], y["count"]))


if __name__ == "__main__":
    if sys.argv[1] == "--compare":
        compare(sys.argv[2], sys.argv[3])
    else:
        run(sys.argv[1])
