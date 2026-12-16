"""Remove the base64 copies of photos from the database: Photo.image, Photo.imageSmall,
GlobalPhoto.image, GlobalPhoto.imageSmall, in every partition and in the root namespace.

A photo is its file in storage, served by the storage service at its link (Photo.link), sized
96 px or 480 px; the base64 copies were written beside it by uploads before that, and nothing
reads them once the schema no longer has the fields. Run it after the schema without them is
deployed (graph), so nothing writes them again.

  python3 migrate_dev/photo_base64_drop.py links     # give a photo with a file and no link its link
  python3 migrate_dev/photo_base64_drop.py attachment-links  # the same for attachments
  python3 migrate_dev/photo_base64_drop.py report    # how many values, per namespace
  python3 migrate_dev/photo_base64_drop.py apply     # delete them, in batches
  python3 migrate_dev/photo_base64_drop.py verify    # none left

links: photo_links_backfill.py records each photo again through the API so the engine writes its
link; a photo whose update the API refuses (its owner's rules turn the system client away) gets it
here, built as the schema builds it (Photo.link's @default): /storage/public/photos/{sId}, and
?v={hash} when the upload has one.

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


def counts(a):
    out = {}
    for pred in PREDICATES:
        d = a.q("{ n(func: has(<%s>)) { count(uid) } }" % pred)
        out[pred] = (d.get("n") or [{}])[0].get("count", 0)
    return out


def drop(a, pred):
    removed = 0
    while True:
        _, queries = a.upsert("  q as var(func: has(<%s>), first: %d)\n  n(func: uid(q)) { count(uid) }" % (pred, BATCH),
                              [("", "delete", "  uid(q) <%s> * ." % pred)])
        n = ((queries.get("n") or [{}])[0]).get("count", 0)
        removed += n
        if n < BATCH:
            return removed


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


def main():
    mode = sys.argv[1] if len(sys.argv) > 1 else "report"
    if mode not in ("links", "attachment-links", "report", "apply", "verify"):
        raise SystemExit("usage: photo_base64_drop.py links|attachment-links|report|apply|verify")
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
    total, left = 0, 0
    for name, ns in spaces:
        a.login(ns)
        c = counts(a)
        n = sum(c.values())
        total += n
        if n and mode == "apply":
            for pred, k in c.items():
                if k:
                    drop(a, pred)
            c = counts(a)
        rest = sum(c.values())
        left += rest
        if n or rest:
            print("namespace %d: %s%s" % (ns, ", ".join("%s %d" % (p, k) for p, k in c.items() if k) or "none left",
                                          (" (removed %d)" % (n - rest)) if mode == "apply" else ""), flush=True)
    print("namespaces: %d; base64 values %s: %d; left: %d" % (
        len(spaces), "found" if mode != "apply" else "before", total, left))
    if mode == "verify" and left:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
