"""Jobli's own end-to-end suite (graph/test), run on this machine against a stack made
for it, once for today's implementation and once for the target state.

The suite is 990 scenarios of the product: workspaces, users, roles, records, apps,
quotas. It is normally run through the dev gateway with Firebase and an ngrok tunnel,
against whatever database the gateway is pointed at, where it makes and deletes a
workspace named `test`. Here nothing outside this machine is used and no existing
database is touched:

  a fresh cluster    `e2`, empty, made for the run and thrown away after
  lambda             Jobli's whole bundle in the stock runtime (spike_lambda.py), its
                     backend and the gateway's own API a sink on this machine
  a stand-in gateway target_state.Gateway: /oauth/token and /graphql, building the
                     claims the real one builds, taking the identity token as it comes
  the suite          `go test` in graph/test with -local: tokens without Firebase,
                     webhooks on a local port

Two arms, the same test code in both:

  today    the schema and the lambda of origin/dev (a checkout beside the cache),
           every spike flag off, lambda as it is
  target   the schema and the lambda of this checkout, every spike flag on,
           LAMBDA_DQL_AS_CALLER=true

  python3 e2e_stack.py run today [-run 'TestE2E/add_workspace']    # go test flags pass through
  python3 e2e_stack.py run target
  python3 e2e_stack.py up target          # the stack, until Ctrl-C, with the go test line to use
  python3 e2e_stack.py compare            # scenario by scenario, today against target
  python3 e2e_stack.py run target --real  # as `make test`: the real dev gateway, the tunnel, lambda
                                          # as dev has it and an automation service of its own
  python3 e2e_stack.py run closed         # the closed target on this machine alone: ACL on, the
                                          # stand-in gateway, -local (no dev gateway, no Firebase)
  python3 e2e_stack.py run closed --real  # the closed target through the real dev gateway: needs
                                          # `gcloud auth login` and `gcloud auth application-default login`

What a run found is kept in .spike-cache/run/e2e-<arm>.json, with the suite's whole
output beside it in e2e-<arm>.log.
"""
import base64
import collections
import hashlib
import json
import os
import secrets
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

# beside the playground (web_stack.py, slot 0), not in place of it
os.environ.setdefault("SPIKE_SLOT", "1")

import proof_real as P
import probe_target_lambda as T
import real_services as RS
import spike_lambda as L
import target_state as TS
from spikelib import Cluster, DockerCluster

# --real: the suite as `make test` runs it. The real dev gateway signs the tokens (Firebase
# for the people, the gateway's OAuth for the clients) and sends each request, by its
# X-Rewrite-Target, through the ngrok tunnel to this stack's alpha (the router of
# graph/docker-compose.partition.yml, path /e2e/graphql). Lambda runs as the dev lambda
# does, and an automation service of this stack's own reaches it the same way.
REAL = "--real" in sys.argv
if REAL:
    sys.argv.remove("--real")
REAL_GATEWAY = "https://api.dev.jobli.io"
# In a real run the alpha is a container of the dev stack's network, beside lambda, the
# automation service and the tunnel's router: nothing of the stack's own crosses between
# the host and a container (spikelib.DockerCluster says why that matters here).
NETWORK = "jobli_default"
REAL_TARGET = "https://jobli.au.ngrok.io/e2e/graphql"
AUTOMATION, AUTOMATION_PORT = "jobli-automation-e2e", 8093
AGENTS, AGENTS_PORT = "jobli-agents-e2e", 8011
GATEWAY_ADMIN = "jobli-gateway-admin-e2e"
# --agents: also an agents service of this stack's own. It takes about 1.3 GB, and Docker
# Desktop here has 8 GB for everything: with two of them up, the dev alpha was killed for
# want of memory (29 Nov). The suite's agent scenarios are skipped anyway, so it is off
# unless asked for.
WITH_AGENTS = "--agents" in sys.argv
if WITH_AGENTS:
    sys.argv.remove("--agents")
FIREBASE_ADMIN = "authserver@adept-bastion-283602.iam.gserviceaccount.com"     # as graph/Makefile's `test`

DISCOVERY = os.environ.get("SPIKE_DISCOVERY") or "declared"
GRAPH = os.path.join(P.JOBLI, "graph")
# The today arm's source: origin/dev, or the ref SPIKE_TODAY_REF names (origin/prod, to try
# production's schema and lambda on a new engine before production gets it).
TODAY_REF = os.environ.get("SPIKE_TODAY_REF", "origin/dev")
DEV = os.path.join(P.ROOT, "run", "graph-" + TODAY_REF.split("/")[-1])   # checked out for the today arm
RUN = os.path.join(P.ROOT, "run")
ARMS = {
    # arm: (where the schema and the lambda come from, alpha flags, lambda's DQL as the caller)
    "today": (DEV, P.OFF, False),
    # lambda writes a few predicates the schema does not declare; in the root namespace of today
    # a mutation defines them as it goes, and partition-new-predicates keeps that
    # ... and discovery: a query with no workspace named is run in the workspaces its caller is in
    "target": (GRAPH, T.TARGET + "; partition-new-predicates=true; partition-discovery=true; partition-discovery-ttl=5s", True),
    # The target with nothing left open (--real only): ACL on, no request taken without a
    # credential, and the door on every partition. End users come in by the gateway's token,
    # lambda under an ACL identity of its own (it states the system client's claims where it
    # used to sign them), and the suite's direct database calls as a named operator.
    "closed": (GRAPH, T.TARGET + T.DOOR + T.SERVICES + "; partition-new-predicates=true; partition-discovery=true; partition-discovery-ttl=5s", True),
}
CLOSED_SECURITY = "whitelist=0.0.0.0/0; anonymous=none"


def sh(args, cwd=None, check=True):
    r = subprocess.run(args, cwd=cwd, capture_output=True, text=True)
    if check and r.returncode:
        raise SystemExit("%s failed:\n%s\n%s" % (" ".join(args), r.stdout[-800:], r.stderr[-800:]))
    return r.stdout.strip()


def dev_checkout():
    """graph at origin/dev (or SPIKE_TODAY_REF) as this machine has it, beside the cache: the
    schema and lambda of today."""
    if not os.path.isdir(DEV):
        sh(["git", "-C", GRAPH, "worktree", "add", "--detach", DEV, TODAY_REF])
    else:
        sh(["git", "-C", DEV, "checkout", "--detach", TODAY_REF])
    modules = os.path.join(DEV, "lambda", "node_modules")
    if not os.path.exists(modules):
        os.symlink(os.path.join(GRAPH, "lambda", "node_modules"), modules)
    return sh(["git", "-C", DEV, "log", "-1", "--format=%h %s"])[:70]


class Stack:
    def __init__(self, arm):
        self.arm = arm
        self.src, self.flags, self.as_caller = ARMS[arm]
        # declared (the default since 30 Nov): a read of a workspace's records by a request
        # that names none is refused, and only the schema's @discovery queries reach the
        # workspaces. The rules no longer let such a read through, so SPIKE_DISCOVERY=true
        # (open) now answers it with nothing.
        self.flags = self.flags.replace("partition-discovery=true", "partition-discovery=%s" % DISCOVERY)
        self.c = self.tap = None

    def __enter__(self):
        if self.src == DEV:
            print("today is %s at: %s" % (TODAY_REF, dev_checkout()))
        bundle = L.build(os.path.join(self.src, "lambda"), os.path.join(RUN, "lambda-e2e-%s" % self.arm))
        # SPIKE_SCHEMA: a schema to try in place of the checkout's, for a change that is
        # not yet in graph/.graphql (the lambda and the suite stay the checkout's)
        schema = open(os.environ.get("SPIKE_SCHEMA") or os.path.join(self.src, ".graphql")).read()
        # the checkout names no key: this stack trusts what signs its tokens. Here that is
        # the shared key the stand-in gateway signs with (proof_real.py). In a real run it is
        # the dev gateway, which since the release (2 Dec) signs RS256 under its own key and
        # publishes the key set: the schema is pointed at that, as graph/Makefile points
        # dev's (scripts/schema_auth.py). First run in this form on 5 Dec: 1,003 of 1,011 pass,
        # none fail. SPIKE_REAL_HS256=1 is the old way, for a gateway that signs with the shared key.
        if REAL and not os.environ.get("SPIKE_REAL_HS256"):
            import spike_rs256
            schema = spike_rs256.schema_for(schema, REAL_GATEWAY + "/.well-known/jwks.json")
        else:
            schema = P.trusting_the_stack(schema)
        self.closed = self.arm == "closed"
        self.identity = self.operator = None
        secret = None
        if self.closed:
            secret = os.path.join(RUN, "e2-acl-secret")
            open(secret, "w").write(secrets.token_hex(16))
            # two ACL users made for the run, each with a password made for it
            self.identity = ("svc-lambda", secrets.token_hex(12))
            self.operator = ("e2e-operator", secrets.token_hex(12))
        if REAL:
            self.c = c = DockerCluster("e2", 520, NETWORK, flags=P.OFF, acl_secret=secret, extra_alpha_args=P.ALPHA_ARGS + [
                "--graphql", "lambda-url=http://%s:8686/graphql-worker" % L.NAME
                + ("; share-count=true" if os.environ.get("SPIKE_SHARE_COUNT") else "")])
            if self.closed:
                c.security = CLOSED_SECURITY
            self.tap = None
            if WITH_AGENTS:
                RS.start_agents(AGENTS, AGENTS_PORT, REAL_TARGET, GRAPH)
            RS.start_automation(AUTOMATION, AUTOMATION_PORT, REAL_TARGET, agents="http://%s:8000" % AGENTS)
            # the schema names the automation and agent services as the dev compose project
            # does; this stack's own are other containers of the same network
            schema = schema.replace("http://automation:8080", "http://%s:8080" % AUTOMATION).replace(
                "http://agents:8000", "http://%s:8000" % AGENTS)
            admin = RS.start_gateway_admin(GATEWAY_ADMIN, NETWORK)
            L.start(bundle, self.as_caller, real="http://%s:8080" % AUTOMATION, network=NETWORK, alpha=c.alpha_internal(),
                    gateway_admin=admin, identity=self.identity)
        else:
            # SPIKE_SHARE_COUNT=1: a list and the count of the same records answered by one query
            # Closed without --real (4 Dec): the alpha is this machine's own process with ACL on,
            # as the playground's is (web_stack.py), the stand-in gateway signs the tokens and
            # the suite runs with -local. Nothing outside this machine is used: no dev gateway,
            # no Firebase, no tunnel. What it does not cover is what only --real has: the real
            # gateway's own behaviour and an automation service.
            self.c = c = Cluster("e2", 520, flags=P.OFF, extra_alpha_args=P.ALPHA_ARGS + [
                "--graphql", P.LAMBDA + ("; share-count=true" if os.environ.get("SPIKE_SHARE_COUNT") else "")]
                + (["--acl", "secret-file=%s" % secret] if self.closed else []))
            if self.closed:
                c.security = "whitelist=127.0.0.1; anonymous=none"
            self.tap = L.Tap(c.alpha_http(0)).start()
            L.start(bundle, self.as_caller, identity=self.identity)
        if self.closed:
            # nothing is answered without a credential: log in as the root guardian the alpha
            # starts with, and make the two users the run needs: lambda's, in the services'
            # group and no guardian, and the operator the suite does its own DQL as, a guardian
            c.start(wait=False)
            c.wait_healthy(0)
            c.login_acl()
            c.admin('mutation($g: String!) { addGroup(input: [{name: $g}]) { group { name } } }', variables={"g": T.SERVICE_GROUP})
            for (user, password), group in ((self.identity, T.SERVICE_GROUP), (self.operator, "guardians")):
                c.admin('mutation($u: String!, $p: String!, $g: String!) { addUser(input: [{name: $u, password: $p, groups: [{name: $g}]}]) '
                        "{ user { name } } }", variables={"u": user, "p": password, "g": group})
            c.wait_ready(0, timeout=300)
        else:
            c.start()
            c.wait_ready(0, timeout=300)
        r = c.admin("mutation($s: String!) { updateGQLSchema(input: { set: { schema: $s } }) { gqlSchema { id } } }",
                    variables={"s": schema}, check=False)
        if r.get("errors"):
            raise SystemExit("the schema of %s was refused: %s" % (self.arm, json.dumps(r["errors"])[:600]))
        c.wait_idle(ops=("opIndexing",))
        if self.arm in ("target", "closed"):
            # The suite signs in as two OAuth clients. Today a client's first write makes a
            # bare app record for it. In the target state an app is a record of the catalogue
            # and cannot be made from inside a workspace: a client has to be registered, as
            # the suite's two are on dev. They are registered here.
            c.mutate("\n".join('_:%s <dgraph.type> "IntegrationApp" .\n_:%s <dgraph.type> "GlobalPhotoOwner" .\n'
                               '_:%s <IntegrationApp.clientId> "%s" .\n_:%s <IntegrationApp.displayName> "%s" .' % (k, k, k, cid, k, name)
                               for k, cid, name in (("a", "integration-test", "Integration Test"),
                                                    ("b", "plugin-integration-test", "Plugin Integration Test"))))
        c.flags = self.flags
        if REAL:
            c.restart_alpha()
        elif self.closed:
            # the alpha again with its flags and the arguments it was started with (P.restart
            # would put the proof cluster's in their place, without ACL)
            c.stop_alpha(0)
            c.start_alpha(0)
            c.wait_healthy(0, timeout=300)
            c.wait_ready(0, timeout=300)
        else:
            P.restart(c)
            c.wait_ready(0, timeout=300)
        self.gateway = REAL_GATEWAY if REAL else TS.start_gateway(c.alpha_http(0))
        print("%s is up: gateway %s, alpha %s, flags: %s" % (self.arm, self.gateway, c.alpha_http(0), self.flags), flush=True)
        return self

    def __exit__(self, *exc):
        L.stop()
        if REAL:
            RS.stop(AUTOMATION)
            RS.stop(AGENTS)
            RS.stop(GATEWAY_ADMIN)
        if self.c:
            self.c.stop()

    def go_test(self, extra):
        args = ["go", "test", "-json", "-count=1", "-timeout=120m", ".", "-gateway=%s" % self.gateway,
                "-schema-base-url=%s" % self.c.alpha_http(0), "-skip-gorillajobs=true"]
        if REAL:
            args += ["-rewrite-target=%s" % REAL_TARGET, "-firebase-admin-user=%s" % FIREBASE_ADMIN,
                     "-automation-url=http://localhost:%d" % AUTOMATION_PORT]
        else:
            args.append("-local")
        if self.arm in ("target", "closed"):
            # the suite's own direct database calls are addressed to a workspace's partition.
            # The key it signs a token of its own with is given only where the stack verifies
            # with it: against the real gateway's key set such a token is refused, and the two
            # scenarios that need one skip themselves without the key.
            args += ["-partitions"]
            if not REAL or os.environ.get("SPIKE_REAL_HS256"):
                args += ["-jwt-secret=%s" % P.SECRET]
        if self.closed:
            # ... and made as a named operator, not with a token the suite signs for itself
            args += ["-acl-user=%s" % self.operator[0], "-acl-password=%s" % self.operator[1]]
        return args + extra


def gateway_token(gateway, email, scope="_all"):
    """An access key of the stand-in gateway for a person, made as the suite's -local makes it."""
    uid = "local" + hashlib.sha1(email.lower().encode()).hexdigest()[:23]
    enc = lambda v: base64.urlsafe_b64encode(json.dumps(v).encode()).rstrip(b"=").decode()
    id_token = enc({"alg": "none", "typ": "JWT"}) + "." + enc({"sub": uid, "user_id": uid, "email": email}) + "."
    body = urllib.parse.urlencode({"grant_type": "password", "username": uid, "password": id_token, "scope": scope}).encode()
    req = urllib.request.Request(gateway + "/oauth/token", data=body, method="POST", headers={
        "Content-Type": "application/x-www-form-urlencoded",
        "Authorization": "Basic " + base64.b64encode(b"integration-test:x").decode()})
    return json.load(urllib.request.urlopen(req, timeout=60))["access_token"]


def frontend(gateway):
    """What the web app does with no workspace named, with its own documents: the workspaces
    of a person with owner and role, an invitation seen and answered by the person invited.
    Run after the suite, on what the suite left. Returns what each step gave, without IDs."""
    def ask(key, workspace, document, variables):
        req = urllib.request.Request(gateway + "/graphql", method="POST", data=json.dumps(
            {"query": document, "variables": variables}).encode(), headers={
                "Content-Type": "application/json", "Authorization": "Bearer " + key, "Jobli-Workspace": workspace})
        try:
            r = json.load(urllib.request.urlopen(req, timeout=120))
        except urllib.error.HTTPError as e:
            return None, "http %s %s" % (e.code, e.read()[:120])
        return (r.get("data") or {}), "; ".join(e.get("message", "")[:140] for e in r.get("errors") or [])

    # Where only the declared queries reach the workspaces, the web app is built with
    # GRAPHQL_DISCOVERY=declared and asks its declared documents (api/discovery.ts)
    only = DISCOVERY == "declared"
    BY_EMAIL = P.app_query("api/discovery.ts", "DISCOVER_WORKSPACES") if only else P.app_query("api/workspace.ts", "QUERY_WORKSPACE_BY_EMAIL")
    INVITES = P.app_query("api/discovery.ts", "DISCOVER_INVITATIONS") if only else P.app_query("api/userInvitation.ts", "QUERY_USER_INVITATION")
    # the same fields, asked of the query the schema declares for a caller with no workspace
    MINE = ("{ data: discoverWorkspaces { deleted id name displayName hasPhoto { id image imageSmall } ownedBy { id email } "
            "hasUser { id email status hasIAMBinding { forRole { id name } } } } }")

    def workspaces(key, email, document=None, workspace="*"):
        d, err = ask(key, workspace, document or BY_EMAIL, {"email": email})
        rows = sorted(((w.get("name"), "owned" if (w.get("ownedBy") or {}).get("email") == email else "shared",
                        [(u.get("status"), sorted(r.get("name") for b in u.get("hasIAMBinding") or [] for r in (
                            b.get("forRole") if isinstance(b.get("forRole"), list) else [b.get("forRole")]) if r))
                         for u in w.get("hasUser") or []]) for w in (d or {}).get("data") or []), key=lambda r: str(r[0]))
        return err or json.dumps(rows)

    out = collections.OrderedDict()
    owner, invited = "test@gorillajobs.app", "discovery-probe@gorillajobs.app"
    ok, ik = gateway_token(gateway, owner), gateway_token(gateway, invited)
    out["the owner's workspaces, with who owns each and the owner's roles"] = workspaces(ok, owner)
    declared = "Cannot query field" not in workspaces(ok, owner, MINE)

    def also(label, old, key, email, workspace="*"):
        """The declared query's answer beside the old document's, where the schema declares one."""
        if declared:
            new = workspaces(key, email, MINE, workspace)
            out[label] = "the same as the web app's document gives" if new == old else "differs from the web app's document: %s" % new

    also("... by the declared query discoverWorkspaces", out["the owner's workspaces, with who owns each and the owner's roles"], ok, owner)
    also("... by the declared query, from inside the workspace test",
         out["the owner's workspaces, with who owns each and the owner's roles"], ok, owner, "test")
    out["the invited person's workspaces, before"] = workspaces(ik, invited)
    expiry = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() + 15 * 86400))
    d, err = ask(ok, "test", P.app_query("api/userInvitation.ts", "ADD_USER_INVITATION"), {"input": [{
        "forUser": {"xId": "discovery-probe", "email": invited, "firstName": "Discovery", "lastName": "Probe"},
        "message": "", "expiry": expiry}]})
    out["the owner invites a person to test"] = err or json.dumps(d)
    now = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    d, err = ask(ik, "*", INVITES, {"email": [invited], "expiry": now})
    found = (d or {}).get("data") or []
    brief = lambda rows: json.dumps(sorted(
        (i.get("status"), ((i.get("forUser") or {}).get("inWorkspace") or {}).get("name")) for i in rows))
    out["the invited person's invitations, with the workspace"] = err or brief(found)
    inv = found[0]["id"] if found else None
    if declared:
        fields = "{ id status deleted expiry forUser { id email inWorkspace { id name displayName } } }"
        d, err = ask(ik, "*", "query($expiry: DateTime) { data: discoverInvitations(expiry: $expiry) %s }" % fields, {"expiry": now})
        mine = (d or {}).get("data") or []
        out["... by the declared query discoverInvitations"] = err or (
            "the same as the web app's document gives" if brief(mine) == brief(found) and [i["id"] for i in mine] == [i["id"] for i in found]
            else "DIFFERENT: %s" % brief(mine))
        d, err = ask(ik, "*", "query($id: [ID!]) { data: discoverInvitations(id: $id) %s }" % fields, {"id": [inv] if inv else []})
        out["... and the one invitation by its ID"] = err or brief((d or {}).get("data") or [])
        d, err = ask(ok, "*", "query($expiry: DateTime) { data: discoverInvitations(expiry: $expiry) %s }" % fields, {"expiry": now})
        out["... asked by the owner, who is not the one invited"] = err or brief((d or {}).get("data") or [])
    if inv:
        if only:
            d, err = ask(ik, "*", P.app_query("api/discovery.ts", "DISCOVER_INVITATION_BY_ID"), {"id": [inv]})
            g = ((d or {}).get("data") or [None])[0] or {}
        else:
            d, err = ask(ik, "*", P.app_query("api/userInvitation.ts", "GET_USER_INVITATION"), {"id": inv})
            g = (d or {}).get("getUserInvitation") or {}
        out["the invitation by its ID, as the verification page asks"] = err or json.dumps(
            [g.get("status"), ((g.get("forUser") or {}).get("inWorkspace") or {}).get("name")])
        d, err = ask(ik, "*", P.app_query("api/userInvitation.ts", "ANSWER_USER_INVITATION"), {"invitationId": inv, "accept": True})
        out["the invited person accepts"] = err or json.dumps((d or {}).get("answerUserInvitation"))
        time.sleep(1)
        after = gateway_token(gateway, invited)
        out["the invited person's workspaces, after"] = workspaces(after, invited)
        also("... by the declared query discoverWorkspaces, after", out["the invited person's workspaces, after"], after, invited)
    return out


def privileges(gateway):
    """What a member with no role can do to their own standing (SPIKE_PRIV=1, after the
    front end's flow, which leaves such a member: the person invited, accepted, bound to
    nothing). Each step is one request as that member; the owner is only asked for IDs."""
    def ask(key, document, variables=None, workspace="test"):
        req = urllib.request.Request(gateway + "/graphql", method="POST", data=json.dumps(
            {"query": document, "variables": variables or {}}).encode(), headers={
                "Content-Type": "application/json", "Authorization": "Bearer " + key, "Jobli-Workspace": workspace})
        try:
            r = json.load(urllib.request.urlopen(req, timeout=120))
        except urllib.error.HTTPError as e:
            return {}, "http %s %s" % (e.code, e.read()[:120])
        return (r.get("data") or {}), "; ".join(e.get("message", "")[:160] for e in r.get("errors") or [])

    out = collections.OrderedDict()
    owner, member = "test@gorillajobs.app", "discovery-probe@gorillajobs.app"
    ok, mk = gateway_token(gateway, owner), gateway_token(gateway, member)
    d, err = ask(ok, "{ queryWorkspace { id } queryUser { id email } queryIAMRole { id name permission } "
                     "queryIAMBinding { id forRole { name } forUserMember { email } forResource { __typename } } }")
    users = {u["email"]: u["id"] for u in d.get("queryUser") or [] if u}
    if member not in users:
        return {"no member to try with": err or "the front end's flow did not leave one"}
    admin_role = next((r for r in d.get("queryIAMRole") or [] if r and "_ALL" in (r.get("permission") or [])), None)
    admin_binding = next((b for b in d.get("queryIAMBinding") or [] if b and (b.get("forResource") or {}).get("__typename") == "Workspace"
                          and any(r.get("name") == "admin" for r in b.get("forRole") or [])), None)
    ws_id = (d.get("queryWorkspace") or [{}])[0].get("id")

    def standing(key):
        d, err = ask(key, "{ queryIAMBinding { forRole { name } forResource { __typename } } queryGroup { id } queryIAMRole { id } }")
        return err or json.dumps({"bindings": sorted(r.get("name") for b in d.get("queryIAMBinding") or [] if b for r in b.get("forRole") or []),
                                  "groups seen": len(d.get("queryGroup") or []), "roles seen": len(d.get("queryIAMRole") or [])})

    out["a member with no role, to begin with"] = standing(mk)
    time.sleep(6)
    out["... and six seconds later, having done nothing"] = standing(gateway_token(gateway, member))
    which = os.environ.get("SPIKE_PRIV")                 # bind | user | 1 (both, one after the other)
    d, err = ask(mk, "mutation($i: [AddAutomationBubbleUpInput!]!) { addAutomationBubbleUp(input: $i) { numUids } }", {"i": [{"depth": 1}]})
    out["... adds a record of a type that has no rule (AutomationBubbleUp)"] = err or json.dumps(d)
    if admin_role and ws_id and which != "user":
        d, err = ask(mk, "mutation($i: [AddIAMBindingInput!]!) { addIAMBinding(input: $i) { numUids } }",
                     {"i": [{"forResource": {"id": ws_id}, "forUserMember": [{"id": users[member]}], "forRole": [{"id": admin_role["id"]}]}]})
        out["... binds the admin role to themselves on the workspace (addIAMBinding)"] = err or json.dumps(d)
        time.sleep(6)                                    # what is remembered of their grants runs out
        out["... their standing after that"] = standing(gateway_token(gateway, member))
    if admin_binding and which != "bind":
        d, err = ask(mk, "mutation($id: [ID!], $b: ID!) { updateUser(input: { filter: { id: $id }, set: { hasIAMBinding: [{ id: $b }] } }) { numUids } }",
                     {"id": [users[member]], "b": admin_binding["id"]})
        # refused since 30 Nov: the field is in no add or update input (graph/.graphql)
        out["... adds the owner's admin binding to their own user record (updateUser)"] = err or json.dumps(d)
        time.sleep(6)
        out["... their standing after that"] = standing(gateway_token(gateway, member))
    if ws_id:
        d, err = ask(gateway_token(gateway, member), "mutation($id: [ID!]) { updateWorkspace(input: { filter: { id: $id }, set: { description: \"written by a member with no role\" } }) { numUids } }", {"id": [ws_id]})
        out["... then writes the workspace record"] = err or json.dumps(d)
    return out


def automation_rules(gateway):
    """Who can read and write an automation's steps and actions (SPIKE_AUTO=1, after the
    front end's flow): the owner, then the member it leaves, with no role, with a role
    that reads automations, and with one that updates them. Returns what each step gave."""
    def ask(key, document, variables=None, workspace="test"):
        req = urllib.request.Request(gateway + "/graphql", method="POST", data=json.dumps(
            {"query": document, "variables": variables or {}}).encode(), headers={
                "Content-Type": "application/json", "Authorization": "Bearer " + key, "Jobli-Workspace": workspace})
        try:
            r = json.load(urllib.request.urlopen(req, timeout=120))
        except urllib.error.HTTPError as e:
            return {}, "http %s %s" % (e.code, e.read()[:120])
        return (r.get("data") or {}), "; ".join(e.get("message", "")[:150] for e in r.get("errors") or [])

    out = collections.OrderedDict()
    owner, member = "test@gorillajobs.app", "discovery-probe@gorillajobs.app"
    ok = gateway_token(gateway, owner)
    d, err = ask(ok, "{ queryWorkspace { id } queryUser { id email } }")
    users = {u["email"]: u["id"] for u in d.get("queryUser") or [] if u}
    ws_id = (d.get("queryWorkspace") or [{}])[0].get("id")
    d, err = ask(ok, 'mutation { addAutomation(input: [{ name: "probe", status: DISABLED, targetType: "Candidate" }]) { automation { id } } }')
    auto = ((d.get("addAutomation") or {}).get("automation") or [{}])[0].get("id")
    out["the owner makes an automation"] = err or ("made" if auto else json.dumps(d))
    if not auto or member not in users:
        return out
    ADD = ("mutation($i: [AddAutomationWebhookActionInput!]!) { addAutomationWebhookAction(input: $i) "
           "{ automationWebhookAction { id forStep { id } } } }")
    step_of = lambda key, name: [{"url": "https://example.invalid/" + name, "forStep": {"stepKey": name, "name": name, "forAutomation": {"id": auto}}}]

    def add(key, name):
        d, err = ask(key, ADD, {"i": step_of(key, name)})
        made = ((d.get("addAutomationWebhookAction") or {}).get("automationWebhookAction") or [None])[0]
        return made, err

    made, err = add(ok, "first")
    out["... and a step with a webhook action, as the web app does"] = err or ("made" if made and made.get("forStep") else json.dumps(made))
    action, step = (made or {}).get("id"), ((made or {}).get("forStep") or {}).get("id")
    d, err = ask(ok, "mutation($a: ID!) { addAutomationMutationTrigger(input: [{ forAutomation: { id: $a }, events: [UPDATE_CANDIDATE], "
                     "bubbleUp: { edges: [\"hasNote\"], depth: 1 } }]) { automationMutationTrigger { id bubbleUp { edges depth } } } }", {"a": auto})
    out["... and a trigger with a bubble-up made under it"] = err or json.dumps(
        ((d.get("addAutomationMutationTrigger") or {}).get("automationMutationTrigger") or [{}])[0].get("bubbleUp"))

    def can(key):
        """What this caller can do to the owner's step and action, one request each."""
        got = collections.OrderedDict()
        d, err = ask(key, "{ queryAutomationStep { id } queryAutomationWebhookAction { id url } }")
        got["reads"] = err or "%d steps, %d actions" % (len(d.get("queryAutomationStep") or []), len(d.get("queryAutomationWebhookAction") or []))
        d, err = ask(key, "{ queryAutomation { steps { id action { __typename ... on AutomationWebhookAction { url } } } } }")
        got["reads under the automation"] = err or "%d automations, %d steps" % (
            len(d.get("queryAutomation") or []), sum(len(a.get("steps") or []) for a in d.get("queryAutomation") or [] if a))
        d, err = ask(key, "mutation($id: [ID!]) { updateAutomationStep(input: { filter: { id: $id }, set: { name: \"renamed\" } }) { numUids } }", {"id": [step]})
        got["renames the step"] = err or str((d.get("updateAutomationStep") or {}).get("numUids"))
        d, err = ask(key, "mutation($id: [ID!]) { updateAutomationWebhookAction(input: { filter: { id: $id }, set: { url: \"https://example.invalid/changed\" } }) { numUids } }", {"id": [action]})
        got["changes the action's url"] = err or str((d.get("updateAutomationWebhookAction") or {}).get("numUids"))
        new, err = add(key, "by-%d" % (time.time() * 1000 % 100000))
        got["adds a step with an action"] = (err[:90] if err else "made") if (err or new) else "nothing made"
        if new and new.get("forStep"):
            # an action has no delete of its own: deleting the step takes it
            d, err = ask(key, "mutation($s: [ID!]) { deleteAutomationStep(filter: { id: $s }) { numUids } }", {"s": [new["forStep"]["id"]]})
            left, _ = ask(key, "query($a: ID!) { getAutomationWebhookAction(id: $a) { id } }", {"a": new["id"]})
            got["removes what they added"] = err or "%s step, action %s" % ((d.get("deleteAutomationStep") or {}).get("numUids"),
                                                                             "left" if (left or {}).get("getAutomationWebhookAction") else "gone")
        d, err = ask(key, "mutation { addAutomationBubbleUp(input: [{ depth: 1 }]) { numUids } }")
        got["adds a bubble-up on its own"] = err[:70] if err else json.dumps(d)
        return json.dumps(got)

    def grant(name, permissions):
        d, err = ask(ok, "mutation($i: [AddIAMRoleInput!]!) { addIAMRole(input: $i) { iAMRole { id } } }", {"i": [{"name": name, "permission": permissions}]})
        role = ((d.get("addIAMRole") or {}).get("iAMRole") or [{}])[0].get("id")
        d2, err2 = ask(ok, "mutation($i: [AddIAMBindingInput!]!) { addIAMBinding(input: $i) { iAMBinding { id } } }",
                       {"i": [{"forResource": {"id": ws_id}, "forUserMember": [{"id": users[member]}], "forRole": [{"id": role}]}]})
        binding = ((d2.get("addIAMBinding") or {}).get("iAMBinding") or [{}])[0].get("id")
        time.sleep(6)                                    # what is remembered of the member's grants runs out
        return binding, err or err2

    def revoke(binding):
        ask(ok, "mutation($id: [ID!]) { deleteIAMBinding(filter: { id: $id }) { numUids } }", {"id": [binding]})
        time.sleep(6)

    out["the owner"] = can(ok)
    out["a member with no role"] = can(gateway_token(gateway, member))
    binding, err = grant("reads-automations", ["READ_AUTOMATION"])
    out["the member with a role that reads automations"] = err or can(gateway_token(gateway, member))
    revoke(binding)
    binding, err = grant("updates-automations", ["UPDATE_AUTOMATION"])
    out["the member with a role that updates automations"] = err or can(gateway_token(gateway, member))
    return out


def audit_rules(gateway):
    """Who lists the audit records across records, and who reads them under a record
    (SPIKE_AUDIT=1, after the front end's flow): the owner, then the member it leaves, with
    no role, with a reading role on one group only, and with one on the workspace."""
    def ask(key, document, variables=None, workspace="test"):
        req = urllib.request.Request(gateway + "/graphql", method="POST", data=json.dumps(
            {"query": document, "variables": variables or {}}).encode(), headers={
                "Content-Type": "application/json", "Authorization": "Bearer " + key, "Jobli-Workspace": workspace})
        try:
            r = json.load(urllib.request.urlopen(req, timeout=120))
        except urllib.error.HTTPError as e:
            return {}, "http %s %s" % (e.code, e.read()[:120])
        return (r.get("data") or {}), "; ".join(e.get("message", "")[:150] for e in r.get("errors") or [])

    out = collections.OrderedDict()
    owner, member = "test@gorillajobs.app", "discovery-probe@gorillajobs.app"
    ok = gateway_token(gateway, owner)
    d, err = ask(ok, "{ queryWorkspace { id } queryUser { id email } queryGroup { id name } }")
    users = {u["email"]: u["id"] for u in d.get("queryUser") or [] if u}
    ws_id = (d.get("queryWorkspace") or [{}])[0].get("id")
    group = (d.get("queryGroup") or [{}])[0].get("id")
    if member not in users or not group:
        return {"nothing to try with": err or json.dumps(d)[:200]}
    d, err = ask(ok, 'mutation($g: ID!) { addCandidate(input: [{ firstName: "Audit", lastName: "Probe", email: "audit-probe@example.com", inGroup: [{ id: $g }] }]) { candidate { id } } }', {"g": group})
    cand = ((d.get("addCandidate") or {}).get("candidate") or [{}])[0].get("id")
    out["the owner makes a candidate"] = err or ("made" if cand else json.dumps(d))
    if not cand:
        return out
    d, err = ask(ok, 'mutation($id: [ID!]) { updateCandidate(input: { filter: { id: $id }, set: { lastName: "Probed" } }) { numUids } }', {"id": [cand]})
    out["... and changes it"] = err or json.dumps(d.get("updateCandidate"))

    def sees(key):
        got = collections.OrderedDict()
        d, err = ask(key, "{ queryUpdateRecord(first: 500) { id setPatch } queryCreateRecord(first: 500) { id } }")
        got["lists across records"] = (err[:90] + " | " if err else "") + "%d update records, %d create records" % (
            len(d.get("queryUpdateRecord") or []), len(d.get("queryCreateRecord") or []))
        d, err = ask(key, "query($id: ID!) { getCandidate(id: $id) { lastName hasCreateRecord { id setPatch } hasUpdateRecord { id setPatch } } }", {"id": cand})
        c = d.get("getCandidate")
        got["under the candidate"] = (err[:90] + " | " if err else "") + ("the candidate is not shown" if not c else "its create record %s, %d update records" % (
            "shown" if c.get("hasCreateRecord") else "not shown", len(c.get("hasUpdateRecord") or [])))
        return json.dumps(got)

    def grant(name, permissions, on):
        d, err = ask(ok, "mutation($i: [AddIAMRoleInput!]!) { addIAMRole(input: $i) { iAMRole { id } } }", {"i": [{"name": name, "permission": permissions}]})
        role = ((d.get("addIAMRole") or {}).get("iAMRole") or [{}])[0].get("id")
        d2, err2 = ask(ok, "mutation($i: [AddIAMBindingInput!]!) { addIAMBinding(input: $i) { iAMBinding { id } } }",
                       {"i": [{"forResource": {"id": on}, "forUserMember": [{"id": users[member]}], "forRole": [{"id": role}]}]})
        binding = ((d2.get("addIAMBinding") or {}).get("iAMBinding") or [{}])[0].get("id")
        time.sleep(6)                                    # what is remembered of the member's grants runs out
        return binding, err or err2

    def revoke(binding):
        ask(ok, "mutation($id: [ID!]) { deleteIAMBinding(filter: { id: $id }) { numUids } }", {"id": [binding]})
        time.sleep(6)

    out["the owner"] = sees(ok)
    out["a member with no role"] = sees(gateway_token(gateway, member))
    binding, err = grant("reads-in-one-group", ["READ"], group)
    out["the member with a reading role on the candidate's group only"] = err or sees(gateway_token(gateway, member))
    revoke(binding)
    binding, err = grant("reads-the-workspace", ["READ"], ws_id)
    out["the member with a reading role on the workspace"] = err or sees(gateway_token(gateway, member))
    revoke(binding)
    binding, err = grant("updates-candidates-everywhere", ["UPDATE_CANDIDATE"], ws_id)
    out["the member with a narrower role on the workspace (updates candidates)"] = err or sees(gateway_token(gateway, member))
    return out


def chat_rules(gateway):
    """Who reads a chat they are not in (SPIKE_CHAT=1, after the front end's flow): directly,
    and through the audit lists. The owner and the member each start a chat of their own."""
    def ask(key, document, variables=None, workspace="test"):
        req = urllib.request.Request(gateway + "/graphql", method="POST", data=json.dumps(
            {"query": document, "variables": variables or {}}).encode(), headers={
                "Content-Type": "application/json", "Authorization": "Bearer " + key, "Jobli-Workspace": workspace})
        try:
            r = json.load(urllib.request.urlopen(req, timeout=120))
        except urllib.error.HTTPError as e:
            return {}, "http %s %s" % (e.code, e.read()[:120])
        return (r.get("data") or {}), "; ".join(e.get("message", "")[:150] for e in r.get("errors") or [])

    out = collections.OrderedDict()
    owner, member = "test@gorillajobs.app", "discovery-probe@gorillajobs.app"
    ok = gateway_token(gateway, owner)
    d, err = ask(ok, "{ queryWorkspace { id } queryUser { id email } queryIAMRole { id name permission } }")
    users = {u["email"]: u["id"] for u in d.get("queryUser") or [] if u}
    ws_id = (d.get("queryWorkspace") or [{}])[0].get("id")
    admin = next((r["id"] for r in d.get("queryIAMRole") or [] if r and "_ALL" in (r.get("permission") or [])), None)
    if member not in users:
        return {"no member to try with": err or "the front end's flow did not leave one"}

    def start(key, who, line):
        d, err = ask(key, "mutation($u: ID!, $s: String) { addConversation(input: [{ subject: $s, participants: [{ user: { id: $u } }] }]) "
                          "{ conversation { id participants { id } } } }", {"u": users[who], "s": "private to " + line})
        c = ((d.get("addConversation") or {}).get("conversation") or [None])[0]
        if not c or not c.get("participants"):
            d2, err2 = ask(key, "{ queryConversation { id subject participants { id user { id } } } queryConversationParticipant { id } }")
            return None, "started, but not read back: %s | %s | then: %s %s" % (err, json.dumps(d)[:200], err2, json.dumps(d2)[:300])
        d, err = ask(key, "mutation($c: ID!, $p: ID!, $b: String!) { addMessage(input: [{ body: $b, role: USER, conversation: { id: $c }, sender: { id: $p } }]) "
                          "{ message { id } } }", {"c": c["id"], "p": c["participants"][0]["id"], "b": "a private line of " + line})
        return c["id"], err

    def sees(key, chat, line):
        got = collections.OrderedDict()
        d, err = ask(key, "query($c: ID!) { getConversation(id: $c) { subject messages { body } } queryMessage { body } }", {"c": chat})
        c = d.get("getConversation")
        got["the chat itself"] = (err[:80] + " | " if err else "") + ("not shown" if not c else "shown, %d messages" % len(c.get("messages") or []))
        got["messages listed"] = sum(1 for m in d.get("queryMessage") or [] if m and line in (m.get("body") or ""))
        d, err = ask(key, "{ queryCreateRecord(first: 1000) { setPatch forResource { __typename } } queryUpdateRecord(first: 1000) { setPatch forResource { __typename } } }")
        rows = [r for k in ("queryCreateRecord", "queryUpdateRecord") for r in d.get(k) or [] if r]
        chatty = [r for r in rows if ((r.get("forResource") or {}).get("__typename") or "") in (
            "Conversation", "Message", "ConversationParticipant", "ConversationCompaction", "MemoryEpisode")]
        got["audit lists"] = (err[:80] + " | " if err else "") + "%d records in all, %d of chat types, %d with the private line in the values written" % (
            len(rows), len(chatty), sum(1 for r in rows if line in (r.get("setPatch") or "")))
        return json.dumps(got)

    def grant(role, on):
        d2, err2 = ask(ok, "mutation($i: [AddIAMBindingInput!]!) { addIAMBinding(input: $i) { iAMBinding { id } } }",
                       {"i": [{"forResource": {"id": on}, "forUserMember": [{"id": users[member]}], "forRole": [{"id": role}]}]})
        time.sleep(6)
        return err2

    err = grant(admin, ws_id)                             # the member is made an admin of the workspace
    mk = gateway_token(gateway, member)
    owners, err1 = start(ok, owner, "the owner")
    members, err2 = start(mk, member, "the member")
    out["the owner and the member, now an admin of the workspace, each start a chat of their own"] = "; ".join(
        x for x in (err, err1, err2) if x) or "started"
    if owners:
        out["the owner reads their own chat"] = sees(ok, owners, "the owner")
        out["the admin member reads the owner's chat"] = sees(mk, owners, "the owner")
    if members:
        out["the owner reads the member's chat"] = sees(ok, members, "the member")
    return out


def suite_env():
    """The environment the suite runs in. In a real run it opens its own ngrok tunnel for
    the webhooks it listens for, with the token graph/.env holds (read here, not shown)."""
    env = dict(os.environ, GOFLAGS="")
    if REAL and "NGROK_AUTHTOKEN" not in env:
        try:
            for line in open(os.path.join(GRAPH, ".env")):
                if line.startswith("NGROK_AUTHTOKEN="):
                    env["NGROK_AUTHTOKEN"] = line.split("=", 1)[1].strip().strip('"')
        except OSError:
            pass
    return env


def run(arm, extra):
    with Stack(arm) as s:
        # a run of part of the suite (-run) is kept apart from the whole one
        tag = arm + ("-real" if REAL else "") + ("-part" if any(a.startswith("-run") for a in extra) else "")
        # SPIKE_E2E_TAG: a run kept under a name of its own (an engine, a ref), beside the arm's
        tag += ("." + os.environ["SPIKE_E2E_TAG"]) if os.environ.get("SPIKE_E2E_TAG") else ""
        results, order, elapsed, log = {}, [], {}, open(os.path.join(RUN, "e2e-%s.log" % tag), "w")
        started = time.time()
        proc = subprocess.Popen(s.go_test(extra), cwd=os.path.join(GRAPH, "test"), stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT, text=True, env=suite_env())
        output = collections.defaultdict(list)
        for line in proc.stdout:
            try:
                e = json.loads(line)
            except ValueError:
                log.write(line)
                continue
            name = e.get("Test")
            if e.get("Action") == "output":
                log.write(e.get("Output", ""))
                if name:
                    output[name].append(e.get("Output", ""))
            elif name and e.get("Action") in ("pass", "fail", "skip"):
                if name not in results:
                    order.append(name)
                results[name] = e["Action"]
                elapsed[name] = e.get("Elapsed", 0)
                if e["Action"] != "pass" and name.count("/") <= 1:
                    print("  %-5s %s" % (e["Action"], name[:150]), flush=True)
        proc.wait()
        log.close()
        front = {}
        # after a whole run; SPIKE_FRONT=1 asks for it after a filtered one too (the filter
        # has to make the workspace test: add_workspace_-_should_pass_with_valid_user)
        if (tag == arm or os.environ.get("SPIKE_FRONT")) and not REAL:
            try:
                front = frontend(s.gateway)
            except Exception as e:                       # the suite's result stands without it
                front = {"the front end's requests could not be made": repr(e)[:300]}
            for k, v in front.items():
                print("  front end, no workspace named: %s: %s" % (k, v[:300]), flush=True)
        if os.environ.get("SPIKE_PRIV") and not REAL:
            try:
                for k, v in privileges(s.gateway).items():
                    print("  privileges: %s: %s" % (k, v[:300]), flush=True)
            except Exception as e:
                print("  privileges: the requests could not be made: %r" % e, flush=True)
        if os.environ.get("SPIKE_AUTO") and not REAL:
            try:
                for k, v in automation_rules(s.gateway).items():
                    print("  automation rules: %s: %s" % (k, v[:900]), flush=True)
            except Exception as e:
                print("  automation rules: the requests could not be made: %r" % e, flush=True)
        if os.environ.get("SPIKE_AUDIT") and not REAL:
            try:
                for k, v in audit_rules(s.gateway).items():
                    print("  audit records: %s: %s" % (k, v[:900]), flush=True)
            except Exception as e:
                print("  audit records: the requests could not be made: %r" % e, flush=True)
        if os.environ.get("SPIKE_CHAT") and not REAL:
            try:
                for k, v in chat_rules(s.gateway).items():
                    print("  chats: %s: %s" % (k, v[:900]), flush=True)
            except Exception as e:
                print("  chats: the requests could not be made: %r" % e, flush=True)
        why = {}
        for name, action in results.items():
            if action == "fail":
                text = "".join(output[name])
                # the first thing the test says went wrong, without the trace
                found = [l.strip() for l in text.splitlines() if "Error:" in l or "Messages:" in l or "rror" in l]
                why[name] = " | ".join(found[:3])[:400]
        lambda_log = L.logs()
        calls = s.tap.calls if s.tap else []          # not recorded where lambda calls the alpha directly
        open(os.path.join(RUN, "e2e-%s.lambda.log" % tag), "w").write(lambda_log)
        errors = [l for l in lambda_log.splitlines() if '"severity":"ERROR"' in l or "[ERROR]" in l]
        json.dump({"arm": arm, "args": extra, "took": time.time() - started, "order": order, "results": results, "why": why,
                   "elapsed": elapsed, "frontend": front,
                   "lambda_errors": len(errors), "lambda_requests": len(calls),
                   "lambda_requests_without_token": sum(1 for x in calls if not x["token"])},
                  open(os.path.join(RUN, "e2e-%s.json" % tag), "w"), indent=1)
        for x in sorted(calls, key=lambda x: -x["ms"])[:int(os.environ.get("E2E_SLOWEST", "0"))]:
            print("  lambda request, %.0f ms, %s %s: %s" % (x["ms"], x["path"], "as the caller" if x["token"] else "no token",
                                                         " ".join(x["body"].split())[:300]))
        n = collections.Counter(results.values())
        print("\n%s: %d scenarios in %.0f s: %d pass, %d fail, %d skipped; go test exit %s; lambda made %d requests of the alpha "
              "and logged %d errors" % (arm, len(results), time.time() - started, n["pass"], n["fail"], n["skip"],
                                        proc.returncode, len(calls), len(errors)))


def compare():
    arms = {}
    for arm in ARMS:
        path = os.path.join(RUN, "e2e-%s.json" % arm)
        if os.path.exists(path):
            arms[arm] = json.load(open(path))
    if len(arms) < 2:
        raise SystemExit("run both arms first")
    a, b = arms["today"], arms["target"]
    names = a["order"] + [n for n in b["order"] if n not in a["results"]]
    leaves = [n for n in names if not any(o.startswith(n + "/") for o in names)]
    table = collections.Counter((a["results"].get(n, "not run"), b["results"].get(n, "not run")) for n in leaves)
    print("%d scenarios (the innermost tests).  today -> target:" % len(leaves))
    for (x, y), k in sorted(table.items(), key=lambda kv: -kv[1]):
        print("  %-8s -> %-8s %4d" % (x, y, k))
    worse = [n for n in leaves if a["results"].get(n) == "pass" and b["results"].get(n) != "pass"]
    print("\npass today and not in the target: %d" % len(worse))
    for n in worse:
        print("  %-8s %s\n           %s" % (b["results"].get(n, "not run"), n[:140], b["why"].get(n, "")[:240]))
    both = [n for n in leaves if a["results"].get(n) == "pass" and b["results"].get(n) == "pass"]
    ta, tb = a.get("elapsed", {}), b.get("elapsed", {})
    if ta and tb:
        slow = sorted((n for n in both if tb.get(n, 0) > ta.get(n, 0) + 0.5), key=lambda n: ta.get(n, 0) - tb.get(n, 0))
        fast = sorted((n for n in both if ta.get(n, 0) > tb.get(n, 0) + 0.5), key=lambda n: tb.get(n, 0) - ta.get(n, 0))
        print("\nthe %d scenarios that pass in both took %.0f s today and %.0f s in the target" % (
            len(both), sum(ta.get(n, 0) for n in both), sum(tb.get(n, 0) for n in both)))
        for label, rows in (("slower in the target by more than half a second", slow), ("faster", fast)):
            print("  %s: %d" % (label, len(rows)))
            for n in rows[:8]:
                print("    today %6.1f s  target %6.1f s  %s" % (ta.get(n, 0), tb.get(n, 0), n[-100:]))
    fa, fb = a.get("frontend") or {}, b.get("frontend") or {}
    if fa or fb:
        print("\nthe web app's own requests with no workspace named, after the suite:")
        for k in fb if fb else fa:
            if k not in fa:
                # a query only the target's schema declares
                print("  %s: %s" % (k, str(fb.get(k))[:260]))
                continue
            same = fa.get(k) == fb.get(k)
            print("  %s: %s" % (k, "the same in both" if same else "DIFFERENT"))
            print("      today:  %s" % str(fa.get(k))[:260])
            if not same:
                print("      target: %s" % str(fb.get(k))[:260])
    better = [n for n in leaves if a["results"].get(n) == "fail" and b["results"].get(n) == "pass"]
    print("\nfail today and pass in the target: %d" % len(better))
    for n in better[:40]:
        print("  %s" % n[:150])


def main():
    if len(sys.argv) < 2 or sys.argv[1] not in ("run", "up", "compare") or (sys.argv[1] != "compare" and (
            len(sys.argv) < 3 or sys.argv[2] not in ARMS)):
        raise SystemExit(__doc__)
    if sys.argv[1] == "compare":
        return compare()
    if sys.argv[1] == "run":
        return run(sys.argv[2], sys.argv[3:])
    with Stack(sys.argv[2]) as s:
        print("in another terminal:\n  cd %s && %s" % (os.path.join(GRAPH, "test"), " ".join(s.go_test([])).replace("-json ", "-v ")))
        try:
            while True:
                time.sleep(1)
        except KeyboardInterrupt:
            pass


if __name__ == "__main__":
    main()
