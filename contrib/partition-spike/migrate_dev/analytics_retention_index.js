// The retention index, built with the cache made smaller for the build and put back after it,
// whatever happens. RETENTION_SECONDS: the period. CACHE_DURING_MB: the cache while building.
const d = db.getSiblingDB("tyk_analytics"), c = d.getCollection("z_tyk_analyticz_jobli"), secs = Number(process.env.RETENTION_SECONDS), during = Number(process.env.CACHE_DURING_MB);
if (!(Number.isInteger(secs) && secs >= 86400)) { print("refused: no period"); quit(1); }
if (!(during >= 64)) { print("refused: no cache size for the build"); quit(1); }
const own = () => c.getIndexes().find(i => Object.keys(i.key).length === 1 && i.key.timestamp !== undefined);
if (own()) { print("the index is there already: ttl " + own().expireAfterSeconds + " s"); quit(0); }
const mem = () => db.serverStatus().mem.resident;
const was = db.serverStatus().wiredTiger.cache["maximum bytes configured"];
print("before: mongod resident " + mem() + " MB, cache limit " + Math.round(was / 1048576) + " MB");
db.adminCommand({setParameter: 1, maxIndexBuildMemoryUsageMegabytes: 50});
db.adminCommand({setParameter: 1, wiredTigerEngineRuntimeConfig: "cache_size=" + during + "M"});
try {
  for (let i = 0; i < 12; i++) { sleep(5000); if (db.serverStatus().wiredTiger.cache["bytes currently in the cache"] <= during * 1048576 * 1.02) break; }
  print("cache at " + Math.round(db.serverStatus().wiredTiger.cache["bytes currently in the cache"] / 1048576) + " MB, mongod resident " + mem() + " MB: building");
  const t0 = Date.now();
  c.createIndex({timestamp: 1}, {expireAfterSeconds: secs, name: "retention"});
  print("index built in " + Math.round((Date.now() - t0) / 1000) + " s; mongod resident " + mem() + " MB");
} catch (e) { print("build failed: " + String(e.message).slice(0, 160)); }
finally {
  db.adminCommand({setParameter: 1, wiredTigerEngineRuntimeConfig: "cache_size=" + was});
  db.adminCommand({setParameter: 1, maxIndexBuildMemoryUsageMegabytes: 200});
  print("cache limit put back to " + Math.round(db.serverStatus().wiredTiger.cache["maximum bytes configured"] / 1048576) + " MB");
}
print("indexes: " + c.getIndexes().map(i => Object.keys(i.key).join("+") + (i.expireAfterSeconds !== undefined ? "[ttl " + i.expireAfterSeconds + "s]" : "")).join(", "));
print("records older than the period (to be removed by the database): " + c.countDocuments({_id: {$lt: ObjectId.createFromTime(Math.floor(Date.now() / 1000) - secs)}}, {hint: {_id: 1}}));
