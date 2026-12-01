"""The catalogue's part of the migration, for an alpha that was migrated without it.

catalogue.migrate_root gives every app the name of its owning workspace
(IntegrationApp.ownerWorkspace) and gives the photos of apps and manifests the control
plane's photo type (GlobalPhoto). It was only ever run by probe_catalogue.py on the proof
cluster; web_migrate.py did not run it, and dev was migrated on 1 Dec 2026 without it.
By then the root namespace no longer holds the workspaces (their names) nor the photos
(typed Photo, they left with their workspace and were removed from the partitions with
the catalogue's copies). Both are in the export the migration took first.

  build  EXPORT_DIR MIGRATED OUT.rdf   from the export: the triples to write. Reads only.
  apply  OUT.rdf                       writes them to the root namespace of MIGRATE_ALPHA
                                       (set DGRAPH_GROOT_PASSWORD where ACL is on), and counts.

What is written: for each app its owner's name, the type GlobalPhotoOwner and the edge to
its photo; for each such photo every triple the export has for it (the record as it was),
the types GlobalPhoto and Publishable, the GlobalPhoto.* fields copied from its Photo.*
ones, its owner's name and the edge back to its app; for each account the type
GlobalPhotoOwner. Nothing is deleted.
"""
import glob
import gzip
import json
import os
import re
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))

LABEL = re.compile(rb" <0x([0-9a-f]+)> \.$")
TRIPLE = re.compile(rb"^<(0x[0-9a-f]+)> <([^>]+)> (.*) \.$", re.S)
FIELDS = ("fileName", "fileSize", "hash", "imageSmall", "image")


def root_triples(files):
    """(subject, predicate, object as written) of the root namespace's triples."""
    for path in files:
        with gzip.open(path, "rb") as f:
            for line in f:
                line = line.rstrip(b"\n")
                m = LABEL.search(line)
                if m and int(m.group(1), 16) != 0:
                    continue
                t = TRIPLE.match(LABEL.sub(b" .", line) if m else line)
                if t:
                    yield t.group(1), t.group(2), t.group(3)


def uid_of(obj):
    m = re.match(rb"^<(0x[0-9a-f]+)>$", obj)
    return m.group(1) if m else None


def build(export_dir, migrated_path, out_path):
    files = sorted(glob.glob(os.path.join(export_dir, "**", "*.rdf.gz"), recursive=True))
    if not files:
        raise SystemExit("no .rdf.gz in %s" % export_dir)
    began = time.time()
    apps, manifests, accounts = set(), set(), set()
    ws_name, app_photo, man_app, man_icon, man_prev = {}, {}, {}, {}, {}
    # first pass: who is what, and the edges of the catalogue
    for s, p, o in root_triples(files):
        if p == b"dgraph.type":
            if o.startswith(b'"IntegrationApp"'):
                apps.add(s)
            elif o.startswith(b'"IntegrationAppManifest"'):
                manifests.add(s)
            elif o.startswith(b'"UserAccount"'):
                accounts.add(s)
        elif p == b"Workspace.name":
            ws_name[s] = o
        elif p == b"PhotoOwner.hasPhoto":
            app_photo.setdefault(s, []).append(uid_of(o))
        elif p == b"IntegrationAppManifest.forApp":
            man_app[s] = uid_of(o)
        elif p == b"IntegrationAppManifest.hasIcon":
            man_icon.setdefault(s, []).append(uid_of(o))
        elif p == b"IntegrationAppManifest.hasPreview":
            man_prev.setdefault(s, []).append(uid_of(o))
    app_photo = {a: v for a, v in app_photo.items() if a in apps}       # other records have photos too
    photos = {ph for v in app_photo.values() for ph in v}
    photos |= {ph for m in manifests for ph in man_icon.get(m, []) + man_prev.get(m, [])}
    photos.discard(None)
    # second pass: the workspace each app and photo is in, and the photos' records whole
    in_ws, record = {}, {ph: [] for ph in photos}
    for s, p, o in root_triples(files):
        if p == b"WorkspaceMember.inWorkspace" and (s in apps or s in photos):
            in_ws[s] = uid_of(o)
        if s in record:
            record[s].append((p, o))

    def owner(uid):
        return ws_name.get(in_ws.get(uid))

    out, named, typed = [], 0, 0

    def photo(ph, own, app=None):
        nonlocal typed
        rec = record.get(ph) or []
        if not rec:
            return
        typed += 1
        out.extend(b"<%s> <%s> %s ." % (ph, p, o) for p, o in rec)          # the record as it was
        out.append(b'<%s> <dgraph.type> "GlobalPhoto" .' % ph)
        out.append(b'<%s> <dgraph.type> "Publishable" .' % ph)
        for p, o in rec:
            if p.startswith(b"Photo.") and p[6:].decode() in FIELDS:
                out.append(b"<%s> <GlobalPhoto.%s> %s ." % (ph, p[6:], o))
        ws = owner(ph) or own
        if ws:
            out.append(b"<%s> <GlobalPhoto.ownerWorkspace> %s ." % (ph, ws))
        if app:
            out.append(b"<%s> <GlobalPhoto.forResource> <%s> ." % (ph, app))
            out.append(b"<%s> <GlobalPhotoOwner.hasPhoto> <%s> ." % (app, ph))

    for a in sorted(apps):
        out.append(b'<%s> <dgraph.type> "GlobalPhotoOwner" .' % a)
        ws = owner(a)
        if ws:
            out.append(b"<%s> <IntegrationApp.ownerWorkspace> %s ." % (a, ws))
            named += 1
        for ph in app_photo.get(a, [])[:1]:
            photo(ph, ws, a)
    for m in sorted(manifests):
        own = owner(man_app.get(m))
        for ph in man_icon.get(m, [])[:1] + man_prev.get(m, []):
            photo(ph, own)
    out.extend(b'<%s> <dgraph.type> "GlobalPhotoOwner" .' % a for a in sorted(accounts))
    # the migration's list of what it removed from the root: IDs in hex, with no 0x
    migrated = {b"0x" + u for u in open(migrated_path, "rb").read().split()} if migrated_path and os.path.exists(migrated_path) else set()
    out = list(dict.fromkeys(out))          # a photo that is an app's and a manifest's is written once
    with open(out_path, "wb") as f:
        f.write(b"\n".join(out) + b"\n")
    owners = sorted({(owner(a) or b'""').decode() for a in apps})
    summary = {"apps": len(apps), "apps that name an owner": named, "apps with a photo": sum(1 for a in apps if app_photo.get(a)),
               "manifests": len(manifests), "accounts": len(accounts), "photos": len(photos), "photos written": typed,
               "photos the migration removed from the root": len(photos & migrated) if migrated else None,
               "owning workspaces": len([o for o in owners if o != '""']), "triples": len(out),
               "megabytes": round(os.path.getsize(out_path) / 1e6, 1), "seconds": round(time.time() - began)}
    print(json.dumps(summary, indent=1))
    return summary


def batches(path, size=1 << 20):
    buf, n = [], 0
    with open(path, "rb") as f:
        for line in f:
            line = line.rstrip(b"\n")
            if not line:
                continue
            if buf and n + len(line) > size:
                yield b"\n".join(buf)
                buf, n = [], 0
            buf.append(line)
            n += len(line) + 1
    if buf:
        yield b"\n".join(buf)


def counts(c):
    q = """{
      apps(func: type(IntegrationApp)) { count(uid) }
      owned(func: has(IntegrationApp.ownerWorkspace)) { count(uid) }
      with_photo(func: type(IntegrationApp)) @filter(has(GlobalPhotoOwner.hasPhoto)) { count(uid) }
      photos(func: type(GlobalPhoto)) { count(uid) }
      photos_with_image(func: type(GlobalPhoto)) @filter(has(GlobalPhoto.image) OR has(GlobalPhoto.imageSmall)) { count(uid) }
      accounts(func: type(UserAccount)) @filter(type(GlobalPhotoOwner)) { count(uid) }
    }"""
    d = c.dql(q).get("data") or {}
    return {k: (v[0].get("count") if v else 0) for k, v in d.items()}


def apply(rdf_path):
    from spikelib import RemoteCluster
    url = os.environ.get("MIGRATE_ALPHA", "").strip()
    if not url:
        raise SystemExit("MIGRATE_ALPHA names the alpha")
    c = RemoteCluster(url, os.environ.get("MIGRATE_WORK") or "/tmp/catalogue-fix")
    if os.environ.get("DGRAPH_GROOT_PASSWORD"):
        # the root namespace's guardian; the password goes as a variable, never into the query's text
        r = c.post("/admin", json.dumps({
            "query": "mutation($p: String!) { login(userId: \"groot\", password: $p, namespace: 0) { response { accessJWT } } }",
            "variables": {"p": os.environ["DGRAPH_GROOT_PASSWORD"]}}))
        c.acl = (((r.get("data") or {}).get("login") or {}).get("response") or {}).get("accessJWT")
        if not c.acl:
            raise SystemExit("could not log in as groot: %s" % json.dumps(r.get("errors"))[:200])
    before = counts(c)
    print("before: %s" % json.dumps(before), flush=True)
    if os.environ.get("DRY_RUN"):
        return print("dry run: nothing written")
    sent = 0
    for body in batches(rdf_path):
        r = c.post("/mutate?commitNow=true", b"{ set {\n" + body + b"\n} }", None, "application/rdf")
        if r.get("errors"):
            raise SystemExit("a batch was refused after %d triples: %s" % (sent, json.dumps(r["errors"])[:400]))
        sent += body.count(b"\n") + 1
    after = counts(c)
    print("written: %d triples" % sent)
    print("after:  %s" % json.dumps(after), flush=True)


if __name__ == "__main__":
    if len(sys.argv) >= 5 and sys.argv[1] == "build":
        build(sys.argv[2], sys.argv[3], sys.argv[4])
    elif len(sys.argv) >= 3 and sys.argv[1] == "apply":
        apply(sys.argv[2])
    else:
        raise SystemExit(__doc__)
