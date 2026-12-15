"""JobAdder's published manifest on dev (jobadder 1.0.0) names its workspace subscription's
webhook https://jobadder.undefined/cipher: the web app's manifest template rendered without
its ENV, copied in by the legacy plugin migration (2026-09-28). Every application and
attachment event of the one install (Demo Dev Environment) failed and was retried.

Repair, through the API as the system client:
  1. add manifest jobadder 1.0.1 (1.0.0 with the version and that one webhook changed),
     PUBLISHED, as an upsert on its sId;
  2. move the plugin to it: the provisioner upserts its subscription by xId with the new URL.

  python3 migrate_dev/jobadder_webhook_repair.py report <manifest-1.0.1.json>   # reads only
  python3 migrate_dev/jobadder_webhook_repair.py apply  <manifest-1.0.1.json>

PROBE_API / PROBE_PROJECT as for probe_dev.py (dev by default). Prints ids, versions,
statuses and hosts only.
"""
import json
import sys
from urllib.parse import urlparse

MODE = sys.argv[1] if len(sys.argv) > 1 else "report"
SRC = sys.argv[2] if len(sys.argv) > 2 else None
sys.argv = sys.argv[:1]
import probe_dev as p  # noqa: E402

APP = "jobadder"
WS = "dc98a028"
# The app's owner workspace: the catalogue's rules for the app read the caller's workspace, and
# a manifest written with none named reaches no app (the write changes nothing, with no error).
APP_WS = "jobli"
VERSION = "1.0.1"

MANIFESTS = """query($s: [String]) { queryIntegrationAppManifest(filter: { sId: { in: $s } }) {
  id sId version status manifestDigest } }"""
PLUGINS = """{ queryPlugin(filter: { clientId: { eq: "jobadder" } }) { id clientId lifecycleState
  installedManifest { id version } } }"""
SUBS = """{ queryEventSubscription { id xId name webhook events } }"""
ADD = """mutation($in: [AddIntegrationAppManifestInput!]!) { addIntegrationAppManifest(input: $in, upsert: true) {
  integrationAppManifest { id sId version status } } }"""
UPGRADE = """mutation($id: [ID!], $m: ID!) { updatePlugin(input: { filter: { id: $id },
  set: { installedManifest: { id: $m } } }) { plugin { id installedManifest { version } } } }"""


def host(url):
    return urlparse(url or "").hostname or "?"


def state(tok):
    d, e = p.gql(tok, MANIFESTS, {"s": [f"{APP}::1.0.0", f"{APP}::{VERSION}"]})
    if e:
        raise SystemExit("manifests not read: %s" % e[0][:200])
    manifests = {m["version"]: m for m in d["queryIntegrationAppManifest"]}
    d, e = p.gql(tok, PLUGINS, ws=WS)
    if e:
        raise SystemExit("plugins not read: %s" % e[0][:200])
    plugins = d["queryPlugin"]
    d, e = p.gql(tok, SUBS, ws=WS)
    if e:
        raise SystemExit("subscriptions not read: %s" % e[0][:200])
    subs = [s for s in d["queryEventSubscription"] if (s.get("xId") or "").startswith(f"{WS}::{APP}::")]
    for v, m in sorted(manifests.items()):
        print("manifest %s %s %s" % (v, m["id"], m["status"]))
    for pl in plugins:
        print("plugin %s %s on %s" % (pl["id"], pl["lifecycleState"], (pl.get("installedManifest") or {}).get("version")))
    for s in subs:
        print("subscription %s %s -> %s (%d events)" % (s["id"], s["xId"], host(s["webhook"]), len(s["events"] or [])))
    return manifests, plugins, subs


def main():
    if MODE not in ("report", "apply") or not SRC:
        raise SystemExit(__doc__)
    manifest = json.load(open(SRC))
    if manifest.get("version") != VERSION:
        raise SystemExit("the file is not version %s" % VERSION)
    print("new webhook host:", host(manifest["workspace"]["subscriptions"][0]["webhook"]))
    tok = p.system_token()
    manifests, plugins, subs = state(tok)
    if len(plugins) != 1:
        raise SystemExit("expected one JobAdder plugin in %s, found %d" % (WS, len(plugins)))
    if MODE == "report":
        return

    m = manifests.get(VERSION)
    if m is None:
        # Added as PUBLISHED in one write, an upsert on its sId: a DRAFT is not readable
        # through the API (the type's query rule shows PUBLISHED only), so a draft added
        # first could not be found again to publish (a first run left one).
        d, e = p.gql(tok, ADD, {"in": [{
            "version": VERSION,
            "manifest": json.dumps(manifest, separators=(",", ":")),
            "status": "PUBLISHED",
            "forApp": {"clientId": APP},
        }]}, ws=APP_WS)
        if e:
            raise SystemExit("not added: %s" % e[0][:300])
        manifests, plugins, subs = state(tok)
        m = manifests.get(VERSION)
        if m is None or m["status"] != "PUBLISHED":
            raise SystemExit("%s::%s is not published after the write" % (APP, VERSION))
        print("published", m["sId"], m["id"])
    pl = plugins[0]
    if (pl.get("installedManifest") or {}).get("version") != VERSION:
        d, e = p.gql(tok, UPGRADE, {"id": [pl["id"]], "m": m["id"]}, ws=WS)
        if e:
            raise SystemExit("plugin not moved: %s" % e[0][:300])
        print("plugin moved", d["updatePlugin"]["plugin"])
    print("-- after")
    state(tok)


if __name__ == "__main__":
    main()
