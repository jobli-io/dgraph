"""The jobs page's class guard, `class: {has: name}`, under each lookup (the engine's own
choice, REVERSE and FORWARD by the _metadata hint), as a member of the playground's
workspace: the count each gives and the IDs one gives that another does not, written to
.spike-cache/run/guard-lookup-<label>.json.

  python3 guard_lookup_probe.py <label>
"""
import json
import os
import sys

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "softdelete"))
import pg  # noqa: E402
from spikelib import ROOT  # noqa: E402

Q = """query($f: JobFilter) { queryJob(filter: $f, first: 100000) { id } aggregateJob(filter: $f) { count } }"""


def guard(lookup):
    inner = {"has": "name"}
    if lookup:
        inner = {"has": "name", "_metadata": {"lookup": lookup}}
    return {"and": [{"and": [{"deleted": False}, {"has": ["title"]},
                             {"or": [{"not": {"has": "class"}}, {"class": inner}]}]}]}


def main():
    label = sys.argv[1]
    users = (pg.gql("{ queryUser(first: 500) { userId email status } }").get("data") or {}).get("queryUser") or []
    who = next((u["userId"], u["email"]) for u in users
               if u and u.get("userId") and u.get("email") and u.get("status") == "ACTIVE")
    ids = {}
    for lookup in ("", "REVERSE", "FORWARD"):
        r = pg.gql(Q, {"f": guard(lookup)}, who=who)
        if r.get("data") is None:
            print("  %-8s ERROR %s" % (lookup or "engine", json.dumps(r.get("errors"))[:200]))
            continue
        got = [x["id"] for x in r["data"]["queryJob"]]
        ids[lookup or "engine"] = got
        print("  %-8s rows %6d  count %6d  %5.0f ms" % (lookup or "engine", len(got), r["data"]["aggregateJob"]["count"], r["ms"]))
    with open(os.path.join(ROOT, "run", "guard-lookup-%s.json" % label), "w") as f:
        json.dump(ids, f)


if __name__ == "__main__":
    main()
