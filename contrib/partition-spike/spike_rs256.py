"""RS256 for the stand-in gateway: the tokens signed with a private key, the public key
published as a JWKS, which is how the real gateway signs once its key is in Cloud KMS.

On with SPIKE_JWKS=1. The key is made once and kept beside the stacks' data
(.spike-cache/run/standin-gateway-key.pem); it is a test key, of no use anywhere else.
Signing is done by the openssl command, so nothing has to be installed: `openssl dgst
-sha256 -sign` is RSASSA-PKCS1-v1_5 over SHA-256, which is RS256.

A signed token is reused for the same claims until it has a minute left, as the real
gateway's are: a signature costs a process here and a call to the key service there."""
import base64
import hashlib
import json
import os
import subprocess
import threading
import time

from spikelib import ROOT

KEY = os.path.join(ROOT, ".spike-cache", "run", "standin-gateway-key.pem")
JWKS_PATH = "/.well-known/jwks.json"
LIFETIME, REUSE_UNTIL = 300, 60
_lock = threading.Lock()
_cache = {}     # claims without their times -> (token, exp)
_jwk = None
signed = 0      # signatures made, for the stacks' reports


def on():
    return os.environ.get("SPIKE_JWKS") == "1"


def b64(raw):
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()


def _key():
    if not os.path.exists(KEY):
        os.makedirs(os.path.dirname(KEY), exist_ok=True)
        subprocess.run(["openssl", "genrsa", "-out", KEY, "2048"], check=True, capture_output=True)
        os.chmod(KEY, 0o600)
    return KEY


def jwk():
    """The public key as a JWK, its kid the RFC 7638 thumbprint."""
    global _jwk
    if _jwk is None:
        out = subprocess.run(["openssl", "rsa", "-in", _key(), "-noout", "-modulus"], check=True, capture_output=True).stdout.decode()
        n = b64(bytes.fromhex(out.strip().split("=", 1)[1]))
        thumb = json.dumps({"e": "AQAB", "kty": "RSA", "n": n}, separators=(",", ":"), sort_keys=True).encode()
        _jwk = {"kty": "RSA", "kid": b64(hashlib.sha256(thumb).digest()), "alg": "RS256", "use": "sig", "n": n, "e": "AQAB"}
    return _jwk


def jwks():
    return json.dumps({"keys": [jwk()]}).encode()


def sign(claims):
    """An RS256 token of the claims. `iat` and `exp` are set here: five minutes."""
    global signed
    body = {k: v for k, v in claims.items() if k not in ("iat", "exp", "nbf", "jti")}
    name = json.dumps(body, sort_keys=True)
    now = int(time.time())
    with _lock:
        held = _cache.get(name)
        if held and held[1] - now > REUSE_UNTIL:
            return held[0]
        body.update(iat=now, exp=now + LIFETIME)
        head = {"alg": "RS256", "typ": "JWT", "kid": jwk()["kid"]}
        signing = b64(json.dumps(head).encode()) + "." + b64(json.dumps(body).encode())
        sig = subprocess.run(["openssl", "dgst", "-sha256", "-sign", _key()], input=signing.encode(), check=True,
                             capture_output=True).stdout
        token = signing + "." + b64(sig)
        if len(_cache) > 5000:
            _cache.clear()
        _cache[name] = (token, now + LIFETIME)
        signed += 1
        return token


def authorization_line(line, jwk_url):
    """The schema's `# Dgraph.Authorization` line with the key taken out and the JWKS URL
    put in: every other field is kept as it was."""
    head, _, text = line.partition("{")
    meta = json.loads("{" + text)
    meta.pop("VerificationKey", None)
    meta.pop("Algo", None)
    meta["JWKUrl"] = jwk_url
    meta.setdefault("Audience", ["urn://api.jobli.io/graphql"])
    return head + json.dumps(meta, separators=(",", ":"))


def schema_for(schema, jwk_url):
    """The schema with its authorization line made over (authorization_line)."""
    lines = schema.split("\n")
    seen = 0
    for i, line in enumerate(lines):
        if line.lstrip().startswith("# Dgraph.Authorization"):
            lines[i] = authorization_line(line, jwk_url)
            seen += 1
    if seen != 1:
        raise SystemExit("the schema has %d Dgraph.Authorization lines; one is expected" % seen)
    return "\n".join(lines)
