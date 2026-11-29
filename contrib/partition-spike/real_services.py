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
