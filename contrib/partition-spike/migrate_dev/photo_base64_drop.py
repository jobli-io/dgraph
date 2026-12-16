"""Remove the base64 copies of photos from the database: Photo.image, Photo.imageSmall,
GlobalPhoto.image, GlobalPhoto.imageSmall, in every partition and in the root namespace.

A photo is its file in storage, served by the storage service at its link (Photo.link), sized
96 px or 480 px; the base64 copies were written beside it by uploads before that, and nothing
reads them once the schema no longer has the fields. Run it after the schema without them is
deployed (graph), so nothing writes them again.

  python3 migrate_dev/photo_base64_drop.py links     # give a photo with a file and no link its link
  python3 migrate_dev/photo_base64_drop.py attachment-links  # the same for attachments
  python3 migrate_dev/photo_base64_drop.py report    # how many values, per namespace
  python3 migrate_dev/photo_base64_drop.py check     # is each photo that holds a base64 copy shown from its link?
  python3 migrate_dev/photo_base64_drop.py apply     # delete them, in batches, where the photo has its link
  python3 migrate_dev/photo_base64_drop.py verify    # none left on a photo with a link

links: photo_links_backfill.py records each photo again through the API so the engine writes its
link; a photo whose update the API refuses (its owner's rules turn the system client away) gets it
here, built as the schema builds it (Photo.link's @default): /storage/public/photos/{sId}, and
?v={hash} when the upload has one.

check reads only. For every photo that holds a base64 copy (with CHECK_ALL=1: every photo
that has a link, which is the check to make after the copies are gone) it says whether the photo has its
link and its file name, and, when CHECK_BASE names the app's address, whether the link answers
with a picture there. It fails if a photo would be left with no picture once the copies go.

apply: BATCH values a transaction (200), PAUSE seconds between them, ONLY for named partitions.

As the operator (groot), the way trash_backfill.py runs (MIGRATE_ALPHA, DGRAPH_GROOT_PASSWORD;
migrate_dev/run_photo_base64_drop.sh on a cluster). Prints counts and namespace numbers only.
"""
import os
import sys
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
from trash_backfill import Alpha  # noqa: E402

PREDICATES = ["Photo.image", "Photo.imageSmall", "GlobalPhoto.image", "GlobalPhoto.imageSmall"]
BATCH = int(os.environ.get("BATCH", "200"))
# For the link stages on an alpha people are using: seconds to wait after each batch, and
# the partitions to do (names, comma-separated; all when empty).
PAUSE = float(os.environ.get("PAUSE", "0") or 0)
ONLY = {n.strip() for n in os.environ.get("ONLY", "").split(",") if n.strip()}


def link_of_pred(pred):
    return pred.split(".")[0] + ".link"


def counts(a, linked=True):
    """Values per predicate: on photos that have their link (those are the ones removed), or,
    with linked=False, on records that have none (left alone: see apply)."""
    out = {}
    for pred in PREDICATES:
        d = a.q("{ n(func: has(<%s>)) @filter(%shas(<%s>)) { count(uid) } }" % (pred, "" if linked else "NOT ", link_of_pred(pred)))
        out[pred] = (d.get("n") or [{}])[0].get("count", 0)
    return out


def drop(a, pred):
    """Removes the base64 copy where the photo has its link, and only there: a record with a
    copy and no link has nothing else to be shown from, so its copy is left for a person to
    look at (check says what such a record is)."""
    removed = 0
    while True:
        _, queries = a.upsert("  q as var(func: has(<%s>), first: %d) @filter(has(<%s>))\n  n(func: uid(q)) { count(uid) }" % (pred, BATCH, link_of_pred(pred)),
                              [("", "delete", "  uid(q) <%s> * ." % pred)])
        n = ((queries.get("n") or [{}])[0]).get("count", 0)
        removed += n
        if n < BATCH:
            return removed
        if PAUSE:
            time.sleep(PAUSE)


def rdf_string(v):
    return '"%s"' % v.replace("\\", "\\\\").replace('"', '\\"')


def link_of(sid, hsh):
    """As Photo.link's @default builds it, from the stored sId and the upload's hash."""
    return "/storage/public/photos/" + sid + ("?v=" + hsh if hsh else "")


def write_links(a):
    written = 0
    for typ in ("Photo", "GlobalPhoto"):
        rows = (a.q("{ p(func: has(<%s.fileName>)) @filter(NOT has(<%s.link>) AND has(<Identifiable.sId>)) "
                    "{ uid s: <Identifiable.sId> h: <%s.hash> f: <%s.fileName> } }" % (typ, typ, typ, typ)).get("p") or [])
        rows = [r for r in rows if (r.get("f") or "").strip() and (r.get("s") or "").strip()]
        for i in range(0, len(rows), BATCH):
            rdf = "\n".join("  <%s> <%s.link> %s ." % (r["uid"], typ, rdf_string(link_of(r["s"], r.get("h")))) for r in rows[i:i + BATCH])
            a.fresh()
            r = a.c.post("/mutate?commitNow=true", "{ set {\n%s\n} }" % rdf, a.at(), "application/rdf")
            if r.get("errors"):
                raise SystemExit("a write failed (namespace %s): %s" % (a.ns, str(r["errors"])[:300]))
        # counted from the database: what has a link now that had none
        left = (a.q("{ p(func: has(<%s.fileName>)) @filter(NOT has(<%s.link>) AND has(<Identifiable.sId>)) { count(uid) } }"
                    % (typ, typ)).get("p") or [{}])[0].get("count", 0)
        written += len(rows) - left
    return written


def write_attachment_links(a):
    """As Attachment.link's @default builds it: /storage/files/{workspace}/{sId}, the workspace
    being the attachment's own (the caller's, when the engine writes it)."""
    rows = (a.q("{ p(func: has(<Attachment.fileName>)) @filter(NOT has(<Attachment.link>) AND has(<Identifiable.sId>)) "
                "{ uid s: <Identifiable.sId> w: <WorkspaceMember.inWorkspace> { n: <Workspace.name> } } }").get("p") or [])
    todo = []
    for r in rows:
        w = r.get("w")
        w = (w[0] if isinstance(w, list) and w else w) or {}
        ws, sid = (w.get("n") or "").strip(), (r.get("s") or "").strip()
        if ws and sid and "/" not in ws and "/" not in sid:
            todo.append((r["uid"], "/storage/files/%s/%s" % (ws, sid)))
    for i in range(0, len(todo), BATCH):
        rdf = "\n".join("  <%s> <Attachment.link> %s ." % (u, rdf_string(l)) for u, l in todo[i:i + BATCH])
        a.fresh()
        r = a.c.post("/mutate?commitNow=true", "{ set {\n%s\n} }" % rdf, a.at(), "application/rdf")
        if r.get("errors"):
            raise SystemExit("a write failed (namespace %s): %s" % (a.ns, str(r["errors"])[:300]))
        if PAUSE:
            time.sleep(PAUSE)
    left = (a.q("{ p(func: has(<Attachment.fileName>)) @filter(NOT has(<Attachment.link>) AND has(<Identifiable.sId>)) { count(uid) } }")
            .get("p") or [{}])[0].get("count", 0)
    return len(rows) - left, left


CHECK_BASE = os.environ.get("CHECK_BASE", "").rstrip("/")
CHECK_ALL = os.environ.get("CHECK_ALL", "") not in ("", "0")


def answers_with_a_picture(link):
    """ok, or why not: what the app's address says when asked for the photo at its link."""
    import urllib.error
    import urllib.request
    try:
        req = urllib.request.Request(CHECK_BASE + link, headers={"User-Agent": "photo-check"})
        with urllib.request.urlopen(req, timeout=20) as r:
            kind = (r.headers.get("Content-Type") or "").split(";")[0]
            size = len(r.read(64))
            if r.status == 200 and kind.startswith("image/") and size:
                return "ok"
            return "answered %d %s" % (r.status, kind or "no type")
    except urllib.error.HTTPError as e:
        return "answered %d" % e.code
    except Exception as e:  # no route from here, a timeout
        return "not reached (%s)" % type(e).__name__


def why_no_link(a, typ, uid):
    """What a photo with no link has to make one from, and what holds it: no values, only whether."""
    d = (a.q("{ p(func: uid(%s)) { t: <dgraph.type> s: <Identifiable.sId> h: <%s.hash> d: <Recordable.deleted> "
             "o: <%s.ownerWorkspace> w: <WorkspaceMember.inWorkspace> { uid } f: <%s.forResource> { t: <dgraph.type> } } }"
             % (uid, typ, typ, typ)).get("p") or [{}])[0]
    held = d.get("f")
    held = held if isinstance(held, list) else [held] if held else []
    kinds = sorted({t for h in held for t in (h.get("t") or [])} - {"Identifiable", "Recordable", "Publishable", "WorkspaceMember", "CommonWorkspaceMember", "Manageable", "Ownable", "Groupable"})
    return "types %s; sId %s; hash %s; deleted %s; owner workspace %s; in a workspace %s; held by %s" % (
        "+".join(sorted(d.get("t") or [])) or "none", "yes" if (d.get("s") or "").strip() else "NO", "yes" if d.get("h") else "no",
        d.get("d") if d.get("d") is not None else "unset", "set" if d.get("o") else "unset", "yes" if d.get("w") else "no",
        "+".join(kinds) if kinds else ("a record with no known type" if held else "nothing"))


def check(a, ns):
    """Counts for one namespace: photos with a base64 copy, and of them those with no link, no
    file name, and (when CHECK_BASE is set) a link that does not answer with a picture."""
    out = {"photos": 0, "no link": 0, "no file name": 0, "link ok": 0, "link not ok": 0, "not reached": 0, "chars": 0}
    bad = []
    for typ in ("Photo", "GlobalPhoto"):
        rows = (a.q("{ p(func: type(%s)) @filter(has(<%s.image>) OR has(<%s.imageSmall>)) "
                    "{ uid l: <%s.link> f: <%s.fileName> i: <%s.image> s: <%s.imageSmall> } }"
                    % (typ, typ, typ, typ, typ, typ, typ)).get("p") or [])
        if CHECK_ALL:  # after the copies are gone: every photo that has a link, whatever else it holds
            rows = (a.q("{ p(func: has(<%s.link>)) { uid l: <%s.link> f: <%s.fileName> } }" % (typ, typ, typ)).get("p") or [])
        # a photo whose type name is gone still holds the values: count those too
        typed = {r["uid"] for r in rows}
        for pred in ("image", "imageSmall"):
            for r in (a.q("{ p(func: has(<%s.%s>)) { uid l: <%s.link> f: <%s.fileName> i: <%s.image> s: <%s.imageSmall> } }"
                          % (typ, pred, typ, typ, typ, typ)).get("p") or []):
                if r["uid"] not in typed:
                    typed.add(r["uid"])
                    rows.append(r)
        for r in rows:
            out["photos"] += 1
            out["chars"] += len(r.get("i") or "") + len(r.get("s") or "")
            link, name = (r.get("l") or "").strip(), (r.get("f") or "").strip()
            if not name:
                out["no file name"] += 1
            if not link:
                out["no link"] += 1
                bad.append("%s %s: no link%s; %s" % (typ, r["uid"], "" if name else ", no file name", why_no_link(a, typ, r["uid"])))
                continue
            if not CHECK_BASE:
                continue
            said = answers_with_a_picture(link)
            if said == "ok":
                out["link ok"] += 1
            elif said.startswith("not reached"):
                out["not reached"] += 1
                bad.append("%s %s: %s" % (typ, r["uid"], said))
            else:
                out["link not ok"] += 1
                bad.append("%s %s: its link %s" % (typ, r["uid"], said))
    return out, bad


def main():
    mode = sys.argv[1] if len(sys.argv) > 1 else "report"
    if mode not in ("links", "attachment-links", "report", "check", "apply", "verify"):
        raise SystemExit("usage: photo_base64_drop.py links|attachment-links|report|check|apply|verify")
    if mode == "check":
        a = Alpha()
        spaces = [("root", 0)] + [(name, ns) for name, ns in a.partitions() if ns != 0]
        total, worries = {}, 0
        for name, ns in spaces:
            a.login(ns)
            c, bad = check(a, ns)
            for k, v in c.items():
                total[k] = total.get(k, 0) + v
            if c["photos"]:
                print("namespace %d: %s" % (ns, ", ".join("%s %d" % (k, v) for k, v in c.items() if v)), flush=True)
            for line in bad:
                worries += 1
                print("  namespace %d: %s" % (ns, line), flush=True)
        print("namespaces: %d; %s" % (len(spaces), ", ".join("%s %d" % kv for kv in total.items())))
        print("check: %s" % ("every photo %s has a link%s" % ("looked at" if CHECK_ALL else "with a base64 copy", "%s") % (" that answers with a picture" if CHECK_BASE else " (links not asked: no CHECK_BASE)")
                             if not worries else "%d photo(s) would be left without a picture, or could not be asked" % worries))
        if worries:
            raise SystemExit(1)
        return
    if mode == "attachment-links":
        a = Alpha()
        spaces = [("root", 0)] + [(name, ns) for name, ns in a.partitions() if ns != 0]
        if ONLY:
            spaces = [(name, ns) for name, ns in spaces if name in ONLY]
        total = left = 0
        for name, ns in spaces:
            a.login(ns)
            n, rest = write_attachment_links(a)
            total, left = total + n, left + rest
            if n or rest:
                print("namespace %d: %d attachments given their link, %d without one (no workspace)" % (ns, n, rest), flush=True)
        print("namespaces: %d; attachments given their link: %d; left without: %d" % (len(spaces), total, left))
        return
    if mode == "links":
        a = Alpha()
        spaces = [("root", 0)] + [(name, ns) for name, ns in a.partitions() if ns != 0]
        total = 0
        for name, ns in spaces:
            a.login(ns)
            n = write_links(a)
            total += n
            if n:
                print("namespace %d: %d photos given their link" % (ns, n), flush=True)
        print("namespaces: %d; photos given their link: %d" % (len(spaces), total))
        return
    a = Alpha()
    spaces = [("root", 0)] + [(name, ns) for name, ns in a.partitions() if ns != 0]
    if ONLY and mode == "apply":  # by name, or by namespace number
        spaces = [(name, ns) for name, ns in spaces if name in ONLY or str(ns) in ONLY]
    total, left, unlinked = 0, 0, 0
    for name, ns in spaces:
        a.login(ns)
        c = counts(a)
        n = sum(c.values())
        total += n
        if n and mode == "apply":
            for pred, k in c.items():
                if k:
                    drop(a, pred)
                    if PAUSE:
                        time.sleep(PAUSE)
            c = counts(a)
        rest = sum(c.values())
        left += rest
        alone = sum(counts(a, linked=False).values())
        unlinked += alone
        if n or rest or alone:
            print("namespace %d: %s%s%s" % (ns, ", ".join("%s %d" % (p, k) for p, k in c.items() if k) or "none left",
                                            (" (removed %d)" % (n - rest)) if mode == "apply" else "",
                                            ("; %d value(s) on records with no link, left alone" % alone) if alone else ""), flush=True)
    print("namespaces: %d; base64 values on photos with a link %s: %d; left: %d; on records with no link (left alone): %d" % (
        len(spaces), "found" if mode != "apply" else "before", total, left, unlinked))
    if mode == "verify" and left:
        raise SystemExit(1)

if __name__ == "__main__":
    main()
