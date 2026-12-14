"""MCP tools whose server is in the Trash, taken out of use (graph: from now on lambda's
McpServer.update hook does it when a server is removed). Removing a server in the web app set
its `deleted` and left its tools live: agents were offered them and took approvals from them
(dev, 14 Dec 2026). Runs as the system client, through the API, one workspace at a time.

  python3 migrate_dev/orphan_mcp_tools.py report [workspace]   # reads only
  python3 migrate_dev/orphan_mcp_tools.py apply  [workspace]

PROBE_API / PROBE_PROJECT as for probe_dev.py (dev by default). Prints counts, workspace names
and server names only.
"""
import sys

MODE = sys.argv[1] if len(sys.argv) > 1 else "report"
ONLY = sys.argv[2] if len(sys.argv) > 2 else None
sys.argv = sys.argv[:1]
import probe_dev as p  # noqa: E402

READ = """{ queryMcpTool(first: 2000) { id name server { id name deleted } } }"""
WRITE = """mutation($id: [ID!]) { updateMcpTool(input: { filter: { id: $id }, set: { deleted: true } }) { numUids } }"""


def main():
    if MODE not in ("report", "apply"):
        raise SystemExit("report or apply")
    tok = p.system_token()
    if ONLY:
        names = [ONLY]
    else:
        d, e = p.gql(tok, "{ discoverAllWorkspaces { name } }")
        names = [w["name"] for w in (d or {}).get("discoverAllWorkspaces") or []]
    total = {"workspaces": 0, "orphaned tools": 0, "marked": 0, "failed": 0}
    for name in names:
        d, e = p.gql(tok, READ, ws=name)
        if e:
            print("  %s: not read: %s" % (name, e[0][:120]))
            continue
        orphans = [t for t in (d or {}).get("queryMcpTool") or [] if (t.get("server") or {}).get("deleted")]
        if not orphans:
            continue
        total["workspaces"] += 1
        total["orphaned tools"] += len(orphans)
        by_server = {}
        for t in orphans:
            by_server[t["server"]["name"]] = by_server.get(t["server"]["name"], 0) + 1
        print("  %s: %d tools of removed servers %s" % (name, len(orphans), by_server))
        if MODE == "apply":
            ids = [t["id"] for t in orphans]
            for i in range(0, len(ids), 200):
                d, e = p.gql(tok, WRITE, {"id": ids[i:i + 200]}, ws=name)
                n = ((d or {}).get("updateMcpTool") or {}).get("numUids") or 0
                if e or not n:
                    total["failed"] += len(ids[i:i + 200])
                    print("    not marked: %s" % ((e or ["no record changed"])[0][:160]))
                else:
                    total["marked"] += n
    print(", ".join("%s %d" % kv for kv in total.items()))


if __name__ == "__main__":
    main()
