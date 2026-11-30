"""The infrastructure's ACL set-up job, run against a real alpha (proof: it asserts).

infrastructure/modules/jbox/values/dgraph-acl-setup-job.yaml.tftpl holds a shell script
that, once ACL is on, gives groot the generated password, makes the services' group and
lambda's user. A partition has no users of its own: the root namespace's guardians enter
one under their own names, which this checks too. This renders that script
(the template's variables put in, as Terraform would), runs it against a fresh alpha with
ACL on and partitions, as the alpha starts after ACL is first turned on (groot with the
default password), and checks the result. Then runs it again, as a re-run of the job.

  python3 proof_acl_setup.py
"""
import json
import os
import secrets
import subprocess
import sys

from spikelib import Checks, Cluster

TEMPLATE = os.path.join(os.environ.get("JOBLI_ROOT", "/Users/idowuayoola/Documents/jobli"),
                        "infrastructure", "modules", "jbox", "values", "dgraph-acl-setup-job.yaml.tftpl")


def script(alpha):
    """The job's script, with the template's variables put in and its $$ escapes undone."""
    text = open(TEMPLATE).read()
    start = text.index("            - |\n") + len("            - |\n")
    body = "\n".join(line[14:] if line.startswith(" " * 14) else line for line in text[start:].splitlines())
    for k, v in {"alpha": alpha, "service_group": "services", "lambda_user": "svc-lambda"}.items():
        body = body.replace("${%s}" % k, v)
    assert "${" not in body.replace("$${", ""), "a template variable is left"
    return body.replace("$${", "${")


def run(alpha, groot, lam):
    env = dict(os.environ, GROOT_PASSWORD=groot, LAMBDA_PASSWORD=lam)
    r = subprocess.run(["sh", "-c", script(alpha)], env=env, capture_output=True, text=True, timeout=600)
    return r.returncode, (r.stdout + r.stderr).strip()


def login(c, user, password, ns):
    c.acl = None
    r = c.post("/admin", json.dumps({"query": 'mutation($u: String!, $p: String!, $n: Int!) { login(userId: $u, password: $p, namespace: $n) '
                                              "{ response { accessJWT } } }", "variables": {"u": user, "p": password, "n": ns}}))
    return (((r.get("data") or {}).get("login") or {}).get("response") or {}).get("accessJWT")


def main():
    p = Checks()
    hmac = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "..", ".spike-cache", "run", "aclsetup-secret")
    os.makedirs(os.path.dirname(hmac), exist_ok=True)
    open(hmac, "w").write(secrets.token_hex(32))
    groot, lam = secrets.token_hex(20), secrets.token_hex(20)
    flags = "partition-namespaces=true; partition-resolver=jwt; partition-claim=ws; partition-door=true; partition-service-group=services"
    c = Cluster("aclsetup", 660, flags=flags, extra_alpha_args=["--acl", "secret-file=%s" % hmac])
    try:
        c.start(wait=False)
        c.wait_healthy(0)
        c.login_acl()
        c.wait_ready(0)
        made = [c.add_partition("ws-%d" % i) for i in range(3)]
        c.acl = None
        p.check("before: groot logs in with the default password", bool(login(c, "groot", "password", 0)))

        code, out = run(c.alpha_http(0), groot, lam)
        print("\n".join("    | " + l for l in out.splitlines()[-6:]))
        p.check("the job succeeds", code == 0, "exit %d" % code)
        p.check("groot logs in with the generated password, and not the default",
                bool(login(c, "groot", groot, 0)) and not login(c, "groot", "password", 0))
        tok = login(c, "groot", groot, 0)
        c.acl = tok
        u = c.admin('{ getUser(name: "svc-lambda") { name groups { name } } }', check=False)
        groups = sorted(g["name"] for g in ((u.get("data") or {}).get("getUser") or {}).get("groups") or [])
        p.check("lambda's user is a member of the services' group and of nothing else", groups == ["services"], str(groups))
        p.check("lambda's user logs in with its password", bool(login(c, "svc-lambda", lam, 0)))

        # partitions: no users of their own; the root namespace's guardian enters them by name
        c.acl = login(c, "groot", groot, 0)
        r = c.admin('mutation($n: Int!, $p: String!) { resetPassword(input: {userId: "groot", password: $p, namespace: $n}) { userId } }',
                    variables={"n": made[0], "p": "a-partitions-own-groot"}, check=False)
        p.check("a partition has no groot of its own to reset", "doesn't exist" in json.dumps(r.get("errors") or ""),
                (r.get("errors") or [{}])[0].get("message", "it has one")[:100])
        p.check("the root namespace's groot enters every partition with the generated password, and with no other",
                all(login(c, "groot", groot, ns) and not login(c, "groot", "password", ns) for ns in made))
        p.check("lambda's user cannot log in to a partition", not any(login(c, "svc-lambda", lam, ns) for ns in made))

        code, out = run(c.alpha_http(0), groot, lam)
        p.check("run again, it succeeds and changes nothing", code == 0 and "updated" in out and bool(login(c, "groot", groot, 0)),
                out.splitlines()[-1] if out else "")

        # a guardian lambda was once (before there was a services' group) is put right
        c.acl = login(c, "groot", groot, 0)
        c.admin('mutation { updateUser(input: {filter: {name: {eq: "svc-lambda"}}, set: {groups: [{name: "guardians"}]}}) { user { name } } }')
        code, out = run(c.alpha_http(0), groot, lam)
        c.acl = login(c, "groot", groot, 0)
        u = c.admin('{ getUser(name: "svc-lambda") { groups { name } } }', check=False)
        groups = sorted(g["name"] for g in ((u.get("data") or {}).get("getUser") or {}).get("groups") or [])
        p.check("lambda made a guardian is taken out of the guardians", code == 0 and groups == ["services"], str(groups))

        code, out = run(c.alpha_http(0), "a-wrong-password-" + secrets.token_hex(4), lam)
        p.check("with a password that is neither the generated one nor the default, it fails and says so",
                code != 0 and "neither" in out, out.splitlines()[-1] if out else "")
    finally:
        c.stop()
    sys.exit(p.done())


if __name__ == "__main__":
    main()
