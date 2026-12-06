"""Every workspace of the playground into its own partition (spike: a first cut of the
migration, run on the playground only; see web_stack.py).

The playground starts as a copy of the proof cluster: the restored dev data in the root
namespace, with one workspace also in a partition. A person who is in nine workspaces
would see nine rows on the selection page and get into one. This moves the rest, the way
proof_real.stage_extract moved the first, for every workspace at once:

  catalogue  before anything is exported: in the root namespace every app is given the name
           of the workspace that owns it, and the photos of apps and manifests and the
           accounts the control plane's types (catalogue.migrate_root). The export then
           shows them as the control plane's, so the split leaves them where they are; run
           after it, the photos would go to a workspace and be removed from the root with
           it, which is what happened to dev (migrate_dev/README.md)
  export   the root namespace is exported
  split    one pass says which workspace each record is in (`inWorkspace`, or the groups it
           is in; what says nothing goes with the record that reaches it, but not through a
           control-plane record: an app's lists of what it made reach every workspace), a
           second writes one file of triples per workspace, every ID kept
  load     each workspace gets a partition under its name and its triples, and its records
           are counted by type against what was written for it; the copies of control-plane
           records are then taken out of it (catalogue.strip_partition)
  verify   every workspace's members are counted in its partition against the source (the
           root namespace, which still holds everything): nothing that removes from the root
           runs unless they agree
  dangling the edges to records with no type (what is left of removed records) are taken
           out of every partition, where today's rules hide such a record
  signin   a client that people sign in through (the web app) is not an app of a
           workspace: where it is installed as one, the bindings it holds are removed and
           its plugin record is left uninstalled, in every partition
  catprefs a person's notification category rows are theirs through the preference they
           hang off (CategoryPreference.forPreference): rows made before that edge
           existed are given it, in the root namespace, where they are kept
  anchors  the workspaces and users are removed from the root namespace: nothing there
           names a person any more, so nobody is found there and no rule passes there
  clean    every other migrated record is removed from the root namespace, which is left
           holding the control plane (apps, manifests, accounts and their photos)

The playground must be stopped (web_stack.py up) while this runs, but for `dangling`,
`signin` and `catprefs`, which can also be run on it as it stands (--live).

A run that stops (a failure, or the machine) is run again with the same command: a stage
already done is skipped, a workspace already loaded is not loaded again, and a removal goes
on from the batches that were not done. Each stage's time is kept (state.json, `timing`).

  python3 web_migrate.py                  # all stages, in order; a stage already done is skipped
  SPIKE_PLAYGROUND=mg python3 web_migrate.py   # the same on another copy of the source: a rehearsal
  python3 web_migrate.py load anchors     # only these
  python3 web_migrate.py dangling --live  # on the running playground, through tokens
  python3 web_migrate.py signin --live    # the same, for the sign-in clients' installs
"""
import concurrent.futures
import glob
import gzip
import itertools
import json
import os
import re
import shutil
import sys
import time

import catalogue as K
import proof_real as P
import web_stack
from spikelib import ACL_HEADER, Cluster, RemoteCluster
from web_stack import HOME, NAME

# MIGRATE_ALPHA: migrate an alpha this machine does not run (the deployment's), by its HTTP
# address, instead of the playground's. Its export is written where MIGRATE_EXPORT_DEST says
# (a bucket, as its backups are) and fetched from MIGRATE_EXPORT_FETCH; what this run keeps is
# in MIGRATE_WORK. See migrate_dev/README.md.
REMOTE = os.environ.get("MIGRATE_ALPHA", "").strip()
WORK = os.environ.get("MIGRATE_WORK") or os.path.join(HOME, "migrate")
STATE = os.path.join(WORK, "state.json")
# Records of the control plane: they stay in the root namespace, and a workspace's walk does
# not go through them into other workspaces.
CONTROL = {b"IntegrationApp", b"IntegrationAppManifest", b"UserAccount", b"DeviceToken", b"NotificationPreference",
           b"CategoryPreference", b"GlobalPhoto", b"GlobalPhotoOwner"}
# The lists a control-plane record keeps of workspaces' records: everything an app made or
# changed and every installation of it, in every workspace; an account's profiles.
LISTS = {b"IntegrationApp.hasCreated", b"IntegrationApp.hasUpdated", b"IntegrationApp.hasPlugin",
         b"IntegrationAppManifest.hasInstalledPlugin", b"UserAccount.hasUserProfile"}
LABEL = re.compile(rb" <0x([0-9a-f]+)> \.$")
WS_NAME = re.compile(rb'^<(0x[0-9a-f]+)> <Workspace\.name> "((?:[^"\\]|\\.)*)"')


def state():
    try:
        return json.load(open(STATE))
    except OSError:
        return {}


def keep_state(**kv):
    s = state()
    s.update(kv)
    os.makedirs(WORK, exist_ok=True)
    json.dump(s, open(STATE, "w"), indent=1)
    return s


def cluster():
    if REMOTE:
        return RemoteCluster(REMOTE, WORK)
    return Cluster(NAME, 700, flags=P.HEADER_MODE, extra_alpha_args=P.ALPHA_ARGS + ["--graphql", P.LAMBDA], fresh=False)


def root_lines(files):
    """The triples of the root namespace in an export, each with its namespace label taken off."""
    for path in files:
        with gzip.open(path, "rb") as f:
            for line in f:
                line = line.rstrip(b"\n")
                m = LABEL.search(line)
                if m and int(m.group(1), 16) != 0:
                    continue
                yield LABEL.sub(b" .", line) if m else line


def stage_export_remote(c):
    """The export of an alpha this machine does not run: written by the alpha where
    MIGRATE_EXPORT_DEST says, then copied here from MIGRATE_EXPORT_FETCH (when they are not
    the same folder of this machine)."""
    dest = os.environ.get("MIGRATE_EXPORT_DEST", "").strip()
    fetch = os.environ.get("MIGRATE_EXPORT_FETCH", "").strip()
    if not dest:
        raise SystemExit("MIGRATE_EXPORT_DEST names where the alpha writes its export")
    local = os.path.join(WORK, "export")
    shutil.rmtree(local, ignore_errors=True)
    os.makedirs(local)
    start = time.time()
    task = c.admin('mutation($d: String!) { export(input: {format: "rdf", destination: $d}) { taskId } }',
                   variables={"d": dest})["export"]["taskId"]
    status = "Queued"
    while status in ("Queued", "Running", "Unknown"):
        time.sleep(5)
        status = c.admin('{ task(input: {id: "%s"}) { status } }' % task)["task"]["status"]
    if status != "Success":
        raise SystemExit("the export did not finish: %s" % status)
    print("export: written by the alpha in %.0f s" % (time.time() - start), flush=True)
    if fetch:
        import subprocess
        r = subprocess.run(["gcloud", "storage", "cp", "-r", fetch.rstrip("/") + "/*", local], capture_output=True, text=True)
        if r.returncode:
            raise SystemExit("the export could not be fetched from %s: %s" % (fetch, r.stderr[-600:]))
        where = local
    else:
        where = dest
    files = sorted(glob.glob(os.path.join(where, "**", "*.rdf.gz"), recursive=True))
    if not files:
        raise SystemExit("the export has no .rdf.gz files in %s" % where)
    print("export: %d files, %.1f GB, in %.0f s" % (len(files), sum(os.path.getsize(f) for f in files) / 1e9,
                                                   time.time() - start), flush=True)
    keep_state(export=files)


def stage_export(c):
    if REMOTE:
        return stage_export_remote(c)
    shutil.rmtree(os.path.join(c.alpha_dir(0), "export"), ignore_errors=True)
    start = time.time()
    task = c.admin('mutation { export(input: {format: "rdf"}) { taskId } }')["export"]["taskId"]
    status = "Queued"
    while status in ("Queued", "Running", "Unknown"):
        time.sleep(2)
        status = c.admin('{ task(input: {id: "%s"}) { status } }' % task)["task"]["status"]
    files = glob.glob(os.path.join(c.alpha_dir(0), "export", "*", "*.rdf.gz"))
    if status != "Success" or not files:
        raise SystemExit("the export did not finish: %s" % status)
    print("export: %d files in %.0f s" % (len(files), time.time() - start), flush=True)
    keep_state(export=files)


def assign(files):
    """Reads the root namespace's triples and says which workspaces keep each record
    (`where`) and which copy it as a leaf (`refs_of`)."""
    start = time.time()
    out_edges, owner, groups, workspaces, names, control, typed, triples = {}, {}, {}, set(), {}, set(), set(), 0
    listed = set()
    for line in root_lines(files):
        triples += 1
        m = P.EDGE.match(line)
        if m:
            s, o = int(m.group(1), 16), int(m.group(3), 16)
            out_edges.setdefault(s, []).append(o)
            if m.group(2).endswith(b"inWorkspace"):
                owner[s] = o
            elif m.group(2) == b"Groupable.inGroup":
                groups.setdefault(s, []).append(o)
            elif m.group(2) in LISTS:
                listed.add(o)
            continue
        m = P.TYPE.match(line)
        if m:
            typed.add(int(m.group(1), 16))
            if m.group(2) == b"Workspace":
                workspaces.add(int(m.group(1), 16))
            elif m.group(2) in CONTROL:
                control.add(int(m.group(1), 16))
            continue
        m = WS_NAME.match(line)
        if m:
            names[int(m.group(1), 16)] = json.loads(b'"' + m.group(2) + b'"')
    print("split: read %d triples of the root namespace, %d workspaces, %d control-plane records (%.0f s)" % (
        triples, len(workspaces), len(control), time.time() - start), flush=True)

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
        """True: this workspace's. False: another's. None: it does not say."""
        if x in workspaces:
            return x == ws
        if x in owner:
            return owner[x] == ws
        said = [owner[g] == ws for g in groups.get(x, ()) if g in owner]
        return any(said) if said else None

    where, refs_of = {}, {}                     # node -> the workspaces that keep it; ... that copy it as a leaf
    stats = {}
    for ws in sorted(workspaces):
        keep, refs, left_out = set(seeds[ws]), set(), 0
        frontier = list(keep)
        while frontier:
            nxt = []
            for x in frontier:
                if x in control:
                    # A workspace's walk ends at a control-plane record. An app lists everything
                    # it ever made or changed, in every workspace (hasCreated, hasUpdated), and an
                    # account every profile: followed, those lists gave the workspace that owns
                    # the apps the records of all the others that do not name a workspace
                    # themselves (addresses, audit records, messages: 37,101 of the 38,148 records
                    # dev's `jobli` was given, design 12.50). Each of them is reached from its own
                    # workspace by its own edges.
                    left_out += len(out_edges.get(x, ()))
                    continue
                for o in out_edges.get(x, ()):
                    if o in keep or o in refs:
                        continue
                    mine = belongs(o, ws)
                    if mine is False:
                        # another workspace's: a user or an app is copied as a leaf, a group or a
                        # workspace is left behind
                        if o in groups or o in workspaces:
                            left_out += 1
                        else:
                            refs.add(o)
                    else:
                        keep.add(o)
                        nxt.append(o)
            frontier = nxt
        for x in keep:
            where.setdefault(x, []).append(ws)
        for x in refs:
            refs_of.setdefault(x, []).append(ws)
        stats[ws] = {"name": names.get(ws), "nodes": len(keep), "leaf_copies": len(refs), "left_out": left_out, "triples": 0}
    # What only a control-plane record's list of workspace records reaches (LISTS), and that
    # names no workspace: what is left of records long removed, still on an app's lists. No
    # workspace keeps it. It is listed, and leaves the root namespace with the rest (`clean`).
    # What a control-plane record points at by any other edge is its own (an old account
    # record a device token names, the upload status of an app's photo) and stays where it is.
    unowned = set(o for o in listed if not (o in where or o in control or o in workspaces or o in owner or o in groups))
    frontier = list(unowned)
    while frontier:
        nxt = []
        for x in frontier:
            for o in out_edges.get(x, ()):
                if o in where or o in unowned or o in control or o in workspaces or o in owner or o in groups:
                    continue
                unowned.add(o)
                nxt.append(o)
        frontier = nxt
    del out_edges
    # A record two workspaces both keep names neither and is reached from both. A few are
    # (a trigger record of an event two workspaces saw); many means a walk has gone through
    # something that lists other workspaces' records, as the apps' lists did.
    shared = sum(1 for x, w in where.items() if len(w) > 1 and x not in control and x not in workspaces)
    print("split: every workspace walked (%.0f s); %d records are kept by more than one workspace, %d by none" % (
        time.time() - start, shared, len(unowned)), flush=True)
    return {"where": where, "refs_of": refs_of, "stats": stats, "workspaces": workspaces, "names": names, "control": control,
            "typed": typed, "owner": owner, "unowned": unowned, "shared": shared}


def stage_split(c):
    files = state()["export"]
    start = time.time()
    a = assign(files)
    where, refs_of, stats, workspaces, names, control, owner = (a[k] for k in (
        "where", "refs_of", "stats", "workspaces", "names", "control", "owner"))
    # Before anything is written: more than a record in a thousand kept by two workspaces is
    # not the data, it is the walk (it was 1.4% while the apps' lists were followed, 0.012%
    # without). MIGRATE_ALLOW_SHARED=1 goes on regardless, for data looked at and found so.
    kept = sum(1 for x in where if x not in control)
    if a["shared"] > max(1000, kept // 1000) and not os.environ.get("MIGRATE_ALLOW_SHARED"):
        raise SystemExit("split: %d of %d records are kept by more than one workspace: a workspace is being given other "
                         "workspaces' records. Nothing was written. (MIGRATE_ALLOW_SHARED=1 to go on.)" % (a["shared"], kept))
    done = {e.get("name") for e in c.registry()}
    os.makedirs(os.path.join(WORK, "rdf"), exist_ok=True)
    outs = {ws: open(os.path.join(WORK, "rdf", "%x.rdf" % ws), "wb") for ws in workspaces if names.get(ws) not in done}
    # A field taken out of the schema leaves its values on the records, and a delete only
    # removes what the record's types declare: such a value outlives its record as a
    # fragment with no type. The database still lists the predicate, so what tells it apart
    # is that no type has it as a field. That is also true of what a service writes outside
    # the schema on purpose (the automation trigger records), so nothing is dropped for it
    # alone: the predicates in no type are counted and reported, and the ones named in
    # MIGRATE_DROP_PREDICATES (or in migrate/drop-predicates.txt, one to a line) are not carried.
    sch = c.dql("schema {}", ns=0).get("data") or {}
    in_a_type = {f["name"].encode() for t in sch.get("types") or [] for f in t.get("fields") or []}
    drop = set(x.strip().encode() for x in os.environ.get("MIGRATE_DROP_PREDICATES", "").split(",") if x.strip())
    listed = os.path.join(WORK, "drop-predicates.txt")
    if os.path.exists(listed):
        drop |= set(x.strip().encode() for x in open(listed).read().split() if x.strip())
    declared = None
    untyped_preds, undeclared = {}, {}
    for v in stats.values():
        v["types"] = {}
    for line in root_lines(files):
        m = P.SUBJ.match(line)
        if not m or m.group(2).startswith(b"dgraph.graphql"):
            continue
        if m.group(2) in drop:
            undeclared[m.group(2)] = undeclared.get(m.group(2), 0) + 1
            continue
        if in_a_type and m.group(2) not in in_a_type and not m.group(2).startswith(b"dgraph."):
            untyped_preds[m.group(2)] = untyped_preds.get(m.group(2), 0) + 1
        s = int(m.group(1), 16)
        e = P.EDGE.match(line)
        o = int(e.group(3), 16) if e else None
        t = None if e else P.TYPE.match(line)
        for ws in where.get(s, ()):
            if ws not in outs:
                continue
            if e and ws not in where.get(o, ()) and ws not in refs_of.get(o, ()):
                continue
            outs[ws].write(line + b"\n")
            stats[ws]["triples"] += 1
            if t:
                name = t.group(2).decode()
                stats[ws]["types"][name] = stats[ws]["types"].get(name, 0) + 1
        if not e:
            for ws in refs_of.get(s, ()):
                if ws in outs and ws not in where.get(s, ()):
                    outs[ws].write(line + b"\n")
                    stats[ws]["triples"] += 1
                    if t:
                        name = t.group(2).decode()
                        stats[ws]["types"][name] = stats[ws]["types"].get(name, 0) + 1
    for f in outs.values():
        f.close()
    if undeclared:
        print("split: %d triples of the %d predicates named to be dropped are not carried" % (sum(undeclared.values()), len(undeclared)),
              flush=True)
    if untyped_preds:
        worst = sorted(untyped_preds.items(), key=lambda kv: -kv[1])[:8]
        print("split: %d triples are of %d predicates that no type has as a field (carried; see state.json, `in_no_type`); most: %s" % (
            sum(untyped_preds.values()), len(untyped_preds), ", ".join("%s %d" % (k.decode(), n) for k, n in worst)), flush=True)
    keep_state(dropped={k.decode(): n for k, n in undeclared.items()}, in_no_type={k.decode(): n for k, n in untyped_preds.items()})
    # what leaves the root namespace afterwards: every record a workspace keeps, but the control plane's
    gone = sorted(x for x in where if x not in control)
    with open(os.path.join(WORK, "migrated.txt"), "w") as f:
        f.write("\n".join("%x" % x for x in gone))
    with open(os.path.join(WORK, "unowned.txt"), "w") as f:
        f.write("\n".join("%x" % x for x in sorted(a["unowned"])))
    orphans = len(set(owner) - set(where))
    keep_state(split={"%x" % ws: v for ws, v in stats.items()}, to_remove=len(gone), already=sorted(n for n in done if n),
               shared=a["shared"], unowned=len(a["unowned"]))
    big = sorted(stats.values(), key=lambda v: -v["triples"])[:6]
    print("split: %d workspaces to load, %d triples in all; the largest: %s" % (
        len(outs), sum(v["triples"] for v in stats.values()), ", ".join("%s %d" % (v["name"], v["triples"]) for v in big)))
    print("split: %d records leave the root namespace afterwards, and %d more that no workspace keeps (what is left on the "
          "apps' lists of records long removed); %d that name a workspace which is not there stay (%.0f s)" % (
              len(gone), len(a["unowned"]), orphans, time.time() - start), flush=True)


def send(c, ns, body, delete=False, attempts=40, name=None):
    """A mutation in a namespace: by its number (the migration runs under the header
    resolver), or, with a name, by a token that names the workspace (the running stack)."""
    msg = ""
    headers = {P.HEADER: P.token(ws=name, sub="migration", email="")} if name else None
    for attempt in range(attempts):
        r = c.post("/mutate?commitNow=true", (b"{ delete {\n" if delete else b"{ set {\n") + body + b"\n} }",
                   None if name else ns, "application/rdf", headers=headers)
        if not r.get("errors"):
            return None
        msg = r["errors"][0].get("message", "")[:200]
        time.sleep(0.05 * (attempt + 1))
    return msg


def batches(path, lines=4000, size=2 << 20):
    buf, n = [], 0
    with open(path, "rb") as f:
        for line in f:
            buf.append(line)
            n += len(line)
            if len(buf) >= lines or n > size:
                yield b"".join(buf)
                buf, n = [], 0
    if buf:
        yield b"".join(buf)


def deferred_predicates(c):
    """MIGRATE_DEFER_VECTORS=1: the embedding vectors are not carried by `load`. Each one
    is put into its HNSW index as it is written, one at a time and slower as the index
    grows (production: 793,000 of them, 20 a second falling to 8 after the first 96,000,
    against thousands a second for everything else). They stay in the workspace's file
    (kept with the run) and are written afterwards, with the workspace already serving.
    Returns the predicates left out: every float32vector predicate of the schema."""
    if not os.environ.get("MIGRATE_DEFER_VECTORS"):
        return set()
    sch = (c.dql("schema {}", ns=0).get("data") or {}).get("schema") or []
    return {p["predicate"].encode() for p in sch if p.get("type") == "float32vector"}


BEYOND = b"(an edge to an ID never issued)"


def without(batch, preds, counts, lease=0):
    """A batch without the triples of the deferred predicates (counted by predicate), and
    without the edges to an ID that Zero has never issued (counted under BEYOND, with the
    predicate). No record has such an ID, and the engine refuses a mutation that names one:
    production's workspace list of notes held 504 of them, each a real ID with one bit
    above the 32nd set. An edge FROM such an ID is not taken out: it would be a record,
    and the load stops on it as before."""
    if not preds and not lease:
        return batch
    out = []
    for line in batch.splitlines(keepends=True):
        m = P.SUBJ.match(line)
        if m and m.group(2) in preds:
            counts[m.group(2)] = counts.get(m.group(2), 0) + 1
            continue
        if lease:
            e = P.EDGE.match(line)
            if e and int(e.group(3), 16) > lease:
                counts[BEYOND + b" " + e.group(2)] = counts.get(BEYOND + b" " + e.group(2), 0) + 1
                continue
        out.append(line)
    return b"".join(out)


def send_file(pool, c, ns, path, key, name, triples, deferred=frozenset(), left_out=None, lease=0):
    """A workspace's file sent to its partition, 64 batches at a time (eight in flight).

    The batches are read as they are sent: a workspace's file can be larger than the
    memory of the machine that runs this (production's largest is 45 GB), and pool.map
    reads all of what it is given before the first is sent. How many batches are in is
    kept after each 64, so a run that stops in the middle of a workspace goes on from
    there: the same file gives the same batches, and a batch sent twice writes the same
    triples under the same IDs. Returns the errors of the first 64 that did not go in."""
    at_path = os.path.join(WORK, "load.%s.at" % key)
    done = int(open(at_path).read().strip() or 0) if os.path.exists(at_path) else 0
    left_out = {} if left_out is None else left_out
    size, pos = os.path.getsize(path), 0
    it = batches(path)
    for b in itertools.islice(it, done):
        pos += len(b)
    if done:
        print("load: %s goes on from batch %d (an earlier run sent those: %.1f of %.1f GB)" % (name, done, pos / 1e9, size / 1e9), flush=True)
    start, n, lines, began_at = time.time(), done, 0, pos
    while True:
        part = list(itertools.islice(it, 64))
        if not part:
            return []
        read = len(part)
        pos += sum(len(b) for b in part)
        lines += sum(b.count(b"\n") for b in part)
        # the batches are counted as they are read, so a run goes on from the same place
        # whatever is left out of them; what is deferred is taken out before sending
        part = [b for b in (without(b, deferred, left_out, lease) for b in part) if b.strip()]
        errs = [e for e in pool.map(lambda b: send(c, ns, b), part) if e]
        if errs:
            return errs
        n += read
        with open(at_path, "w") as f:
            f.write(str(n))
        if (n - done) % 1280 == 0 or pos >= size:
            took = max(time.time() - start, 1)
            print("load: %s: %d batches, %.1f of %.1f GB, %d triples read this run, %.0f a second; about %.0f min to go%s" % (
                name, n, pos / 1e9, size / 1e9, lines, lines / took, (size - pos) / max((pos - began_at) / took, 1) / 60,
                "; left out: %d vectors for later, %d edges to IDs never issued" % (
                    sum(k for p, k in left_out.items() if not p.startswith(BEYOND)),
                    sum(k for p, k in left_out.items() if p.startswith(BEYOND))) if left_out else ""), flush=True)


def stage_load(c):
    s = state()
    loaded = s.get("loaded", {})
    registry = {e.get("name"): e["id"] for e in c.registry() if e.get("name")}
    todo = sorted(((k, v) for k, v in s["split"].items() if v["name"] and v["name"] not in s["already"] and k not in loaded),
                  key=lambda kv: kv[1]["triples"])
    start, failed = time.time(), []
    # the highest ID Zero has issued: an edge to anything above it is to no record
    st = c.state()
    lease = int((st[0] if isinstance(st, tuple) else st or {}).get("maxUID") or 0)
    print("load: IDs have been issued up to %d; an edge to a higher one is left out and counted" % lease, flush=True)
    deferred = deferred_predicates(c)
    if deferred:
        print("load: the vectors of %d predicates are left for later (MIGRATE_DEFER_VECTORS): %s" % (
            len(deferred), ", ".join(sorted(p.decode() for p in deferred))), flush=True)
    with concurrent.futures.ThreadPoolExecutor(int(os.environ.get("MIGRATE_LOAD_THREADS", "8"))) as pool:
        for i, (key, v) in enumerate(todo):
            name = v["name"]
            ns = registry.get(name) or c.add_partition(name)
            path = os.path.join(WORK, "rdf", "%s.rdf" % key)
            left_out = {}
            errs = send_file(pool, c, ns, path, key, name, v["triples"], deferred, left_out, lease)
            if left_out:
                # what a workspace's load left for later, by predicate (added up over the runs)
                kept = state().get("deferred", {})
                mine = kept.get(key, {})
                for pred, k in left_out.items():
                    mine[pred.decode()] = mine.get(pred.decode(), 0) + k
                kept[key] = mine
                keep_state(deferred=kept)
            if errs:
                failed.append((name, errs[0]))
                print("load: %s was not loaded whole: %s" % (name, errs[0]), flush=True)
                continue
            # Every record written for the workspace is there, by type, before anything is
            # taken out of the partition. A workspace that does not agree is not marked
            # loaded: the next run loads it again (the same triples, the same IDs).
            diff = type_counts_differ(c, ns, v.get("types"))
            if diff:
                # the next run sends the whole file again, not only what was left of it
                with open(os.path.join(WORK, "load.%s.at" % key), "w") as f:
                    f.write("0")
                failed.append((name, "counts differ: %s" % diff))
                print("load: %s does not hold what was written for it: %s" % (name, diff), flush=True)
                continue
            stripped = K.strip_partition(c, ns)
            loaded[key] = {"name": name, "namespace": ns, "triples": v["triples"], "removed": sum(stripped["removed"].values()),
                           "records": sum((v.get("types") or {}).values()), "counted": v.get("types") is not None}
            keep_state(loaded=loaded)
            if i % 20 == 19 or v["triples"] > 500000:
                print("load: %d of %d workspaces, last %s (%d triples), %.0f s" % (i + 1, len(todo), name, v["triples"], time.time() - start),
                      flush=True)
            stop_here("load", i + 1)
    keep_state(loaded=loaded)
    print("load: %d workspaces in their partitions, %d triples, %.0f s; %d failed" % (
        len(loaded), sum(v["triples"] for v in loaded.values()), time.time() - start, len(failed)), flush=True)
    if failed:
        raise SystemExit("not every workspace was loaded: %s" % failed[:3])


def type_counts_differ(c, ns, expected):
    """Compares a partition's records by type with what the split wrote for the workspace.
    Returns what differs ("" if nothing, or if the split kept no counts). A record has
    several types (its own and its interfaces'), and is counted under each: a block for
    each type, since grouping by dgraph.type counts a record under one of them only."""
    if not expected:
        return ""
    types = sorted(expected)
    query = "{ %s }" % " ".join("t%d(func: type(%s)) { count(uid) }" % (i, t) for i, t in enumerate(types))
    r = c.dql(query, ns=ns)
    if r.get("errors"):
        return "could not be counted: %s" % r["errors"][0].get("message", "")[:120]
    d = r.get("data") or {}
    got = {t: ((d.get("t%d" % i) or [{}])[0]).get("count", 0) for i, t in enumerate(types)}
    return "; ".join("%s %d, written %d" % (t, got[t], expected[t]) for t in types if got[t] != expected[t])[:400]


# What the source and a partition are both asked: the workspace's members, but the control
# plane's records and the photos (an app's photos are taken out of a partition with it).
MEMBERS = " AND ".join("NOT type(%s)" % t.decode() for t in sorted(
    {b"IntegrationApp", b"IntegrationAppManifest", b"UserAccount", b"DeviceToken", b"NotificationPreference",
     b"CategoryPreference", b"GlobalPhoto", b"GlobalPhotoOwner", b"Photo"}))


def stage_verify(c):
    """Each workspace's members, counted in its partition and in the source. The source is
    the root namespace as it still is: this has to run before anything is removed from it."""
    s = state()
    if s.get("anchors") or s.get("clean_started"):
        raise SystemExit("verify: the root namespace has already had records removed, so it is no longer the source")
    start = time.time()
    rows = (c.dql("{ q(func: has(WorkspaceMember.inWorkspace)) @filter(%s) @groupby(WorkspaceMember.inWorkspace) { count(uid) } }" % MEMBERS,
                  ns=0).get("data") or {}).get("q") or []
    source = {int(g["WorkspaceMember.inWorkspace"], 16): g["count"] for r in rows for g in r.get("@groupby") or []}
    wrong, checked, members = [], 0, 0
    for key, v in sorted(s.get("loaded", {}).items()):
        d = (c.dql("{ q(func: has(WorkspaceMember.inWorkspace)) @filter(%s) { n: count(uid) } }" % MEMBERS, ns=v["namespace"]).get("data") or {})
        here = ((d.get("q") or [{}])[0]).get("n", 0)
        there = source.get(int(key, 16), 0)
        checked += 1
        members += here
        if here != there:
            wrong.append((v["name"], here, there))
    uncounted = sum(1 for v in s.get("loaded", {}).values() if not v.get("counted"))
    print("verify: %d workspaces, %d members in their partitions; %d differ from the source%s (%.0f s)" % (
        checked, members, len(wrong), "; %d were loaded before counts by type were kept" % uncounted if uncounted else "",
        time.time() - start), flush=True)
    for name, here, there in wrong[:10]:
        print("verify:   %s: %d in its partition, %d in the source" % (name, here, there), flush=True)
    keep_state(verify=not wrong, verify_checked=checked, verify_wrong=[list(w) for w in wrong[:50]])
    if wrong:
        raise SystemExit("verify: not every workspace agrees with the source; nothing is removed from the root namespace")


def stop_here(stage, units):
    """MIGRATE_STOP_AFTER=load:40,clean:300 stops a run after that many workspaces or
    batches of a stage, the way a failure would: for showing that the next run goes on."""
    for part in os.environ.get("MIGRATE_STOP_AFTER", "").split(","):
        name, _, n = part.partition(":")
        if name == stage and n.isdigit() and units >= int(n) and not state().get("stopped_" + stage):
            keep_state(**{"stopped_" + stage: units})
            raise SystemExit("%s: stopped after %d, as asked (MIGRATE_STOP_AFTER)" % (stage, units))


DECL = re.compile(r"^(type|interface|union|enum|input|scalar|directive) (\w+)", re.M)
FIELD = re.compile(r"^\s+(\w+)(?:\([^)]*\))?: \[?(\w+)", re.M)


def ruled_predicates(schema):
    """The edges whose records today's rules decide: predicate -> the type it leads to, for
    every field whose type has a query rule of its own, through an interface it implements,
    or (an interface) through a type that implements it. Read from the schema's text."""
    marks = [(m.start(), m.group(1), m.group(2)) for m in DECL.finditer(schema)]
    blocks = {}
    for i, (at, kind, name) in enumerate(marks):
        if kind in ("type", "interface"):
            blocks[name] = (kind, schema[at:marks[i + 1][0] if i + 1 < len(marks) else len(schema)])
    def own_rule(text):
        at = text.find("@auth(")
        return at >= 0 and re.search(r"\bquery\s*:", text[at:]) is not None
    def implements(text):
        head = text.split("\n", 1)[0]
        return re.findall(r"\w+", head.split("implements", 1)[1].split("@")[0].split("{")[0]) if "implements" in head else []
    own = {n: own_rule(t) for n, (_, t) in blocks.items()}
    parents = {n: implements(t) for n, (_, t) in blocks.items()}
    def ruled(name):
        if name not in blocks:
            return False
        if own[name] or any(own.get(p) for p in parents[name]):
            return True
        return blocks[name][0] == "interface" and any(name in ps and (own[n] or any(own.get(p) for p in ps)) for n, ps in parents.items())
    out = {}
    for name, (_, text) in blocks.items():
        for f in FIELD.finditer(text):
            if ruled(f.group(2)):
                out["%s.%s" % (name, f.group(1))] = f.group(2)
    return out


def release_schema():
    """The schema the release deploys, read from SPIKE_GRAPHQL (a copy of graph/.graphql sent
    with the run). Against an alpha this machine does not run, the schema is not read from
    the alpha: P.get_schema loads a marked copy back into an alpha whose schema lacks the
    markers, and a deployment's alpha holds the schema of before the release."""
    path = os.environ.get("SPIKE_GRAPHQL", "")
    if not path or not os.path.exists(path):
        raise SystemExit("SPIKE_GRAPHQL names no file: the release's graph/.graphql is needed for `dangling`")
    return P.unmarked(open(path).read())


def dangling_edges(c):
    """(workspace, the edge as a triple, its predicate) for every edge, in a workspace's
    records, to a record with no type, where the type the edge leads to has a query rule."""
    ruled = ruled_predicates(release_schema() if REMOTE else P.get_schema(c))
    a = assign(state()["export"])
    where, typed, names = a["where"], a["typed"], a["names"]
    for line in root_lines(state()["export"]):
        e = P.EDGE.match(line)
        if not e or e.group(2).decode() not in ruled:
            continue
        s, o = int(e.group(1), 16), int(e.group(3), 16)
        if s in typed and o not in typed:
            for ws in where.get(s, ()):
                if ws in where.get(o, ()) and names.get(ws):
                    yield names[ws], b"<0x%x> <%s> <0x%x> ." % (s, e.group(2), o), e.group(2).decode()


def stage_dangling(c, live=False):
    """Today's data holds leftovers: records with no type (what is left of a record that
    was removed), still pointed at. Where the type an edge leads to has a query rule,
    today's rule hides them, since a rule starts from the records of a type. Where the
    workspace settles the rule instead, they would be returned, as a record with none of
    its required fields (a workspace's owner with no email). Those edges are removed, in
    every partition. The leftovers themselves stay, and so does every edge to an untyped
    record that today's app can read (a type with no rule: the automation service's
    trigger records, written with no type)."""
    start = time.time()
    out, by_pred = {}, {}
    for name, triple, pred in dangling_edges(c):
        out.setdefault(name, set()).add(triple)
        by_pred[pred] = by_pred.get(pred, 0) + 1
    registry = {} if live else {e.get("name"): e["id"] for e in c.registry() if e.get("name")}
    failed, total = [], 0
    for name, lines in sorted(out.items()):
        if not live and name not in registry:
            continue
        lines = sorted(lines)
        total += len(lines)
        for i in range(0, len(lines), 1000):
            err = send(c, registry.get(name), b"\n".join(lines[i:i + 1000]), delete=True, name=name if live else None)
            if err:
                failed.append((name, err))
    top = sorted(by_pred.items(), key=lambda kv: -kv[1])
    print("dangling: %d edges to leftovers removed in %d workspaces in %.0f s: %s%s" % (
        total, len(out), time.time() - start, ", ".join("%s %d" % kv for kv in top),
        "; FAILED: %s" % failed[:3] if failed else ""), flush=True)
    keep_state(dangling=not failed)


# Clients that people sign in through. A binding held by an app counts for a request made
# through that app, so one of these installed in a workspace with bindings gave every
# person signed in through it, member or not, what the bindings allow there (design doc
# 12.38: 1,626 candidates of one dev workspace read by a made-up person). The rules no
# longer let a binding count for a person who is not an active user of the workspace; this
# takes the installs themselves out, which were never meant to be there.
SIGNIN_CLIENTS = ["jobli-web"]


def stage_signin(c, live=False):
    """In every partition: the bindings held by a sign-in client's plugin record are removed
    (the binding, and the edges to it from the plugin, its role, its resource and the
    workspace), and the plugin record is left as an uninstall leaves it (deleted,
    UNINSTALLED). A record already uninstalled keeps its state and loses its bindings."""
    start = time.time()
    clients = ", ".join(json.dumps(x) for x in SIGNIN_CLIENTS)
    query = """{
      P as var(func: eq(Plugin.clientId, %s)) @filter(type(Plugin))
      p(func: uid(P)) { uid st: Plugin.lifecycleState del: Recordable.deleted }
      b(func: type(IAMBinding)) @filter(uid_in(IAMBinding.forAppMember, uid(P))) {
        uid
        app: IAMBinding.forAppMember { uid }
        role: IAMBinding.forRole { uid }
        res: IAMBinding.forResource { uid }
        ws: WorkspaceMember.inWorkspace { uid }
      }
    }""" % clients
    if live:
        c.login_acl(ns=0)
    entries = [e for e in c.registry() if e.get("name")]
    plugins = bindings = touched = 0
    failed = []
    many = lambda v: v if isinstance(v, list) else [v] if v else []
    for e in sorted(entries, key=lambda e: e["id"]):
        ns = e["id"]
        if live:
            c.login_acl(ns=ns)
        d = (c.dql(query, None if live else ns).get("data") or {})
        ps, bs = d.get("p") or [], d.get("b") or []
        if not ps:
            continue
        gone, kept = [], []
        for b in bs:
            u = b["uid"]
            gone.append("<%s> * * ." % u)
            for pred, key in (("Plugin.hasIAMBinding", "app"), ("IAMRole.hasBinding", "role"),
                              ("IAMResource.hasIAMBinding", "res"), ("Workspace.hasIAMRoleBinding", "ws")):
                for other in many(b.get(key)):
                    gone.append("<%s> <%s> <%s> ." % (other["uid"], pred, u))
        for pl in ps:
            if not pl.get("del") or pl.get("st") != "UNINSTALLED":
                kept.append('<%s> <Recordable.deleted> "true"^^<xs:boolean> .' % pl["uid"])
                kept.append('<%s> <Plugin.lifecycleState> "UNINSTALLED" .' % pl["uid"])
        for body, delete in ((gone, True), (kept, False)):
            if not body:
                continue
            raw = "\n".join(body).encode()
            if live:
                r = c.post("/mutate?commitNow=true", (b"{ delete {\n" if delete else b"{ set {\n") + raw + b"\n} }", None, "application/rdf")
                err = (r.get("errors") or [{}])[0].get("message", "")[:200] if r.get("errors") else None
            else:
                err = send(c, ns, raw, delete=delete)
            if err:
                failed.append((e.get("name"), err))
        plugins, bindings, touched = plugins + len(ps), bindings + len(bs), touched + 1
    if live:
        c.login_acl(ns=0)
    print("signin: %d plugin records of %s in %d workspaces left uninstalled, %d bindings removed, in %.0f s%s" % (
        plugins, "/".join(SIGNIN_CLIENTS), touched, bindings, time.time() - start,
        "; FAILED: %s" % failed[:3] if failed else ""), flush=True)
    keep_state(signin=not failed)


def stage_catprefs(c, live=False):
    """A notification preference lists its category rows (categorySettings); the rows did
    not point back. The rules that make a row its account's own walk from the row to its
    preference, so each row is given the edge back. Control-plane records: the root
    namespace. A row listed by more than one preference is reported and left alone."""
    start = time.time()
    if live:
        c.login_acl(ns=0)
    d = (c.dql("{ p(func: has(NotificationPreference.categorySettings)) { uid rows: NotificationPreference.categorySettings "
               "{ uid back: CategoryPreference.forPreference { uid } } } }", None if live else 0).get("data") or {})
    owner, shared = {}, set()
    for pref in d.get("p") or []:
        for row in pref.get("rows") or []:
            if row["uid"] in owner and owner[row["uid"]][0] != pref["uid"]:
                shared.add(row["uid"])
            owner[row["uid"]] = (pref["uid"], bool(row.get("back")))
    lines = ["<%s> <CategoryPreference.forPreference> <%s> ." % (row, pref)
             for row, (pref, has) in sorted(owner.items()) if not has and row not in shared]
    failed = []
    if not live:
        # The edge is one preference, not a list. Written before the schema that says so is
        # loaded, the store takes it for a list, and then refuses that schema ("Schema change
        # not allowed from [uid] => uid"): found by rehearsing the migration. So its shape is
        # declared first; where an earlier run already wrote it as a list, it is put right.
        PRED = "CategoryPreference.forPreference"
        shape = ((c.dql("schema(pred: [%s]) { type list }" % PRED, 0).get("data") or {}).get("schema") or [{}])[0]
        if shape.get("list"):
            r = c.post("/alter", json.dumps({"drop_attr": PRED}), 0, "application/json")
            if r.get("errors"):
                failed.append("the list-shaped edge could not be dropped: %s" % r["errors"][0].get("message", "")[:150])
            lines = ["<%s> <%s> <%s> ." % (row, PRED, pref) for row, (pref, has) in sorted(owner.items()) if row not in shared]
            print("catprefs: the edge had been written as a list; dropped, to be written again as one preference", flush=True)
        r = c.alter("%s: uid ." % PRED, 0)
        if r.get("errors"):
            failed.append("the edge's shape could not be declared: %s" % r["errors"][0].get("message", "")[:150])
    for i in range(0, len(lines), 1000):
        raw = "\n".join(lines[i:i + 1000]).encode()
        if live:
            r = c.post("/mutate?commitNow=true", b"{ set {\n" + raw + b"\n} }", None, "application/rdf")
            err = (r.get("errors") or [{}])[0].get("message", "")[:200] if r.get("errors") else None
        else:
            err = send(c, 0, raw)
        if err:
            failed.append(err)
    print("catprefs: %d category rows of %d preferences; %d given their edge back, %d had it, %d listed by "
          "more than one preference and left, in %.0f s%s" % (
              len(owner), len(d.get("p") or []), len(lines), sum(1 for _, has in owner.values() if has), len(shared),
              time.time() - start, "; FAILED: %s" % failed[:2] if failed else ""), flush=True)
    keep_state(catprefs=not failed)


def live_login(c, ns=0):
    """The operator's token for a namespace of an alpha that is serving (ACL on). The password
    comes from DGRAPH_GROOT_PASSWORD and goes as a variable, never in the query's text. The
    token replaces the one in use in a single step: requests on other threads always carry one.
    The login itself carries no token: with a partition's token on it, the alpha takes the
    request as that partition's and refuses it the admin API (production, 5 Dec: the second
    workspace's login failed)."""
    r = c.post("/admin", json.dumps({
        "query": "mutation($p: String!, $n: Int!) { login(userId: \"groot\", password: $p, namespace: $n) { response { accessJWT } } }",
        "variables": {"p": os.environ.get("DGRAPH_GROOT_PASSWORD", "password"), "n": ns}}),
        headers={ACL_HEADER: None})
    tok = (((r.get("data") or {}).get("login") or {}).get("response") or {}).get("accessJWT")
    if not tok:
        raise SystemExit("could not log in as the operator to namespace %d: %s" % (ns, json.dumps(r.get("errors"))[:200]))
    c.acl = tok


def remove(c, uids, label, live=False):
    """Removes records from the root namespace, a thousand to a batch. The batches that
    are done are kept in a file, so a run that stops goes on from there; a batch that
    keeps being aborted (batches run eight at a time and can touch the same index keys)
    is tried again at the end, alone.

    live: the alpha is serving (ACL on, the namespace from the token). The operator is
    logged in to the root namespace and its short-lived token renewed as the batches go;
    MIGRATE_CLEAN_THREADS (default 8) says how many batches run at a time, for an alpha
    that is answering people meanwhile."""
    start = time.time()
    at = None if live else 0
    threads = int(os.environ.get("MIGRATE_CLEAN_THREADS", "8"))
    logged = time.time()
    if live:
        live_login(c, 0)
    uids = sorted(uids)
    # A serving alpha applies a batch while every reader waits for it (production, 6 Dec: a
    # thousand records to a batch, eight batches in flight, held page loads up for seconds).
    # MIGRATE_CLEAN_BATCH makes the batches small, MIGRATE_CLEAN_PAUSE leaves the readers a
    # gap after each, MIGRATE_CLEAN_SECONDS ends the run after that long (a slice, to look at
    # what it does to page loads before letting it run). With another batch size the batches
    # are other batches: what a run of a thousand to a batch did is taken out of the list
    # first, and this size keeps its own record of what is done.
    per = int(os.environ.get("MIGRATE_CLEAN_BATCH", "1000"))
    pause = float(os.environ.get("MIGRATE_CLEAN_PAUSE", "0"))
    budget = float(os.environ.get("MIGRATE_CLEAN_SECONDS", "0"))
    # MIGRATE_CLEAN_UNTIL: a clock time (seconds since 1970, UTC) the run ends at, whatever
    # time it began: for a run let go faster in a quiet window that has an end.
    until = float(os.environ.get("MIGRATE_CLEAN_UNTIL", "0"))
    if until:
        left = until - time.time()
        if left <= 0:
            print("%s: the time to stop at has passed (MIGRATE_CLEAN_UNTIL): nothing is removed" % label, flush=True)
            return False
        budget = min(budget, left) if budget else left
        print("%s: this run ends itself in %.0f min at the latest" % (label, budget / 60), flush=True)
    path = os.path.join(WORK, "%s.done" % label)
    if per != 1000:
        if os.path.exists(path):
            gone = set(int(x) for x in open(path).read().split())
            uids = [u for k in range(0, len(uids), 1000) if k // 1000 not in gone for u in uids[k:k + 1000]]
            print("%s: %d batches of a thousand were done by an earlier run; %d records are left" % (label, len(gone), len(uids)), flush=True)
        path = os.path.join(WORK, "%s.%d.done" % (label, per))
    chunks = [b"\n".join(b"<0x%s> * * ." % u.encode() for u in uids[i:i + per]) for i in range(0, len(uids), per)]
    done = set(int(x) for x in open(path).read().split()) if os.path.exists(path) else set()
    todo = [i for i in range(len(chunks)) if i not in done]
    if done:
        print("%s: %d of %d batches were done by an earlier run" % (label, len(done), len(chunks)), flush=True)

    def one(i):
        err = send(c, at, chunks[i], delete=True, attempts=12)
        if pause:
            time.sleep(pause)
        return err

    failed, n, told, stopped = [], 0, time.time(), False
    group = 64 if per >= 1000 else max(threads, 8)
    with open(path, "a") as log, concurrent.futures.ThreadPoolExecutor(threads) as pool:
        for first in range(0, len(todo), group):
            part = todo[first:first + group]
            if live and time.time() - logged > 240:
                live_login(c, 0)
                logged = time.time()
            for i, err in zip(part, pool.map(one, part)):
                if err:
                    failed.append(i)
                else:
                    log.write("%d\n" % i)
                    n += 1
            log.flush()
            if n and (n % 640 < group if per >= 1000 else time.time() - told > 60):
                told = time.time()
                rate = n * per / max(time.time() - start, 1)
                print("%s: %d of %d batches in %.0f s (%.0f records a second; about %.0f min to go)" % (
                    label, n, len(todo), time.time() - start, rate, (len(todo) - n) * per / max(rate, 1) / 60), flush=True)
            stop_here(label, n)
            if budget and time.time() - start > budget:
                stopped = True
                rate = n * per / max(time.time() - start, 1)
                print("%s: stopped after %.0f s as asked (MIGRATE_CLEAN_SECONDS or _UNTIL): %d of %d batches of %d, %.0f records a second; "
                      "at that rate the rest takes about %.1f hours" % (label, time.time() - start, n, len(todo), per, rate,
                                                                         (len(todo) - n) * per / max(rate, 1) / 3600), flush=True)
                break
        still = []
        for i in failed:
            if live and time.time() - logged > 240:
                live_login(c, 0)
                logged = time.time()
            err = send(c, at, chunks[i], delete=True, attempts=40)
            if err:
                still.append((i, err))
            else:
                log.write("%d\n" % i)
        log.flush()
    print("%s: %d records in %d batches removed from the root namespace in %.0f s; %d batches were tried again alone%s" % (
        label, len(uids), len(chunks), time.time() - start, len(failed),
        "; %d still failed: %s" % (len(still), still[0][1]) if still else ""), flush=True)
    return not still and not stopped


# What the catalogue's part writes, declared as the release's schema declares it, before it
# is written. The schema of before the release (production's) declares none of it: an edge
# written first is stored as a list, and the release's schema is then refused where it says
# there is one; a size written first is stored as text.
CATALOGUE_EDGES = "\n".join((
    "GlobalPhoto.forResource: uid .",
    "GlobalPhotoOwner.hasPhoto: uid .",
    "IntegrationApp.ownerWorkspace: string @index(hash) .",
    "GlobalPhoto.ownerWorkspace: string @index(hash) .",
    "GlobalPhoto.fileName: string .",
    "GlobalPhoto.fileSize: int @index(int) .",
    "GlobalPhoto.hash: string .",
    "GlobalPhoto.imageSmall: string .",
    "GlobalPhoto.image: string .",
))
CATALOGUE_COUNTS = """{
  apps(func: type(IntegrationApp)) { count(uid) }
  owned(func: has(IntegrationApp.ownerWorkspace)) { count(uid) }
  with_photo(func: type(IntegrationApp)) @filter(has(PhotoOwner.hasPhoto)) { count(uid) }
  with_global_photo(func: type(IntegrationApp)) @filter(has(GlobalPhotoOwner.hasPhoto)) { count(uid) }
  photos(func: type(GlobalPhoto)) { count(uid) }
  accounts(func: type(UserAccount)) { count(uid) }
  accounts_typed(func: type(UserAccount)) @filter(type(GlobalPhotoOwner)) { count(uid) }
}"""


def catalogue_counts(c):
    d = c.dql(CATALOGUE_COUNTS, ns=0).get("data") or {}
    return {k: (v[0].get("count") if v else 0) for k, v in d.items()}


def stage_catalogue(c):
    """The catalogue's part, in the root namespace, before the export. What it must leave:
    every app that has a workspace names it, every app that has a photo has it as the control
    plane's, every account has the control plane's type."""
    done = state()
    if done.get("export") or done.get("split"):
        # the split has already said which workspace each photo goes to
        raise SystemExit("catalogue: this run has exported already, and the catalogue's part goes before the export. "
                         "For an alpha migrated without it, see migrate_dev/catalogue_fix.py")
    before = catalogue_counts(c)
    print("catalogue: before: %s" % json.dumps(before), flush=True)
    r = c.alter(CATALOGUE_EDGES, ns=0)
    if isinstance(r, dict) and r.get("errors"):
        raise SystemExit("catalogue: the edges could not be declared: %s" % json.dumps(r["errors"])[:400])
    wrote = K.migrate_root(c)
    after = catalogue_counts(c)
    print("catalogue: %s\ncatalogue: after:  %s" % (json.dumps(wrote), json.dumps(after)), flush=True)
    short = []
    if after["owned"] != wrote["apps that name an owner"]:
        short.append("%d apps name an owner, %d were given one" % (after["owned"], wrote["apps that name an owner"]))
    if after["with_global_photo"] != after["with_photo"]:
        short.append("%d apps have a photo, %d have it as the control plane's" % (after["with_photo"], after["with_global_photo"]))
    if after["accounts_typed"] != after["accounts"]:
        short.append("%d accounts, %d with the control plane's type" % (after["accounts"], after["accounts_typed"]))
    if short:
        raise SystemExit("catalogue: not as it must be left: " + "; ".join(short))
    keep_state(catalogue=dict(wrote, before=before, after=after))


def stage_anchors(c):
    if not state().get("verify"):
        raise SystemExit("anchors: the workspaces have not been checked against the source (run `verify` first)")
    d = c.dql("{ w(func: type(Workspace)) { uid } u(func: type(User)) { uid } }", ns=0).get("data") or {}
    uids = [x["uid"][2:] for k in ("w", "u") for x in d.get(k) or []]
    ok = remove(c, uids, "anchors")
    left = c.dql("{ w(func: type(Workspace)) { count(uid) } u(func: has(User.userId)) { count(uid) } e(func: has(User.email)) { count(uid) } }",
                 ns=0).get("data")
    print("anchors: left in the root namespace: %s" % json.dumps(left), flush=True)
    keep_state(anchors=ok)


def stage_clean(c, live=False):
    """live: after the alpha has begun to serve (`clean --live`). What the workspaces took
    is by then in their partitions and checked, and the root namespace has no workspace and
    no user left (anchors), so what is still to be removed there is reached by no rule; it
    is removed while people work, the outage not waiting for it."""
    if not state().get("verify"):
        raise SystemExit("clean: the workspaces have not been checked against the source (run `verify` first)")
    uids = open(os.path.join(WORK, "migrated.txt")).read().split()
    unowned = os.path.join(WORK, "unowned.txt")
    if os.path.exists(unowned):
        # ... and what no workspace keeps (split). One list, so a run that stops goes on
        # from the same batches.
        uids = sorted(set(uids) | set(open(unowned).read().split()))
    if live and not state().get("anchors"):
        raise SystemExit("clean --live: the root namespace still has its workspaces and users (run `anchors` first)")
    keep_state(clean_started=True)
    ok = remove(c, uids, "clean", live=live)
    if live:
        live_login(c, 0)
    left = c.dql("{ all(func: has(dgraph.type)) { count(uid) } c(func: type(Candidate)) { count(uid) } j(func: type(Job)) { count(uid) } "
                 "apps(func: type(IntegrationApp)) { count(uid) } accounts(func: type(UserAccount)) { count(uid) } }",
                 ns=None if live else 0).get("data")
    print("clean: left in the root namespace: %s" % json.dumps(left), flush=True)
    keep_state(clean=ok)


HNSW = {"tokenizer": ["hnsw"], "index_specs": [{"name": "hnsw"}]}


def vector_index(c, live, preds, on):
    """Takes the HNSW index off the named vector predicates, or puts it back and waits until
    it is built. The schema is the template's, so it is every partition's: with the index
    off, a search by one of these predicates is refused in every workspace ("is not
    indexed"), and with it back, the build goes over every namespace's vectors.

    Only a predicate declared as `float32vector @index(hnsw)` and nothing more is touched:
    that line is what is put back. A predicate found with no index (a run that stopped in
    between) is taken as already off. A backup that starts while the index builds cancels
    the build (worker/draft.go, startTask): keep the backup jobs from starting meanwhile."""
    if live:
        live_login(c, 0)
    sch = {p["predicate"]: p for p in (c.dql("schema {}", ns=None if live else 0).get("data") or {}).get("schema") or []}
    todo = []
    for pred in preds:
        e = {k: v for k, v in (sch.get(pred) or {}).items() if k != "predicate"}
        indexed = {k: v for k, v in e.items() if k != "type"} == HNSW
        if e.get("type") != "float32vector" or not (indexed or set(e) == {"type"}):
            raise SystemExit("vectors: %s is not declared as a float32vector with a plain hnsw index or none: %s" % (pred, json.dumps(e)[:200]))
        if indexed != on:
            todo.append(pred)
    if not todo:
        print("vectors: the index is already %s for %s" % ("on" if on else "off", ", ".join(preds)), flush=True)
        return
    began = time.time()
    line = "%s: float32vector @index(hnsw) ." if on else "%s: float32vector ."
    try:
        for attempt in range(30):
            r = c.post("/alter", "\n".join(line % x for x in todo), None if live else 0, "text/plain", timeout=3600)
            msg = json.dumps(r.get("errors") or "")
            # refused while a transaction is open or another operation runs: nothing was changed, ask again
            if not r.get("errors") or not ("Pending transactions" in msg or "already running" in msg or "retry" in msg.lower()):
                break
            print("vectors: the alter was refused for now (%s); asking again" % msg[:120], flush=True)
            time.sleep(10)
        if r.get("errors"):
            raise SystemExit("vectors: the alter was refused: %s" % json.dumps(r["errors"])[:300])
    except (OSError, ValueError) as e:  # the answer did not come back: the alpha goes on; what it did is read below
        print("vectors: the alter's answer did not come back (%s); watching the alpha" % str(e)[:80], flush=True)
    # done when the schema says so and no index is being built, seen twice
    seen, logged, told = 0, time.time(), time.time()
    while seen < 2:
        time.sleep(5)
        if live and time.time() - logged > 240:
            live_login(c, 0)
            logged = time.time()
        try:
            busy = "opIndexing" in (c.health(0).get("ongoing") or [])
            now = {p["predicate"]: p for p in (c.dql("schema {}", ns=None if live else 0).get("data") or {}).get("schema") or []}
        except (OSError, ValueError):
            continue
        ok = all(({k: v for k, v in (now.get(x) or {}).items() if k not in ("predicate", "type")} == HNSW) == on for x in todo)
        seen = seen + 1 if ok and not busy else 0
        if time.time() - told > 300:
            print("vectors: the index is %s after %.0f min" % ("being built" if busy else "not yet as asked", (time.time() - began) / 60), flush=True)
            told = time.time()
        if not busy and not ok and time.time() - began > 120:
            raise SystemExit("vectors: no index is being built and the schema is not as asked for %s: put it right by hand" % ", ".join(todo))
    print("vectors: the index is %s for %s, in %.0f s" % ("back and built" if on else "off", ", ".join(todo), time.time() - began), flush=True)


def stage_vectors(c, live=False):
    """The embedding vectors `load` left out (MIGRATE_DEFER_VECTORS), written to their
    partitions from the workspaces' files.

    One batch at a time. Two batches in flight both change the HNSW index's neighbour
    lists and one of them is aborted and sent again with all its inserts: eight in flight
    wrote 46 vectors a second and falling in a test where one at a time wrote 390.

    A vector is written only where the record has none: what an earlier run wrote is not
    written twice (a second write of a vector is a removal and an insert in the index), and
    a record given a newer embedding since the workspace began to serve keeps it. So the
    stage can be stopped and run again at any time.

    MIGRATE_VECTOR_PREDS: only these predicates (comma separated). MIGRATE_VECTOR_SKIP: all
    but these.

    MIGRATE_VECTOR_REINDEX=1: the index of the predicates written is taken off first and put
    back, and built once, at the end (vector_index). While a write goes into an HNSW index
    every reader of the alpha, in any partition, waits for it: on production a page's
    queries took 2 to 4.5 s behind each batch of 50 where they take 0.3 alone, and the
    writes slow as the index grows. With no index the same vectors are written thousands a
    second and readers do not wait, nor while the index is built afterwards. Give
    MIGRATE_VECTOR_BATCH=500 with it.

    live: the alpha is serving (ACL on): the operator logs in to each partition."""
    start = time.time()
    if live:
        live_login(c, 0)
    sch = (c.dql("schema {}", ns=None if live else 0).get("data") or {}).get("schema") or []
    preds = sorted(p["predicate"] for p in sch if p.get("type") == "float32vector")
    if not preds:
        print("vectors: the schema has no vector predicate", flush=True)
        return keep_state(vectors=True)
    named = [x for x in os.environ.get("MIGRATE_VECTOR_PREDS", "").split(",") if x]
    if named:
        if [x for x in named if x not in preds]:
            raise SystemExit("vectors: not a vector predicate of the schema: %s" % ", ".join(x for x in named if x not in preds))
        preds = [x for x in preds if x in named]
    left = [x for x in os.environ.get("MIGRATE_VECTOR_SKIP", "").split(",") if x]
    if left:  # every vector predicate but these (ones already done)
        preds, named = [x for x in preds if x not in left], left
    reindex = os.environ.get("MIGRATE_VECTOR_REINDEX", "") == "1"
    if reindex:
        vector_index(c, live, preds, on=False)
    wanted = {p.encode() for p in preds}
    per = int(os.environ.get("MIGRATE_VECTOR_BATCH", "50"))
    s = state()
    registry = {e.get("name"): e["id"] for e in c.registry() if e.get("name")}
    only = set(x for x in os.environ.get("MIGRATE_ONLY", "").split(",") if x)
    total = failed = 0
    for key, v in sorted(s.get("loaded", {}).items(), key=lambda kv: kv[1]["triples"]):
        name, ns = v["name"], registry.get(v["name"])
        if ns is None or (only and name not in only):
            continue
        at = None if live else ns
        logged = time.time()
        if live:
            live_login(c, ns)
        # what the partition already holds, by predicate
        have = {}
        for pred in preds:
            rows = (c.dql("{ q(func: has(%s)) { uid } }" % pred, at).get("data") or {}).get("q") or []
            have[pred.encode()] = {int(r["uid"], 16) for r in rows}
        path = os.path.join(WORK, "rdf", "%s.rdf" % key)
        if not os.path.exists(path):
            print("vectors: %s: its file is not here (%s)" % (name, path), flush=True)
            failed += 1
            continue
        # The workspace's vectors, taken out of its file once into a file for each predicate,
        # so they can be written in an order that is chosen (MIGRATE_VECTOR_ORDER: the
        # predicates people search by first; the rest follow by name) and not the file's.
        side = os.path.join(WORK, "vectors", key)
        if not os.path.exists(os.path.join(side, "done")):
            os.makedirs(side, exist_ok=True)
            outs, t0 = {}, time.time()
            with open(path, "rb") as f:
                for line in f:
                    m = P.SUBJ.match(line)
                    if m and m.group(2) in wanted:
                        if m.group(2) not in outs:
                            outs[m.group(2)] = open(os.path.join(side, m.group(2).decode() + ".rdf"), "wb")
                        outs[m.group(2)].write(line)
            for o in outs.values():
                o.close()
            open(os.path.join(side, "done"), "w").write("%d\n" % len(outs))
            print("vectors: %s: its vectors read out of its file in %.0f s (%d predicates)" % (name, time.time() - t0, len(outs)), flush=True)
        first = [x for x in os.environ.get("MIGRATE_VECTOR_ORDER", "").split(",") if x]
        order = [x for x in first if x in preds] + [x for x in preds if x not in first]
        sent = skipped = 0
        buf, began = [], time.time()

        def flush_buf():
            nonlocal buf, sent, failed, logged
            if not buf:
                return
            if live and time.time() - logged > 240:
                live_login(c, ns)
                logged = time.time()
            err = send(c, at, b"".join(buf), attempts=20)
            if err:
                failed += 1
                print("vectors: %s: a batch was not written: %s" % (name, err), flush=True)
            else:
                sent += len(buf)
            buf = []

        for pred in order:
            ppath = os.path.join(side, pred + ".rdf")
            if not os.path.exists(ppath):
                continue
            there, p0, s0, k0, last, mark = have[pred.encode()], time.time(), sent, skipped, time.time(), sent
            with open(ppath, "rb") as f:
                for line in f:
                    m = P.SUBJ.match(line)
                    if int(m.group(1), 16) in there:
                        skipped += 1
                        continue
                    buf.append(line)
                    if len(buf) >= per:
                        flush_buf()
                        if sent - mark >= 5000:
                            print("vectors: %s: %s: %d written, the last %d at %.0f a second" % (
                                name, pred, sent - s0, sent - mark, (sent - mark) / max(time.time() - last, 1)), flush=True)
                            last, mark = time.time(), sent
            flush_buf()
            if sent - s0 or skipped - k0:
                print("vectors: %s: %s: %d written, %d were already there, in %.0f s" % (
                    name, pred, sent - s0, skipped - k0, time.time() - p0), flush=True)
        total += sent
        if sent or skipped:
            print("vectors: %s: %d written, %d were already there, in %.0f s" % (name, sent, skipped, time.time() - began), flush=True)
    print("vectors: %d written in %.0f s%s" % (total, time.time() - start, "; %d batches or files FAILED" % failed if failed else ""), flush=True)
    if reindex:
        vector_index(c, live, preds, on=True)
    keep_state(vectors=not failed and not named)


STAGES = [("catalogue", stage_catalogue), ("export", stage_export), ("split", stage_split), ("load", stage_load), ("verify", stage_verify),
          ("dangling", stage_dangling), ("signin", stage_signin), ("catprefs", stage_catprefs), ("anchors", stage_anchors),
          ("clean", stage_clean)]


def disk_mb(c):
    """What the alpha's data takes on disk."""
    total = 0
    for base, _, files in os.walk(os.path.join(c.alpha_dir(0), "p")):
        for name in files:
            try:
                total += os.path.getsize(os.path.join(base, name))
            except OSError:
                pass
    return total >> 20


def main():
    live = "--live" in sys.argv
    asked = [a for a in sys.argv[1:] if a != "--live"]
    if live:
        on = {"dangling": stage_dangling, "signin": stage_signin, "catprefs": stage_catprefs, "clean": stage_clean,
              "vectors": stage_vectors}
        if len(asked) != 1 or asked[0] not in on:
            raise SystemExit("--live is for `dangling`, `signin`, `catprefs`, `clean` or `vectors`, one at a time")
        if REMOTE:
            print("on the serving alpha at %s; this run's files are in %s" % (REMOTE, WORK), flush=True)
            began = time.time()
            try:
                return on[asked[0]](RemoteCluster(REMOTE, WORK), live=True)
            finally:
                timing = state().get("timing", {})
                t = timing.get(asked[0] + " (live)", {"seconds": 0, "runs": 0})
                t.update(seconds=round(t["seconds"] + time.time() - began, 1), runs=t["runs"] + 1)
                timing[asked[0] + " (live)"] = t
                keep_state(timing=timing)
        return on[asked[0]](Cluster(NAME, 700, flags=P.HEADER_MODE, fresh=False), live=True)
    if asked == ["vectors"]:
        with cluster() as c:
            c.wait_ready(0, timeout=900)
            return stage_vectors(c)
    unknown = [a for a in asked if a not in dict(STAGES)]
    if unknown:
        raise SystemExit(__doc__)
    if REMOTE:
        print("migrating the alpha at %s; this run's files are in %s" % (REMOTE, WORK), flush=True)
    elif not os.path.isdir(os.path.join(HOME, "alpha0")):
        if not os.environ.get("SPIKE_PLAYGROUND"):
            raise SystemExit("there is no playground yet: run web_stack.py up once")
        web_stack.copy()   # a rehearsal: a new copy of the source
    os.makedirs(WORK, exist_ok=True)
    done = state()
    with cluster() as c:
        c.wait_ready(0, timeout=900)
        for name, stage in STAGES:
            if asked and name not in asked:
                continue
            if not asked and (done.get(name) or (name == "load" and done.get("anchors"))):
                print("%s: already done" % name)
                continue
            began, before = time.time(), disk_mb(c)
            try:
                stage(c)
            finally:
                # the time a stage took over every run of it, and the data's size after it
                timing = state().get("timing", {})
                t = timing.get(name, {"seconds": 0, "runs": 0})
                t.update(seconds=round(t["seconds"] + time.time() - began, 1), runs=t["runs"] + 1,
                         disk_mb_before=t.get("disk_mb_before", before), disk_mb_after=disk_mb(c))
                timing[name] = t
                keep_state(timing=timing)
            done = state()
        timing = state().get("timing", {})
        if timing:
            print("timing: " + "; ".join("%s %.0f s (%d run%s, %d MB after)" % (
                n, timing[n]["seconds"], timing[n]["runs"], "" if timing[n]["runs"] == 1 else "s", timing[n]["disk_mb_after"])
                for n, _ in STAGES if n in timing), flush=True)


if __name__ == "__main__":
    main()
