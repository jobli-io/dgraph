"""Every workspace of the playground into its own partition (spike: a first cut of the
migration, run on the playground only; see web_stack.py).

The playground starts as a copy of the proof cluster: the restored dev data in the root
namespace, with one workspace also in a partition. A person who is in nine workspaces
would see nine rows on the selection page and get into one. This moves the rest, the way
proof_real.stage_extract moved the first, for every workspace at once:

  export   the root namespace is exported
  split    one pass says which workspace each record is in (`inWorkspace`, or the groups it
           is in; what says nothing goes with the record that reaches it), a second writes
           one file of triples per workspace, every ID kept
  load     each workspace gets a partition under its name and its triples; the copies of
           control-plane records are then taken out of it (catalogue.strip_partition)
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

  python3 web_migrate.py                  # all stages, in order; a stage already done is skipped
  python3 web_migrate.py load anchors     # only these
  python3 web_migrate.py dangling --live  # on the running playground, through tokens
  python3 web_migrate.py signin --live    # the same, for the sign-in clients' installs
"""
import concurrent.futures
import glob
import gzip
import json
import os
import re
import shutil
import sys
import time

import catalogue as K
import proof_real as P
from spikelib import Cluster
from web_stack import HOME, NAME

WORK = os.path.join(HOME, "migrate")
STATE = os.path.join(WORK, "state.json")
# Records of the control plane: they stay in the root namespace, and a workspace's walk does
# not go through them into other workspaces.
CONTROL = {b"IntegrationApp", b"IntegrationAppManifest", b"UserAccount", b"DeviceToken", b"NotificationPreference",
           b"CategoryPreference", b"GlobalPhoto", b"GlobalPhotoOwner"}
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


def stage_export(c):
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
                through_control = x in control
                for o in out_edges.get(x, ()):
                    if o in keep or o in refs:
                        continue
                    mine = belongs(o, ws)
                    if mine is False:
                        # another workspace's. Reached through a control-plane record (an app's list of
                        # everything it made, an account's profiles) it is not this workspace's business.
                        # Otherwise a user or an app is copied as a leaf and a record is left behind.
                        if through_control or o in groups or o in workspaces:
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
    del out_edges
    print("split: every workspace walked (%.0f s)" % (time.time() - start), flush=True)
    return {"where": where, "refs_of": refs_of, "stats": stats, "workspaces": workspaces, "names": names, "control": control,
            "typed": typed, "owner": owner}


def stage_split(c):
    files = state()["export"]
    start = time.time()
    a = assign(files)
    where, refs_of, stats, workspaces, names, control, owner = (a[k] for k in (
        "where", "refs_of", "stats", "workspaces", "names", "control", "owner"))
    done = {e.get("name") for e in c.registry()}
    os.makedirs(os.path.join(WORK, "rdf"), exist_ok=True)
    outs = {ws: open(os.path.join(WORK, "rdf", "%x.rdf" % ws), "wb") for ws in workspaces if names.get(ws) not in done}
    keeps = {ws: None for ws in workspaces}
    for line in root_lines(files):
        m = P.SUBJ.match(line)
        if not m or m.group(2).startswith(b"dgraph.graphql"):
            continue
        s = int(m.group(1), 16)
        e = P.EDGE.match(line)
        o = int(e.group(3), 16) if e else None
        for ws in where.get(s, ()):
            if ws not in outs:
                continue
            if e and ws not in where.get(o, ()) and ws not in refs_of.get(o, ()):
                continue
            outs[ws].write(line + b"\n")
            stats[ws]["triples"] += 1
        if not e:
            for ws in refs_of.get(s, ()):
                if ws in outs and ws not in where.get(s, ()):
                    outs[ws].write(line + b"\n")
                    stats[ws]["triples"] += 1
    for f in outs.values():
        f.close()
    del keeps
    # what leaves the root namespace afterwards: every record a workspace keeps, but the control plane's
    gone = sorted(x for x in where if x not in control)
    with open(os.path.join(WORK, "migrated.txt"), "w") as f:
        f.write("\n".join("%x" % x for x in gone))
    orphans = len(set(owner) - set(where))
    keep_state(split={"%x" % ws: v for ws, v in stats.items()}, to_remove=len(gone), already=sorted(n for n in done if n))
    big = sorted(stats.values(), key=lambda v: -v["triples"])[:6]
    print("split: %d workspaces to load, %d triples in all; the largest: %s" % (
        len(outs), sum(v["triples"] for v in stats.values()), ", ".join("%s %d" % (v["name"], v["triples"]) for v in big)))
    print("split: %d records leave the root namespace afterwards; %d that name a workspace which is not there stay (%.0f s)" % (
        len(gone), orphans, time.time() - start), flush=True)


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


def stage_load(c):
    s = state()
    loaded = s.get("loaded", {})
    registry = {e.get("name"): e["id"] for e in c.registry() if e.get("name")}
    todo = sorted(((k, v) for k, v in s["split"].items() if v["name"] and v["name"] not in s["already"] and k not in loaded),
                  key=lambda kv: kv[1]["triples"])
    start, failed = time.time(), []
    with concurrent.futures.ThreadPoolExecutor(8) as pool:
        for i, (key, v) in enumerate(todo):
            name = v["name"]
            ns = registry.get(name) or c.add_partition(name)
            path = os.path.join(WORK, "rdf", "%s.rdf" % key)
            errs = [e for e in pool.map(lambda b: send(c, ns, b), batches(path)) if e]
            if errs:
                failed.append((name, errs[0]))
                print("load: %s was not loaded whole: %s" % (name, errs[0]), flush=True)
                continue
            stripped = K.strip_partition(c, ns)
            loaded[key] = {"name": name, "namespace": ns, "triples": v["triples"], "removed": sum(stripped["removed"].values())}
            if i % 20 == 19 or v["triples"] > 500000:
                keep_state(loaded=loaded)
                print("load: %d of %d workspaces, last %s (%d triples), %.0f s" % (i + 1, len(todo), name, v["triples"], time.time() - start),
                      flush=True)
    keep_state(loaded=loaded)
    print("load: %d workspaces in their partitions, %d triples, %.0f s; %d failed" % (
        len(loaded), sum(v["triples"] for v in loaded.values()), time.time() - start, len(failed)), flush=True)
    if failed:
        raise SystemExit("not every workspace was loaded: %s" % failed[:3])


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


def dangling_edges(c):
    """(workspace, the edge as a triple, its predicate) for every edge, in a workspace's
    records, to a record with no type, where the type the edge leads to has a query rule."""
    ruled = ruled_predicates(P.get_schema(c))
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


def remove(c, uids, label):
    start = time.time()
    chunks = [b"\n".join(b"<0x%s> * * ." % u.encode() for u in uids[i:i + 1000]) for i in range(0, len(uids), 1000)]
    with concurrent.futures.ThreadPoolExecutor(8) as pool:
        errs = [e for e in pool.map(lambda b: send(c, 0, b, delete=True), chunks) if e]
    print("%s: %d records removed from the root namespace in %.0f s%s" % (
        label, len(uids), time.time() - start, "; %d batches failed: %s" % (len(errs), errs[0]) if errs else ""), flush=True)
    return not errs


def stage_anchors(c):
    d = c.dql("{ w(func: type(Workspace)) { uid } u(func: type(User)) { uid } }", ns=0).get("data") or {}
    uids = [x["uid"][2:] for k in ("w", "u") for x in d.get(k) or []]
    ok = remove(c, uids, "anchors")
    left = c.dql("{ w(func: type(Workspace)) { count(uid) } u(func: has(User.userId)) { count(uid) } e(func: has(User.email)) { count(uid) } }",
                 ns=0).get("data")
    print("anchors: left in the root namespace: %s" % json.dumps(left), flush=True)
    keep_state(anchors=ok)


def stage_clean(c):
    uids = open(os.path.join(WORK, "migrated.txt")).read().split()
    ok = remove(c, uids, "clean")
    left = c.dql("{ all(func: has(dgraph.type)) { count(uid) } c(func: type(Candidate)) { count(uid) } j(func: type(Job)) { count(uid) } "
                 "apps(func: type(IntegrationApp)) { count(uid) } accounts(func: type(UserAccount)) { count(uid) } }", ns=0).get("data")
    print("clean: left in the root namespace: %s" % json.dumps(left), flush=True)
    keep_state(clean=ok)


STAGES = [("export", stage_export), ("split", stage_split), ("load", stage_load), ("dangling", stage_dangling),
          ("signin", stage_signin), ("catprefs", stage_catprefs), ("anchors", stage_anchors), ("clean", stage_clean)]


def main():
    live = "--live" in sys.argv
    asked = [a for a in sys.argv[1:] if a != "--live"]
    if live:
        on = {"dangling": stage_dangling, "signin": stage_signin, "catprefs": stage_catprefs}
        if len(asked) != 1 or asked[0] not in on:
            raise SystemExit("--live is for `dangling`, `signin` or `catprefs`, one at a time")
        return on[asked[0]](Cluster(NAME, 700, flags=P.HEADER_MODE, fresh=False), live=True)
    unknown = [a for a in asked if a not in dict(STAGES)]
    if unknown:
        raise SystemExit(__doc__)
    if not os.path.isdir(os.path.join(HOME, "alpha0")):
        raise SystemExit("there is no playground yet: run web_stack.py up once")
    done = state()
    with cluster() as c:
        c.wait_ready(0, timeout=900)
        for name, stage in STAGES:
            if asked and name not in asked:
                continue
            if not asked and (done.get(name) or (name == "load" and done.get("anchors"))):
                print("%s: already done" % name)
                continue
            stage(c)
            done = state()


if __name__ == "__main__":
    main()
