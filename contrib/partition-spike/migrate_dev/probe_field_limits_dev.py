"""The length limits (@length) on a deployment, through the real gateway, writing nothing: what
introspection tells a client, and a refusal and a pass asked with @dryRun. Signs in as probe_dev does
(jobli-system, its secret from Secret Manager, never printed).

  python3 migrate_dev/probe_field_limits_dev.py [workspace]
"""
import sys

sys.argv = sys.argv[:2]  # probe_dev reads its workspaces from the command line
import probe_dev as p  # noqa: E402

fails = []


def ok(name, cond, detail=""):
    if not cond:
        fails.append(name)
    print("%s  %s%s" % ("ok  " if cond else "FAIL", name, ("  <- " + str(detail)[:300]) if (detail and not cond) else ""))


def ask(tok, doc, variables=None):
    data, errors = p.gql(tok, doc, variables, ws=p.WS)
    return data or {}, " | ".join(errors)


def main():
    tok = p.system_token()
    d, e = ask(tok, '{ a: __type(name: "AddNoteInput") { inputFields { name description } } '
                    'b: __type(name: "JobAdPatch") { inputFields { name description } } }')
    desc = lambda k, f: next(((x.get("description") or "") for x in ((d.get(k) or {}).get("inputFields") or []) if x["name"] == f), "")
    ok("AddNoteInput.text tells its limit", desc("a", "text").endswith("Maximum length: 65535 characters."), desc("a", "text") or e)
    ok("JobAdPatch.bulletPoints tells it per item", desc("b", "bulletPoints").endswith("Maximum length of each item: 80 characters."), desc("b", "bulletPoints") or e)

    add = 'mutation($f: String!) @dryRun(enabled: true) { addCandidate(input: [{firstName: $f, lastName: "Probe"}]) { numUids } }'
    _, e = ask(tok, add, {"f": "a" * 101})
    ok("a first name of 101 is refused, and told why",
       "Field firstName is 101 characters long, more than the 100 allowed" in e, e)
    _, e = ask(tok, add, {"f": "é" * 100})
    ok("a first name of 100 two-byte characters is not refused for length", "characters long" not in e, e)

    print("\n%d failed" % len(fails) if fails else "\nall passed")
    sys.exit(1 if fails else 0)


if __name__ == "__main__":
    main()
