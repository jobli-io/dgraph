#!/usr/bin/env python3
"""Where the engine spends a page load: the web app's own queries, as a member of a
workspace, against the running playground (web_stack.py up), with the alpha's CPU and
allocation profiles taken while they run.

  1. one at a time   each query of proof_real.suite plus the contact list, median and p95
  2. page loads      bursts of N list queries at once (as a browser sends a page), for
                     the profile's length, while the alpha is profiled
  3. the profiles    cpu.pb.gz, allocs before and after, kept in .spike-cache/run/profile-<name>/
                     read them with profile_buckets.sh

Nobody's ID or email is printed.

  python3 profile_pages.py [name=pf] [burst N=12] [profile seconds=30]
"""
import concurrent.futures
import hashlib
import json
import os
import statistics
import sys
import threading
import time
import urllib.request

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "softdelete"))
import pg  # noqa: E402
import proof_real as P  # noqa: E402
from spikelib import ROOT  # noqa: E402

ALPHA = "http://localhost:8780"
NAME = sys.argv[1] if len(sys.argv) > 1 else "pf"
BURST = int(sys.argv[2]) if len(sys.argv) > 2 else 12
SECONDS = int(sys.argv[3]) if len(sys.argv) > 3 else 30
OUT = os.path.join(ROOT, "run", "profile-" + NAME)
LISTS = [("api/application.ts", "QUERY_APPLICATION_FOR_LIST"), ("api/candidate.ts", "QUERY_CANDIDATE_FOR_LIST"),
         ("api/job.ts", "QUERY_JOB_FOR_LIST"), ("api/company.ts", "QUERY_COMPANY_FOR_LIST"),
         ("api/contact.ts", "QUERY_CONTACT_FOR_LIST")]


def fetch(path, dest, timeout=120):
    with urllib.request.urlopen(ALPHA + path, timeout=timeout) as r, open(dest, "wb") as f:
        f.write(r.read())


def main():
    os.makedirs(OUT, exist_ok=True)
    # dev's data holds statuses the schema no longer lists: take the rows that came back
    users = (pg.gql("{ queryUser(first: 500) { userId email status } }").get("data") or {}).get("queryUser") or []
    who = next((u["userId"], u["email"]) for u in users
               if u and u.get("userId") and u.get("email") and u.get("status") == "ACTIVE")
    cand = pg.data("{ queryCandidate(first: 1, filter: {has: email}) { id email lastName } }", who=who)["queryCandidate"][0]
    params = {"ws_id": pg.WS, "candidate_id": cand["id"], "candidate_email": cand["email"],
              "term": "".join(ch for ch in (cand.get("lastName") or "").lower() if ch.isalpha())[:4] or "smith"}
    live = {"and": [{"and": [{"deleted": False}]}]}
    order = {"desc": "updatedAt", "then": {"desc": "createdAt", "then": {"asc": "xId"}}}
    suite = P.suite(params) + [("Contact list, page 1, with count", P.app_query("api/contact.ts", "QUERY_CONTACT_FOR_LIST"),
                                {"offset": 0, "first": P.PAGE, "filter": live, "order": order})]

    print("1. one at a time, as a member of %s (median / p95 ms, rows)" % pg.WS, flush=True)
    single = {}
    for label, q, v in suite:
        r = pg.gql(q, v, who=who)
        if r.get("data") is None:
            print("  %-42s ERROR %s" % (label, json.dumps(r.get("errors"))[:200]), flush=True)
            continue
        for _ in range(2):
            pg.gql(q, v, who=who)
        ms = [pg.gql(q, v, who=who)["ms"] for _ in range(12)]
        single[label] = {"p50": statistics.median(ms), "p95": max(ms), "rows": P.rows_in(r["data"]),
                         "sha": hashlib.sha256(P.answer(r).encode()).hexdigest()}
        print("  %-42s %7.0f  %7.0f   rows %d" % (label, single[label]["p50"], single[label]["p95"], single[label]["rows"]), flush=True)

    docs = [P.app_query(p, n) for p, n in LISTS]
    lists_vars = {"first": P.PAGE, "offset": 0, "filter": live, "order": order}
    stop = threading.Event()
    bursts = []

    def page_loads():
        with concurrent.futures.ThreadPoolExecutor(BURST) as pool:
            while not stop.is_set():
                t = time.perf_counter()
                rs = list(pool.map(lambda i: pg.gql(docs[i % len(docs)], lists_vars, who=who), range(BURST)))
                bursts.append(((time.perf_counter() - t) * 1000, sum(1 for r in rs if r.get("data") is None)))

    print("\n2. page loads: bursts of %d list queries, profiled for %d s" % (BURST, SECONDS), flush=True)
    fetch("/debug/pprof/allocs", os.path.join(OUT, "allocs-before.pb.gz"))
    loader = threading.Thread(target=page_loads)
    loader.start()
    time.sleep(2)
    fetch("/debug/pprof/profile?seconds=%d" % SECONDS, os.path.join(OUT, "cpu.pb.gz"), timeout=SECONDS + 60)
    fetch("/debug/pprof/allocs", os.path.join(OUT, "allocs-after.pb.gz"))
    stop.set()
    loader.join()
    took = sorted(b[0] for b in bursts)
    print("  %d bursts: median %.0f ms, 90th %.0f ms, slowest %.0f ms; queries with no data: %d" % (
        len(took), statistics.median(took), took[int(len(took) * 0.9) - 1] if len(took) > 1 else took[0], took[-1],
        sum(b[1] for b in bursts)), flush=True)
    print("  queries per second: %.1f" % (len(bursts) * BURST / sum(b[0] / 1000 for b in bursts)), flush=True)
    with open(os.path.join(OUT, "timings.json"), "w") as f:
        json.dump({"single": single, "bursts": bursts, "burst": BURST}, f, indent=1)
    print("\nprofiles in %s" % OUT, flush=True)


if __name__ == "__main__":
    main()
