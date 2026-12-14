"""Release plan step 18: probes of dev after the partition release, through the real gateway.

Read only. It signs in as the deployment's own client (jobli-system, client credentials,
its secret read from Secret Manager and never printed) and acts as itself, as a member of
a workspace (delegation, X-User-ID), and as a stranger. It prints what each probe found:
counts and outcomes, never a token, an ID or an email.

  python3 migrate_dev/probe_dev.py [workspace] [other workspace]

The workspaces default to `dc98a028` (the largest) and `shared-test`. Counts are checked
against what the migration wrote for the workspace (PROBE_STATE, its state.json in the bucket).
"""
import json
import os
import random
import re
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request

API = os.environ.get("PROBE_API", "https://api.dev.jobli.io")
PROJECT = os.environ.get("PROBE_PROJECT", "joblidev")
APP = os.environ.get("PROBE_APP", "https://app.dev.jobli.io")
# the job board app: the client the public job-ads pages sign in as, and where its secret is
BOARD_CLIENT = os.environ.get("PROBE_BOARD_CLIENT", "jobli-jobboard")
BOARD_SECRET = os.environ.get("PROBE_BOARD_SECRET", "dev-jobboard-client-secret" if PROJECT == "joblidev" else "")
WS = sys.argv[1] if len(sys.argv) > 1 else "dc98a028"
OTHER = sys.argv[2] if len(sys.argv) > 2 else "shared-test"
HERE = os.path.dirname(os.path.abspath(__file__))
MCP_OPS = os.path.join(HERE, "..", "..", "..", "..", "graph", "mcp", "operations")

results = []


def note(name, ok, detail):
    results.append((name, ok))
    print("%s  %-58s %s" % ("PASS" if ok else "FAIL", name, detail), flush=True)


def info(name, detail):
    print("INFO  %-58s %s" % (name, detail), flush=True)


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


def client_token(client_id, secret_name):
    secret = subprocess.run(["gcloud", "secrets", "versions", "access", "latest", "--secret=%s" % secret_name,
                             "--project=%s" % PROJECT], capture_output=True, text=True, check=True).stdout.strip()
    code, body = http("POST", "/oauth/token", {"grant_type": "client_credentials", "client_id": client_id,
                                               "client_secret": secret}, form=True)
    if code != 200 or not body.get("access_token"):
        raise SystemExit("no token for %s: HTTP %s %s" % (client_id, code, str(body)[:200]))
    return body["access_token"]


def system_token():
    return client_token("jobli-system", "jobli_system_client_secret")


def public_page(path):
    """A page of the web app that has no user: its status, whether the server read its list
    for it (the page's props carry it: the server finds the workspace and the app in it and
    reads with the app's token) and whether a token reached the browser (it must not, since
    nextgorillaapp c4ae2007b)."""
    req = urllib.request.Request(APP + path, headers={"Accept": "text/html"})
    try:
        with urllib.request.urlopen(req, timeout=120) as r:
            status, html = r.status, r.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as err:
        return err.code, False
    m = re.search(r'<script id="__NEXT_DATA__"[^>]*>(.*?)</script>', html, re.S)
    props = (json.loads(m.group(1)).get("props") or {}).get("pageProps") if m else None
    listed = bool(props and isinstance(props.get("page"), dict) and "jobAds" in props["page"])
    return status, listed and "access_token" not in html


def gql(token, doc, variables=None, ws=None, user=None):
    """user: (userId, email) of the person the system client acts for. Discovery and many
    rules find a person by their email, so both are sent, as automation sends them."""
    h = {"Authorization": "Bearer " + token}
    if ws:
        h["Jobli-Workspace"] = ws
    if user:
        h["X-User-ID"] = user[0]
        if user[1]:
            h["X-User-Email"] = user[1]
    code, body = http("POST", "/graphql", {"query": doc, "variables": variables or {}}, h)
    errs = [e.get("message", "") for e in body.get("errors") or []] if isinstance(body, dict) else []
    if code != 200 and not errs:
        errs = ["HTTP %s %s" % (code, str(body)[:160])]
    return (body.get("data") if isinstance(body, dict) else None), errs


def written_counts():
    """What the migration wrote for each workspace, by type (its state.json)."""
    src = os.environ.get("PROBE_STATE", "gs://joblidev-dev-dgraph-backups/migration/dev-20261201b/work/state.json")
    try:
        raw = subprocess.run(["gcloud", "storage", "cat", src], capture_output=True, text=True, check=True).stdout
        return {v["name"]: v.get("types") or {} for v in json.loads(raw)["split"].values() if v.get("name")}
    except (subprocess.CalledProcessError, ValueError, KeyError):
        return {}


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
    note("system client lists the workspaces not deleted (discoverAllWorkspaces)", len(every) > 0 and not e,
         "%d workspaces%s" % (len(every), "; errors: " + short(e) if e else ""))
    for name in (WS, OTHER):
        if name not in every:
            raise SystemExit("workspace %r is not among the workspaces found" % name)

    written = written_counts().get(WS, {})
    d, e = gql(tok, "{ total: aggregateCandidate { count } queryCandidate(first: 3) { id } }", ws=WS)
    n = ((d or {}).get("total") or {}).get("count")
    w = written.get("Candidate")
    note("system client reads a workspace's records, with their count",
         bool(n) and len((d or {}).get("queryCandidate") or []) == 3 and (w is None or n <= w),
         "%s candidates in %s (the migration wrote %s)%s" % (n, WS, w, "; errors: " + short(e) if e else ""))

    d, e = gql(tok, "{ queryCandidate(first: 1) { id } }")
    rows = (d or {}).get("queryCandidate") or []
    note("with no workspace named, no workspace's records are read", not rows,
         "rows %d%s" % (len(rows), "; refused: " + short(e) if e else ""))

    # a member of WS, by delegation
    d, e = gql(tok, "{ queryUser(first: 200) { userId email status } }", ws=WS)
    members = [(u["userId"], u.get("email") or "") for u in (d or {}).get("queryUser") or []
               if u.get("userId") and u.get("email") and u.get("status") == "ACTIVE"]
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
        # Through the system client this is not a test of people: a delegated request keeps
        # azp jobli-system, which the rules trust whoever it acts for (design 12.41: every
        # holder of the system client's credentials can act as any person). People's
        # isolation is tested with their own tokens (the e2e suite; a browser sign-in).
        info("system client acting for a member, in a workspace not theirs",
             "rows %d (by design: the system client's own reach)" % len(rows))

    stranger = ("probe-nobody-%06d" % random.randrange(10 ** 6), "probe-nobody@probe.invalid")
    d, e = gql(tok, "{ queryCandidate(first: 1) { id } }", ws=WS, user=stranger)
    rows = (d or {}).get("queryCandidate") or []
    info("system client acting for a person nobody has heard of",
         "rows %d (by design: the system client's own reach)" % len(rows))

    # An app client with no person (the public job-ads pages): it is told the workspaces its
    # app is installed in and no other, and the system client, which is no installed app, none.
    # PROBE_BOARD_SECRET empty: the environment keeps the job board client's secret where this
    # machine cannot read it (production), and these four are not asked.
    doc = "query ($id: [ID!]) { discoverInstalledWorkspaces(id: $id) { id name } }"
    installed = []
    if BOARD_SECRET:
        board = client_token(BOARD_CLIENT, BOARD_SECRET)
        d, e = gql(board, doc)
        installed = [w for w in (d or {}).get("discoverInstalledWorkspaces") or [] if w]
        note("an app client lists the workspaces its app is installed in", len(installed) > 0 and not e,
             "%d workspaces%s" % (len(installed), "; errors: " + short(e) if e else ""))
    else:
        info("the job board client's lookup", "not asked: its secret is not readable here")
    if installed:
        one = installed[0]
        d, e = gql(board, doc, {"id": [one["id"]]})
        got = [w for w in (d or {}).get("discoverInstalledWorkspaces") or [] if w]
        note("... and finds one of them by its ID", len(got) == 1 and got[0]["name"] == one["name"] and not e,
             "%d row(s)%s" % (len(got), "; errors: " + short(e) if e else ""))
        d, e = gql(tok, doc, {"id": [one["id"]]})
        got = [w for w in (d or {}).get("discoverInstalledWorkspaces") or [] if w]
        note("... which the system client is not told", len(got) == 0,
             "%d row(s)%s" % (len(got), "; errors: " + short(e) if e else ""))
        status, listed = public_page("/job-ads/list/%s" % one["id"])
        note("the public job-ads page of that workspace loads its ads", status == 200 and listed,
             "HTTP %s, %s" % (status, "its list read by the server, no token in the page" if listed
                              else "no list read, or a token in the page"))

    req = urllib.request.Request(APP + "/login", method="GET")
    try:
        with urllib.request.urlopen(req, timeout=60) as r:
            app = r.status
    except urllib.error.HTTPError as err:
        app = err.code
    note("the web app answers its sign-in page", app == 200, "HTTP %s" % app)

    failed = [n for n, ok in results if not ok]
    print("\n%d probes, %d failed" % (len(results), len(failed)))
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
