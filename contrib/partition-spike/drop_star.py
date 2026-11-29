"""graph/.graphql without the five "no workspace named" branches of its query rules.

Each has the shape   { or: [ <$ws in ["*", ""]>  { rule: <the workspace test> } ] }
and becomes          { rule: <the workspace test> }.
Usage: drop_star.py <in> <out>
"""
import re, sys

src = open(sys.argv[1]).read()
star = r'\{\s*rule:\s*(?:"\{ \$ws: \{ in: \[\\"\*\\", \\"\\"\] \} \}"|"""\s*\{ \$ws: \{ in: \["\*", ""\] \} \}\s*""")\s*\}'
pat = re.compile(r'\{\s*or:\s*\[\s*' + star + r'\s*(\{\s*rule:\s*"""(?:(?!""").)*"""\s*\})\s*\]\s*\}', re.S)
out, n = pat.subn(lambda m: m.group(1), src)
out = out.replace('#* Discovery mode ($ws is "*" or "") OR Active tenant mode (name == $ws)', '#* The record is in the workspace the token names')
print("branches removed: %d" % n)
assert n == 5, n
assert 'in: [\\"*\\", \\"\\"]' not in out and 'in: ["*", ""]' not in out
open(sys.argv[2], "w").write(out)
