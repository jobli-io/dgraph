"""What a page load costs on a deployment, read only: the web app's five list documents,
N at once on kept-alive connections (as a browser sends them), as the system client acting
for an active member of the workspace. Prints how long each burst took to be all back, and
the spread. Nobody's ID or email is printed.

  PROBE_API=... PROBE_PROJECT=... python3 migrate_dev/page_bursts.py <workspace> [N=12] [rounds=20] [gap seconds=1]
"""
import concurrent.futures
import http.client
import json
import os
import statistics
import sys
import time
import urllib.parse

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
import probe_dev as D
import proof_real as P

DOCS = [("api/application.ts", "QUERY_APPLICATION_FOR_LIST"), ("api/candidate.ts", "QUERY_CANDIDATE_FOR_LIST"),
        ("api/job.ts", "QUERY_JOB_FOR_LIST"), ("api/company.ts", "QUERY_COMPANY_FOR_LIST"), ("api/contact.ts", "QUERY_CONTACT_FOR_LIST")]


class Conn:
    """One kept-alive connection, as a browser holds."""

    def __init__(self, url):
        u = urllib.parse.urlparse(url)
        self.u = u
        self.c = None

    def post(self, body, headers, timeout=120):
        for attempt in (0, 1):
            try:
                if self.c is None:
                    self.c = (http.client.HTTPSConnection if self.u.scheme == "https" else http.client.HTTPConnection)(self.u.netloc, timeout=timeout)
                t = time.perf_counter()
                self.c.request("POST", self.u.path, json.dumps(body), dict(headers, **{"Content-Type": "application/json"}))
                r = self.c.getresponse()
                raw = r.read()
                ms = (time.perf_counter() - t) * 1000
                try:
                    return json.loads(raw), ms
                except ValueError:
                    return {"errors": [{"message": "HTTP %s" % r.status}]}, ms
            except Exception as e:  # a dropped connection is opened again once
                self.c = None
                if attempt:
                    return {"errors": [{"message": str(e)[:80]}]}, 120000.0


def main():
    ws = sys.argv[1]
    n = int(sys.argv[2]) if len(sys.argv) > 2 else 12
    rounds = int(sys.argv[3]) if len(sys.argv) > 3 else 20
    gap = float(sys.argv[4]) if len(sys.argv) > 4 else 1.0
    tok = D.system_token()
    d, e = D.gql(tok, "{ queryUser(first: 200) { userId email status } }", ws=ws)
    m = next((u["userId"], u["email"]) for u in (d or {}).get("queryUser") or [] if u.get("userId") and u.get("email") and u.get("status") == "ACTIVE")
    h = {"Authorization": "Bearer " + tok, "Jobli-Workspace": ws, "X-User-ID": m[0], "X-User-Email": m[1]}
    docs = [P.app_query(p, name) for p, name in DOCS]
    conns = [Conn(D.API + "/graphql") for _ in range(n)]
    for c in conns:
        c.post({"query": "{ __typename }"}, h)
    took, failed = [], 0
    for _ in range(rounds):
        time.sleep(gap)
        t = time.perf_counter()
        with concurrent.futures.ThreadPoolExecutor(n) as pool:
            rs = list(pool.map(lambda i: conns[i].post({"query": docs[i % len(docs)], "variables": {"first": 20, "offset": 0}}, h), range(n)))
        took.append((time.perf_counter() - t) * 1000)
        failed += sum(1 for r, _ in rs if r.get("data") is None)
    xs = sorted(took)
    print("%s %s: %d bursts of %d: fastest %.0f, median %.0f, 90th %.0f, slowest %.0f ms; queries with no data: %d" % (
        time.strftime("%H:%M:%S"), ws, len(xs), n, xs[0], statistics.median(xs), xs[int(len(xs) * 0.9) - 1], xs[-1], failed))
    print("each (ms): " + " ".join("%.0f" % x for x in took))


if __name__ == "__main__":
    main()
