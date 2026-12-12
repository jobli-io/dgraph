#!/usr/bin/env python3
"""The web app's list filter with and without its own `deleted: false` (useCollectionQuery),
on the running playground, as a member through the stand-in gateway. The engine leaves
soft-deleted records out itself (@softDelete on Recordable), so the answers must be the same.

  1. answers   each list's first page and count, both ways: equal?
  2. bursts    12 list queries at once, the two ways alternating burst by burst
  3. missing   records of each listed type with no `deleted` value at all: the client's
               eq(deleted, false) leaves them out, the engine's rule does not

  python3 client_filter_ab.py [bursts per way=40]
"""
import concurrent.futures
import os
import statistics
import sys
import time

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "softdelete"))
import dq  # noqa: E402
import pg  # noqa: E402
import proof_real as P  # noqa: E402

N = int(sys.argv[1]) if len(sys.argv) > 1 else 40
LISTS = [("api/application.ts", "QUERY_APPLICATION_FOR_LIST"), ("api/candidate.ts", "QUERY_CANDIDATE_FOR_LIST"),
         ("api/job.ts", "QUERY_JOB_FOR_LIST"), ("api/company.ts", "QUERY_COMPANY_FOR_LIST"),
         ("api/contact.ts", "QUERY_CONTACT_FOR_LIST")]
ORDER = {"desc": "updatedAt", "then": {"desc": "createdAt", "then": {"asc": "xId"}}}
WAYS = {"with deleted: false": {"and": [{"and": [{"deleted": False}]}]},
        "without": {"and": [{"and": []}]}}


def main():
    users = (pg.gql("{ queryUser(first: 500) { userId email status } }").get("data") or {}).get("queryUser") or []
    who = next((u["userId"], u["email"]) for u in users
               if u and u.get("userId") and u.get("email") and u.get("status") == "ACTIVE")
    docs = [(name, P.app_query(path, name)) for path, name in LISTS]

    print("1. answers, both ways")
    for name, doc in docs:
        got = [P.answer(pg.gql(doc, {"offset": 0, "first": 25, "filter": f, "order": ORDER}, who=who))
               for f in WAYS.values()]
        print("  %-28s same: %s" % (name, got[0] == got[1]), flush=True)

    def burst(f):
        t = time.perf_counter()
        with concurrent.futures.ThreadPoolExecutor(12) as pool:
            list(pool.map(lambda i: pg.gql(docs[i % len(docs)][1],
                                           {"offset": 0, "first": 25, "filter": f, "order": ORDER}, who=who), range(12)))
        return (time.perf_counter() - t) * 1000

    for f in WAYS.values():
        for _ in range(3):
            burst(f)
    took = {k: [] for k in WAYS}
    for _ in range(N):
        for k, f in WAYS.items():
            took[k].append(burst(f))
    print("\n2. bursts of 12 list queries")
    for k, v in took.items():
        v = sorted(v)
        print("  %-20s median %5.0f ms, 90th %5.0f ms" % (k, statistics.median(v), v[int(len(v) * 0.9) - 1]))

    print("\n3. records with no `deleted` value")
    ns = dq.partition()
    for t in ["Candidate", "Job", "Application", "Company", "Contact", "Placement", "JobAd", "Group", "User",
              "EmailOutbound", "Tag"]:
        d, _ = dq.q("{ q(func: type(%s)) @filter(NOT has(Recordable.deleted)) { count(uid) } }" % t, ns)
        print("  %-14s %d" % (t, d["q"][0]["count"]))


main()
