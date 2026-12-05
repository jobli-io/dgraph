"""Production before and after the engine alone changes (partitions off): is it up, and does
it answer as before. Read only, through the real gateway.

It signs in as the deployment's own client (jobli-system, client credentials, its secret
read from Secret Manager and never printed) and prints counts, statuses and times: never
a token, an ID or an email.

  python3 migrate_dev/probe_prod_engine.py            # once
  python3 migrate_dev/probe_prod_engine.py watch 600  # every 5 s for 600 s: one line each,
                                                      # to see how long the alpha was away
"""
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

API = os.environ.get("PROBE_API", "https://api.prod.jobli.io")
APP = os.environ.get("PROBE_APP", "https://app.prod.jobli.io")
PROJECT = os.environ.get("PROBE_PROJECT", "jobliprod")

READS = [
    ("workspaces", "{ aggregateWorkspace { count } }", lambda d: d["aggregateWorkspace"]["count"]),
    ("candidates", "{ aggregateCandidate { count } }", lambda d: d["aggregateCandidate"]["count"]),
    ("jobs", "{ aggregateJob { count } }", lambda d: d["aggregateJob"]["count"]),
    ("a page of candidates", "{ queryCandidate(first: 20) { id } }",
     lambda d: len(d["queryCandidate"])),
    ("a job ad with its portal forms", "{ queryJobAd(first: 5) { id hasPortalForm { id } } }", lambda d: len(d["queryJobAd"])),
    ("one workspace", "{ queryWorkspace(first: 1) { id } }", lambda d: len(d["queryWorkspace"])),
    ("the schema's types", "{ __schema { types { name } } }", lambda d: len(d["__schema"]["types"])),
    ("users of one workspace", "{ queryWorkspace(first: 1) { hasUser(first: 5) { id } } }", lambda d: len(d["queryWorkspace"])),
]


def http(method, url, body=None, headers=None, form=False, timeout=60):
    data, h = None, dict(headers or {})
    if body is not None:
        if form:
            data, h["Content-Type"] = urllib.parse.urlencode(body).encode(), "application/x-www-form-urlencoded"
        else:
            data, h["Content-Type"] = json.dumps(body).encode(), "application/json"
    req = urllib.request.Request(url, data=data, method=method, headers=h)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read()
            return r.status, raw
    except urllib.error.HTTPError as e:
        return e.code, e.read()
    except Exception as e:  # the alpha or the gateway away
        return 0, str(e)[:80].encode()


def token():
    secret = subprocess.run(["gcloud", "secrets", "versions", "access", "latest", "--secret=jobli_system_client_secret",
                             "--project=%s" % PROJECT], capture_output=True, text=True, check=True).stdout.strip()
    code, raw = http("POST", API + "/oauth/token", {"grant_type": "client_credentials", "client_id": "jobli-system",
                                                    "client_secret": secret}, form=True)
    try:
        tok = json.loads(raw).get("access_token")
    except ValueError:
        tok = None
    if code != 200 or not tok:
        raise SystemExit("no token for jobli-system: HTTP %s" % code)
    return tok


def gql(tok, doc, timeout=60):
    began = time.time()
    code, raw = http("POST", API + "/graphql", {"query": doc}, {"Authorization": "Bearer " + tok}, timeout=timeout)
    ms = (time.time() - began) * 1000
    try:
        body = json.loads(raw)
    except ValueError:
        return code, None, [raw.decode(errors="replace")[:80]], ms
    errs = [e.get("message", "")[:110] for e in body.get("errors") or []] if isinstance(body, dict) else []
    return code, (body.get("data") if isinstance(body, dict) else None), errs, ms


def once():
    code, _ = http("GET", APP + "/login")
    print("%-34s HTTP %s" % ("the web app's sign-in page", code))
    tok = token()
    print("%-34s ok" % "a token for the system client")
    failed = 0
    for name, doc, pick in READS:
        code, data, errs, ms = gql(tok, doc)
        try:
            val = pick(data)
        except Exception:
            val = None
        ok = code == 200 and val is not None and not errs
        failed += 0 if ok else 1
        print("%-34s %s  %6.0f ms  %s%s" % (name, "ok  " if ok else "FAIL", ms, val, ("  errors: " + "; ".join(errs)) if errs else ""))
    return failed


def watch(seconds):
    tok = token()
    began, down_since, longest = time.time(), None, 0.0
    while time.time() - began < seconds:
        code, data, errs, ms = gql(tok, "{ queryWorkspace(first: 1) { id } }", timeout=30)
        ok = code == 200 and data and not errs
        now = time.time()
        if not ok and down_since is None:
            down_since = now
        if ok and down_since is not None:
            longest = max(longest, now - down_since)
            print("%s back after %.0f s" % (time.strftime("%H:%M:%S"), now - down_since), flush=True)
            down_since = None
        print("%s %s HTTP %s %5.0f ms%s" % (time.strftime("%H:%M:%S"), "up  " if ok else "DOWN", code, ms,
                                           ("  " + "; ".join(errs)[:90]) if errs else ""), flush=True)
        time.sleep(5)
    if down_since is not None:
        print("still down at the end, for %.0f s" % (time.time() - down_since))
    print("longest time away: %.0f s" % longest)


if __name__ == "__main__":
    if len(sys.argv) > 1 and sys.argv[1] == "watch":
        watch(int(sys.argv[2]) if len(sys.argv) > 2 else 600)
    else:
        sys.exit(1 if once() else 0)
