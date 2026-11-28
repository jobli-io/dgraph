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

What a run found is kept in .spike-cache/run/e2e-<arm>.json, with the suite's whole
output beside it in e2e-<arm>.log.
"""
import collections
import json
import os
import subprocess
import sys
import time

import proof_real as P
import probe_target_lambda as T
import spike_lambda as L
import target_state as TS
from spikelib import Cluster

GRAPH = os.path.join(P.JOBLI, "graph")
DEV = os.path.join(P.ROOT, "run", "graph-dev")           # origin/dev, checked out for the today arm
RUN = os.path.join(P.ROOT, "run")
ARMS = {
    # arm: (where the schema and the lambda come from, alpha flags, lambda's DQL as the caller)
    "today": (DEV, P.OFF, False),
    "target": (GRAPH, T.TARGET, True),
}


def sh(args, cwd=None, check=True):
    r = subprocess.run(args, cwd=cwd, capture_output=True, text=True)
    if check and r.returncode:
        raise SystemExit("%s failed:\n%s\n%s" % (" ".join(args), r.stdout[-800:], r.stderr[-800:]))
    return r.stdout.strip()


def dev_checkout():
    """graph at origin/dev as this machine has it, beside the cache: the schema and lambda of today."""
    if not os.path.isdir(DEV):
        sh(["git", "-C", GRAPH, "worktree", "add", "--detach", DEV, "origin/dev"])
    else:
        sh(["git", "-C", DEV, "checkout", "--detach", "origin/dev"])
    modules = os.path.join(DEV, "lambda", "node_modules")
    if not os.path.exists(modules):
        os.symlink(os.path.join(GRAPH, "lambda", "node_modules"), modules)
    return sh(["git", "-C", DEV, "log", "-1", "--format=%h %s"])[:70]


class Stack:
    def __init__(self, arm):
        self.arm = arm
        self.src, self.flags, self.as_caller = ARMS[arm]
        self.c = self.tap = None

    def __enter__(self):
        if self.src == DEV:
            print("today is origin/dev at: %s" % dev_checkout())
        bundle = L.build(os.path.join(self.src, "lambda"), os.path.join(RUN, "lambda-e2e-%s" % self.arm))
        schema = open(os.path.join(self.src, ".graphql")).read()
        self.c = c = Cluster("e2", 520, flags=P.OFF, extra_alpha_args=P.ALPHA_ARGS + ["--graphql", P.LAMBDA])
        self.tap = L.Tap(c.alpha_http(0)).start()
        L.start(bundle, self.as_caller)
        c.start()
        c.wait_ready(0, timeout=300)
        r = c.admin("mutation($s: String!) { updateGQLSchema(input: { set: { schema: $s } }) { gqlSchema { id } } }",
                    variables={"s": schema}, check=False)
        if r.get("errors"):
            raise SystemExit("the schema of %s was refused: %s" % (self.arm, json.dumps(r["errors"])[:600]))
        c.wait_idle(ops=("opIndexing",))
        c.flags = self.flags
        P.restart(c)
        c.wait_ready(0, timeout=300)
        self.gateway = TS.start_gateway(c.alpha_http(0))
        print("%s is up: gateway %s, alpha %s, flags: %s" % (self.arm, self.gateway, c.alpha_http(0), self.flags), flush=True)
        return self

    def __exit__(self, *exc):
        L.stop()
        if self.c:
            self.c.stop()

    def go_test(self, extra):
        return ["go", "test", "-json", "-count=1", "-timeout=120m", ".", "-gateway=%s" % self.gateway,
                "-schema-base-url=%s" % self.c.alpha_http(0), "-skip-gorillajobs=true", "-local"] + extra


def run(arm, extra):
    with Stack(arm) as s:
        results, order, log = {}, [], open(os.path.join(RUN, "e2e-%s.log" % arm), "w")
        started = time.time()
        proc = subprocess.Popen(s.go_test(extra), cwd=os.path.join(GRAPH, "test"), stdout=subprocess.PIPE,
                                stderr=subprocess.STDOUT, text=True, env=dict(os.environ, GOFLAGS=""))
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
                if e["Action"] != "pass" and name.count("/") <= 1:
                    print("  %-5s %s" % (e["Action"], name[:150]), flush=True)
        proc.wait()
        log.close()
        why = {}
        for name, action in results.items():
            if action == "fail":
                text = "".join(output[name])
                # the first thing the test says went wrong, without the trace
                found = [l.strip() for l in text.splitlines() if "Error:" in l or "Messages:" in l or "rror" in l]
                why[name] = " | ".join(found[:3])[:400]
        errors = [l for l in L.logs().splitlines() if '"severity":"ERROR"' in l or "[ERROR]" in l]
        json.dump({"arm": arm, "args": extra, "took": time.time() - started, "order": order, "results": results, "why": why,
                   "lambda_errors": len(errors), "lambda_requests": len(s.tap.calls),
                   "lambda_requests_without_token": sum(1 for x in s.tap.calls if not x["token"])},
                  open(os.path.join(RUN, "e2e-%s.json" % arm), "w"), indent=1)
        n = collections.Counter(results.values())
        print("\n%s: %d scenarios in %.0f s: %d pass, %d fail, %d skipped; go test exit %s; lambda made %d requests of the alpha "
              "and logged %d errors" % (arm, len(results), time.time() - started, n["pass"], n["fail"], n["skip"],
                                        proc.returncode, len(s.tap.calls), len(errors)))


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
