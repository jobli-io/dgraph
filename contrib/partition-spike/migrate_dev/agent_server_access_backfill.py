"""Agent.mcpServerAccess written on the agents made before the field (graph b56355f, 16 Dec
2026). The schema stores it when an agent is made: SELECTED if MCP servers are linked to the
agent, ALL otherwise. An agent with no value is read by the same rule each time, so one that
loses its last link would go from "only these servers" to "every server". This writes the
value once, by that rule, so that it stays what it was.

Runs as the system client, through the API, one workspace at a time. An agent that already
has a value is left alone, so it is safe to run again.

  python3 migrate_dev/agent_server_access_backfill.py report [workspace]   # reads only
  python3 migrate_dev/agent_server_access_backfill.py apply  [workspace]

PROBE_API / PROBE_PROJECT as for probe_dev.py (dev by default). Prints counts and workspace
names only.
"""
import sys

MODE = sys.argv[1] if len(sys.argv) > 1 else "report"
ONLY = sys.argv[2] if len(sys.argv) > 2 else None
sys.argv = sys.argv[:1]
import probe_dev as p  # noqa: E402

READ = """{ queryAgent(first: 2000) { id mcpServerAccess mcpServers { id } } }"""
WRITE = """mutation($id: [ID!], $access: AgentMcpServerAccess) {
  updateAgent(input: { filter: { id: $id }, set: { mcpServerAccess: $access } }) { numUids } }"""


def main():
    if MODE not in ("report", "apply"):
        raise SystemExit("report or apply")
    tok = p.system_token()
    if ONLY:
        names = [ONLY]
    else:
        d, e = p.gql(tok, "{ discoverAllWorkspaces { name } }")
        names = [w["name"] for w in (d or {}).get("discoverAllWorkspaces") or []]
    total = {"workspaces read": 0, "agents": 0, "already set": 0, "to SELECTED": 0, "to ALL": 0, "written": 0, "failed": 0}
    for name in names:
        d, e = p.gql(tok, READ, ws=name)
        if e:
            if "mcpServerAccess" in e[0]:
                raise SystemExit("this graph's schema has no Agent.mcpServerAccess yet: nothing to do (%s)" % e[0][:120])
            print("  %s: not read: %s" % (name, e[0][:120]))
            continue
        agents = (d or {}).get("queryAgent") or []
        total["workspaces read"] += 1
        total["agents"] += len(agents)
        unset = [a for a in agents if not a.get("mcpServerAccess")]
        total["already set"] += len(agents) - len(unset)
        groups = {
            "SELECTED": [a["id"] for a in unset if a.get("mcpServers")],
            "ALL": [a["id"] for a in unset if not a.get("mcpServers")],
        }
        total["to SELECTED"] += len(groups["SELECTED"])
        total["to ALL"] += len(groups["ALL"])
        if unset:
            print("  %s: %d agents without a value: %d with servers linked (SELECTED), %d without (ALL)"
                  % (name, len(unset), len(groups["SELECTED"]), len(groups["ALL"])))
        if MODE != "apply":
            continue
        for access, ids in groups.items():
            for i in range(0, len(ids), 100):
                part = ids[i:i + 100]
                d, e = p.gql(tok, WRITE, {"id": part, "access": access}, ws=name)
                n = ((d or {}).get("updateAgent") or {}).get("numUids") or 0
                if e or n != len(part):
                    total["failed"] += len(part) - (0 if e else n)
                    total["written"] += 0 if e else n
                    print("    %s not written for all: %s" % (access, (e or ["%d of %d records changed" % (n, len(part))])[0][:160]))
                else:
                    total["written"] += n
    print(", ".join("%s %d" % kv for kv in total.items()))


if __name__ == "__main__":
    main()
