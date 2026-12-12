"""page_bursts.py with the variables the web app really sends (useCollectionQuery): the stable
three-key order and its filter, once with the app's own `deleted: false` and once without.
Read only. Nobody's ID or email is printed.

  PROBE_API=... PROBE_PROJECT=... python3 migrate_dev/page_bursts_app.py <workspace> [N=12] [rounds=20] [gap=1]
"""
import concurrent.futures, os, statistics, sys, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
import page_bursts as B
import probe_dev as D
import proof_real as P

ORDER = {"desc": "updatedAt", "then": {"desc": "createdAt", "then": {"asc": "xId"}}}
WAYS = {"app as released (deleted: false)": {"and": [{"and": [{"deleted": False}]}]},
        "without the client filter": {"and": [{"and": []}]}}

def main():
    ws = sys.argv[1]
    n = int(sys.argv[2]) if len(sys.argv) > 2 else 12
    rounds = int(sys.argv[3]) if len(sys.argv) > 3 else 20
    gap = float(sys.argv[4]) if len(sys.argv) > 4 else 1.0
    tok = D.system_token()
    d, e = D.gql(tok, "{ queryUser(first: 200) { userId email status } }", ws=ws)
    m = next((u["userId"], u["email"]) for u in (d or {}).get("queryUser") or [] if u and u.get("userId") and u.get("email") and u.get("status") == "ACTIVE")
    h = {"Authorization": "Bearer " + tok, "Jobli-Workspace": ws, "X-User-ID": m[0], "X-User-Email": m[1]}
    docs = [P.app_query(p, name) for p, name in B.DOCS]
    conns = [B.Conn(D.API + "/graphql") for _ in range(n)]
    for c in conns:
        c.post({"query": "{ __typename }"}, h)
    took = {k: [] for k in WAYS}
    failed = {k: 0 for k in WAYS}
    for _ in range(rounds):
        for k, f in WAYS.items():
            time.sleep(gap)
            v = {"first": 25, "offset": 0, "filter": f, "order": ORDER}
            t = time.perf_counter()
            with concurrent.futures.ThreadPoolExecutor(n) as pool:
                rs = list(pool.map(lambda i: conns[i].post({"query": docs[i % len(docs)], "variables": v}, h), range(n)))
            took[k].append((time.perf_counter() - t) * 1000)
            failed[k] += sum(1 for r, _ in rs if r.get("data") is None)
    for k, xs in took.items():
        xs = sorted(xs)
        print("%s %s, %s: %d bursts of %d: fastest %.0f, median %.0f, 90th %.0f, slowest %.0f ms; queries with no data: %d" % (
            time.strftime("%H:%M:%S"), ws, k, len(xs), n, xs[0], statistics.median(xs), xs[int(len(xs) * 0.9) - 1], xs[-1], failed[k]))

if __name__ == "__main__":
    main()
