// Reads only: sizes by age, from the _id index (no records fetched), and a small random sample.
const d = db.getSiblingDB("tyk_analytics"), c = d.getCollection("z_tyk_analyticz_jobli");
const DAYS = Number(process.env.RETAIN_DAYS || 0);
const now = new Date();
const first = c.find({}, {timestamp: 1, expireAt: 1}).sort({_id: 1}).limit(1).toArray()[0];
const last = c.find({}, {timestamp: 1, expireAt: 1}).sort({_id: -1}).limit(1).toArray()[0];
print("_id is an ObjectId: " + (first._id instanceof ObjectId) + " | oldest " + first.timestamp.toISOString().slice(0, 10) + " | newest " + last.timestamp.toISOString().slice(0, 16));
print("oldest's _id time and its timestamp differ by " + Math.round(Math.abs(first._id.getTimestamp() - first.timestamp) / 1000) + " s; newest's by " + Math.round(Math.abs(last._id.getTimestamp() - last.timestamp) / 1000) + " s");
const at = days => ObjectId.createFromTime(Math.floor((now.getTime() - days * 86400000) / 1000));
const total = c.estimatedDocumentCount();
const older = c.countDocuments({_id: {$lt: at(DAYS)}}, {hint: {_id: 1}});
print("records ~" + total + " | older than " + DAYS + " days: " + older + " (" + Math.round(100 * older / Math.max(total, 1)) + "%) | within: ~" + (total - older));
let prev = 0, line = [];
for (const m of [30, 60, 90, 120, 150, 180, 270, 365, 730]) {
  const n = c.countDocuments({_id: {$gte: at(m), $lt: at(prev)}}, {hint: {_id: 1}});
  line.push(prev + "-" + m + "d: " + n); prev = m;
}
print("by age: " + line.join(" | "));
const kept = {};
c.aggregate([{$sample: {size: 400}}, {$project: {timestamp: 1, expireAt: 1}}]).forEach(x => {
  const k = (x.expireAt && x.timestamp) ? Math.round((x.expireAt - x.timestamp) / 86400000) : "none";
  const b = k === "none" ? "no expireAt" : k > 30000 ? "100 years" : k + " days";
  kept[b] = (kept[b] || 0) + 1;
});
print("random 400, kept for: " + Object.entries(kept).map(([k, v]) => k + ": " + v).join(", "));
