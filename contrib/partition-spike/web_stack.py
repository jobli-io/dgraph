"""The target state for a person to use, with the web app in a browser.

  the playground      `ux`: a copy of the proof cluster's data (the restored dev backup,
                      one workspace in its partition, the catalogue and the accounts in the
                      control plane), made the first time and kept between runs. The proof
                      cluster itself (`rj`) is not opened, so the probes still start from
                      what they expect. The two use the same ports: one at a time.
  the schema          this checkout's graph/.graphql, the schema the branch would deploy. If
                      the data does not take it, the one the probes run on is kept (the
                      restored schema with the catalogue placed, catalogue.place).
  the alpha           every flag of the target state, with discovery open and new predicates
                      allowed, as the end-to-end runs have it. And closed: ACL on, no request
                      taken without a credential (--security anonymous=none), and the door on
                      every partition. A person comes in by the gateway's token and only into
                      a workspace they hold something in. SPIKE_OPEN=1 runs it as it was
                      before: no ACL, no door, any request taken.
  lambda              Jobli's whole bundle of this checkout, its DQL as the caller, making a
                      partition for a new workspace. It runs as graph/docker-compose.yml runs
                      the dev lambda: the machine's network, and no backend configured. Closed,
                      it has an ACL identity of its own (svc-lambda, in the services' group), made on the
                      first run with a password kept beside the data.
  an operator         the root guardian the alpha starts with, `groot`, with Dgraph's default
                      password: this alpha listens on this machine only, and of the tunnel
                      only /new/graphql leads to it, where nobody logs in. To look inside a
                      workspace, log in to its namespace (spike log 12.11).
  automation, agents  copies of the dev automation and agents services that reach this database
                      (through the dev gateway, rewritten to /new/graphql), on :8094 and :8010.
                      The agents service only with SPIKE_AGENTS=1: it is heavy (see WITH_AGENTS).
  the gateway         the dev gateway, by X-Rewrite-Target https://jobli.au.ngrok.io/new/graphql
                      (graph/docker-compose.partition.yml). A stand-in is also up on :8790 for
                      use with no network: it does not verify the identity token.

  python3 web_stack.py up       # until Ctrl-C. What is made while it is up is kept.
  SPIKE_DISCOVERY=declared python3 web_stack.py up
                                # only the schema's @discovery queries answer a request that
                                # names no workspace: run the web app with GRAPHQL_DISCOVERY=declared
  python3 web_stack.py reset    # throws the playground away; the next `up` copies it again

With it up, in another terminal (the web app's .env.local is not touched):

  cd nextgorillaapp && GRAPHQL_API=http://localhost:8790/graphql \\
      TOKEN_API=http://localhost:8790/oauth/token npm run dev
"""
import json
import os
import secrets
import shutil
import subprocess
import sys
import time

import catalogue as K
import probe_cross_workspace as X
import probe_target_lambda as T
import proof_real as P
import real_services as RS
import spike_lambda as L
import spike_rs256 as RS256
import target_state as TS
from spikelib import ROOT, Cluster

# SPIKE_PLAYGROUND names another copy of the proof cluster to work on (a rehearsal of the
# migration, say), beside the playground. It uses the same ports, so one runs at a time.
NAME = os.environ.get("SPIKE_PLAYGROUND", "ux")
HOME = os.path.join(ROOT, "run", NAME)
# SPIKE_SOURCE: another cluster's folder to copy in place of the proof cluster's, for a
# rehearsal from data in another state (run/rj-before-catalogue: before the catalogue's part)
SOURCE = os.environ.get("SPIKE_SOURCE") or os.path.join(ROOT, "run", "rj")
CLOSED = not os.environ.get("SPIKE_OPEN")
FLAGS = (T.TARGET + (T.DOOR + T.SERVICES if CLOSED else "")
         + "; partition-new-predicates=true; partition-discovery=%s; partition-discovery-ttl=5s"
         # declared: only the schema's @discovery queries answer a request that names no
         # workspace. The rules no longer let such a read through (graph/.graphql, 30 Nov),
         # so `open` now answers it with nothing; it is kept to show that.
         % os.environ.get("SPIKE_DISCOVERY", "declared"))
# SPIKE_PERMISSION_TTL: how long a caller's grants and the door's answer are remembered
# (5s as deployed), to measure what a longer time saves
if os.environ.get("SPIKE_PERMISSION_TTL"):
    for _flag in ("partition-grants-ttl", "partition-door-ttl"):
        FLAGS = FLAGS.replace("%s=5s" % _flag, "%s=%s" % (_flag, os.environ["SPIKE_PERMISSION_TTL"]))
SERVICE = "svc-lambda"
AUTOMATION, AUTOMATION_PORT = "jobli-automation-new", 8094
AGENTS, AGENTS_PORT = "jobli-agents-new", 8010
# SPIKE_AGENTS=1: also an agents service for this database. It takes about 1.3 GB of the 8 GB
# Docker Desktop has here; with too much running, the dev alpha was killed for want of memory
# (29 Nov). Off unless asked for: without it the assistant in the web app does not answer.
WITH_AGENTS = bool(os.environ.get("SPIKE_AGENTS"))
REWRITE_TARGET = "https://jobli.au.ngrok.io/new/graphql"


def copy():
    if os.path.isdir(os.path.join(HOME, "alpha0")):
        return
    if not os.path.isdir(os.path.join(SOURCE, "alpha0")):
        raise SystemExit("there is no proof cluster to copy (%s): run proof_real.py and probe_catalogue.py first" % SOURCE)
    shutil.rmtree(HOME, ignore_errors=True)
    # -c: a clone where the file system has them (APFS), so the copy costs no space until it changes
    r = subprocess.run(["cp", "-cR", SOURCE, HOME], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit("the proof cluster could not be copied: %s" % r.stderr[-300:])
    for name in os.listdir(HOME):
        if name.endswith(".log"):
            os.remove(os.path.join(HOME, name))
    print("the playground is a new copy of the proof cluster")


def kept(name, make):
    """A value made once and kept beside the playground's data (a secret, a password)."""
    path = os.path.join(HOME, name)
    if not os.path.exists(path):
        with open(path, "w") as f:
            f.write(make())
        os.chmod(path, 0o600)
    return path, open(path).read().strip()


def ensure_service(c, password):
    """Lambda's ACL identity: a member of the services' group of the root namespace, and
    no guardian, with the password kept for it."""
    group = T.SERVICE_GROUP
    r = c.admin('query($g: String!) { getGroup(name: $g) { name } }', variables={"g": group}, check=False)
    if not ((r.get("data") or {}).get("getGroup") or {}).get("name"):
        c.admin('mutation($g: String!) { addGroup(input: [{name: $g}]) { group { name } } }', variables={"g": group})
    r = c.admin('query($n: String!) { getUser(name: $n) { name groups { name } } }', variables={"n": SERVICE}, check=False)
    user = (r.get("data") or {}).get("getUser") or {}
    if user.get("name"):
        c.admin('mutation($n: String!, $p: String!, $g: String!) { updateUser(input: {filter: {name: {eq: $n}}, '
                'set: {password: $p, groups: [{name: $g}]}}) { user { name } } }', variables={"n": SERVICE, "p": password, "g": group})
        if any(g.get("name") == "guardians" for g in user.get("groups") or []):
            # it was made a guardian before there was a group for services
            c.admin('mutation($n: String!) { updateUser(input: {filter: {name: {eq: $n}}, '
                    'remove: {groups: [{name: "guardians"}]}}) { user { name groups { name } } } }', variables={"n": SERVICE})
    else:
        c.admin('mutation($n: String!, $p: String!, $g: String!) { addUser(input: [{name: $n, password: $p, groups: [{name: $g}]}]) '
                "{ user { name } } }", variables={"n": SERVICE, "p": password, "g": group})


def main():
    mode = sys.argv[1] if len(sys.argv) > 1 else "up"
    if mode == "reset":
        shutil.rmtree(HOME, ignore_errors=True)
        return print("the playground is gone; `up` makes it again")
    if mode != "up":
        raise SystemExit(__doc__)
    copy()
    original = open(os.path.join(P.OUT, "schema_today.graphql")).read()
    fallback = K.place(dict(X.arms(original))["scope"])
    agents = (RS.start_agents(AGENTS, AGENTS_PORT, REWRITE_TARGET, os.path.join(P.JOBLI, "graph")) if WITH_AGENTS
              else "http://localhost:%d" % AGENTS_PORT)
    automation = RS.start_automation(AUTOMATION, AUTOMATION_PORT, REWRITE_TARGET, agents="http://%s:8000" % AGENTS)
    # the schema names the automation and agent services as the compose network does; this
    # alpha is on the host
    schema = open(os.path.join(P.JOBLI, "graph", ".graphql")).read().replace(
        "http://automation:8080", automation).replace("http://agents:8000", agents)
    if RS256.on():
        # tokens are signed RS256 and verified against the stand-in gateway's key set
        jwk_url = "http://localhost:%d%s" % (TS.GATEWAY_PORT, RS256.JWKS_PATH)
        schema, fallback = RS256.schema_for(schema, jwk_url), RS256.schema_for(fallback, jwk_url)
    else:
        # the checkout names no key: the playground trusts the shared key the deployed dev
        # gateway still signs with (proof_real.py)
        schema = P.trusting_the_stack(schema)
    bundle = L.build()
    # the proof cluster's ports: what the copy holds was written for them
    # SPIKE_DEBUG=1: the alpha answers ?debug=true with the DQL a request compiled to
    # SPIKE_SHARE_COUNT=1: a list and the count of the same records are answered by one query
    args, identity = P.ALPHA_ARGS + ["--graphql", P.LAMBDA + ("; debug=true" if os.environ.get("SPIKE_DEBUG") else "")
                                     + ("; share-count=true" if os.environ.get("SPIKE_SHARE_COUNT") else "")
                                     # the most records one mutation may take (0, the default, is no limit)
                                     + ("; max-records=%d" % int(os.environ["SPIKE_MAX_RECORDS"]) if os.environ.get("SPIKE_MAX_RECORDS") else "")], None
    if CLOSED:
        secret, _ = kept("acl-secret", lambda: secrets.token_hex(16))
        identity = (SERVICE, kept("acl-%s" % SERVICE, lambda: secrets.token_hex(12))[1])
        args += ["--acl", "secret-file=%s" % secret]
    c = Cluster(NAME, 700, flags=P.OFF, extra_alpha_args=args, fresh=False)
    if CLOSED:
        c.security = "whitelist=127.0.0.1; anonymous=none"
    L.Tap(c.alpha_http(0)).start()
    gateway = TS.start_gateway(c.alpha_http(0))
    try:
        L.start(bundle, True, real="http://host.docker.internal:%d" % AUTOMATION_PORT, identity=identity)
        if CLOSED:
            # nothing is answered without a credential: log in as the root guardian first
            c.start(wait=False)
            c.wait_healthy(0, timeout=900)
            c.login_acl(timeout=300)
            ensure_service(c, identity[1])
        else:
            c.start()
        c.wait_ready(0, timeout=900)
        if P.get_schema(c) != P.unmarked(schema):
            started = time.time()
            r = P.set_schema(c, schema)
            if r.get("errors"):
                print("the data did not take graph/.graphql, the probes' schema is kept: %s" % json.dumps(r["errors"])[:900], flush=True)
                if P.get_schema(c) != fallback:
                    r = P.set_schema(c, fallback)
                    if r.get("errors"):
                        raise SystemExit("the schema was refused: %s" % json.dumps(r["errors"])[:600])
            else:
                print("graph/.graphql loaded in %.0f s" % (time.time() - started), flush=True)
        c.flags = FLAGS
        # the alpha again with its flags, and the arguments it was started with (P.restart
        # would put the proof cluster's in their place)
        c.stop_alpha(0)
        c.start_alpha(0)
        c.wait_healthy(0, timeout=900)
        c.wait_ready(0, timeout=900)
        print("the playground is up, %s: alpha %s, lambda on %d, stand-in gateway %s\nflags: %s" % (
            "closed (ACL on, no request without a credential, the door on)" if CLOSED else "open",
            c.alpha_http(0), P.LAMBDA_PORT, gateway, FLAGS))
        print("\nthe web app, in another terminal:\n  cd %s && GRAPHQL_API=%s/graphql TOKEN_API=%s/oauth/token npm run dev\n"
              "\nCtrl-C here stops it. What was made is kept for the next time." % (P.APP, gateway, gateway), flush=True)
        while True:
            time.sleep(5)
    except KeyboardInterrupt:
        print("\nstopping")
    finally:
        L.stop()
        RS.stop(AUTOMATION)
        RS.stop(AGENTS)
        if c.procs:
            c.stop()


if __name__ == "__main__":
    main()
