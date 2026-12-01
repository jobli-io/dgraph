"""Release plan step 18: probes of dev after the partition release, through the real gateway.

Read only. It signs in as the deployment's own client (jobli-system, client credentials,
its secret read from Secret Manager and never printed) and acts as itself, as a member of
a workspace (delegation, X-User-ID), and as a stranger. It prints what each probe found:
counts and outcomes, never a token, an ID or an email.

  python3 migrate_dev/probe_dev.py [workspace] [other workspace]

The workspaces default to `jobli` and `shared-test`.
"""
import json
import os
import random
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request

API = os.environ.get("PROBE_API", "https://api.dev.jobli.io")
PROJECT = os.environ.get("PROBE_PROJECT", "joblidev")
WS = sys.argv[1] if len(sys.argv) > 1 else "jobli"
OTHER = sys.argv[2] if len(sys.argv) > 2 else "shared-test"
HERE = os.path.dirname(os.path.abspath(__file__))
MCP_OPS = os.path.join(HERE, "..", "..", "..", "..", "graph", "mcp", "operations")

results = []


def note(name, ok, detail):
    results.append((name, ok))
    print("%s  %-58s %s" % ("PASS" if ok else "FAIL", name, detail), flush=True)


def http(method, path, body=None, headers=None, form=False):
    data = None
    h = dict(headers or {})
    if body is not None:
        if form:
            data = urllib.parse.urlencode(body).encode()
            h["Content-Type"] = "application/x-www-form-urlencoded"
        else:
            data = json.dumps(body).encode()
            h["Content-Type"] = "application/json"
    req = urllib.request.Request(API + path, data=data, method=method, headers=h)
    try:
        with urllib.request.urlopen(req, timeout=120) as r:
            return r.status, json.loads(r.read() or b"{}")
    except urllib.error.HTTPError as e:
        raw = e.read() or b"{}"
        try:
            return e.code, json.loads(raw)
        except ValueError:
            return e.code, {"raw": raw.decode(errors="replace")[:200]}


def system_token():
    secret = subprocess.run(["gcloud", "secrets", "versions", "access", "latest", "--secret=jobli_system_client_secret",
                             "--project=%s" % PROJECT], capture_output=True, text=True, check=True).stdout.strip()
    code, body = http("POST", "/oauth/token", {"grant_type": "client_credentials", "client_id": "jobli-system",
                                               "client_secret": secret}, form=True)
    if code != 200 or not body.get("access_token"):
        raise SystemExit("no token for jobli-system: HTTP %s %s" % (code, str(body)[:200]))
    return body["access_token"]


def gql(token, doc, variables=None, ws=None, user=None):
    h = {"Authorization": "Bearer " + token}
    if ws:
        h["Jobli-Workspace"] = ws
    if user:
        h["X-User-ID"] = user
    code, body = http("POST", "/graphql", {"query": doc, "variables": variables or {}}, h)
    errs = [e.get("message", "") for e in body.get("errors") or []] if isinstance(body, dict) else []
    if code != 200 and not errs:
        errs = ["HTTP %s %s" % (code, str(body)[:160])]
    return (body.get("data") if isinstance(body, dict) else None), errs


def short(errs):
    return "; ".join(sorted({e[:110] for e in errs}))[:240]


def main():
    code, jwks = http("GET", "/.well-known/jwks.json")
    note("the gateway publishes its key set", code == 200 and len(jwks.get("keys", [])) >= 1,
         "HTTP %s, %d key(s)" % (code, len(jwks.get("keys", []))))

    tok = system_token()

    # the system client, as itself
    d, e = gql(tok, "{ discoverAllWorkspaces { name } }")
    every = sorted(w["name"] for w in (d or {}).get("discoverAllWorkspaces") or [] if w and w.get("name"))
    note("system client lists every workspace (discoverAllWorkspaces)", len(every) > 100 and not e,
         "%d workspaces%s" % (len(every), "; errors: " + short(e) if e else ""))
    for name in (WS, OTHER):
        if name not in every:
            raise SystemExit("workspace %r is not among the workspaces found" % name)

    d, e = gql(tok, "{ total: aggregateCandidate { count } queryCandidate(first: 3) { id } }", ws=WS)
    n = ((d or {}).get("total") or {}).get("count")
    note("system client reads a workspace's records, with their count", bool(n) and len((d or {}).get("queryCandidate") or []) == 3,
         "%s candidates in %s%s" % (n, WS, "; errors: " + short(e) if e else ""))

    d, e = gql(tok, "{ queryCandidate(first: 1) { id } }")
    rows = (d or {}).get("queryCandidate") or []
    note("with no workspace named, no workspace's records are read", not rows,
         "rows %d%s" % (len(rows), "; refused: " + short(e) if e else ""))

    # a member of WS, by delegation
    d, e = gql(tok, "{ queryUser(first: 100) { userId status } }", ws=WS)
    members = [u["userId"] for u in (d or {}).get("queryUser") or [] if u.get("userId") and u.get("status") == "ACTIVE"]
    if not members:
        raise SystemExit("no active member of %s found: %s" % (WS, short(e)))
    member = random.choice(members)
    d, e = gql(tok, "{ discoverWorkspaces { name } }", user=member)
    mine = sorted(w["name"] for w in (d or {}).get("discoverWorkspaces") or [] if w and w.get("name"))
    note("a member finds their workspaces (discoverWorkspaces)", WS in mine and not e,
         "%d workspace(s), %s among them: %s" % (len(mine), WS, WS in mine))

    d, e = gql(tok, "{ total: aggregateJob { count } queryJob(first: 2) { id title } }", ws=WS, user=member)
    note("a member reads their workspace's jobs, with the count", d is not None and (d.get("total") or {}).get("count") is not None and not e,
         "%s jobs%s" % (((d or {}).get("total") or {}).get("count"), "; errors: " + short(e) if e else ""))

    d, e = gql(tok, "{ me { userId } }", ws=WS, user=member)
    me = [u for u in (d or {}).get("me") or [] if u]
    note("lambda answers for a member (me)", bool(me) and not e, "%d row(s)%s" % (len(me), "; errors: " + short(e) if e else ""))

    mcp = open(os.path.join(MCP_OPS, "QueryCandidates.graphql")).read()
    d, e = gql(tok, mcp, {"first": 5}, ws=WS, user=member)
    total = ((d or {}).get("total") or {}).get("count")
    rows = (d or {}).get("queryCandidate") or []
    note("the MCP list tool answers its total", total is not None and len(rows) <= 5,
         "total %s, %d rows%s" % (total, len(rows), "; errors: " + short(e) if e else ""))

    others = [w for w in every if w not in mine]
    if others:
        away = OTHER if OTHER not in mine else others[0]
        d, e = gql(tok, "{ queryCandidate(first: 1) { id } }", ws=away, user=member)
        rows = (d or {}).get("queryCandidate") or []
        note("a member is refused a workspace they are not in", not rows,
             "rows %d; %s" % (len(rows), short(e) or "no error"))

    stranger = "probe-nobody-%06d" % random.randrange(10 ** 6)
    d, e = gql(tok, "{ queryCandidate(first: 1) { id } }", ws=WS, user=stranger)
    rows = (d or {}).get("queryCandidate") or []
    note("a person nobody has heard of is refused", not rows, "rows %d; %s" % (len(rows), short(e) or "no error"))

    failed = [n for n, ok in results if not ok]
    print("\n%d probes, %d failed" % (len(results), len(failed)))
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
