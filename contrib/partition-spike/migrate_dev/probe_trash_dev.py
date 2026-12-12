"""The trash release on a deployment, read only: the workspace an operation names itself, by
name and by ID, through the real gateway; @includeDeleted; an MCP operation as written; and a
tool call through the MCP server.

  python3 migrate_dev/probe_trash_dev.py [workspace]       # dc98a028 by default
  PROBE_API / PROBE_PROJECT as probe_dev.py.
"""
import json, os, sys, urllib.request, urllib.error
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import probe_dev as P

WS = sys.argv[1] if len(sys.argv) > 1 else "dc98a028"
fails = []
def note(name, ok, detail=""):
    if not ok: fails.append(name)
    P.note(name, ok, detail)

tok = P.system_token()
d, e = P.gql(tok, "{ w: discoverAllWorkspaces { id name } }")
ws_id = next((w["id"] for w in (d or {}).get("w") or [] if w["name"] == WS), None)
note("the workspace is found, with the ID of its record", bool(ws_id), e)

Q = "query($w: String) @workspace(id: $w) { queryCompany(first: 3) { id } total: aggregateCompany { count } }"
d, e = P.gql(tok, "{ queryCompany(first: 3) { id } }")
note("no header, no directive: no workspace's records", not (d or {}).get("queryCompany"), P.short(e))
d, e = P.gql(tok, Q, {"w": WS})
by_name = (d or {}).get("total", {}) or {}
note("no header, @workspace by name: the gateway mints it, the records are read", bool((d or {}).get("queryCompany")) and not e, "%s %s" % (by_name, P.short(e)))
d, e = P.gql(tok, Q, {"w": ws_id})
note("no header, @workspace by the ID of its record: the same", ((d or {}).get("total") or {}) == by_name and not e, "%s %s" % ((d or {}).get("total"), P.short(e)))
d, e = P.gql(tok, Q, {"w": "some-other-workspace"}, ws=WS)
note("header for one workspace, directive for another: refused", bool(e) and not (d or {}).get("queryCompany"), P.short(e))

C = "query($w: String, $d: Boolean) @workspace(id: $w) @includeDeleted(enabled: $d) { aggregateCompany { count } }"
live = ((P.gql(tok, C, {"w": WS})[0] or {}).get("aggregateCompany") or {}).get("count")
alls = ((P.gql(tok, C, {"w": WS, "d": True})[0] or {}).get("aggregateCompany") or {}).get("count")
note("@includeDeleted counts the companies in the Trash too", isinstance(live, int) and isinstance(alls, int) and alls > live, "%s live, %s with the Trash" % (live, alls))

mcp = open(os.path.join(P.MCP_OPS, "QueryCompanies.graphql")).read()
d, e = P.gql(tok, mcp, {"first": 3, "workspace_name": ws_id})
note("the MCP operation QueryCompanies as written, workspace_name by ID, no header", ((d or {}).get("total") or {}).get("count") == live and not e, "%s %s" % ((d or {}).get("total"), P.short(e)))

# a tool call through the MCP server, as a client makes it
def mcp_call(method, params, session=None):
    h = {"Authorization": "Bearer " + tok, "Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
    if session: h["mcp-session-id"] = session
    req = urllib.request.Request(P.API + "/mcp", data=json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode(), headers=h, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=120) as r:
            raw, sid = r.read().decode("utf-8", "replace"), r.headers.get("mcp-session-id")
    except urllib.error.HTTPError as err:
        return err.code, {"raw": err.read().decode("utf-8", "replace")[:200]}, None
    for line in raw.splitlines():
        if line.startswith("data:"):
            raw = line[5:].strip()
    try:
        return 200, json.loads(raw), sid
    except ValueError:
        return 200, {"raw": raw[:200]}, sid
code, init, sid = mcp_call("initialize", {"protocolVersion": "2025-03-26", "capabilities": {}, "clientInfo": {"name": "probe", "version": "1"}})
code, lst, _ = mcp_call("tools/list", {}, sid)
tools = {t["name"]: t for t in ((lst.get("result") or {}).get("tools") or [])}
props = ((tools.get("QueryCompanies") or {}).get("inputSchema") or {}).get("properties") or {}
note("tools/list: QueryCompanies declares workspace_name and include_deleted itself", "workspace_name" in props and "include_deleted" in props, "%d tools, %s" % (len(tools), sorted(props)[:12]))
code, res, _ = mcp_call("tools/call", {"name": "QueryCompanies", "arguments": {"first": 2, "workspace_name": WS}}, sid)
text = json.dumps(res)[:4000]
note("tools/call QueryCompanies with workspace_name: answered with the workspace's total", ('"count"' in text or 'count' in text) and str(live) in text and '"isError": true' not in text, text[:220])

print("\n%d probes, %d failed" % (9 + 1, len(fails)))
sys.exit(1 if fails else 0)
