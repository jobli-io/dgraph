import dq
ns = dq.partition()
def n(q): return dq.q(q, ns)[0]["q"][0]["count"]
checks = [("Group.hasJob", "Group"), ("Group.hasJobAd", "Group"), ("Group.hasCompany", "Group"), ("Group.hasApplication", "Group"), ("Group.hasCandidate", "Group"),
          ("NoteOwner.hasNote", "NoteOwner"), ("Company.hasJob", "Company"), ("Job.hasJobAd", "Job"), ("Job.hasApplication", "Job"), ("Candidate.hasApplication", "Candidate"), ("RecordDeletion.hasRecord", "RecordDeletion")]
print({p: n("{ var(func: type(%s)) { x as %s @filter(NOT has(dgraph.type)) } q(func: uid(x)) { count(uid) } }" % (t, p)) for p, t in checks})
