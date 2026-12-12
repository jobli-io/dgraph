"""The Trash that was there before deletions, brought to what the schema now declares.

Before this release a soft delete was a flag on each record, set by whoever called. The
release's engine records a delete as a deletion (the unit of @softDelete), takes what a
record owns with it, and takes its notes, tasks and attachments when nothing else holds
them. Records trashed before it have none of that. This puts them right, in every
partition, from what the data itself says:

  dangling   edges to a record that is gone (a node with no type), on the edges the
             schema declares for the Trash and on every edge that leads to a type that
             goes to the Trash or to an audit record: removed.
  stamps     a live record that still carries the time of an old delete: the time is
             taken off, as a restore does today.
  types      records of the types that go to the Trash are given the interface's name
             (dgraph.type), so that a query of the interface finds them.
  deletions  every record in the Trash with no deletion is given one. Records go into one
             deletion when one mutation deleted them (the same person, from the same app,
             at the same millisecond), or when one owns or holds the other and the same
             person deleted both within LINK_WINDOW seconds (60). Nothing else is put
             together: deletes a few seconds apart are a person working down a list. Who
             and when come from the record's audit trail. Records that say no time (and so
             nobody's delete can be told from another's) are one deletion for the workspace,
             dated at this run, rather than one each. The records nothing in their deletion owns are marked as
             the ones that were picked.
  audit      an audit record (the record of a create or of an update) whose record is gone:
             removed, with the edges that lead to it. A record deleted for good takes its
             audit records with it today; these are what earlier deletes left. And an
             audit record that several records list (an update of many records in one
             mutation wrote one for them all, before the engine wrote one apiece): each
             record that lists it is given a copy of its own, so that a delete of one of
             them takes that one's entry and not everyone's.
  items      a live note, task or attachment (an edge declared soft and onlyIfOrphan)
             whose every holder is in the Trash goes there too, into the deletion of the
             holder that was deleted last, with that holder's time.

It does not decide what is a person's to decide. Live records under an owner that is in
the Trash (a live job under a deleted company) are left as they are and listed, with the
deletion that would take them: `trashRecordDeletion` takes them, `restore{X}` of the owner
is the other way out.

  report   reads only: for each partition what each stage would do, and what is left.
  apply    does it, stage by stage, each write conditional on the records still being as
           they were read. Run again, it goes on from what is there: it plans from the
           data, and keeps no state of its own.
  verify   reads only: what is left that is not right. Exits 1 if anything is.

  MIGRATE_ALPHA           the alpha's HTTP address
  DGRAPH_GROOT_PASSWORD   the operator's password (ACL on); read from the environment only
  ONLY=a,b                only these workspaces (namespace names)
  STAGES="dangling audit stamps types deletions items"   the stages to run, in this order
  CHUNK=1000              records in one transaction
  PAUSE=0                 seconds to wait between transactions
  OUT=<folder>            where the plan and the lists are kept (ids only)

What a deletion is made of is read from the schema the alpha serves (@softDelete and
@cascadeDelete), so it follows the declarations. What a deletion record carries beside
that (its workspace, who made it, from which app) is Jobli's, and named below.
"""
import collections
import datetime
import json
import os
import re
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))

LINK_WINDOW = float(os.environ.get("LINK_WINDOW", "60"))
CHUNK = int(os.environ.get("CHUNK", "1000"))
PAUSE = float(os.environ.get("PAUSE", "0"))
GROUP_MAX = int(os.environ.get("GROUP_MAX", "20000"))
STAGES = ("dangling", "audit", "stamps", "types", "deletions", "items")

# What a deletion record carries that the declarations do not say: Jobli's own fields.
WORKSPACE_TYPE, IN_WORKSPACE = "Workspace", "WorkspaceMember.inWorkspace"
CREATED_AT, UPDATED_AT = "Recordable.createdAt", "Recordable.updatedAt"
CREATED_BY, HAS_CREATED, PERSON_TYPE = "Recordable.createdBy", "User.hasCreated", "User"
FROM_SOURCE = "Recordable.fromSource"
FALSE_FLAGS = ("Recordable.createdByAi", "Recordable.updatedByAi")
# The audit trail: the update that set the flag says who and from where.
# An audit record belongs to the record it is of (the edge back to it), and is listed by who
# made the change and by the automation activity that did: (type, edge to its record, the
# record's edge to it, lists it is on).
AUDIT_PARTS = (
    ("UpdateRecord", "UpdateRecord.forResource", "Recordable.hasUpdateRecord",
     (("UpdateRecord.updatedBy", "User.hasUpdateHistory"), ("UpdateRecord.hasActivity", "AutomationActivity.hasUpdatedRecord"))),
    ("CreateRecord", "CreateRecord.forResource", "Recordable.hasCreateRecord", (("CreateRecord.hasActivity", "AutomationActivity.hasCreatedRecord"),)),
)
AUDIT, AUDIT_AT, AUDIT_BY, AUDIT_SOURCE, AUDIT_PATCH = (
    "Recordable.hasUpdateRecord", "UpdateRecord.updatedAt", "UpdateRecord.updatedBy", "UpdateRecord.fromSource", "UpdateRecord.setPatch")


# ---------------------------------------------------------------- the declarations

DECL = re.compile(r"^(type|interface|union|enum|input|scalar|directive) (\w+)", re.M)
FIELD = re.compile(r"^    (\w+)(?:\([^)]*\))?: (\[?)(\w+)", re.M)


def declarations(schema):
    """What the schema declares for the Trash, read from its text."""
    schema = re.sub(r"^\s*#.*$", "", schema, flags=re.M)
    marks = [(m.start(), m.group(1), m.group(2)) for m in DECL.finditer(schema)]
    blocks = {}
    for i, (at, kind, name) in enumerate(marks):
        if kind in ("type", "interface"):
            blocks[name] = (kind, schema[at:marks[i + 1][0] if i + 1 < len(marks) else len(schema)])

    def implements(name):
        head = blocks[name][1].split("\n", 1)[0]
        return re.findall(r"\w+", head.split("implements", 1)[1].split("@")[0].split("{")[0]) if "implements" in head else []

    def fields(name):
        text = blocks[name][1]
        starts = list(FIELD.finditer(text))
        for i, f in enumerate(starts):
            yield f.group(1), f.group(3), text[f.start():starts[i + 1].start() if i + 1 < len(starts) else len(text)]

    def directive(text, name):
        m = re.search(r"@%s\(([^)]*)\)" % name, text)
        return None if not m else dict(re.findall(r"(\w+):\s*\"?([\w.]+)\"?", m.group(1)))

    def head(name):
        text = blocks[name][1]
        first = FIELD.search(text)
        return text[:first.start()] if first else text

    def declared_in(typ, field):
        """The predicate of a field of a type: named for the type or the interface that declares it."""
        for b in [typ] + implements(typ):
            if b in blocks and any(n == field for n, _, _ in fields(b)):
                return "%s.%s" % (b, field)
        return None

    d = {"flag": None, "at": None, "unit": None}
    for name in blocks:
        cfg = directive(head(name), "softDelete")
        if not cfg:
            continue
        if cfg.get("unit"):
            if d["unit"]:
                raise SystemExit("two unit declarations (%s and %s): this handles one" % (d["interface"], name))
            unit_type = next(t for n, t, _ in fields(name) if n == cfg["unit"])
            unit_field = next(text for n, _, text in fields(name) if n == cfg["unit"])
            inverse = (directive(unit_field, "hasInverse") or {}).get("field")
            d.update(interface=name, unit="%s.%s" % (name, cfg["unit"]), unit_type=unit_type,
                     unit_types=[unit_type] + implements(unit_type),
                     holds=declared_in(unit_type, inverse) if inverse else None,
                     picked="%s.%s" % (name, cfg["picked"]) if cfg.get("picked") else None)
        if cfg.get("flag"):
            if d["flag"]:
                raise SystemExit("two flag declarations: this handles one")
            d.update(flag="%s.%s" % (name, cfg["flag"]), at="%s.%s" % (name, cfg["at"]) if cfg.get("at") else None)
    if not d["flag"] or not d["unit"] or not d["holds"]:
        raise SystemExit("the schema the alpha serves declares no deletion (@softDelete with a unit): the release is not loaded here")
    d["types"] = sorted(n for n, (kind, _) in blocks.items() if kind == "type" and d["interface"] in implements(n))
    d["owned"], d["items"] = [], []
    for name in blocks:
        for field, target, text in fields(name):
            cfg = directive(text, "cascadeDelete")
            if not cfg or cfg.get("soft") != "true":
                continue
            edge = {"pred": "%s.%s" % (name, field), "to": target}
            if cfg.get("onlyIfOrphan") == "true":
                back = (directive(text, "hasInverse") or {}).get("field")
                edge["back"] = declared_in(target, back) if back else None
                if not edge["back"]:
                    raise SystemExit("%s names no inverse: the holders of a %s cannot be read" % (edge["pred"], target))
                d["items"].append(edge)
            else:
                d["owned"].append(edge)
    # every edge that leads to a type that goes to the Trash, to its interface, to the deletion, or to an audit record
    going = set(d["types"]) | {d["interface"], d["unit_type"]} | {part[0] for part in AUDIT_PARTS}
    d["edges_to_trashable"] = sorted({"%s.%s" % (name, field) for name in blocks for field, target, _ in fields(name) if target in going}
                                     | {e["back"] for e in d["items"]})
    return d


# ---------------------------------------------------------------- the alpha

class Alpha:
    def __init__(self):
        from spikelib import RemoteCluster
        url = os.environ.get("MIGRATE_ALPHA", "").strip()
        if not url:
            raise SystemExit("MIGRATE_ALPHA names the alpha")
        self.out = os.environ.get("OUT") or os.environ.get("MIGRATE_WORK") or "/tmp/trash-backfill"
        self.c = RemoteCluster(url, self.out)
        self.acl = bool(os.environ.get("DGRAPH_GROOT_PASSWORD"))
        self.ns, self.logged = None, 0

    def login(self, ns):
        """The operator's token for a namespace; the password goes as a variable, never in the query's text."""
        self.ns = ns
        if not self.acl:
            return
        self.c.acl = None
        r = self.c.post("/admin", json.dumps({
            "query": "mutation($p: String!, $n: Int!) { login(userId: \"groot\", password: $p, namespace: $n) { response { accessJWT } } }",
            "variables": {"p": os.environ["DGRAPH_GROOT_PASSWORD"], "n": ns}}))
        self.c.acl = (((r.get("data") or {}).get("login") or {}).get("response") or {}).get("accessJWT")
        if not self.c.acl:
            raise SystemExit("could not log in as the operator to namespace %d: %s" % (ns, json.dumps(r.get("errors"))[:200]))
        self.logged = time.time()

    def fresh(self):
        if self.acl and time.time() - self.logged > 240:        # an access token is short-lived
            self.login(self.ns)

    def at(self):
        return None if self.acl else self.ns

    def q(self, query):
        self.fresh()
        r = self.c.dql(query, ns=self.at())
        if r.get("errors"):
            raise SystemExit("query failed (namespace %s): %s\n%s" % (self.ns, json.dumps(r["errors"])[:400], query[:600]))
        return r.get("data") or {}

    def upsert(self, query, mutations, attempts=8):
        """One transaction: the query's blocks, and each mutation under its own condition.
        Returns the new nodes by their names (a mutation whose condition did not hold made none)
        and the query's answers."""
        self.fresh()
        body = "upsert {\n query {\n%s\n }\n%s\n}" % (query, "\n".join(
            " mutation %s{ %s {\n%s\n } }" % ("@if(%s) " % cond if cond else "", verb, rdf) for cond, verb, rdf in mutations))
        msg = ""
        for attempt in range(attempts):
            r = self.c.post("/mutate?commitNow=true", body, self.at(), "application/rdf")
            if not r.get("errors"):
                data = r.get("data") or {}
                if PAUSE:
                    time.sleep(PAUSE)
                return data.get("uids") or {}, data.get("queries") or {}
            msg = r["errors"][0].get("message", "")[:300]
            if "retry" not in msg.lower() and "abort" not in msg.lower():
                break
            time.sleep(0.2 * (attempt + 1))
        raise SystemExit("a write failed (namespace %s): %s" % (self.ns, msg))

    def schema(self):
        self.login(0)
        r = self.c.post("/admin", json.dumps({"query": "{ getGQLSchema { schema } }"}))
        text = ((r.get("data") or {}).get("getGQLSchema") or {}).get("schema")
        if not text:
            raise SystemExit("the alpha gave no schema: %s" % json.dumps(r.get("errors"))[:200])
        return text

    def partitions(self):
        self.login(0)
        return sorted((e["name"], e["id"]) for e in self.c.registry() if isinstance(e, dict) and e.get("name") and e.get("id"))


def uids(xs):
    return ", ".join(sorted(xs))


def chunks(xs, n):
    xs = list(xs)
    for i in range(0, len(xs), n):
        yield xs[i:i + n]


def stamp(s):
    """A stored time as seconds, to the millisecond."""
    if not s:
        return None
    m = re.match(r"(.*?)(\.\d+)?(Z|[+-]\d\d:\d\d)$", s)
    if not m:
        return None
    zone = "+00:00" if m.group(3) == "Z" else m.group(3)
    whole = datetime.datetime.fromisoformat(m.group(1) + zone).timestamp()
    return round(whole + float((m.group(2) or ".0")[:4]), 3)


# ---------------------------------------------------------------- reading a partition

class Partition:
    def __init__(self, a, d, name, ns, now):
        self.a, self.d, self.name, self.ns, self.now = a, d, name, ns, now
        self.flagged = "eq(%s, true)" % d["flag"]
        self.live = "NOT eq(%s, true)" % d["flag"]

    def ready(self):
        """The partition knows the predicates, and holds one workspace."""
        preds = [self.d["unit"], self.d["holds"], self.d["flag"]]
        have = {p["predicate"] for p in self.a.q("schema(pred: [%s]) { type }" % ", ".join(preds)).get("schema") or []}
        if set(preds) - have:
            return "its schema has no %s" % ", ".join(sorted(set(preds) - have))
        ws = self.a.q("{ q(func: type(%s)) { uid } }" % WORKSPACE_TYPE).get("q") or []
        if len(ws) != 1:
            return "it holds %d workspaces" % len(ws)
        self.workspace = ws[0]["uid"]
        return None

    def pages(self, typ, filt, body, size=5000):
        after = "0x0"
        while True:
            rows = self.a.q("{ q(func: type(%s), first: %d, after: %s) @filter(%s) { uid %s } }" % (typ, size, after, filt, body)).get("q") or []
            yield from rows
            if len(rows) < size:
                return
            after = rows[-1]["uid"]

    # -- dangling
    def dangling(self):
        """(holder, predicate, what it points at) for each edge to a node with no type."""
        known = {p["predicate"] for p in self.a.q("schema(pred: [%s]) { type }" % ", ".join(self.d["edges_to_trashable"])).get("schema") or []
                 if p.get("type") == "uid"}
        out = []
        for pred in sorted(known):
            rows = self.a.q("{ q(func: has(%s)) @cascade { uid e: %s @filter(NOT has(dgraph.type)) { uid } } }" % (pred, pred)).get("q") or []
            for r in rows:
                es = r["e"] if isinstance(r["e"], list) else [r["e"]]
                out += [(r["uid"], pred, e["uid"]) for e in es]
        return out

    # -- audit
    def audit_without_a_record(self, typ, of, held_by, lists):
        """Audit records of a type whose record is gone: the edge to it is not there, or leads
        to a node with no type, and no record that is there lists it."""
        body = " ".join("l%d: %s { uid }" % (i, to) for i, (to, _) in enumerate(lists))
        out = []
        for r in self.pages(typ, "NOT has(%s)" % of, body):
            out.append(r)
        rows = self.a.q("{ var(func: type(%s)) { x as %s @filter(NOT has(dgraph.type)) } q(func: type(%s)) @filter(uid_in(%s, uid(x))) { uid %s } }"
                        % (typ, of, typ, of, body)).get("q") or []
        out += rows
        listed = set()
        for part in chunks([r["uid"] for r in out], 5000):
            listed |= {r["uid"] for r in self.a.q("{ var(func: has(%s)) @filter(has(dgraph.type)) { k as %s @filter(uid(%s)) } q(func: uid(k)) { uid } }"
                                                  % (held_by, held_by, uids(part))).get("q") or []}
        return [r for r in out if r["uid"] not in listed]

    def audit_shared(self, typ, held_by):
        """Audit records of a type that more than one record lists, with how many list each."""
        rows = self.a.q("""{
  var(func: has(%s)) { one as math(1) %s @filter(type(%s)) { n as math(one) } }
  q(func: uid(n)) @filter(gt(val(n), 1)) { uid n: val(n) }
}""" % (held_by, held_by, typ)).get("q") or []
        return {r["uid"]: int(r["n"]) for r in rows}

    def audit_holders(self, uid, held_by, of):
        """The records that list an audit record, and the record it says it is of."""
        d = self.a.q("{ h(func: has(%s)) @filter(uid_in(%s, %s)) { uid } a(func: uid(%s)) { of: %s { uid } } }"
                     % (held_by, held_by, uid, uid, of))
        mine = [(x.get("of") or {}) for x in d.get("a") or []]
        of_uid = None
        if mine:
            o = mine[0]
            of_uid = (o[0] if isinstance(o, list) and o else o).get("uid") if o else None
        return sorted(h["uid"] for h in d.get("h") or []), of_uid

    def audit_values(self, uid):
        """What an audit record holds, as triples to write on a copy: (predicate, value, is an edge)."""
        d = (self.a.q("{ q(func: uid(%s)) { dgraph.type expand(_all_) { uid } } }" % uid).get("q") or [{}])[0]
        out = []
        for pred, v in d.items():
            if pred == "uid":
                continue
            for one in (v if isinstance(v, list) else [v]):
                if isinstance(one, dict):
                    if one.get("uid"):
                        out.append((pred, one["uid"], True))
                else:
                    out.append((pred, one, False))
        return out

    # -- stamps
    def stale_stamps(self):
        """Live records that carry the time, the deletion or the mark of a delete."""
        out = collections.defaultdict(list)
        for p in (self.d["at"], self.d["unit"], self.d["picked"]):
            if not p:
                continue
            for t in self.d["types"]:
                for r in self.pages(t, "%s AND has(%s)" % (self.live, p), ""):
                    out[p].append(r["uid"])
        return out

    # -- types
    def untyped(self, typ):
        return [r["uid"] for r in self.pages(typ, "NOT type(%s)" % self.d["interface"], "", size=20000)]

    # -- deletions
    def went_with_a_record_that_has_no_deletion(self):
        """Items in the Trash on a record that is in the Trash and is of a type with no deletion
        (a chat message's attachment). The engine sends such an item to the Trash with its
        record and gives it no deletion, the record having none; it is left the same here."""
        d, out = self.d, set()
        other = " AND ".join("NOT type(%s)" % t for t in d["types"])
        for e in d["items"]:
            rows = self.a.q("{ var(func: %s) @filter(has(%s) AND %s) { x as %s @filter(%s AND NOT has(%s)) } q(func: uid(x)) { uid } }"
                            % (self.flagged, e["pred"], other, e["pred"], self.flagged, d["unit"])).get("q") or []
            out |= {r["uid"] for r in rows}
        return out

    def trashed_without_a_deletion(self):
        d, recs = self.d, {}
        apart = self.went_with_a_record_that_has_no_deletion()
        # an edge is on a type when the type, or an interface it implements, declares it: asked of
        # every type, and an edge a type does not have answers nothing
        edges = sorted({e["pred"] for e in d["owned"] + d["items"]})
        body = "at: %s %s audit: %s @filter(regexp(%s, /\"deleted\": ?\"?true/)) { at: %s by: %s { uid } source: %s { uid } }" % (
            d["at"] or "uid", " ".join("%s { uid }" % p for p in edges), AUDIT, AUDIT_PATCH, AUDIT_AT, AUDIT_BY, AUDIT_SOURCE)
        for t in d["types"]:
            for r in self.pages(t, "%s AND NOT has(%s)" % (self.flagged, d["unit"]), body):
                if r["uid"] in apart:
                    continue
                at = stamp(r.get("at"))
                audit = sorted((x for x in r.get("audit") or [] if stamp(x.get("at")) is not None), key=lambda x: stamp(x["at"]))
                last = audit[-1] if audit else None
                # the audit record counts as this delete's when it is of the same moment
                if last and at is not None and abs(stamp(last["at"]) - at) > 60:
                    last = None
                recs[r["uid"]] = {
                    "type": t, "at": at, "at_text": r.get("at"),
                    "by": ((last or {}).get("by") or {}).get("uid"), "source": ((last or {}).get("source") or {}).get("uid"),
                    "audited": bool(last),
                    "under": [k["uid"] for p in edges for k in (r.get(p) if isinstance(r.get(p), list) else [r[p]] if r.get(p) else [])],
                }
        return recs

    def plan_deletions(self, recs):
        """The records put into groups, one deletion each."""
        parent = {u: u for u in recs}

        def find(u):
            while parent[u] != u:
                parent[u] = parent[parent[u]]
                u = parent[u]
            return u

        def union(a, b):
            ra, rb = find(a), find(b)
            if ra != rb:
                parent[max(ra, rb)] = min(ra, rb)

        same, joined = {}, {"one mutation": 0, "owner and owned": 0, "no time": 0}
        undated = None
        for u, r in sorted(recs.items()):
            if r["at"] is None:
                # nothing tells one such delete from another: they are one deletion
                if undated is None:
                    undated = u
                else:
                    union(u, undated)
                    joined["no time"] += 1
                continue
            key = (r["at"], r["by"], r["source"])
            if key in same:
                union(u, same[key])
                joined["one mutation"] += 1
            else:
                same[key] = u
        owner_of = collections.defaultdict(set)
        for u, r in recs.items():
            for k in r["under"]:
                if k not in recs:
                    continue
                owner_of[k].add(u)
                o = recs[k]
                if r["by"] and r["by"] == o["by"] and r["at"] is not None and o["at"] is not None and abs(r["at"] - o["at"]) <= LINK_WINDOW:
                    if find(u) != find(k):
                        joined["owner and owned"] += 1
                    union(u, k)
        groups = collections.defaultdict(list)
        for u in recs:
            groups[find(u)].append(u)
        plan = []
        for members in groups.values():
            members.sort(key=lambda u: int(u, 16))
            inside = set(members)
            roots = [u for u in members if not (owner_of[u] & inside)] or members
            dated = [recs[u] for u in roots if recs[u]["at"] is not None] or [recs[u] for u in members if recs[u]["at"] is not None]
            first = min(dated, key=lambda r: r["at"]) if dated else None
            who = next((recs[u] for u in roots if recs[u]["by"]), None) or next((recs[u] for u in members if recs[u]["by"]), None)
            source = next((recs[u]["source"] for u in roots + members if recs[u]["source"]), None)
            top = set(roots)
            for part in chunks(members, GROUP_MAX):
                plan.append({"records": part, "picked": [u for u in part if u in top],
                             "at": first["at_text"] if first else self.now, "by": who["by"] if who else None, "source": source,
                             "undated": [u for u in part if recs[u]["at"] is None]})
        plan.sort(key=lambda g: int(g["records"][0], 16))
        return plan, joined

    # -- items
    def stranded(self, edge):
        """Live items of an edge with no holder that stays, and for each the holder deleted last."""
        d = self.d
        rows = self.a.q("""{
  var(func: %s) @filter(has(%s)) { c as %s @filter(%s) }
  var(func: uid(c)) { %s @filter(%s) { o as uid } }
  var(func: uid(o)) { k as %s @filter(uid(c)) }
  s as var(func: uid(c)) @filter(NOT uid(k))
  q(func: %s) @filter(has(%s)) { uid at: %s unit: %s { uid } items: %s @filter(uid(s)) { uid } }
}""" % (self.flagged, edge["pred"], edge["pred"], self.live, edge["back"], self.live, edge["pred"],
                        self.flagged, edge["pred"], d["at"] or "uid", d["unit"], edge["pred"])).get("q") or []
        best = {}
        for h in rows:
            items = h.get("items") or []
            unit = h.get("unit")
            unit = (unit[0] if isinstance(unit, list) else unit or {}).get("uid")
            for i in items if isinstance(items, list) else [items]:
                cur = best.get(i["uid"])
                at = stamp(h.get("at")) or 0
                if cur is None or at > cur["when"] or (at == cur["when"] and int(h["uid"], 16) > int(cur["holder"], 16)):
                    best[i["uid"]] = {"holder": h["uid"], "unit": unit, "at": h.get("at"), "when": at}
        return best

    # -- loose
    def loose(self):
        """Live records under an owner in the Trash: per edge, the owners with their deletion and what is live under each."""
        out = {}
        for e in self.d["owned"]:
            rows = self.a.q("{ q(func: %s) @filter(has(%s)) @cascade { uid unit: %s { uid } under: %s @filter(%s) { uid } } }"
                            % (self.flagged, e["pred"], self.d["unit"], e["pred"], self.live)).get("q") or []
            if rows:
                out[e["pred"]] = [{"owner": r["uid"], "deletion": (r["unit"][0] if isinstance(r["unit"], list) else r["unit"])["uid"],
                                   "live": [k["uid"] for k in (r["under"] if isinstance(r["under"], list) else [r["under"]])]} for r in rows]
            # owners that have no deletion yet (before the deletions stage) are counted too
            rows = self.a.q("{ q(func: %s) @filter(has(%s) AND NOT has(%s)) @cascade { uid under: %s @filter(%s) { uid } } }"
                            % (self.flagged, e["pred"], self.d["unit"], e["pred"], self.live)).get("q") or []
            if rows:
                out.setdefault(e["pred"], []).extend({"owner": r["uid"], "deletion": None,
                                                      "live": [k["uid"] for k in (r["under"] if isinstance(r["under"], list) else [r["under"]])]} for r in rows)
        return out


# ---------------------------------------------------------------- writing

def write_dangling(p, edges):
    done = 0
    for part in chunks(edges, CHUNK):
        targets = sorted({o for _, _, o in part})
        # only while what is pointed at still has no type
        _, ans = p.a.upsert("  t as var(func: uid(%s)) @filter(has(dgraph.type))\n  n(func: uid(t)) { count(uid) }" % uids(targets),
                            [("eq(len(t), 0)", "delete", "\n".join("<%s> <%s> <%s> ." % e for e in part))])
        if not (ans.get("n") or [{}])[0].get("count"):
            done += len(part)
    return done


def write_audit(p, typ, of, lists, rows):
    done = 0
    for part in chunks(rows, CHUNK):
        us = [r["uid"] for r in part]
        # still of this type, and still with no record: no edge to one, or an edge to a node with no type
        query = ("  c as var(func: uid(%s)) @filter(type(%s)) { %s @filter(has(dgraph.type)) { k as uid } }\n"
                 "  v as var(func: uid(c)) @filter(NOT uid_in(%s, uid(k)))") % (uids(us), typ, of, of)
        mutations = [("gt(len(v), 0)", "delete", "uid(v) * * .")]
        for i, (_, back) in enumerate(lists):
            edges = []
            for r in part:
                held = r.get("l%d" % i)
                for h in (held if isinstance(held, list) else [held] if held else []):
                    edges.append((h["uid"], r["uid"]))
            for n, (holder, u) in enumerate(edges):
                query += "\n  e%d_%d as var(func: uid(v)) @filter(uid(%s))" % (i, n, u)
                mutations.append(("gt(len(e%d_%d), 0)" % (i, n), "delete", "<%s> <%s> <%s> ." % (holder, back, u)))
        p.a.upsert(query, mutations)
        done += len(part)
    return done


def rdf_value(v):
    if isinstance(v, bool):
        return '"%s"' % ("true" if v else "false")
    return json.dumps(v if isinstance(v, str) else str(v))


def write_audit_apiece(p, typ, of, held_by, lists, uid):
    """Gives each record that lists a shared audit record a copy of its own, and leaves the
    first with the one that is there. Returns the copies made."""
    holders, of_uid = p.audit_holders(uid, held_by, of)
    if len(holders) < 2:
        return 0
    keeps = of_uid if of_uid in holders else holders[0]
    values = [(pred, v, edge) for pred, v, edge in p.audit_values(uid) if pred != of]
    back = {to: inv for to, inv in lists}
    made = 0
    for part in chunks([h for h in holders if h != keeps], 200):
        query = ["  a as var(func: uid(%s)) @filter(type(%s))" % (uid, typ)]
        mutations = []
        for i, h in enumerate(part):
            # while the record still lists the shared one
            query.append("  h%d as var(func: uid(%s)) @filter(uid_in(%s, %s))" % (i, h, held_by, uid))
            c = "_:c%d" % i
            rdf = ["%s <%s> %s ." % (c, pred, ("<%s>" % v) if edge else rdf_value(v)) for pred, v, edge in values]
            rdf += ["%s <%s> <%s> ." % (c, of, h), "<%s> <%s> %s ." % (h, held_by, c)]
            rdf += ["<%s> <%s> %s ." % (v, back[pred], c) for pred, v, edge in values if edge and pred in back]
            cond = "eq(len(a), 1) AND eq(len(h%d), 1)" % i
            mutations.append((cond, "set", "\n".join(rdf)))
            mutations.append((cond, "delete", "<%s> <%s> <%s> ." % (h, held_by, uid)))
        new, _ = p.a.upsert("\n".join(query), mutations)
        made += len(new)
    # the one that is left is of the record that keeps it
    if of_uid != keeps:
        p.a.upsert("  a as var(func: uid(%s)) @filter(type(%s))" % (uid, typ),
                   [("eq(len(a), 1)", "set", "<%s> <%s> <%s> ." % (uid, of, keeps))])
    return made


def write_stamps(p, stale):
    done = 0
    for pred, us in stale.items():
        for part in chunks(us, CHUNK):
            p.a.upsert("  v as var(func: uid(%s)) @filter(%s AND has(%s))" % (uids(part), p.live, pred),
                       [("gt(len(v), 0)", "delete", "uid(v) <%s> * ." % pred)])
            done += len(part)
    return done


def write_types(p, typ, us):
    done = 0
    for part in chunks(us, CHUNK * 5):
        # a record removed since it was read is not given a type: that would leave a node of nothing but the name
        p.a.upsert("  v as var(func: uid(%s)) @filter(type(%s) AND NOT type(%s))" % (uids(part), typ, p.d["interface"]),
                   [("gt(len(v), 0)", "set", "uid(v) <dgraph.type> \"%s\" ." % p.d["interface"])])
        done += len(part)
    return done


def write_deletions(p, plan):
    """Each group in one transaction, several groups a request. Returns (made, changed meanwhile)."""
    d, made, skipped = p.d, 0, 0
    people = sorted({g["by"] for g in plan if g["by"]})
    real = set()
    for part in chunks(people, 2000):
        real |= {r["uid"] for r in p.a.q("{ q(func: uid(%s)) @filter(type(%s)) { uid } }" % (uids(part), PERSON_TYPE)).get("q") or []}
    batch, size = [], 0

    def send(batch):
        nonlocal made, skipped
        if not batch:
            return
        query, mutations = [], []
        for i, g in enumerate(batch):
            query.append("  g%d as var(func: uid(%s)) @filter(%s AND NOT has(%s))" % (i, uids(g["records"]), p.flagged, d["unit"]))
            n = "_:d%d" % i
            rdf = ["%s <dgraph.type> \"%s\" ." % (n, t) for t in d["unit_types"]]
            rdf += ["%s <%s> \"%s\" ." % (n, pred, g["at"]) for pred in (CREATED_AT, UPDATED_AT)]
            rdf += ["%s <%s> \"false\" ." % (n, pred) for pred in (d["flag"],) + FALSE_FLAGS]
            rdf.append("%s <%s> <%s> ." % (n, IN_WORKSPACE, p.workspace))
            if g["by"] in real:
                rdf += ["%s <%s> <%s> ." % (n, CREATED_BY, g["by"]), "<%s> <%s> %s ." % (g["by"], HAS_CREATED, n)]
            if g["source"]:
                rdf.append("%s <%s> <%s> ." % (n, FROM_SOURCE, g["source"]))
            for u in g["records"]:
                rdf += ["<%s> <%s> %s ." % (u, d["unit"], n), "%s <%s> <%s> ." % (n, d["holds"], u)]
            if d["picked"]:
                rdf += ["<%s> <%s> \"true\" ." % (u, d["picked"]) for u in g["picked"]]
            if d["at"]:
                rdf += ["<%s> <%s> \"%s\" ." % (u, d["at"], g["at"]) for u in g["undated"]]
            mutations.append(("eq(len(g%d), %d)" % (i, len(g["records"])), "set", "\n".join(rdf)))
        new, _ = p.a.upsert("\n".join(query), mutations)
        for i in range(len(batch)):
            if "d%d" % i in new:
                made += 1
            else:
                skipped += 1

    for g in plan:
        if batch and size + len(g["records"]) > CHUNK:
            send(batch)
            batch, size = [], 0
        batch.append(g)
        size += len(g["records"])
        if len(batch) >= 100:
            send(batch)
            batch, size = [], 0
    send(batch)
    return made, skipped


def write_items(p, edge, best):
    """The stranded items of an edge, each into the deletion of the holder deleted last, while
    it is still live, still held by nothing that stays, and the holder is still in the Trash."""
    d, sent = p.d, 0
    for part in chunks(sorted(best), CHUNK):
        buckets = collections.defaultdict(list)
        for i in part:
            b = best[i]
            buckets[(b["holder"], b["unit"], b["at"])].append(i)
        query = ["  c as var(func: uid(%s)) @filter(%s)" % (uids(part), p.live),
                 "  var(func: uid(c)) { %s @filter(%s) { o as uid } }" % (edge["back"], p.live),
                 "  var(func: uid(o)) { k as %s @filter(uid(c)) }" % edge["pred"],
                 "  s as var(func: uid(c)) @filter(NOT uid(k))"]
        mutations = []
        for n, ((holder, unit, at), items) in enumerate(sorted(buckets.items(), key=lambda kv: kv[0][0])):
            query.append("  b%d as var(func: uid(s)) @filter(uid(%s))" % (n, uids(items)))
            query.append("  h%d as var(func: uid(%s)) @filter(%s%s)" % (n, holder, p.flagged, " AND uid_in(%s, %s)" % (d["unit"], unit) if unit else ""))
            rdf = ["uid(b%d) <%s> \"true\" ." % (n, d["flag"])]
            if d["at"] and at:
                rdf.append("uid(b%d) <%s> \"%s\" ." % (n, d["at"], at))
            if unit:
                rdf += ["uid(b%d) <%s> <%s> ." % (n, d["unit"], unit), "<%s> <%s> uid(b%d) ." % (unit, d["holds"], n)]
            mutations.append(("gt(len(b%d), 0) AND eq(len(h%d), 1)" % (n, n), "set", "\n".join(rdf)))
        p.a.upsert("\n".join(query), mutations)
        sent += len(part)
    return sent


# ---------------------------------------------------------------- the three commands

def run(mode):
    a = Alpha()
    d = declarations(a.schema())
    stages = [s for s in (os.environ.get("STAGES") or " ".join(STAGES)).split() if s]
    if set(stages) - set(STAGES):
        raise SystemExit("unknown stage: %s" % ", ".join(sorted(set(stages) - set(STAGES))))
    only = [x for x in os.environ.get("ONLY", "").split(",") if x]
    now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.000Z")
    os.makedirs(a.out, exist_ok=True)
    print("declared: flag %s, time %s, deletion %s (%s, holding by %s), picked %s" % (d["flag"], d["at"], d["unit"], d["unit_type"], d["holds"], d["picked"]))
    print("declared: %d types go to the Trash (%s)" % (len(d["types"]), ", ".join(d["types"])))
    print("declared: owned by %s; items by %s" % (", ".join(e["pred"] for e in d["owned"]), ", ".join("%s (back %s)" % (e["pred"], e["back"]) for e in d["items"])))
    print("declared: %d edges lead to a record that goes to the Trash or to an audit record" % len(d["edges_to_trashable"]), flush=True)
    total, not_right, began = collections.Counter(), 0, time.time()
    for name, ns in a.partitions():
        if only and name not in only:
            continue
        a.login(ns)
        p = Partition(a, d, name, ns, now)
        why = p.ready()
        if why:
            print("%-14s skipped: %s" % (name, why), flush=True)
            total["partitions skipped"] += 1
            continue
        t0, line, left = time.time(), collections.OrderedDict(), collections.OrderedDict()
        write = mode == "apply"
        if mode == "verify":
            stages_here = STAGES
        else:
            stages_here = [s for s in STAGES if s in stages]
        for stage in stages_here:
            if stage == "dangling":
                edges = p.dangling()
                line["edges to nothing"] = len(edges)
                if edges:
                    by = collections.Counter(pred for _, pred, _ in edges)
                    line["of them"] = ", ".join("%s %d" % kv for kv in by.most_common(6))
                    json.dump(edges, open(os.path.join(a.out, "%s.dangling.json" % name), "w"))
                if write and edges:
                    line["edges removed"] = write_dangling(p, edges)
                if mode == "verify":
                    left["edges to nothing"] = len(edges)
            elif stage == "audit":
                n = done = 0
                for typ, of, held_by, lists in AUDIT_PARTS:
                    rows = p.audit_without_a_record(typ, of, held_by, lists)
                    n += len(rows)
                    if rows:
                        line["%s of a record that is gone" % typ] = len(rows)
                        json.dump([r["uid"] for r in rows], open(os.path.join(a.out, "%s.%s.json" % (name, typ)), "w"))
                    if write and rows:
                        done += write_audit(p, typ, of, lists, rows)
                if write and n:
                    line["audit records removed"] = done
                if mode == "verify":
                    left["audit records of a record that is gone"] = n
                shared_n = copies = 0
                for typ, of, held_by, lists in AUDIT_PARTS:
                    shared = p.audit_shared(typ, held_by)
                    if shared:
                        shared_n += len(shared)
                        line["%s that several records list" % typ] = "%d, listed by %d" % (len(shared), sum(shared.values()))
                        json.dump(shared, open(os.path.join(a.out, "%s.%s.shared.json" % (name, typ)), "w"))
                    if write:
                        for uid in sorted(shared):
                            copies += write_audit_apiece(p, typ, of, held_by, lists, uid)
                if write and shared_n:
                    line["audit records copied, one for each record"] = copies
                if mode == "verify":
                    left["audit records that several records list"] = shared_n
            elif stage == "stamps":
                stale = p.stale_stamps()
                n = sum(len(v) for v in stale.values())
                line["live with a delete's stamp"] = n
                if write and n:
                    line["stamps taken off"] = write_stamps(p, stale)
                if mode == "verify":
                    left["live with a delete's stamp"] = n
            elif stage == "types":
                n = done = 0
                for t in d["types"]:
                    us = p.untyped(t)
                    n += len(us)
                    if write and us:
                        done += write_types(p, t, us)
                line["without the interface's name"] = n
                if write and n:
                    line["named"] = done
                if mode == "verify":
                    left["without the interface's name"] = n
            elif stage == "deletions":
                recs = p.trashed_without_a_deletion()
                plan, joined = p.plan_deletions(recs)
                line["in the Trash with no deletion"] = len(recs)
                line["deletions to make"] = len(plan)
                if recs:
                    line["joined"] = "%d by one mutation, %d by owning, %d with no time" % (
                        joined["one mutation"], joined["owner and owned"], joined["no time"])
                    line["no audit"] = sum(1 for r in recs.values() if not r["audited"])
                    line["no time"] = sum(1 for r in recs.values() if r["at"] is None)
                    json.dump(plan, open(os.path.join(a.out, "%s.deletions.json" % name), "w"))
                if write and plan:
                    made, skipped = write_deletions(p, plan)
                    line["deletions made"] = made
                    if skipped:
                        line["changed meanwhile, left for the next run"] = skipped
                if mode == "verify":
                    left["in the Trash with no deletion"] = len(recs)
            elif stage == "items":
                n = sent = 0
                for e in d["items"]:
                    best = p.stranded(e)
                    n += len(best)
                    line["%s with every holder in the Trash" % e["to"]] = len(best)
                    if best:
                        json.dump(best, open(os.path.join(a.out, "%s.%s.json" % (name, e["to"])), "w"))
                    if write and best:
                        sent += write_items(p, e, best)
                if write and n:
                    line["items sent to the Trash"] = sent
                if mode == "verify":
                    left["items with every holder in the Trash"] = n
        loose = p.loose()
        if loose:
            json.dump(loose, open(os.path.join(a.out, "%s.loose.json" % name), "w"))
            line["live under an owner in the Trash (left as they are)"] = ", ".join(
                "%s: %d under %d" % (pred, sum(len(o["live"]) for o in owners), len(owners)) for pred, owners in sorted(loose.items()))
        if mode == "verify":
            empty = (p.a.q("{ q(func: type(%s)) @filter(NOT has(%s)) { count(uid) } }" % (d["unit_type"], d["holds"])).get("q") or [{}])[0].get("count", 0)
            left["deletions that hold nothing"] = empty
            bad = {k: v for k, v in left.items() if v}
            not_right += 1 if bad else 0
            print("%-14s %s%s (%.1f s)" % (name, "not right: %s" % json.dumps(bad) if bad else "right",
                                           "; " + line["live under an owner in the Trash (left as they are)"] if loose else "", time.time() - t0), flush=True)
            for k, v in left.items():
                total[k] += v
        else:
            shown = {k: v for k, v in line.items() if v}
            if shown:
                print("%-14s %s (%.1f s)" % (name, json.dumps(shown), time.time() - t0), flush=True)
            for k, v in line.items():
                if isinstance(v, int):
                    total[k] += v
        total["partitions"] += 1
    print("%s: %s (%.0f s)" % ({"report": "report, nothing written", "apply": "applied", "verify": "verify"}[mode], json.dumps(total), time.time() - began), flush=True)
    return not_right


if __name__ == "__main__":
    if len(sys.argv) == 2 and sys.argv[1] in ("report", "apply", "verify"):
        sys.exit(1 if run(sys.argv[1]) else 0)
    raise SystemExit(__doc__)
