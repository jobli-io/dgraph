#!/usr/bin/env python3
"""Answers and timings of multi-key sorts on the running playground, kept per arm so two
engines can be compared answer by answer (the multi-key sort count fix, worker/sort.go).

  python3 sort_check.py run <arm>        # writes .spike-cache/run/sort-check-<arm>.json
  python3 sort_check.py compare <a> <b>  # every answer equal? and the timings side by side
"""
import json
import os
import statistics
import sys

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "softdelete"))
import dq  # noqa: E402
from spikelib import ROOT  # noqa: E402

TYPES = ["Job", "Candidate", "Company", "Contact", "Application"]
ORDERS = {
    "3 keys": "orderdesc: Recordable.updatedAt, orderdesc: Recordable.createdAt, orderasc: %s.xId",
    "2 keys": "orderdesc: Recordable.updatedAt, orderdesc: Recordable.createdAt",
    "2 keys asc": "orderasc: Recordable.updatedAt, orderdesc: Recordable.createdAt",
    "createdAt first": "orderdesc: Recordable.createdAt, orderasc: Recordable.updatedAt",
}


def queries(ns):
    out = []
    for t in TYPES:
        total = dq.q("{ q(func: type(%s)) { count(uid) } }" % t, ns)[0]["q"][0]["count"]
        pages = [(25, 0), (25, 25), (25, 475), (1000, 0), (25, max(0, total - 30)), (25, max(0, total - 10)),
                 (300, max(0, total - 250))]
        for oname, order in ORDERS.items():
            o = order % t if "%s" in order else order
            for first, offset in pages:
                out.append(("%s %s first %d offset %d" % (t, oname, first, offset),
                            "{ q(func: type(%s), %s, first: %d, offset: %d) { uid } }" % (t, o, first, offset)))
    # several lists in one sort (the UID matrix of a child): each group's records, sorted
    for t in ["Job", "Candidate", "Company", "Contact"]:
        out.append(("groups' %s, 3 keys, first 5 offset 2" % t,
                    "{ q(func: type(Group)) { uid r: ~Groupable.inGroup @filter(type(%s)) "
                    "(orderdesc: Recordable.updatedAt, orderdesc: Recordable.createdAt, orderasc: %s.xId, first: 5, offset: 2) { uid } } }" % (t, t)))
    return out


def run(arm):
    ns = dq.partition()
    res = {}
    for label, q in queries(ns):
        try:
            for _ in range(2):
                dq.q(q, ns)
            ms, d = [], None
            for _ in range(7):
                d, m = dq.q(q, ns)
                ms.append(m)
            res[label] = {"ms": statistics.median(ms), "answer": d}
        except RuntimeError as e:
            res[label] = {"error": str(e)[:200]}
    path = os.path.join(ROOT, "run", "sort-check-%s.json" % arm)
    json.dump(res, open(path, "w"))
    print("%d queries, %d errors -> %s" % (len(res), sum(1 for v in res.values() if "error" in v), path))


def compare(a, b):
    A = json.load(open(os.path.join(ROOT, "run", "sort-check-%s.json" % a)))
    B = json.load(open(os.path.join(ROOT, "run", "sort-check-%s.json" % b)))
    differ = [k for k in A if A[k].get("answer") != B.get(k, {}).get("answer") or ("error" in A[k]) != ("error" in B.get(k, {}))]
    print("%d queries, %d answers differ, %d errored in both" % (len(A), len(differ), sum(1 for k in A if "error" in A[k] and "error" in B.get(k, {}))))
    for k in differ[:10]:
        print("  DIFFERS:", k)
    print("\n%-56s %9s %9s %6s" % ("query", a, b, "x"))
    for k in A:
        if "ms" in A[k] and "ms" in B.get(k, {}):
            print("%-56s %7.1f ms %7.1f ms %5.1fx" % (k, A[k]["ms"], B[k]["ms"], A[k]["ms"] / max(B[k]["ms"], 0.01)))


if __name__ == "__main__":
    {"run": lambda: run(sys.argv[2]), "compare": lambda: compare(sys.argv[2], sys.argv[3])}[sys.argv[1]]()
