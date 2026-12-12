#!/usr/bin/env python3
"""The list page's sort alone, as DQL in the workspace's partition on the running playground:
one, two and three order keys over every Job, pages 1 and 20, and the real job and candidate
list DQL kept by profile_pages (profile-pf/*.dql). Median of 15 after 3 warm-ups.

  python3 sort_micro.py
"""
import os
import re
import statistics
import sys

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "softdelete"))
import dq  # noqa: E402
from spikelib import ROOT  # noqa: E402

KEYS = ["orderdesc: Recordable.updatedAt", "orderdesc: Recordable.createdAt", "orderasc: Job.xId"]


def timed(query, ns):
    for _ in range(3):
        dq.q(query, ns)
    return statistics.median(dq.q(query, ns)[1] for _ in range(15))


def main():
    ns = dq.partition()
    rows = []
    for k in (1, 2, 3):
        for page in (1, 20):
            q = "{ R as var(func: type(Job), %s, first: 25, offset: %d) q(func: uid(R)) { uid } }" % (
                ", ".join(KEYS[:k]), (page - 1) * 25)
            rows.append(("jobs, %d key%s, page %d" % (k, "s" if k > 1 else "", page), q))
    for name in ("QUERY_JOB_FOR_LIST", "QUERY_CANDIDATE_FOR_LIST"):
        path = os.path.join(ROOT, "run", "profile-pf", name + ".dql")
        if os.path.exists(path):
            rows.append((name + " (list part)", open(path).read().replace(" @template", "").split("\nquery {")[0]))
    for label, q in rows:
        print("  %-40s %7.1f ms" % (label, timed(q, ns)), flush=True)


if __name__ == "__main__":
    main()
