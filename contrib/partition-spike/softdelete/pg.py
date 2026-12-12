"""Talks to the running playground through its stand-in gateway, as the system client or as a person."""
import base64, json, time, urllib.parse, urllib.request, urllib.error
GATEWAY = "http://localhost:8790"
WS = "dc98a028"
def _post(url, body, headers):
    req = urllib.request.Request(url, data=body, headers=headers, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=600) as r:
            return json.loads(r.read() or b"{}")
    except urllib.error.HTTPError as e:
        return {"errors": [{"message": "HTTP %s: %s" % (e.code, e.read().decode("utf-8", "replace")[:300])}]}
def b64(b): return base64.urlsafe_b64encode(b).rstrip(b"=").decode()
_keys = {}
def key(client="jobli-system", sub=None, email=None):
    k = (client, sub)
    if k not in _keys:
        basic = "Basic " + base64.b64encode(("%s:unused" % client).encode()).decode()
        if sub:
            idt = "x.%s.x" % b64(json.dumps({"email": email or "", "user_id": sub}).encode())
            q = {"grant_type": "password", "username": sub, "password": idt, "scope": "_all"}
        else:
            q = {"grant_type": "client_credentials", "scope": "_all"}
        _keys[k] = _post(GATEWAY + "/oauth/token?" + urllib.parse.urlencode(q), b"", {"Authorization": basic})["access_token"]
    return _keys[k]
def gql(query, variables=None, who=None, deleted=False, ws=WS, group=None, client=None):
    """who: None for the system client, or (userId, email) for a person signed in to the web app."""
    k = key(client or ("jobli-web" if who else "jobli-system"), *(who or (None, None)))
    h = {"Authorization": "Bearer " + k, "Content-Type": "application/json", "Jobli-Workspace": ws}
    if deleted: h["Jobli-Include-Deleted"] = "true"
    if group: h["Jobli-Group"] = group
    t = time.time()
    r = _post(GATEWAY + "/graphql", json.dumps({"query": query, "variables": variables or {}}).encode(), h)
    r["ms"] = (time.time() - t) * 1000
    return r
def data(*a, **k):
    r = gql(*a, **k)
    if r.get("errors"): raise RuntimeError(json.dumps(r["errors"])[:600])
    return r["data"]
