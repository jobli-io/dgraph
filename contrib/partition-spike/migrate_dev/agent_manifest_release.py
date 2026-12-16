"""Bring an environment's Jobli agent app (jobli-agent) to a manifest version: publish the
version in the catalogue, then upgrade the app in a workspace. Catalogue manifests are data
published in each environment; a code release does not carry them (prod was on 1.0.3 of
9 Nov while dev had 1.0.10 of 24 Nov, found 16 Dec 2026).

As the system client, through the API. A workspace's upgrade is the plugin's own update
(installedManifest), so the installer provisions the manifest's agents, skills and
automations as it does for anyone.

  python3 migrate_dev/agent_manifest_release.py report
  python3 migrate_dev/agent_manifest_release.py publish <manifest.json>      # catalogue only
  python3 migrate_dev/agent_manifest_release.py upgrade <version> <workspace>

PROBE_API / PROBE_PROJECT as for probe_dev.py (dev by default). Prints record IDs, keys,
versions and counts; never a manifest's or a prompt's text.
"""
import hashlib
import json
import sys

MODE = sys.argv[1] if len(sys.argv) > 1 else "report"
ARGS = sys.argv[2:]
sys.argv = sys.argv[:1]
import probe_dev as p  # noqa: E402

APP = "jobli-agent"
MANIFESTS = """{ queryIntegrationAppManifest(first: 500) { id sId version status isLatest publishedAt } }"""
APPS = """query($c: String!) { queryIntegrationApp(filter: { clientId: { eq: $c } }) { id clientId ownerWorkspace } }"""
ADD = """mutation($in: [AddIntegrationAppManifestInput!]!) { addIntegrationAppManifest(input: $in, upsert: true) {
  integrationAppManifest { id sId version status isLatest } } }"""
UPGRADE = """mutation($id: [ID!], $m: ID!) { updatePlugin(input: { filter: { id: $id },
  set: { installedManifest: { id: $m } } }) { plugin { id lifecycleState installedManifest { sId } } } }"""
RESTORE = """mutation($id: [ID!], $s: AutomationStatus, $en: Boolean) { updateAutomation(input: { filter: { id: $id },
  set: { status: $s, enabled: $en } }) { automation { id status enabled } } }"""
STATE = """{ queryPlugin(first: 200) { id lifecycleState installedManifest { id sId } }
  queryAutomation(first: 500) { id key name status enabled selection
    triggers { __typename ... on AutomationMutationTrigger { events } }
    steps { stepKey name when } }
  queryAgent(first: 200) { id sId name isCoordinator instruction allowedToolNames mcpServerAccess }
  querySkill(first: 200) { id key name instructions } }"""


def digest(v):
    return hashlib.sha256(json.dumps(v, sort_keys=True, default=str).encode()).hexdigest()[:8]


def manifests(tok, owner):
    d, e = p.gql(tok, MANIFESTS, ws=owner)
    if e:
        raise SystemExit("manifests not read: %s" % e[0][:200])
    return {m["version"]: m for m in d["queryIntegrationAppManifest"] if (m.get("sId") or "").startswith(APP + "::")}


def owner_of(tok):
    d, e = p.gql(tok, APPS, {"c": APP}, ws="jobli")
    apps = (d or {}).get("queryIntegrationApp") or []
    if e or len(apps) != 1:
        raise SystemExit("expected one %s app, found %d %s" % (APP, len(apps), (e or [""])[0][:160]))
    return apps[0].get("ownerWorkspace") or "jobli"


def state(tok, ws):
    d, e = p.gql(tok, STATE, ws=ws)
    if e and not d:
        raise SystemExit("%s not read: %s" % (ws, e[0][:200]))
    d = d or {}
    out = {"plugins": [], "automations": {}, "agents": {}, "skills": {}}
    for pl in d.get("queryPlugin") or []:
        s = ((pl or {}).get("installedManifest") or {}).get("sId") or ""
        if s.startswith(APP + "::"):
            out["plugins"].append((pl["id"], pl.get("lifecycleState"), s))
    for a in d.get("queryAutomation") or []:
        if a:
            out["automations"][a.get("key") or a["id"]] = {
                "id": a["id"], "status": a.get("status"), "enabled": a.get("enabled"),
                "events": sorted(ev for t in a.get("triggers") or [] for ev in (t.get("events") or [])),
                "triggers": sorted(t.get("__typename") for t in a.get("triggers") or []),
                "steps": [s.get("stepKey") for s in a.get("steps") or [] if s],
                "content": digest([a.get("selection"), [(s.get("stepKey"), s.get("when")) for s in a.get("steps") or [] if s]]),
            }
    for g in d.get("queryAgent") or []:
        out["agents"][g.get("name") or g["id"]] = {"id": g["id"], "coordinator": g.get("isCoordinator"), "access": g.get("mcpServerAccess"),
                                                  "tools": len(g.get("allowedToolNames") or []), "instruction": digest(g.get("instruction"))}
    for s in d.get("querySkill") or []:
        out["skills"][s.get("key") or s["id"]] = {"id": s["id"], "instructions": digest(s.get("instructions"))}
    return out


def show(label, st):
    print("%s: plugin %s" % (label, st["plugins"]))
    for k, a in sorted(st["automations"].items()):
        print("   automation %-32s %s %s enabled=%s | events %s | steps %d | content %s" % (k, a["id"], a["status"], a["enabled"], a["events"], len(a["steps"]), a["content"]))
    print("   agents %s" % {k: (v["id"], v["access"], v["instruction"]) for k, v in sorted(st["agents"].items())})
    print("   skills %s" % {k: v["instructions"] for k, v in sorted(st["skills"].items())})


def main():
    tok = p.system_token()
    owner = owner_of(tok)
    ms = manifests(tok, owner)
    if MODE == "report":
        print("%s: owner workspace %s; manifests %s" % (APP, owner, sorted((v, m["status"], "latest" if m.get("isLatest") else "") for v, m in ms.items())))
        d, e = p.gql(tok, "{ discoverAllWorkspaces { name } }")
        for w in sorted(x["name"] for x in (d or {}).get("discoverAllWorkspaces") or []):
            st = state(tok, w)
            if st["plugins"]:
                show(w, st)
        return
    if MODE == "publish":
        manifest = json.load(open(ARGS[0]))
        version = manifest.get("version")
        if manifest.get("appId") not in (None, APP) or not version:
            raise SystemExit("not a %s manifest with a version" % APP)
        if version in ms:
            print("%s::%s is already in the catalogue (%s, %s)" % (APP, version, ms[version]["id"], ms[version]["status"]))
            return
        # PUBLISHED in one write, an upsert on its sId, in the app's owner workspace: a draft
        # cannot be read back through the API, and a write that names no owner changes nothing.
        d, e = p.gql(tok, ADD, {"in": [{"version": version, "manifest": json.dumps(manifest, separators=(",", ":")),
                                         "status": "PUBLISHED", "forApp": {"clientId": APP}}]}, ws=owner)
        if e:
            raise SystemExit("not added: %s" % e[0][:400])
        ms = manifests(tok, owner)
        m = ms.get(version)
        if m is None or m["status"] != "PUBLISHED":
            raise SystemExit("%s::%s is not published after the write" % (APP, version))
        print("published %s::%s as %s; manifests now %s" % (APP, version, m["id"], sorted((v, "latest" if x.get("isLatest") else "") for v, x in ms.items())))
        return
    if MODE == "upgrade":
        version, ws = ARGS[0], ARGS[1]
        m = ms.get(version)
        if m is None or m["status"] != "PUBLISHED":
            raise SystemExit("%s::%s is not published here" % (APP, version))
        before = state(tok, ws)
        if len(before["plugins"]) != 1:
            raise SystemExit("expected one %s plugin in %s, found %d" % (APP, ws, len(before["plugins"])))
        show("before", before)
        plugin, _, on = before["plugins"][0]
        if on == "%s::%s" % (APP, version):
            print("%s is already on %s" % (ws, version))
            return
        d, e = p.gql(tok, UPGRADE, {"id": [plugin], "m": m["id"]}, ws=ws)
        if e:
            raise SystemExit("not upgraded: %s" % e[0][:400])
        after = state(tok, ws)
        show("after", after)
        for kind in ("automations", "agents", "skills"):
            gone = sorted(set(before[kind]) - set(after[kind])); new = sorted(set(after[kind]) - set(before[kind]))
            changed = sorted(k for k in set(before[kind]) & set(after[kind]) if {x: y for x, y in before[kind][k].items() if x != "id"} != {x: y for x, y in after[kind][k].items() if x != "id"})
            reid = sorted(k for k in set(before[kind]) & set(after[kind]) if before[kind][k]["id"] != after[kind][k]["id"])
            print("%s: %d before, %d after | gone %s | new %s | changed %s | made again as new records %s" % (kind, len(before[kind]), len(after[kind]), gone, new, changed, reid))
        # The installer writes an automation's on/off from the manifest: an upgrade switched
        # on automations a workspace had off (prod, 16 Dec 2026). Whether an automation runs
        # is the workspace's choice, so each is put back to what it was.
        for k, a in sorted(after["automations"].items()):
            b = before["automations"].get(k)
            if b and (b["status"], b["enabled"]) != (a["status"], a["enabled"]):
                d, e = p.gql(tok, RESTORE, {"id": [a["id"]], "s": b["status"], "en": bool(b["enabled"])}, ws=ws)
                got = (((d or {}).get("updateAutomation") or {}).get("automation") or [{}])[0]
                if e or (got.get("status"), got.get("enabled")) != (b["status"], bool(b["enabled"])):
                    raise SystemExit("ERROR: %s is %s/%s after the upgrade and could not be put back to %s/%s: %s" % (
                        k, a["status"], a["enabled"], b["status"], b["enabled"], (e or ["not changed"])[0][:200]))
                print("put back: %s was switched to %s/%s by the upgrade; it is %s/%s again" % (k, a["status"], a["enabled"], got["status"], got["enabled"]))
        return
    raise SystemExit(__doc__)


if __name__ == "__main__":
    main()
