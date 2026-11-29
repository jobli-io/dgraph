"""The target state for a person to use, with the web app in a browser.

  the playground      `ux`: a copy of the proof cluster's data (the restored dev backup,
                      one workspace in its partition, the catalogue and the accounts in the
                      control plane), made the first time and kept between runs. The proof
                      cluster itself (`rj`) is not opened, so the probes still start from
                      what they expect. The two use the same ports: one at a time.
  the schema          the one the probes run on, with the catalogue placed and the discovery
                      queries declared (catalogue.place)
  the alpha           every flag of the target state, with discovery open and new predicates
                      allowed, as the end-to-end runs have it. The door is off: with it on a
                      new workspace cannot be made yet (no system identity).
  lambda              Jobli's whole bundle of this checkout, its DQL as the caller, making a
                      partition for a new workspace. Its backend is a sink on this machine
                      and it has no name server: no notification, email, storage or billing
                      call leaves the machine, so those features do nothing here.
  a stand-in gateway  target_state.Gateway on :8790. It reads the Firebase identity token for
                      its email and does not verify it: one person, their own machine.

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
import spike_lambda as L
import target_state as TS
from spikelib import ROOT, Cluster

NAME = "ux"
HOME = os.path.join(ROOT, "run", NAME)
SOURCE = os.path.join(ROOT, "run", "rj")
FLAGS = T.TARGET + "; partition-new-predicates=true; partition-discovery=open; partition-discovery-ttl=5s"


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
    schema = K.place(dict(X.arms(original))["scope"])
    bundle = L.build()
    # the proof cluster's ports: what the copy holds was written for them
    c = Cluster(NAME, 700, flags=P.OFF, extra_alpha_args=P.ALPHA_ARGS + ["--graphql", P.LAMBDA], fresh=False)
    L.Tap(c.alpha_http(0)).start()
    gateway = TS.start_gateway(c.alpha_http(0))
    try:
        L.start(bundle, True)
        c.start()
        c.wait_ready(0, timeout=900)
        if P.get_schema(c) != schema:
            r = P.set_schema(c, schema)
            if r.get("errors"):
                raise SystemExit("the schema was refused: %s" % json.dumps(r["errors"])[:600])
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
        if c.procs:
            c.stop()


if __name__ == "__main__":
    main()
