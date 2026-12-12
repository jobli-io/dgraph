"""Give every stored photo its link (Photo.link, GlobalPhoto.link), through the real gateway.

The engine writes `link` when a photo's upload is recorded (graph .graphql, @default on link, from
the stored sId and the upload's hash). Photos recorded before that have none. This records each
one again exactly as the storage service does (set: {hash: <its own hash>}), so the engine writes
the link the same way: one rule, not two. Nothing else of the photo changes.

  python3 migrate_dev/photo_links_backfill.py            # report: what has no link, per workspace
  python3 migrate_dev/photo_links_backfill.py --apply    # write them

Signs in as probe_dev does (jobli-system, its secret from Secret Manager, never printed);
PROBE_API / PROBE_PROJECT choose the environment. Prints counts, never an ID or a name.
"""
import sys

APPLY = "--apply" in sys.argv
sys.argv = sys.argv[:1]
import probe_dev as p  # noqa: E402

BATCH = 25


def missing(tok, ws, typ):
    q = "{ q: query%s(first: 10000, filter: {has: fileName}) { sId hash link } }" % typ
    data, errs = p.gql(tok, q, ws=ws)
    if errs:
        raise RuntimeError("%s: %s" % (typ, errs[:1]))
    rows = data.get("q") or []
    return len(rows), [r for r in rows if not r.get("link") and r.get("sId") and r.get("hash")]


def record(tok, ws, typ, rows):
    done = 0
    for i in range(0, len(rows), BATCH):
        chunk = rows[i:i + BATCH]
        parts, variables, decl = [], {}, []
        for j, r in enumerate(chunk):
            decl.append("$s%d: String!, $h%d: String" % (j, j))
            variables["s%d" % j], variables["h%d" % j] = r["sId"], r["hash"]
            parts.append("u%d: update%s(input: {filter: {sId: {eq: $s%d}}, set: {hash: $h%d}}) { numUids }" % (j, typ, j, j))
        data, errs = p.gql(tok, "mutation(%s) { %s }" % (", ".join(decl), " ".join(parts)), variables, ws=ws)
        if errs:
            raise RuntimeError("%s: %s" % (typ, errs[:1]))
        done += sum((v or {}).get("numUids", 0) for v in (data or {}).values())
    return done


def main():
    tok = p.system_token()
    data, errs = p.gql(tok, "{ discoverAllWorkspaces { name } }", ws="*")
    if errs:
        raise SystemExit("workspaces: %s" % errs[:1])
    workspaces = [w["name"] for w in data["discoverAllWorkspaces"]]
    total = without = written = 0
    for ws in workspaces:
        n, rows = missing(tok, ws, "Photo")
        total += n
        without += len(rows)
        if APPLY and rows:
            written += record(tok, ws, "Photo", rows)
    n, rows = missing(tok, "*", "GlobalPhoto")
    gtotal, gwithout, gwritten = n, len(rows), (record(tok, "*", "GlobalPhoto", rows) if APPLY and rows else 0)
    print("workspaces: %d" % len(workspaces))
    print("photos with a file: %d, without a link: %d%s" % (total, without, (", recorded again: %d" % written) if APPLY else ""))
    print("global photos with a file: %d, without a link: %d%s" % (gtotal, gwithout, (", recorded again: %d" % gwritten) if APPLY else ""))
    if APPLY:
        left = sum(len(missing(tok, ws, "Photo")[1]) for ws in workspaces) + len(missing(tok, "*", "GlobalPhoto")[1])
        print("left without a link: %d" % left)


if __name__ == "__main__":
    main()
