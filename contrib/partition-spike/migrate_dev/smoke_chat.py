"""A chat with the workspace's agent, asked as the smoke test's own person in a workspace
made for it and removed after it: does an environment's chat answer, end to end (gateway,
lambda, agents service, model), without touching a real workspace or person?

The system client acts for the smoke person (smoke-ci), as graph's post-deploy smoke test
does (graph/test/smoke_test.go); the workspace is named smoke-<unix seconds>-chat, so a run
that dies leaves something the smoke test's own clean-up removes. One short question, asked
twice (two model answers).

  python3 migrate_dev/smoke_chat.py          # dev by default; PROBE_API / PROJECT / APP for another

Prints times, statuses and counts, and the first words of the reply.
"""
import json
import sys
import time
import urllib.request

sys.argv = sys.argv[:1]
import probe_dev as p  # noqa: E402

PERSON = ("smoke-ci", "smoke-ci@jobli.io")
QUESTION = "In one short sentence, what can you help me with in this workspace?"
RUN_AGENT = """subscription RunAgent($input: AgentRunRequestInput!) { runAgent(input: $input) {
  status body agentName stream { delta finishReason } } }"""


def ask(tok, ws, query, variables=None):
    d, e = p.gql(tok, query, variables, ws=ws, user=PERSON)
    return d or {}, e


def remove(tok, name):
    v = {"n": name}
    _, e1 = ask(tok, name, "mutation($n: String!) { trashWorkspace(filter: {name: {eq: $n}}) { numUids } }", v)
    _, e2 = ask(tok, name, "mutation($n: String!) @includeDeleted(enabled: true) { deleteWorkspace(filter: {name: {eq: $n}}) { numUids } }", v)
    for _ in range(30):
        d, _ = p.gql(tok, "{ discoverAllWorkspaces { name } }")
        if name not in [w["name"] for w in (d or {}).get("discoverAllWorkspaces") or []]:
            return "removed"
        time.sleep(3)
    return "STILL LISTED after 90 s (%s)" % "; ".join((e1 + e2)[:2])[:200]


def chat(tok, ws):
    d, e = ask(tok, ws, "mutation($in: [AddConversationInput!]!) { addConversation(input: $in) { conversation { id participants { id } } } }",
               {"in": [{"aiAssisted": True, "subject": "Smoke chat"}]})
    if e:
        return {"error": "addConversation: " + e[0][:200]}
    conv = d["addConversation"]["conversation"][0]
    _, e = ask(tok, ws, "mutation($in: [AddMessageInput!]!) { addMessage(input: $in) { numUids } }",
               {"in": [{"body": QUESTION, "role": "USER", "conversation": {"id": conv["id"]}, "sender": {"id": conv["participants"][0]["id"]}}]})
    if e:
        return {"error": "addMessage: " + e[0][:200]}
    body = {"query": RUN_AGENT, "variables": {"input": {"body": QUESTION, "conversationId": conv["id"], "workspaceName": ws,
                                                        "context": {"timezone": "Australia/Sydney"}}}}
    req = urllib.request.Request(p.API.rstrip("/") + "/graphql", data=json.dumps(body).encode(), method="POST", headers={
        "Content-Type": "application/json", "Accept": "text/event-stream", "Authorization": "Bearer " + tok,
        "Jobli-Workspace": ws, "X-User-ID": PERSON[0], "X-User-Email": PERSON[1]})
    out = {"frames": 0, "reply": "", "agents": [], "first_text_s": None, "status": None}
    t0 = time.time()
    try:
        with urllib.request.urlopen(req, timeout=180) as r:
            for raw in r:
                line = raw.decode("utf-8", "replace").strip()
                if not line.startswith("data:") or not line[5:].strip():
                    continue
                try:
                    j = json.loads(line[5:].strip())
                except ValueError:
                    continue
                if j.get("errors"):
                    out["error"] = json.dumps(j["errors"])[:300]
                    continue
                f = (j.get("data") or {}).get("runAgent") or (((j.get("payload") or {}).get("data")) or {}).get("runAgent")
                if not f:
                    continue
                out["frames"] += 1
                delta = (f.get("stream") or {}).get("delta") or ""
                if delta and out["first_text_s"] is None:
                    out["first_text_s"] = round(time.time() - t0, 1)
                out["reply"] += delta
                if f.get("agentName") and f["agentName"] not in out["agents"]:
                    out["agents"].append(f["agentName"])
                if f.get("status") in ("COMPLETED", "FAILED", "ACTION_REQUIRED"):
                    out["status"] = f["status"]
                    if f.get("body") and not out["reply"]:
                        out["reply"] = f["body"]
    except Exception as ex:  # noqa: BLE001
        out["error"] = "%s: %s" % (type(ex).__name__, str(ex)[:200])
    out["total_s"] = round(time.time() - t0, 1)
    return out


def main():
    tok = p.system_token()
    name = "smoke-%d-chat" % int(time.time())
    print("environment: %s" % p.PROJECT)
    t0 = time.time()
    _, e = p.gql(tok, "mutation($i: CreateWorkspaceInput!) { createWorkspace(input: $i) { id name } }",
                 {"i": {"name": name, "displayName": "Smoke chat"}}, user=PERSON)
    ok = False
    try:
        if e:
            print("createWorkspace failed: %s" % e[0][:240])
            return 1
        print("workspace %s made in %.1f s" % (name, time.time() - t0))
        d, e = ask(tok, name, "{ queryAgent(first: 50) { name modelTier } }")
        agents = d.get("queryAgent") or []
        print("agents in it: %d%s" % (len(agents), (" (%s)" % e[0][:120]) if e else ""))
        # asked twice, each in a chat of its own: the first pays for whatever was asleep (the
        # agents service scales to nothing), the second is what a person waits once it is up
        ok = True
        for label in ("first chat", "second chat"):
            c = chat(tok, name)
            if c.get("error"):
                print("%s error: %s" % (label, c["error"]))
            print("%s: status %s | first text after %s s | whole turn %s s | frames %s | answered by %s | reply of %d characters: %s" % (
                label, c.get("status"), c.get("first_text_s"), c.get("total_s"), c.get("frames"), ", ".join(c.get("agents") or []) or "?",
                len(c.get("reply") or ""), json.dumps((c.get("reply") or "")[:100])))
            ok = ok and c.get("status") == "COMPLETED" and len(c.get("reply") or "") > 10
    finally:
        print("workspace %s: %s" % (name, remove(tok, name)))
    print("RESULT: %s" % ("the chat answers" if ok else "THE CHAT DID NOT ANSWER"))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
