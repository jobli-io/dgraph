"""A predicate first named by a mutation inside a partition (spike probe, not a proof:
it prints and asserts nothing).

A partition owns no schema: its predicates are the template's. A mutation that names
one the template does not have is refused, unless `partition-new-predicates` is on:
then the predicate is defined in the template, with the type the mutation implies, as
a mutation defines a new predicate in a namespace of its own.

Two fresh small clusters, one with the switch off and one with it on. In each, two
partitions; the first writes a value and an edge under names nobody declared.

  python3 probe_new_predicates.py
"""
import json

from spikelib import Cluster

HEADER = "partition-namespaces=true; partition-resolver=header"


def tablets(c):
    state = c.state()
    state = state[0] if isinstance(state, tuple) else state
    return sum(len(g.get("tablets") or {}) for g in (state.get("groups") or {}).values())


def run(label, flags):
    print("\n%s" % label)
    with Cluster("np", 560, flags=flags) as c:
        a, b = c.add_partition(), c.add_partition()
        before = tablets(c)

        def write(ns, rdf):
            r = c.post("/mutate?commitNow=true", "{ set {\n%s\n} }" % rdf, ns, "application/rdf")
            return "refused: %s" % r["errors"][0]["message"][:150] if r.get("errors") else "written"

        print("  partition %d writes a value and an edge under new names: %s" % (
            a, write(a, '_:x <Brand.new> "first" .\n_:x <Brand.link> _:y .\n_:y <Brand.new> "second" .')))
        for ns, who in ((a, "the partition that wrote"), (b, "the other partition"), (0, "the root namespace")):
            r = c.post("/query", "{ q(func: has(Brand.new)) { v: Brand.new l: Brand.link { v: Brand.new } } }", ns, "application/dql")
            print("  %-26s reads: %s" % (who, json.dumps((r.get("data") or {}).get("q") or r.get("errors"))[:120]))
        s = c.post("/query", "schema(pred: [Brand.new, Brand.link]) { type list }", 0, "application/dql")
        print("  the template's schema has: %s" % json.dumps((s.get("data") or {}).get("schema") or []))
        print("  the other partition writes under the same names: %s" % write(b, '_:z <Brand.new> "third" .'))
        r = c.post("/query", "{ q(func: has(Brand.new)) { v: Brand.new } }", b, "application/dql")
        print("  and reads back: %s" % json.dumps((r.get("data") or {}).get("q"))[:100])
        print("  tablets Zero holds: %d before, %d after" % (before, tablets(c)))


def main():
    run("partition-new-predicates off:", HEADER)
    run("partition-new-predicates on:", HEADER + "; partition-new-predicates=true")


if __name__ == "__main__":
    main()
