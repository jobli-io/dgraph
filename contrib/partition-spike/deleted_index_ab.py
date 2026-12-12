#!/usr/bin/env python3
"""Page-load bursts of the five list queries' DQL (as the engine compiled them, kept by
profile_pages in profile-pf/*.dql), sent straight to the alpha in the workspace's partition:
  as written  every soft-delete check an eq() on Recordable.deleted, read record by record
  index       the same checks answered from the index: uid(DEL) / NOT uid(DEL), with
              DEL as var(func: eq(Recordable.deleted, true)) at the root of each block
The two alternate burst by burst. A measure of what an engine change could give, not a design.
  python3 deleted_index_ab.py [bursts per variant=40] [burst size=12]
"""
import concurrent.futures, os, re, statistics, sys, time
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "softdelete"))
import dq
from spikelib import ROOT
N = int(sys.argv[1]) if len(sys.argv) > 1 else 40
SIZE = int(sys.argv[2]) if len(sys.argv) > 2 else 12
NAMES = ["QUERY_APPLICATION_FOR_LIST", "QUERY_CANDIDATE_FOR_LIST", "QUERY_JOB_FOR_LIST", "QUERY_COMPANY_FOR_LIST", "QUERY_CONTACT_FOR_LIST"]

def blocks(name):
    text = open(os.path.join(ROOT, "run", "profile-pf", name + ".dql")).read().replace(" @template", "")
    return ["query {" + b if i else b for i, b in enumerate(text.split("\nquery {"))]

def indexed(block):
    b = block.replace("eq(Recordable.deleted, true)", "uid(DEL)")
    b = b.replace("eq(Recordable.deleted, false)", "NOT uid(DEL)")
    return b.replace("query {", "query {\n  DEL as var(func: eq(Recordable.deleted, true))", 1)

def main():
    ns = dq.partition()
    written = [blocks(n) for n in NAMES]
    index = [[indexed(b) for b in bs] for bs in written]
    # same answers?
    for n, a, b in zip(NAMES, written, index):
        ra = [dq.q(x, ns)[0] for x in a]; rb = [dq.q(x, ns)[0] for x in b]
        print("%-28s same answer: %s" % (n, ra == rb))
    def burst(variant):
        def one(i):
            for blk in variant[i % len(variant)]:
                dq.q(blk, ns)
        t = time.perf_counter()
        with concurrent.futures.ThreadPoolExecutor(SIZE) as pool:
            list(pool.map(one, range(SIZE)))
        return (time.perf_counter() - t) * 1000
    for _ in range(3):
        burst(written); burst(index)
    took = {"as written": [], "index": []}
    for _ in range(N):
        took["as written"].append(burst(written))
        took["index"].append(burst(index))
    for k, v in took.items():
        v = sorted(v)
        print("%-11s bursts of %d: median %6.0f ms, 90th %6.0f ms" % (k, SIZE, statistics.median(v), v[int(len(v) * 0.9) - 1]))

main()
