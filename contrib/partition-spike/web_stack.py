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
                      allowed, as the end-to-end runs have it. The door is off: with it on a
                      new workspace cannot be made yet (no system identity).
  lambda              Jobli's whole bundle of this checkout, its DQL as the caller, making a
                      partition for a new workspace. It runs as graph/docker-compose.yml runs
                      the dev lambda: the machine's network, and no backend configured.
  automation, agents  copies of the dev automation and agents services that reach this database
                      (through the dev gateway, rewritten to /new/graphql), on :8094 and :8010.
                      The agents service only with SPIKE_AGENTS=1: it is heavy (see WITH_AGENTS).
  the gateway         the dev gateway, by X-Rewrite-Target https://jobli.au.ngrok.io/new/graphql
                      (graph/docker-compose.partition.yml). A stand-in is also up on :8790 for
                      use with no network: it does not verify the identity token.

  python3 web_stack.py up       # until Ctrl-C. What is made while it is up is kept.
  python3 web_stack.py reset    # throws the playground away; the next `up` copies it again

With it up, in another terminal (the web app's .env.local is not touched):

  cd nextgorillaapp && GRAPHQL_API=http://localhost:8790/graphql \\
      TOKEN_API=http://localhost:8790/oauth/token npm run dev
"""
import json
import os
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
import target_state as TS
from spikelib import ROOT, Cluster

NAME = "ux"
HOME = os.path.join(ROOT, "run", NAME)
SOURCE = os.path.join(ROOT, "run", "rj")
FLAGS = T.TARGET + "; partition-new-predicates=true; partition-discovery=open; partition-discovery-ttl=5s"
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
    bundle = L.build()
    # the proof cluster's ports: what the copy holds was written for them
    c = Cluster(NAME, 700, flags=P.OFF, extra_alpha_args=P.ALPHA_ARGS + ["--graphql", P.LAMBDA], fresh=False)
    L.Tap(c.alpha_http(0)).start()
    gateway = TS.start_gateway(c.alpha_http(0))
    try:
        L.start(bundle, True, real="http://host.docker.internal:%d" % AUTOMATION_PORT)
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
        P.restart(c)
        probe = P.token(sub="nobody", email="")
        end = time.time() + 180
        while time.time() < end and "data" not in P.gql(c, probe, "{ __typename }", {}):
            time.sleep(0.5)
        print("the playground is up: alpha %s, lambda on %d, stand-in gateway %s\nflags: %s" % (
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
