"""The length limits (@length) on the playground: what a client reads, what is refused, what passes,
and the history copy of a long value.

usage: python3 softdelete/field_limits_live.py    (the playground up: web_stack.py up)

Refusals and passes are asked with @dryRun, so nothing is written but one note's text, which is put
back; its history keeps the two updates.
"""
import json
import dq, pg

ns = dq.partition()
fails = []


def ok(name, cond, detail=""):
    if not cond:
        fails.append(name)
    print("%s  %s%s" % ("ok  " if cond else "FAIL", name, ("  <- " + str(detail)[:300]) if (detail and not cond) else ""))


def err(r):
    return " | ".join(e.get("message", "") for e in r.get("errors") or [])


def dry(m, v=None):
    return pg.gql("mutation%s @dryRun(enabled: true) %s" % (m[0], m[1]), v)


print("== what a client reads ==")
r = pg.data('{ t: __type(name: "AddNoteInput") { inputFields { name description } } '
            'p: __type(name: "JobAdPatch") { inputFields { name description } } '
            'c: __type(name: "Candidate") { fields { name description } } }')
desc = lambda k, f: next((x["description"] or "") for x in (r[k].get("inputFields") or r[k].get("fields")) if x["name"] == f)
ok("AddNoteInput.text says its limit", desc("t", "text").endswith("Maximum length: 65535 characters."), desc("t", "text"))
ok("JobAdPatch.bulletPoints says it per item", desc("p", "bulletPoints").endswith("Maximum length of each item: 80 characters."), desc("p", "bulletPoints"))
ok("Candidate.firstName keeps its own words first", desc("c", "firstName").startswith("Candidate's first name") and desc("c", "firstName").endswith("Maximum length: 100 characters."), desc("c", "firstName"))

print("== refused, and told why ==")
# a note the system client sees, so that a write reaches it
note = pg.data('{ queryNote(first: 1, filter: {has: text}) { uid: id t: text } }')["queryNote"][0]
ad = dq.q('{ q(func: type(JobAd), first: 1) @filter(eq(Recordable.deleted, false)) { uid } }', ns)[0]["q"][0]["uid"]
UPD_NOTE = ("($u: [ID!], $s: String)", "{ updateNote(input: {filter: {id: $u}, set: {subject: $s}}) { numUids } }")
r = dry(UPD_NOTE, {"u": [note["uid"]], "s": "x" * 501})
ok("a note's subject of 501", "Field subject is 501 characters long, more than the 500 allowed" in err(r), r)
r = dry(UPD_NOTE, {"u": [note["uid"]], "s": "x" * 500})
ok("a note's subject of 500 passes", not r.get("errors"), r)
r = dry(("($u: [ID!], $b: [String])", "{ updateJobAd(input: {filter: {id: $u}, set: {bulletPoints: $b}}) { numUids } }"),
        {"u": [ad], "b": ["short", "y" * 81]})
ok("a job ad's bullet point of 81", "Field bulletPoints: item 2 is 81 characters long, more than the 80 allowed" in err(r), r)
r = dry(("($u: [ID!], $t: String)", "{ updateJobAd(input: {filter: {id: $u}, set: {title: $t}}) { numUids } }"),
        {"u": [ad], "t": "z" * 81})
ok("a job ad's title of 81", "Field title is 81 characters long, more than the 80 allowed" in err(r), r)
ADD_CAND = ("($f: String!, $l: String)", "{ addCandidate(input: [{firstName: $f, lastName: $l}]) { numUids } }")
r = dry(ADD_CAND, {"f": "a" * 101, "l": "b"})
ok("a candidate's first name of 101", "Field firstName is 101 characters long, more than the 100 allowed" in err(r), r)
r = dry(ADD_CAND, {"f": "é" * 100, "l": "日本語"})
ok("100 characters of two bytes each pass: characters, not bytes", "firstName is" not in err(r), r)
r = dry(("($u: [ID!])", "{ updateNote(input: {filter: {id: $u}, remove: {subject: \"%s\"}}) { numUids } }" % ("x" * 600)),
        {"u": [note["uid"]]})
ok("removing a long value is not writing one", "characters long" not in err(r), r)

print("== the history copy of a long value ==")
long_text = "<p>" + "w" * 12000 + "</p>"
r = pg.gql('mutation($u: [ID!], $t: String) { updateNote(input: {filter: {id: $u}, set: {text: $t}}) { numUids } }',
           {"u": [note["uid"]], "t": long_text})
ok("a note of 12,007 characters is taken", (r.get("data") or {}).get("updateNote", {}).get("numUids") == 1, r)
hist = pg.data('query($u: [ID!]) { queryNote(filter: {id: $u}) { hasUpdateRecord(order: {desc: updatedAt}, first: 1) { setPatch } } }',
               {"u": [note["uid"]]})["queryNote"][0]["hasUpdateRecord"][0]["setPatch"]
copied = json.loads(hist).get("text", "")
ok("its history holds the first 10,000 characters and a mark", len(copied) == 10001 and copied.endswith("…") and copied.startswith("<p>www"), len(copied))
r = pg.gql('mutation($u: [ID!], $t: String) { updateNote(input: {filter: {id: $u}, set: {text: $t}}) { numUids } }',
           {"u": [note["uid"]], "t": note["t"]})
ok("the note's own text put back", (r.get("data") or {}).get("updateNote", {}).get("numUids") == 1, r)

print("\n%d failed" % len(fails) if fails else "\nall passed")
