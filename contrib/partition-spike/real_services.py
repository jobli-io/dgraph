"""Companion services for a stack that is used through the real gateway (spike).

The dev stack (graph/docker-compose.yml) runs an automation service that reaches the
database through the dev gateway, with an X-Rewrite-Target that sends it to the dev alpha
behind the tunnel. A stack beside it needs its own, with its own rewrite target. This
starts one as a copy of the running `jobli-automation-service` (its image, environment
and mounts, read from the container and passed on unseen), changing only where it sends
its requests and which host port it has.
"""
import json
import subprocess
import time
import urllib.request

SOURCE = "jobli-automation-service"


def stop(name):
    subprocess.run(["docker", "rm", "-f", name], capture_output=True)


def start_automation(name, port, rewrite_target, agents=None):
    """A copy of the dev automation service that sends its GraphQL to rewrite_target.
    Returns its address on this host."""
    r = subprocess.run(["docker", "inspect", SOURCE], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit("the dev automation service (%s) is not running: it is what a copy is made of" % SOURCE)
    src = json.loads(r.stdout)[0]
    env = dict(e.split("=", 1) for e in src["Config"]["Env"])
    env["X_REWRITE_TARGET"] = rewrite_target
    if agents:
        env["AGENT_SERVICE_URL"] = agents
    stop(name)
    cmd = ["docker", "run", "-d", "--name", name, "-p", "127.0.0.1:%d:%s" % (port, env.get("PORT", "8080")),
           "--add-host", "host.docker.internal:host-gateway"]
    for net in src["NetworkSettings"]["Networks"]:
        cmd += ["--network", net]
    for b in src["HostConfig"].get("Binds") or []:
        cmd += ["-v", b]
    for k, v in env.items():
        cmd += ["-e", "%s=%s" % (k, v)]
    r = subprocess.run(cmd + [src["Config"]["Image"]], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit("the automation service did not start: %s" % r.stderr[-400:])
    url = "http://localhost:%d" % port
    end = time.time() + 60
    while time.time() < end:
        try:
            urllib.request.urlopen(url + "/", timeout=3).read()
            return url
        except urllib.error.HTTPError:
            return url                              # it answered
        except (urllib.error.URLError, ConnectionError, OSError):
            time.sleep(1)
    raise SystemExit("the automation service did not answer on %s:\n%s" % (
        url, subprocess.run(["docker", "logs", "--tail", "30", name], capture_output=True, text=True).stderr[-1500:]))


AGENTS_SOURCE = "jobli-agent-service"


def env_file(path):
    """The names and values of an env file (read to be passed on, never shown)."""
    out = {}
    try:
        for line in open(path):
            line = line.strip()
            if line and not line.startswith("#") and "=" in line:
                k, v = line.split("=", 1)
                out[k.strip()] = v.strip().strip('"').strip("'")
    except OSError:
        pass
    return out


AGENTS_IMAGE = "jobli-agents:partition"      # docker build -f agents/Dockerfile -t jobli-agents:partition . (in graph/)


def start_agents(name, port, rewrite_target, graph_dir):
    """A copy of the dev agents service that reaches the database at rewrite_target, through
    the gateway: its image and mounts are the running container's (so its code is this
    checkout's graph/agents/src), its gateway credentials are those of graph/agents/.env."""
    r = subprocess.run(["docker", "inspect", AGENTS_SOURCE], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit("the dev agents service (%s) is not running: it is what a copy is made of" % AGENTS_SOURCE)
    src = json.loads(r.stdout)[0]
    env = dict(e.split("=", 1) for e in src["Config"]["Env"])
    env.update(env_file(graph_dir + "/agents/.env"))
    for gone in ("GRAPHQL_KEY",):
        env.pop(gone, None)
    env.update(PORT="8000", GRAPHQL_ENDPOINT="https://api.dev.jobli.io/graphql", X_REWRITE_TARGET=rewrite_target)
    if not (env.get("JOBLI_CLIENT_ID") and env.get("JOBLI_CLIENT_SECRET") and (env.get("JOBLI_OAUTH_TOKEN_URL") or env.get("JOBLI_TOKEN_URL"))):
        raise SystemExit("graph/agents/.env does not hold the agents service's gateway credentials "
                         "(JOBLI_OAUTH_TOKEN_URL, JOBLI_CLIENT_ID, JOBLI_CLIENT_SECRET)")
    stop(name)
    cmd = ["docker", "run", "-d", "--name", name, "-p", "127.0.0.1:%d:8000" % port,
           "--add-host", "host.docker.internal:host-gateway"]
    for net in src["NetworkSettings"]["Networks"]:
        cmd += ["--network", net]
    for b in src["HostConfig"].get("Binds") or []:
        cmd += ["-v", b]
    for k, v in env.items():
        cmd += ["-e", "%s=%s" % (k, v)]
    # the dev image when this checkout's has not been built: it may be older than the source it mounts
    have = subprocess.run(["docker", "image", "inspect", AGENTS_IMAGE], capture_output=True).returncode == 0
    r = subprocess.run(cmd + [AGENTS_IMAGE if have else src["Config"]["Image"]], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit("the agents service did not start: %s" % r.stderr[-400:])
    url = "http://localhost:%d" % port
    end = time.time() + 120
    while time.time() < end:
        try:
            urllib.request.urlopen(url + "/", timeout=3).read()
            return url
        except urllib.error.HTTPError:
            return url
        except (urllib.error.URLError, ConnectionError, OSError):
            time.sleep(1)
    raise SystemExit("the agents service did not answer on %s:\n%s" % (
        url, subprocess.run(["docker", "logs", "--tail", "30", name], capture_output=True, text=True).stderr[-1500:]))


def start_gateway_admin(name, network, key="spike"):
    """A stand-in for the gateway's admin API (gateway_admin_standin.js), as a container of
    the network, for lambda to register OAuth clients with. Returns its address there."""
    import os
    stop(name)
    script = os.path.join(os.path.dirname(os.path.abspath(__file__)), "gateway_admin_standin.js")
    r = subprocess.run(["docker", "run", "-d", "--name", name, "--network", network, "-e", "ADMIN_KEY=%s" % key,
                        "-v", "%s:/standin.js:ro" % script, "--entrypoint", "node", "dgraph/dgraph-lambda:latest", "/standin.js"],
                       capture_output=True, text=True)
    if r.returncode:
        raise SystemExit("the gateway admin stand-in did not start: %s" % r.stderr[-400:])
    return "http://%s:8080" % name
