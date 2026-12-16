// Removes analytics records older than RETAIN_DAYS, oldest first, BATCH at a time, at most
// MAX_BATCHES in a run. By _id (an ObjectId, whose time is the record's to within a minute).
const d = db.getSiblingDB("tyk_analytics"), c = d.getCollection("z_tyk_analyticz_jobli");
const DAYS = Number(process.env.RETAIN_DAYS), BATCH = Number(process.env.BATCH || 500), MAX = Number(process.env.MAX_BATCHES || 20), PAUSE = Number(process.env.PAUSE_MS || 300);
if (!(DAYS >= 30)) { print("refused: RETAIN_DAYS must be 30 or more"); quit(1); }
const cut = ObjectId.createFromTime(Math.floor((Date.now() - DAYS * 86400000) / 1000));
let removed = 0, rounds = 0;
while (rounds < MAX) {
  const ids = c.find({_id: {$lt: cut}}, {_id: 1}).sort({_id: 1}).limit(BATCH).toArray().map(x => x._id);
  if (!ids.length) break;
  removed += c.deleteMany({_id: {$in: ids}}).deletedCount;
  rounds++;
  sleep(PAUSE);
}
const left = c.countDocuments({_id: {$lt: cut}}, {hint: {_id: 1}});
print("removed " + removed + " in " + rounds + " batches; older than " + DAYS + " days left: " + left);
