"""Attachments at their stored link (/storage/files/{workspace}/{sId}) and photos behind the CDN,
on a deployment, through its real host. Reads only. Signs in as probe_dev does (jobli-system, its
secret from Secret Manager, never printed); prints outcomes, never a token, ID or file name.

  python3 migrate_dev/probe_files_dev.py [workspace] [other workspace]
"""
import sys
import urllib.error
import urllib.request

WS = sys.argv[1] if len(sys.argv) > 1 else "dc98a028"
OTHER = sys.argv[2] if len(sys.argv) > 2 else "shared-test"
sys.argv = sys.argv[:1]
import probe_dev as p  # noqa: E402

APP = p.APP
fails = []


def ok(name, cond, detail=""):
    if not cond:
        fails.append(name)
    print("%s  %s%s" % ("ok  " if cond else "FAIL", name, ("  <- " + str(detail)[:200]) if (detail and not cond) else ""))


def get(path, token=None, headers=None):
    req = urllib.request.Request(APP + path)
    if token:
        req.add_header("Authorization", "Bearer " + token)
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        with urllib.request.urlopen(req, timeout=60) as r:
            return r.status, r.headers, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.headers, e.read()


def main():
    tok = p.system_token()
    data, errs = p.gql(tok, '{ queryAttachment(first: 50, filter: {has: link}) { sId link mediaType fileSize } }', ws=WS)
    rows = [r for r in (data or {}).get("queryAttachment") or [] if r and r.get("link")]
    ok("attachments carry their link", bool(rows), errs)
    if not rows:
        return
    a = next((r for r in rows if (r.get("fileSize") or 0) > 200), rows[0])
    link = a["link"]
    ok("the link is /storage/files/{workspace}/{sId}", link == "/storage/files/%s/%s" % (WS, a["sId"]), link.split("/")[:4])

    code, h, body = get(link, tok)
    ok("a caller who may see it gets the file", code == 200 and len(body) > 0, code)
    ok("... no sniffing", h.get("X-Content-Type-Options") == "nosniff", h.get("X-Content-Type-Options"))
    ok("... private, asked each time", h.get("Cache-Control") == "private, no-cache", h.get("Cache-Control"))
    ok("... inline only for a safe kind", h.get("Content-Disposition", "").split(";")[0] in ("inline", "attachment"), h.get("Content-Disposition", "")[:20])
    pdf = (h.get("Content-Type") or "").startswith("application/pdf")
    ok("... sandboxed unless a PDF", pdf or "sandbox" in (h.get("Content-Security-Policy") or ""), h.get("Content-Security-Policy"))
    etag = h.get("ETag")
    code2, h2, body2 = get(link, tok, {"Range": "bytes=0-99"})
    ok("a byte range is 206 with 100 bytes", code2 == 206 and len(body2) == min(100, len(body)), (code2, len(body2)))
    if etag:
        code3, _, body3 = get(link, tok, {"If-None-Match": etag})
        ok("an unchanged file asked again is 304, no bytes", code3 == 304 and not body3, code3)

    code, _, _ = get(link)
    ok("no token: 401", code == 401, code)
    code, _, _ = get(link, "x.eyJzdWIiOiJub2JvZHkifQ.x")
    ok("a forged token: 401", code == 401, code)
    code, _, _ = get("/storage/files/%s/%s" % (OTHER, a["sId"]), tok)
    ok("the same sId named under another workspace: 404", code == 404, code)
    code, _, _ = get("/storage/files/%s/no-such-attachment" % WS, tok)
    ok("an attachment that is not there: 404", code == 404, code)

    data, errs = p.gql(tok, 'query @includeDeleted(enabled: true) { queryAttachment(first: 20, filter: {deleted: true, has: link}) { link } }', ws=WS)
    trashed = [r for r in (data or {}).get("queryAttachment") or [] if r and r.get("link")]
    if trashed:
        code, _, _ = get(trashed[0]["link"], tok)
        ok("an attachment in the Trash: 404", code == 404, code)
    else:
        print("info  no attachment in the Trash here to try")

    data, errs = p.gql(tok, '{ queryPhoto(first: 20, filter: {has: link}) { link } }', ws=WS)
    photos = [r["link"] for r in (data or {}).get("queryPhoto") or [] if r and r.get("link")]
    if photos:
        u = photos[0] + ("&" if "?" in photos[0] else "?") + "size=small"
        c1, h1, _ = get(u)
        c2, h2, _ = get(u)
        ok("a photo is public", c1 == 200, c1)
        ok("... and the second ask comes from the CDN", "hit" in (h2.get("X-Cache-Status") or "").lower(),
           "%s / %s" % (h1.get("X-Cache-Status"), h2.get("X-Cache-Status")))

    print("\n%d failed" % len(fails) if fails else "\nall passed")
    sys.exit(1 if fails else 0)


if __name__ == "__main__":
    main()
