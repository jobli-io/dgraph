"""Catalogue manifests that exist more than once, made one.

A release of an app is one record, named by its sId (`<app>::<version>`). Before November
2026 publishing Jobli's own manifests again added a record instead of finding the one there,
so `jobli-system::1.0.0` is held by 3 records on prod and 15 on dev, `jobli-agent::1.0.0` by
2 and 3 (read 16 Dec 2026). They hold the same manifest. Plugins point at whichever of them
was newest when their workspace was made.

For every sId held by more than one record whose copies are the same (the manifest read as
data, its app, version and status), one is kept: the one most plugins point at, the oldest
among equals. In every partition the plugins that point at another copy are pointed at the
kept one; then the other copies are removed from their app's list and deleted. The kept one
is the latest if any copy was. A group whose copies differ, or whose spare copies own
photos, is reported and left alone.

As the operator, straight to the alpha: the API cannot delete a manifest, and changing a
plugin's manifest through it would run the installer for a change that changes nothing.

  MIGRATE_ALPHA=http://... [DGRAPH_GROOT_PASSWORD=...] python3 migrate_dev/manifest_duplicates.py report
  ... manifest_duplicates.py apply     # safe to run again
  ... manifest_duplicates.py verify    # reads only; fails if a duplicate is left

Prints sIds, record IDs and counts; never a manifest's text.
"""
import hashlib
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))
sys.path.insert(0, HERE)

from trash_backfill import Alpha  # noqa: E402  (the operator's connection: login per namespace)

TYPE = "IntegrationAppManifest"
SID, VERSION, STATUS, LATEST = "Identifiable.sId", TYPE + ".version", TYPE + ".status", TYPE + ".isLatest"
BODY, FOR_APP, ICON, PREVIEW = TYPE + ".manifest", TYPE + ".forApp", TYPE + ".hasIcon", TYPE + ".hasPreview"
APP_LIST, PLUGIN_EDGE = "IntegrationApp.hasManifest", "Plugin.installedManifest"


def as_data(text):
    """A manifest's text as what it says: the same manifest written with other spacing or
    key order is the same manifest."""
    try:
        return hashlib.sha256(json.dumps(json.loads(text or ""), sort_keys=True).encode()).hexdigest()
    except (TypeError, ValueError):
        return hashlib.sha256((text or "").encode()).hexdigest()


def manifests(a):
    a.login(0)
    rows = a.q("""{ q(func: type(%s)) { uid sid: %s version: %s status: %s latest: %s body: %s
        app: %s { uid } icon: %s { uid } preview: %s { uid } } }""" % (TYPE, SID, VERSION, STATUS, LATEST, BODY, FOR_APP, ICON, PREVIEW)).get("q") or []
    out = []
    for r in rows:
        app = r.get("app")
        app = (app[0] if isinstance(app, list) and app else app) or {}
        out.append({
            "uid": r["uid"], "sid": r.get("sid"), "version": r.get("version"), "status": r.get("status"),
            "latest": bool(r.get("latest")), "data": as_data(r.get("body")), "app": app.get("uid"),
            "photos": bool(r.get("icon") or r.get("preview")),
        })
    return out


def plugin_refs(a, wanted):
    """For each partition, the plugins that point at one of `wanted`: {(name, ns): {plugin uid: manifest uid}}."""
    refs = {}
    # the root namespace as well: a plugin left there would otherwise keep pointing at a copy
    for name, ns in [("(root)", 0)] + list(a.partitions()):
        a.login(ns)
        rows = a.q("{ q(func: type(Plugin)) @filter(has(%s)) { uid m: %s { uid } } }" % (PLUGIN_EDGE, PLUGIN_EDGE)).get("q") or []
        here = {}
        for r in rows:
            m = r.get("m")
            m = (m[0] if isinstance(m, list) and m else m) or {}
            if m.get("uid") in wanted:
                here[r["uid"]] = m["uid"]
        if here:
            refs[(name, ns)] = here
    return refs


def plan(a):
    ms = manifests(a)
    groups = {}
    for m in ms:
        if m["sid"]:
            groups.setdefault(m["sid"], []).append(m)
    dups = {sid: g for sid, g in groups.items() if len(g) > 1}
    wanted = {m["uid"] for g in dups.values() for m in g}
    refs = plugin_refs(a, wanted) if wanted else {}
    count = {}
    for here in refs.values():
        for m in here.values():
            count[m] = count.get(m, 0) + 1
    todo, left = [], []
    for sid, g in sorted(dups.items()):
        same = len({(m["data"], m["app"], m["version"], m["status"]) for m in g}) == 1
        keep = sorted(g, key=lambda m: (-count.get(m["uid"], 0), int(m["uid"], 16)))[0]
        spare = [m for m in g if m["uid"] != keep["uid"]]
        if not same:
            kinds = {}
            for m in g:
                key = (m["data"], m["app"], m["version"], m["status"])
                kinds.setdefault(key, [0, 0])
                kinds[key][0] += 1
                kinds[key][1] += count.get(m["uid"], 0)
            left.append((sid, len(g), "its copies differ: %d different contents (copies/plugins each: %s)" % (
                len(kinds), ", ".join("%d/%d" % (n, c) for n, c in sorted(kinds.values(), reverse=True)))))
            continue
        if any(m["photos"] for m in spare):
            left.append((sid, len(g), "a spare copy owns photos"))
            continue
        todo.append({"sid": sid, "keep": keep, "spare": spare, "latest": any(m["latest"] for m in g)})
    return len(ms), todo, left, refs, count


def show(total, todo, left, count):
    print("manifests %d; sIds held by more than one record: %d" % (total, len(todo) + len(left)))
    for t in todo:
        print("  %s: %d copies, all the same; keep %s (%d plugins); remove %s (plugins to move: %d)%s" % (
            t["sid"], len(t["spare"]) + 1, t["keep"]["uid"], count.get(t["keep"]["uid"], 0),
            ", ".join(m["uid"] for m in t["spare"]), sum(count.get(m["uid"], 0) for m in t["spare"]),
            "; the kept one becomes the latest" if t["latest"] and not t["keep"]["latest"] else ""))
    for sid, n, why in left:
        print("  %s: %d copies, LEFT ALONE: %s" % (sid, n, why))


def run(mode):
    if mode not in ("report", "apply", "verify"):
        raise SystemExit("report, apply or verify")
    a = Alpha()
    total, todo, left, refs, count = plan(a)
    show(total, todo, left, count)
    if mode == "verify":
        if todo or left:
            raise SystemExit("ERROR: duplicates are left")
        print("verify: no sId is held by more than one record")
        return
    if mode == "report":
        print("report, nothing written")
        return
    keep_of = {m["uid"]: t["keep"]["uid"] for t in todo for m in t["spare"]}
    moved = 0
    for (name, ns), here in sorted(refs.items()):
        moves = [(p, m) for p, m in sorted(here.items()) if m in keep_of]
        if not moves:
            continue
        a.login(ns)
        for p, m in moves:
            # one transaction a plugin: the edge is moved only if it still points at the spare copy
            a.upsert("  p as var(func: uid(%s)) @filter(uid_in(%s, %s))" % (p, PLUGIN_EDGE, m), [
                ("gt(len(p), 0)", "delete", "<%s> <%s> <%s> ." % (p, PLUGIN_EDGE, m)),
                ("gt(len(p), 0)", "set", "<%s> <%s> <%s> ." % (p, PLUGIN_EDGE, keep_of[m])),
            ])
            moved += 1
        print("  %s: %d plugin(s) moved to the kept copy" % (name, len(moves)))
    a.login(0)
    removed = 0
    for t in todo:
        keep = t["keep"]["uid"]
        if t["latest"] and not t["keep"]["latest"]:
            a.upsert("  k as var(func: uid(%s)) @filter(type(%s))" % (keep, TYPE), [("gt(len(k), 0)", "set", '<%s> <%s> "true" .' % (keep, LATEST))])
        for m in t["spare"]:
            app = m["app"]
            muts = [("gt(len(s), 0)", "delete", "<%s> * * ." % m["uid"])]
            if app:
                muts.insert(0, ("gt(len(s), 0)", "delete", "<%s> <%s> <%s> ." % (app, APP_LIST, m["uid"])))
            a.upsert("  s as var(func: uid(%s)) @filter(type(%s))" % (m["uid"], TYPE), muts)
            removed += 1
    print("apply: %d plugin(s) moved, %d spare copies removed" % (moved, removed))
    total, todo, left, refs, count = plan(a)
    if todo:
        raise SystemExit("ERROR: duplicates are left after the apply")
    print("after: manifests %d; duplicates left alone: %d" % (total, len(left)))


if __name__ == "__main__":
    run(sys.argv[1] if len(sys.argv) > 1 else "report")
