"""Other workspaces' records, taken out of the partitions that were given them.

Until 5 Dec 2026 the migration's split followed a control-plane record's edges (web_migrate.py,
assign). An app lists everything it ever made or changed, in every workspace, so the workspace
that owns the apps was given every such record that names no workspace itself: addresses, audit
records, messages. Dev was migrated that way on 1 Dec 2026. The records are also where they
belong; these are copies, and a workspace admin of the owning workspace can read some of them
(design 12.50). Applied to dev on 5 Dec 2026: 83,789 records out of 165 partitions, 83,476 of
them out of `jobli`.

  build  EXPORT_DIR OUT_DIR   from the export the migration took: the walk as it was and as it
                              is now, and for each workspace what it holds under the first and
                              not under the second. Reads only. Writes OUT_DIR/<namespace
                              name>.rdf (the triples to delete, by subject and predicate, as
                              the export has them) and OUT_DIR/summary.json.
  apply  OUT_DIR              deletes them, each workspace's in its own partition of
                              MIGRATE_ALPHA. DRY_RUN=1 only counts what is there. Where ACL is
                              on, DGRAPH_GROOT_PASSWORD logs in to each partition; without it
                              the partition is named by header (an alpha in migrate mode).

Nothing is deleted from the root namespace, and nothing a workspace keeps under the walk as it
is now. Every record removed is in the export, as it was.
"""
import collections
import glob
import json
import os
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))

GENERIC = {b"WorkspaceMember", b"Recordable", b"Identifiable", b"Ownable", b"Manageable", b"CommonWorkspaceMember",
           b"Groupable", b"ClientDataOwner", b"AttachmentOwner", b"NoteOwner", b"TaskOwner", b"Automatable", b"Links",
           b"Tagable", b"PhotoOwner", b"Asynchronousable", b"TokenUsageOwner", b"IAMResource", b"Subscribable"}


def build(export_dir, out_dir):
    import proof_real as P
    import web_migrate as M
    files = sorted(glob.glob(os.path.join(export_dir, "**", "*.rdf.gz"), recursive=True))
    if not files:
        raise SystemExit("no .rdf.gz in %s" % export_dir)
    began = time.time()
    out_edges, owner, groups, workspaces, names, control, types = {}, {}, {}, set(), {}, set(), {}
    for line in M.root_lines(files):
        m = P.EDGE.match(line)
        if m:
            s, o = int(m.group(1), 16), int(m.group(3), 16)
            out_edges.setdefault(s, []).append(o)
            if m.group(2).endswith(b"inWorkspace"):
                owner[s] = o
            elif m.group(2) == b"Groupable.inGroup":
                groups.setdefault(s, []).append(o)
            continue
        m = P.TYPE.match(line)
        if m:
            u = int(m.group(1), 16)
            types.setdefault(u, []).append(m.group(2))
            if m.group(2) == b"Workspace":
                workspaces.add(u)
            elif m.group(2) in M.CONTROL:
                control.add(u)
            continue
        m = M.WS_NAME.match(line)
        if m:
            names[int(m.group(1), 16)] = json.loads(b'"' + m.group(2) + b'"')
    print("read the export: %d workspaces, %d control-plane records (%.0f s)" % (len(workspaces), len(control), time.time() - began),
          flush=True)

    seeds = {w: {w} for w in workspaces}
    for x, w in owner.items():
        if w in seeds and x not in workspaces:
            seeds[w].add(x)
    for x, gs in groups.items():
        if x in owner or x in workspaces:
            continue
        for g in gs:
            if owner.get(g) in seeds:
                seeds[owner[g]].add(x)

    def belongs(x, ws):
        if x in workspaces:
            return x == ws
        if x in owner:
            return owner[x] == ws
        said = [owner[g] == ws for g in groups.get(x, ()) if g in owner]
        return any(said) if said else None

    def walk(ws, as_it_was):
        """What the workspace keeps and what it copies as a leaf: as the split was on 1 Dec
        (through a control-plane record's edges), or as it is now (it ends there)."""
        keep, refs = set(seeds[ws]), set()
        frontier = list(keep)
        while frontier:
            nxt = []
            for x in frontier:
                through_control = x in control
                if through_control and not as_it_was:
                    continue
                for o in out_edges.get(x, ()):
                    if o in keep or o in refs:
                        continue
                    mine = belongs(o, ws)
                    if mine is False:
                        if not (through_control or o in groups or o in workspaces):
                            refs.add(o)
                    else:
                        keep.add(o)
                        nxt.append(o)
            frontier = nxt
        return keep, refs

    def kind(u):
        t = sorted(x.decode() for x in types.get(u, []) if x not in GENERIC)
        return t[0] if t else "(no type of its own)"

    gone_of, stays_of, summary = {}, {}, {}
    for ws in sorted(workspaces):
        k0, r0 = walk(ws, True)
        k1, r1 = walk(ws, False)
        stays = k1 | r1
        gone = ((k0 | r0) - stays) - control          # the control plane's copies were taken out by the load
        if not gone:
            continue
        # what stays and has edges in the partition: what the workspace keeps. A leaf copy
        # is written with no edges out of it (web_migrate.py, stage_split).
        gone_of[ws], stays_of[ws] = gone, k1 - control
        summary[names.get(ws) or "%x" % ws] = {
            "records it was given": len(k0 - control), "of them not its own": len((k0 - k1) - control),
            "leaf copies it was given": len(r0), "of them not needed": len(r0 - stays),
            "to remove": len(gone), "kinds": dict(collections.Counter(kind(u) for u in gone).most_common(12))}
    del seeds

    # Second pass: every predicate each of those records has in the export (a delete by
    # `* *` only removes what the record's types declare, and many of these have no type),
    # and any edge from a record the workspace keeps to one that goes: there should be none.
    preds = {ws: collections.defaultdict(set) for ws in gone_of}
    where_gone = collections.defaultdict(list)
    for ws, gone in gone_of.items():
        for u in gone:
            where_gone[u].append(ws)
    dangling = collections.Counter()
    for line in M.root_lines(files):
        m = P.SUBJ.match(line)
        if not m or m.group(2).startswith(b"dgraph.graphql"):
            continue
        s = int(m.group(1), 16)
        for ws in where_gone.get(s, ()):
            preds[ws][s].add(m.group(2))
        e = P.EDGE.match(line)
        if e:
            o = int(e.group(3), 16)
            for ws in where_gone.get(o, ()):
                if s in stays_of[ws]:
                    dangling[(names.get(ws), e.group(2).decode())] += 1
    os.makedirs(out_dir, exist_ok=True)
    for ws, by in preds.items():
        name = names.get(ws) or "%x" % ws
        with open(os.path.join(out_dir, "%s.rdf" % name), "wb") as f:
            for u in sorted(by):
                for p in sorted(by[u]):
                    f.write(b"<0x%x> <%s> * .\n" % (u, p))
        with open(os.path.join(out_dir, "%s.uids" % name), "w") as f:
            f.write("\n".join("0x%x" % u for u in sorted(gone_of[ws])))
        summary[name]["triples patterns"] = sum(len(v) for v in by.values())
    total = {"workspaces": len(summary), "records to remove": sum(v["to remove"] for v in summary.values()),
             "edges from a record a workspace keeps to one that goes": dict(("%s %s" % k, n) for k, n in dangling.most_common(10)),
             "seconds": round(time.time() - began)}
    json.dump({"total": total, "workspaces": summary}, open(os.path.join(out_dir, "summary.json"), "w"), indent=1)
    print(json.dumps(total))
    for name, v in sorted(summary.items(), key=lambda kv: -kv[1]["to remove"])[:8]:
        print("  %-16s to remove %6d (not its own %d of %d, leaf copies not needed %d of %d) %s" % (
            name, v["to remove"], v["of them not its own"], v["records it was given"], v["of them not needed"],
            v["leaf copies it was given"], list(v["kinds"].items())[:5]))
    return total


def _login(c, ns):
    """groot's token for a namespace; the password goes as a variable, never in the query's text."""
    c.acl = None
    r = c.post("/admin", json.dumps({
        "query": "mutation($p: String!, $n: Int!) { login(userId: \"groot\", password: $p, namespace: $n) { response { accessJWT } } }",
        "variables": {"p": os.environ["DGRAPH_GROOT_PASSWORD"], "n": ns}}))
    c.acl = (((r.get("data") or {}).get("login") or {}).get("response") or {}).get("accessJWT")
    if not c.acl:
        raise SystemExit("could not log in as groot to namespace %d: %s" % (ns, json.dumps(r.get("errors"))[:200]))


def _present(c, ns, uids):
    """How many of these records the partition holds anything of."""
    n = 0
    for i in range(0, len(uids), 2000):
        r = c.dql("{ q(func: uid(%s)) @filter(has(dgraph.type) OR has(Recordable.createdAt) OR has(Identifiable.sId)) { count(uid) } }"
                  % ",".join(uids[i:i + 2000]), ns=ns)
        if r.get("errors"):
            raise SystemExit("count failed: %s" % json.dumps(r["errors"])[:300])
        n += ((r.get("data") or {}).get("q") or [{}])[0].get("count", 0)
    return n


COUNTS = """{
  all(func: has(dgraph.type)) { count(uid) }
  audit(func: type(UpdateRecord)) { count(uid) }
  made(func: type(CreateRecord)) { count(uid) }
  messages(func: type(Message)) { count(uid) }
  addresses(func: type(Address)) { count(uid) }
  plugins(func: type(Plugin)) { count(uid) }
  plugins_placed(func: type(Plugin)) @filter(has(WorkspaceMember.inWorkspace)) { count(uid) }
  users(func: type(User)) { count(uid) }
}"""


def _counts(c, ns):
    d = c.dql(COUNTS, ns=ns).get("data") or {}
    return {k: (v[0].get("count") if v else 0) for k, v in d.items()}


def apply(out_dir):
    from spikelib import RemoteCluster
    from web_migrate import batches, send
    url = os.environ.get("MIGRATE_ALPHA", "").strip()
    if not url:
        raise SystemExit("MIGRATE_ALPHA names the alpha")
    c = RemoteCluster(url, os.environ.get("MIGRATE_WORK") or "/tmp/misplaced-fix")
    acl, dry = bool(os.environ.get("DGRAPH_GROOT_PASSWORD")), bool(os.environ.get("DRY_RUN"))
    only = [x for x in os.environ.get("ONLY", "").split(",") if x]
    if acl:
        _login(c, 0)
    by_name = {e["name"]: e["id"] for e in c.registry() if isinstance(e, dict) and e.get("name")}
    summary = json.load(open(os.path.join(out_dir, "summary.json")))["workspaces"]
    done = failed = 0
    for name, v in sorted(summary.items(), key=lambda kv: -kv[1]["to remove"]):
        if only and name not in only:
            continue
        if name not in by_name:
            print("%-16s has no partition here: skipped" % name, flush=True)
            continue
        ns = by_name[name]
        if acl:
            _login(c, ns)
        at = None if acl else ns
        uids = open(os.path.join(out_dir, "%s.uids" % name)).read().split()
        before, there = _counts(c, at), _present(c, at, uids)
        print("%-16s to remove %6d, of which there now %6d | before: %s" % (name, len(uids), there, json.dumps(before)), flush=True)
        if dry:
            continue
        began, errs = time.time(), 0
        for body in batches(os.path.join(out_dir, "%s.rdf" % name), lines=4000):
            if acl and time.time() - began > 240:
                _login(c, ns)               # an access token is short-lived
                began = time.time()
            err = send(c, at, body, delete=True, attempts=12)
            if err:
                errs += 1
                print("  a batch failed: %s" % err, flush=True)
        if acl:
            _login(c, ns)
        after, left = _counts(c, at), _present(c, at, uids)
        print("%-16s after:  %s | of those to remove, still there: %d%s" % (
            "", json.dumps(after), left, "; %d batches failed" % errs if errs else ""), flush=True)
        done += 1
        failed += 1 if (errs or left) else 0
    print("dry run: nothing written" if dry else "%d workspaces done, %d not clean" % (done, failed), flush=True)
    return failed


if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "build":
        build(sys.argv[2], sys.argv[3])
    elif len(sys.argv) == 3 and sys.argv[1] == "apply":
        sys.exit(1 if apply(sys.argv[2]) else 0)
    else:
        raise SystemExit(__doc__)
