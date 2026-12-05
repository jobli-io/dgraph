"""Shared helpers for the partition-namespace proof scripts (spike).

Starts throwaway dgraph clusters from a spike binary on offset ports and talks
to them over HTTP. Nothing here is specific to one proof.

Ports for offset o: zero grpc 5080+o, zero http 6080+o, alpha internal 7080+o,
alpha http 8080+o, alpha grpc 9080+o.
"""

import json
import os
import shutil
import signal
import subprocess
import time
import urllib.error
import urllib.request

ROOT = os.environ.get("SPIKE_ROOT", "/Users/idowuayoola/Documents/jobli/.spike-cache")
BIN = os.environ.get("SPIKE_BIN", os.path.join(ROOT, "bin", "dgraph-spike"))
NS_HEADER = "x-dgraph-partition-ns"
ACL_HEADER = "X-Dgraph-AccessToken"
TELEMETRY = "reports=false; sentry=false;"


def acknowledged(flags, acl_on):
    """The feature flags with the unsafe partition settings they amount to named, as the
    alpha asks (partition-unsafe): a test stack runs without the door, without ACL or by
    the header on purpose, and says so. A deployment's flags are written out by hand."""
    if "partition-namespaces=true" not in flags or "partition-unsafe=" in flags:
        return flags
    named = []
    if "partition-resolver=jwt" in flags:
        if "partition-door=true" not in flags:
            named.append("no-door")
        if not acl_on:
            named.append("no-acl")
    elif "partition-resolver=acl" not in flags:
        named.append("header")
    return flags + "; partition-unsafe=" + ",".join(named) if named else flags


class Cluster:
    """One Zero and one or more alphas of a single group."""

    def __init__(self, name, offset, alphas=1, flags="partition-namespaces=true", env=None,
                 extra_alpha_args=None, fresh=True):
        self.name = name
        self.offset = offset
        self.n = alphas
        self.flags = flags
        self.env = dict(os.environ, DGRAPH_TABLET_SIZE_INTERVAL="20s", **(env or {}))
        self.extra = extra_alpha_args or []
        # the alpha's --security: who may call the admin API by address, and (anonymous=none)
        # whether a request with no credential is taken at all
        self.security = "whitelist=127.0.0.1"
        # an ACL access token to send with every request of this object's own (set by login_acl)
        self.acl = None
        self.dir = os.path.join(ROOT, "run", name)
        self.procs = {}
        if fresh:
            shutil.rmtree(self.dir, ignore_errors=True)
        os.makedirs(self.dir, exist_ok=True)

    # -- addresses
    def zero_grpc(self):
        return "localhost:%d" % (5080 + self.offset)

    def zero_http(self):
        return "http://localhost:%d" % (6080 + self.offset)

    def alpha_http(self, i=0):
        return "http://localhost:%d" % (8080 + self.offset + i)

    def alpha_dir(self, i=0):
        return os.path.join(self.dir, "alpha%d" % i)

    # -- lifecycle
    def _spawn(self, key, args, cwd):
        os.makedirs(cwd, exist_ok=True)
        log = open(os.path.join(self.dir, key + ".log"), "ab")
        self.procs[key] = subprocess.Popen([BIN] + args, cwd=cwd, stdout=log, stderr=log, env=self.env)

    def start_zero(self):
        self._spawn("zero", ["zero", "--my=" + self.zero_grpc(), "-o", str(self.offset),
                             "--replicas", str(self.n), "--telemetry", TELEMETRY,
                             "--logtostderr", "-v=2"], os.path.join(self.dir, "zero"))

    def start_alpha(self, i=0):
        o = self.offset + i
        flags = ["--feature-flags", acknowledged(self.flags, "--acl" in self.extra)]
        # SPIKE_BIN_BEFORE_PARTITIONS: the binary is an engine from before the partition flags
        # (the one production runs, latest163), which stops at a flag it does not know. With
        # partitions off it is given none.
        if os.environ.get("SPIKE_BIN_BEFORE_PARTITIONS") and self.flags in ("partition-namespaces=false", ""):
            flags = []
        self._spawn("alpha%d" % i, ["alpha", "--my=localhost:%d" % (7080 + o), "-o", str(o),
                                    "--zero=" + self.zero_grpc(), "--telemetry", TELEMETRY,
                                    "--security", self.security] + flags + ["--cache", "size-mb=512",
                                    "--logtostderr", "-v=2"] + self.extra, self.alpha_dir(i))

    def stop_alpha(self, i=0, sig=signal.SIGTERM):
        p = self.procs.pop("alpha%d" % i, None)
        if p:
            p.send_signal(sig)
            try:
                p.wait(600)
            except subprocess.TimeoutExpired:
                p.kill()
                p.wait(30)

    def start(self, wait=True):
        self.start_zero()
        time.sleep(2)
        for i in range(self.n):
            self.start_alpha(i)
        if wait:
            for i in range(self.n):
                self.wait_ready(i)
        return self

    def stop(self):
        """Stops the alphas, then Zero, and waits for each: a data directory stays locked
        until its alpha has really gone, and after a large load that takes a while."""
        keys = sorted(self.procs, key=lambda k: k == "zero")
        for key in keys:
            p = self.procs.pop(key)
            p.send_signal(signal.SIGTERM)
            try:
                p.wait(600)
            except subprocess.TimeoutExpired:
                p.kill()
                p.wait(30)
        time.sleep(1)

    def __enter__(self):
        return self.start()

    def __exit__(self, *exc):
        self.stop()

    def wait_ready(self, i=0, timeout=180):
        """Waits until alpha i serves both DQL and the GraphQL admin API."""
        end = time.time() + timeout
        while time.time() < end:
            try:
                r = self.admin("{ health { status } }", i=i, check=False)
                if r.get("data") and not r.get("errors"):
                    q = self.dql("{ q(func: has(dgraph.type), first: 1) { uid } }", i=i)
                    if "data" in q and not q.get("errors"):
                        return
            except (urllib.error.URLError, ConnectionError, OSError):
                pass
            time.sleep(1)
        raise SystemExit("alpha %d of %s not ready after %ds" % (i, self.name, timeout))

    # -- requests
    def post(self, path, body, ns=None, ctype="application/json", i=0, headers=None, timeout=900):
        data = body if isinstance(body, bytes) else body.encode()
        req = urllib.request.Request(self.alpha_http(i) + path, data=data, method="POST")
        req.add_header("Content-Type", ctype)
        if ns is not None:
            req.add_header(NS_HEADER, str(ns))
        if self.acl and ACL_HEADER not in (headers or {}):
            req.add_header(ACL_HEADER, self.acl)
        for k, v in (headers or {}).items():
            if v is not None:  # a header named with None is left out (the token, for a login)
                req.add_header(k, v)
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return json.loads(resp.read() or b"{}")
        except urllib.error.HTTPError as e:
            raw = e.read() or b"{}"
            try:
                return json.loads(raw)
            except ValueError:
                return {"errors": [{"message": raw.decode(errors="replace")[:300]}]}

    def wait_healthy(self, i=0, timeout=300):
        """Waits until alpha i says it is healthy: all that can be asked of an alpha that
        takes no request without a credential, before there is one to give."""
        end = time.time() + timeout
        while time.time() < end:
            try:
                with urllib.request.urlopen(self.alpha_http(i) + "/health", timeout=5) as r:
                    if json.loads(r.read())[0].get("status") == "healthy":
                        return
            except Exception:
                pass
            time.sleep(1)
        raise SystemExit("alpha %d of %s not healthy after %ds" % (i, self.name, timeout))

    def login_acl(self, user="groot", password="password", ns=0, timeout=180):
        """Logs in to the alpha's ACL and sends the token with every request from here on."""
        end = time.time() + timeout
        why = ""
        while time.time() < end:
            self.acl = None
            r = self.post("/admin", json.dumps({"query": 'mutation { login(userId: "%s", password: "%s", namespace: %d) '
                                                         "{ response { accessJWT } } }" % (user, password, ns)}))
            tok = (((r.get("data") or {}).get("login") or {}).get("response") or {}).get("accessJWT")
            if tok:
                self.acl = tok
                return tok
            why = json.dumps(r.get("errors"))[:200]
            time.sleep(2)
        raise SystemExit("%s could not log in to %s: %s" % (user, self.name, why))

    def dql(self, query, ns=None, i=0, headers=None):
        return self.post("/query", query, ns, "application/dql", i, headers)

    def rows(self, query, ns=None, i=0, block="q"):
        r = self.dql(query, ns, i)
        if r.get("errors"):
            return "error: %s" % json.dumps(r["errors"])[:200]
        return (r.get("data") or {}).get(block) or []

    def mutate(self, rdf, ns=None, i=0, delete=False):
        body = "{ %s {\n%s\n} }" % ("delete" if delete else "set", rdf)
        r = self.post("/mutate?commitNow=true", body, ns, "application/rdf", i)
        if r.get("errors"):
            raise SystemExit("mutate error (ns %s): %s" % (ns, json.dumps(r["errors"])[:300]))
        return r

    def alter(self, schema, ns=None, i=0):
        return self.post("/alter", schema, ns, "text/plain", i)

    def admin(self, query, i=0, check=True, variables=None):
        r = self.post("/admin", json.dumps({"query": query, "variables": variables or {}}), i=i)
        if check and r.get("errors"):
            raise SystemExit("admin error: %s" % json.dumps(r["errors"])[:400])
        return r if not check else r["data"]

    def graphql(self, query, ns=None, i=0, headers=None, variables=None):
        return self.post("/graphql", json.dumps({"query": query, "variables": variables or {}}),
                         ns, i=i, headers=headers)

    def add_partition(self, name=None):
        """Makes a partition, under a name in the registry of namespaces if one is given."""
        if name is None:
            return self.admin("mutation { addNamespace { namespaceId } }")["addNamespace"]["namespaceId"]
        return self.admin("mutation($n: String) { addNamespace(input: {name: $n}) { namespaceId } }",
                          variables={"n": name})["addNamespace"]["namespaceId"]

    def name_partition(self, ns, name):
        """Gives a namespace its name in the registry, or says why not."""
        r = self.admin("mutation($i: Int!, $n: String!) { nameNamespace(input: {namespaceId: $i, name: $n}) { namespaceId } }",
                       check=False, variables={"i": ns, "n": name})
        return (r.get("errors") or [{}])[0].get("message", "") if r.get("errors") else ""

    def registry(self):
        """The registry of namespaces, as the root namespace holds it."""
        return self.rows("{ q(func: type(dgraph.namespace)) { id: dgraph.namespace.id name: dgraph.namespace.name "
                         "template: dgraph.namespace.template } }")

    def state(self, i=0):
        with urllib.request.urlopen(self.alpha_http(i) + "/state", timeout=300) as resp:
            raw = resp.read()
        s = json.loads(raw)
        tablets = [t for g in s.get("groups", {}).values() for t in g.get("tablets", {})]
        return s, tablets, len(raw)

    def health(self, i=0):
        with urllib.request.urlopen(self.alpha_http(i) + "/health", timeout=30) as resp:
            return json.loads(resp.read())[0]

    def wait_idle(self, i=0, ops=("opIndexing", "opRestore", "opBackup"), timeout=3600):
        """Waits until none of the named background operations is running on alpha i."""
        end = time.time() + timeout
        time.sleep(1)
        while time.time() < end:
            try:
                ongoing = self.health(i).get("ongoing") or []
            except (urllib.error.URLError, ConnectionError, OSError):
                ongoing = ["unreachable"]
            if not any(o in ongoing for o in ops) and "unreachable" not in ongoing:
                return
            time.sleep(1)
        raise SystemExit("alpha %d still busy after %ds" % (i, timeout))

    def rss_mb(self, key):
        p = self.procs.get(key)
        if not p:
            return 0
        out = subprocess.run(["ps", "-o", "rss=", "-p", str(p.pid)], capture_output=True, text=True).stdout
        return int(out.strip() or 0) // 1024

    def heap_mb(self, i=0):
        """Go heap in use on alpha i, which unlike RSS does not count freed memory not yet returned."""
        try:
            with urllib.request.urlopen(self.alpha_http(i) + "/debug/vars", timeout=30) as resp:
                return json.loads(resp.read())["memstats"]["HeapInuse"] >> 20
        except (urllib.error.URLError, ConnectionError, OSError, KeyError, ValueError):
            return 0

    def zero_heap_mb(self):
        """Go heap in use on Zero. Its transaction oracle is the part that grows with writes."""
        try:
            with urllib.request.urlopen(self.zero_http() + "/debug/vars", timeout=30) as resp:
                return json.loads(resp.read())["memstats"]["HeapInuse"] >> 20
        except (urllib.error.URLError, ConnectionError, OSError, KeyError, ValueError):
            return 0

    def log_count(self, key, needle):
        n = 0
        with open(os.path.join(self.dir, key + ".log"), "rb") as f:
            for line in f:
                if needle.encode() in line:
                    n += 1
        return n


class RemoteCluster(Cluster):
    """An alpha this machine does not run: the deployment's, for the migration. Requests
    only; nothing is started or stopped, and nothing is read from the alpha's disk.

    url is the alpha's HTTP address; work is a folder of this machine's for what the caller
    keeps (the export it fetched, its state)."""

    def __init__(self, url, work):
        self.name = "remote"
        self.offset = 0
        self.n = 1
        self.flags = ""
        self.env = dict(os.environ)
        self.extra = []
        self.security = ""
        self.acl = None
        self.dir = work
        self.procs = {}
        self.url = url.rstrip("/")
        os.makedirs(work, exist_ok=True)

    def alpha_http(self, i=0):
        return self.url

    def start(self, wait=True):
        if wait:
            self.wait_ready(0, timeout=300)
        return self

    def stop(self):
        pass

    def start_zero(self):
        raise SystemExit("a remote cluster is not started from here")

    def start_alpha(self, i=0):
        raise SystemExit("a remote cluster is not started from here")


# The branch's engine built for Linux, to run in a container:
#   GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o <ROOT>/bin/linux/dgraph ./dgraph/
BIN_LINUX_DIR = os.environ.get("SPIKE_BIN_LINUX", os.path.join(ROOT, "bin", "linux"))
# SPIKE_STOCK_IMAGE: run a deployed engine image instead (the one dev runs, to compare with)
STOCK_IMAGE = os.environ.get("SPIKE_STOCK_IMAGE", "")


class DockerCluster(Cluster):
    """One Zero and one alpha in containers on a Docker network, for a stack whose other
    parts are containers too (lambda, the automation service, the tunnel's router).

    On this machine a call between a process on the host and a container crosses Docker
    Desktop's forwarding, where now and then a connection hangs: an idle one dropped
    unseen, or one that never opens. The end-to-end runs lost a group of scenarios to
    that every run. With the alpha a container beside lambda, as in the dev stack and in
    production, no call of the stack's own crosses it. The alpha's HTTP port is still
    published on this host, for the schema, admin calls and the suite's direct ones.

    The binary is mounted into a small image; the data is in named volumes, so the alpha
    can be started again with other flags and keep it."""
    IMAGE = "alpine:latest"

    def __init__(self, name, offset, network, flags="partition-namespaces=true", extra_alpha_args=None, fresh=True,
                 acl_secret=None):
        self.network = network
        # the file that holds the ACL secret, on this host: with one, the alpha runs with ACL on
        self.acl_secret = acl_secret
        if not STOCK_IMAGE and not os.path.exists(os.path.join(BIN_LINUX_DIR, "dgraph")):
            raise SystemExit("no Linux build of the engine in %s (see spikelib.BIN_LINUX_DIR)" % BIN_LINUX_DIR)
        super().__init__(name, offset, alphas=1, flags=flags, extra_alpha_args=extra_alpha_args, fresh=fresh)
        # Requests reach the alpha from the other containers and, through the published port,
        # from this host: any address may ask. The port is published on 127.0.0.1 only, and of
        # the tunnel's router only /graphql leads here.
        self.security = "whitelist=0.0.0.0/0"
        if fresh:
            for c in (self.alpha_name(), self.zero_name()):
                subprocess.run(["docker", "rm", "-f", c], capture_output=True)
            for v in (self.alpha_name() + "-data", self.zero_name() + "-data"):
                subprocess.run(["docker", "volume", "rm", "-f", v], capture_output=True)

    def zero_name(self):
        return "%s-zero" % self.name

    def alpha_name(self, i=0):
        return "%s-alpha" % self.name

    def alpha_internal(self):
        """The alpha's address for the other containers of the network."""
        return "http://%s:8080" % self.alpha_name()

    def _run(self, key, name, args, publish=None):
        subprocess.run(["docker", "rm", "-f", name], capture_output=True)
        cmd = ["docker", "run", "-d", "--name", name, "--network", self.network,
               "-e", "DGRAPH_TABLET_SIZE_INTERVAL=20s", "-v", "%s-data:/data" % name, "-w", "/data"]
        if STOCK_IMAGE:
            # an engine image as deployed (amd64, run emulated here), in place of the branch's
            # build: its binary is the image's own, and it is given no flag it does not know
            cmd += ["--platform", "linux/amd64", "--entrypoint", "/usr/local/bin/dgraph"]
            if "--feature-flags" in args:
                i = args.index("--feature-flags")
                if args[i + 1] in ("partition-namespaces=false", ""):
                    args = args[:i] + args[i + 2:]
                else:
                    raise SystemExit("%s cannot be run with the feature flags %r" % (STOCK_IMAGE, args[i + 1]))
        else:
            cmd += ["-v", "%s:/spikebin:ro" % BIN_LINUX_DIR]
        if self.acl_secret:
            cmd += ["-v", "%s:/acl-secret:ro" % self.acl_secret]
        if publish:
            cmd += ["-p", publish]
        image = [STOCK_IMAGE] if STOCK_IMAGE else [self.IMAGE, "/spikebin/dgraph"]
        r = subprocess.run(cmd + image + args, capture_output=True, text=True)
        if r.returncode:
            raise SystemExit("%s did not start: %s" % (name, r.stderr[-400:]))
        self.procs[key] = name

    def start_zero(self):
        self._run("zero", self.zero_name(), ["zero", "--my=%s:5080" % self.zero_name(), "--replicas", "1",
                                             "--telemetry", TELEMETRY, "--logtostderr", "-v=2"])

    def start_alpha(self, i=0):
        acl = ["--acl", "secret-file=/acl-secret"] if self.acl_secret else []
        self._run("alpha0", self.alpha_name(), ["alpha", "--my=%s:7080" % self.alpha_name(),
                                                "--zero=%s:5080" % self.zero_name(), "--telemetry", TELEMETRY,
                                                "--security", self.security,
                                                "--feature-flags", acknowledged(self.flags, bool(acl) or "--acl" in self.extra), "--cache", "size-mb=512",
                                                "--logtostderr", "-v=2"] + acl + self.extra,
                  publish="127.0.0.1:%d:8080" % (8080 + self.offset))

    def stop_alpha(self, i=0, sig=None):
        name = self.procs.pop("alpha0", None)
        if name:
            subprocess.run(["docker", "stop", "-t", "120", name], capture_output=True)
            self._keep_log(name)
            subprocess.run(["docker", "rm", "-f", name], capture_output=True)

    def _keep_log(self, name):
        r = subprocess.run(["docker", "logs", name], capture_output=True)
        with open(os.path.join(self.dir, name + ".log"), "ab") as f:
            f.write(r.stdout + r.stderr)

    def restart_alpha(self):
        """The alpha again on the same data, with the flags and arguments as they now are."""
        self.stop_alpha(0)
        self.start_alpha(0)
        self.wait_ready(0, timeout=900)

    def stop(self):
        self.stop_alpha(0)
        name = self.procs.pop("zero", None)
        if name:
            subprocess.run(["docker", "stop", "-t", "60", name], capture_output=True)
            self._keep_log(name)
            subprocess.run(["docker", "rm", "-f", name], capture_output=True)


class Checks:
    def __init__(self):
        self.results = []

    def check(self, name, ok, detail=""):
        self.results.append(bool(ok))
        d = (" -> %s" % detail) if detail != "" else ""
        print("%s  %s%s" % ("PASS" if ok else "FAIL", name, d[:230]), flush=True)
        return ok

    def done(self):
        passed = sum(self.results)
        print("\n%d/%d passed" % (passed, len(self.results)))
        return 0 if passed == len(self.results) else 1
