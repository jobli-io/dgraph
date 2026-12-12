"""How long the values of each String field of the schema are, in one workspace of the playground:
for choosing the limits of field validation from the data, not from a guess.

usage: field_lengths.py <graph/.graphql> <out.json>
Reads only. For each String predicate: how many values, and the 50th, 99th, 99.9th and largest length
(in characters), with the type and field it is declared on.
"""
import json, re, sys, time
import dq

ns = dq.partition()
sch = open(sys.argv[1]).read()
sch = re.sub(r'"""[\s\S]*?"""', '', sch); sch = re.sub(r'#[^\n]*', '', sch)
preds = {}
for kind, name, body in re.findall(r'^(type|interface)\s+(\w+)[^{]*\{([\s\S]*?)^\}', sch, re.M):
    for m in re.finditer(r'^\s+(\w+)(\([^)]*\))?\s*:\s*(\[?)String\b', body, re.M):
        field = m.group(1)
        pm = re.search(r'@dgraph\(pred:\s*"([^"]+)"\)', body[m.start():m.start()+600].split("\n")[0])
        pred = pm.group(1) if pm else "%s.%s" % (name, field)
        preds.setdefault(pred, {"declared": [], "list": bool(m.group(3))})["declared"].append("%s.%s" % (name, field))
schema = {p["predicate"] for p in dq.q("schema {}", ns)[0].get("schema", [])}
out, t0 = {}, time.time()
for pred, info in sorted(preds.items()):
    if pred not in schema:
        continue
    lens, after = [], "0x0"
    while True:
        rows = dq.q('{ q(func: has(<%s>), first: 20000, after: %s) { uid v: <%s> } }' % (pred, after, pred), ns)[0]["q"]
        for r in rows:
            v = r.get("v")
            for one in (v if isinstance(v, list) else [v]):
                if isinstance(one, str):
                    lens.append(len(one))
        if len(rows) < 20000:
            break
        after = rows[-1]["uid"]
    if not lens:
        continue
    lens.sort()
    pick = lambda q: lens[min(len(lens) - 1, int(len(lens) * q))]
    out[pred] = {"declared": info["declared"], "list": info["list"], "values": len(lens),
                 "p50": pick(0.5), "p99": pick(0.99), "p999": pick(0.999), "max": lens[-1]}
json.dump(out, open(sys.argv[2], "w"), indent=1)
print("%d string predicates with values, of %d declared; %.0f s" % (len(out), len(preds), time.time() - t0))
