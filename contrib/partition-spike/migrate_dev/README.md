# Migrating dev into partitions: the runbook for steps 9 to 13

Release plan steps 9 to 13, in the window that started with the gateway (step 8). Dev's
sign-in is refused from the gateway's deploy until step 13 deploys the new schema.

The migration is `web_migrate.py` (design 12.45 says what each stage does and what the
rehearsal found). Against dev it runs in remote mode (`MIGRATE_ALPHA`), from a one-off
Cloud Build on the private worker pool: the pool is inside the network the alpha is on and
its address is allowed to call the alpha's admin API, as the graph build's schema deploy
already is. Nothing is port-forwarded.

## Before starting

- The pre-partition backup is in `gs://joblidev-dev-dgraph-backups/release/pre-partition/dgraph_20261201/`
  (full, 1 Dec 19:50 AEST). It is the restore point.
- The gateway (step 8) is deployed: `https://api.dev.jobli.io/.well-known/jwks.json` answers.
- `kubectl` reaches the dev cluster from your network (your address is in its authorized
  networks).

## Step 9: the alpha in migrate mode

In `infrastructure/environments/dev/main.tf`, set

```hcl
locals {
  dgraph_partition_mode = "migrate"
}
```

commit, fast-forward `dev`, push `dev` only (pushing the feature branch at the same time
starts a second plan that takes the state lock). The pipeline plans and applies.

What changes: the alpha restarts with partitions on, a request naming its partition in a
header, ACL off (`partition-unsafe=header,no-acl`); the schema deploy now writes the
schema's verification line to trust the gateway's key set. No partitions exist yet.

Check:

```sh
kubectl -n dgraph get pods                     # alpha and zero ready, image latest200
kubectl -n dgraph logs dgraph-dgraph-alpha-0 | grep 'partition namespaces run UNSAFE (header)'
```

## Step 11: the migration

From `dgraph/contrib/partition-spike`:

```sh
cp ../../../graph/.graphql migrate_dev/release.graphql   # the release's schema (graph ia/partition-build)
gcloud builds submit . --config=migrate_dev/cloudbuild.yaml \
  --project=joblideploy --region=australia-southeast1 \
  --substitutions=_RUN=dev-20261201,_STAGES=
```

It refuses to run unless the alpha is in migrate mode. Then, in order, each stage not
already done: `export` (the alpha writes it to the bucket, the build fetches it), `split`,
`load`, `verify`, `dangling`, `signin`, `catprefs`, `anchors`, `clean`. About 45 minutes
on the rehearsal's data, plus the fetch; it has four hours.

Watch the log (the build's page, or `gcloud builds log --stream <id> --project=joblideploy
--region=australia-southeast1`). The lines that matter:

| Stage | Expect |
| :--- | :--- |
| load | `N workspaces in their partitions ...; 0 failed` |
| verify | `verify: N workspaces, M members in their partitions; 0 differ from the source` |
| anchors | no workspace and no user left in the root namespace |
| clean | the root namespace holds the control plane only; no batch left undone |

Nothing is removed from the root namespace unless `verify` agrees. If the build stops
(an error, the time limit), submit the same command with the same `_RUN`: it goes on from
what the run kept in `gs://joblidev-dev-dgraph-backups/migration/<_RUN>/work`. Do not start
a new `_RUN` once `anchors` has begun: a new export would no longer hold what was removed.

## Step 12: serve

Set `dgraph_partition_mode = "serve"`, commit, push `dev`. The alpha restarts with every
partition flag on, ACL on and `share-count=true`; the ACL set-up job sets groot's password
and makes `svc-lambda` in the services group.

Check: `kubectl -n dgraph get jobs` shows the ACL set-up job complete; the alpha's log
names no error at start.

## Step 13: graph, and the services

Merge graph `ia/partition-build` into `dev` and push: its build deploys the schema (logging
in as groot), lambda (as `svc-lambda`), agents and MCP. Storage goes with it (step 14), then
the web app (15) and the other services (16).

Check, in order: the schema deploy's log says the schema was updated; signing in to dev
works and a workspace's lists load; a person who is not a member of a workspace is refused
it; an MCP list tool answers `total`.

## If it has to be undone

Before step 13, put `dgraph_partition_mode = "off"`, apply, and restore the pre-partition
backup into the alpha:

```graphql
mutation { restore(input: {
  location: "s3://storage.googleapis.com/joblidev-dev-dgraph-backups/release/pre-partition/dgraph_20261201?secure=true"
}) { code message } }
```

sent to the alpha's `/admin` from inside the network (the same Cloud Build way, or a pod),
then put the gateway's `dev` branch back to `f38717fb4` with a new commit (it redeploys the
old gateway). An online restore in place was proven on a cluster with partitions
(`proof_backup_restore.py`); restoring dev itself this way has not been rehearsed.

## What has been tried

- The migration's stages: on two copies of the restored dev data (design 12.45).
- Remote mode, against a local alpha in migrate mode, with the export to a folder:
  `migrate_dev/rehearse_remote.py`.
- The way there on dev: the export stage alone, from this build, against dev's alpha
  (`_RUN=preflight-20261201`, `_STAGES=export`).

## The catalogue's part (found missing on dev, 2 Dec)

`catalogue.migrate_root` gives each app the name of its owning workspace and gives the
photos of apps and manifests the control plane's photo type. `web_migrate.py` does not run
it: it had only been run by `probe_catalogue.py`, on the proof cluster that the playground
and both rehearsals were copied from, so every rehearsal began with it already done. Dev
was migrated without it: no app named an owner (nobody could list or maintain apps), and
the eight app photos left the root with their workspaces.

Dev was put right afterwards from the migration's own export, with `catalogue_fix.py`
(`build` from the export, `apply` through `cloudbuild-catalogue.yaml`): 227 triples, in
one transaction, nothing deleted. After it dev's root has what the playground's has: 25
of 34 apps name an owner (the same nine do not in both), 8 apps have their photo, and
the 26 accounts carry the photo-owner type.

**Now the first stage (4 Dec, `c418d5a8a`).** `web_migrate.py` runs it as `catalogue`,
before `export`: run after the export, the split has already sent the photos to their
workspaces, and `clean` would remove them from the root with the rest. Production's schema
declares none of what it writes (no `GlobalPhoto`, no `ownerWorkspace`), so the stage first
declares all of it with the release schema's types (the two edges as single uids, the
size as an int), then writes, then checks what it must leave: every app that has a
workspace names it, every app photo has the control plane's type, every account the
photo-owner type. It refuses to run once a run has exported. A run of the whole migration
(`_STAGES` empty) on production starts with it.

Rehearsed from data that never had it (`run/rj-before-catalogue`, the proof cluster as it
was on 29 Nov, copied with `SPIKE_SOURCE`): see design 12.49 for what each stage gave.


## Other workspaces' records in the workspace that owns the apps (found 5 Dec)

Until 5 Dec the split followed an app's lists of everything it made (`hasCreated`,
`hasUpdated`, `hasPlugin`), so the workspace that owns the apps (`jobli`) was given every other
workspace's records that name no workspace: audit records, addresses, messages (design 12.50).
`web_migrate.py` no longer does: a workspace's walk ends at a control-plane record, what only
those lists reach is listed (`unowned.txt`) and removed from the root by `clean`, and the split
writes nothing if more than one record in a thousand is kept by two workspaces
(`MIGRATE_ALLOW_SHARED=1` to go on, for data looked at and found so).

Dev, migrated on 1 Dec, was repaired on 5 Dec with `misplaced_fix.py`:

    python3 migrate_dev/misplaced_fix.py build <the migration's export> <out>     # reads only
    DRY_RUN=1 MIGRATE_ALPHA=http://localhost:18080 DGRAPH_GROOT_PASSWORD=... \
        python3 migrate_dev/misplaced_fix.py apply <out>                          # counts
    MIGRATE_ALPHA=... DGRAPH_GROOT_PASSWORD=... python3 migrate_dev/misplaced_fix.py apply <out>

through `kubectl -n dgraph port-forward pod/dgraph-dgraph-alpha-0 18080:8080`, the operator's
password read from the cluster's secret into the environment. 83,789 records out of 165
partitions, 83,476 of them out of `jobli`. An environment migrated with the fixed split does
not need it.

Before production's migration: count the Plugin records that have no workspace edge. Such a
record goes to whichever workspace reaches it (dev has six, the 23 Nov data 191).


## Production

**Done, 5 Dec: the new engine alone.** Production runs `latest201` with no partition flag
(infrastructure `prod` at `c3a7dfa`: the image tag and the allow-list entry, nothing else
of `dev`'s 22 commits). Checked before with production's schema on both engines
(`SPIKE_TODAY_REF=origin/prod e2e_stack.py run today`), watched during with
`migrate_dev/probe_prod_engine.py watch` (away 58 s), compared after with
`probe_prod_engine.py`. Design 12.52. Back to `latest163` is the tag.

**Done, 5 Dec: the window** (design 12.53 has the times and what each stage gave). The
steps were dev's (8 to 13 above, then storage, the web app and the services), on the `prod`
branches. The migration ran as `_RUN=prod-20261205`:

    gcloud builds submit . --config=migrate_dev/cloudbuild.yaml \
      --project=joblideploy --region=australia-southeast1 \
      --substitutions=_PROJECT=jobliprod,_CLUSTER=prod-jbox,_BUCKET=jobliprod-prod-dgraph-backups,_RUN=prod-20261205,_STAGES=...

What production needed that dev did not:

- **A workspace of 176 M triples** (a 44 GB file). The load sends a file as it reads it and
  keeps its place every 64 batches (`load.<key>.at`): a build that stops goes on from there
  with the same `_RUN`. `_LOAD_THREADS` sets how many batches are in flight (12 was used).
- **The embeddings left out of the load.** `_DEFER_VECTORS=1`: the float32vector predicates
  are not written by `load`. A vector goes into its HNSW index as it is written and the cost
  grows with the index; with them the large workspace would have taken most of a day.
  `_STAGES=load verify dangling signin catprefs anchors` then stops before `clean`.
- **Edges to IDs Zero never issued** are left out and counted (504 note links): the engine
  refuses a mutation that names one.
- **After go-live, against the serving alpha** (the build reads the operator's password from
  the cluster; `run.sh` refuses unless the alpha says it serves): the embeddings, then the
  root's clean.

  **The embeddings: with their index off** (design 12.54). Written into an HNSW index, each
  batch holds every reader of the alpha up, in any workspace, for as long as it takes (a
  page load of 0.3 s took 2 to 4.5 s), so do not run `vectors --live` plain on an alpha
  that people are using for more than a few thousand vectors. Instead:

      kubectl -n dgraph patch cronjob dgraph-backups-inc  -p '{"spec":{"suspend":true}}'
      kubectl -n dgraph patch cronjob dgraph-backups-full -p '{"spec":{"suspend":true}}'
      ... --substitutions='^|^_PROJECT=jobliprod|_CLUSTER=prod-jbox|_BUCKET=jobliprod-prod-dgraph-backups|_RUN=prod-20261205|_STAGES=vectors --live|_VECTOR_REINDEX=1|_VECTOR_BATCH=500|_VECTOR_PREDS=Candidate.search'

  then the same for the next predicates (`_VECTOR_PREDS`, or `_VECTOR_SKIP` for all but
  the ones done), and the cron jobs back to `"suspend":false`. A backup that starts while
  an index builds cancels the build. While a predicate's index is off or building, a search
  by it is refused in every workspace: the schema is every partition's. Production's
  597,072 vectors took 7 minutes to write and 38 to index, in three runs. A last run with
  no option but `_STAGES=vectors --live` must say `0 written`.

  **The clean: do not run `clean --live` as it is on a production people are using.** Tried
  6 Dec for seven minutes (about 250,000 of 15.8 M records, 608 a second): page loads in
  every workspace took 1 to 6 s, some over 30 s with queries unanswered, until it was
  cancelled. A local run on a copy an eighth the size showed no wait at all. The root's
  copies are still there (design 12.54 lists the ways on).
- **The pod does not restart for a change of mode alone** when only the config file
  changes: `kubectl -n dgraph rollout restart statefulset/dgraph-dgraph-alpha` (needed for
  `migrate`; for `serve` it restarted itself).
- **The schema deploy** went through on the first try in the window: nothing else was
  writing. Outside a window, production's deploy of 23 Nov was refused five times with
  `Pending transactions found`.
- **The restore point** is `release/pre-partition/dgraph_20261205/` in production's backup
  bucket, a full backup taken after the gateway's deploy had stopped sign-in.


## The Trash from before deletions (built 11 Dec, not run on dev or production)

The release that brings deletions (`RecordDeletion`, graph `design/deletion_scheme.md`) leaves
the records already in the Trash as they were: flagged, with no deletion, and with their
notes, tasks and attachments still live. `trash_backfill.py` puts them right, in every
partition, once the release's engine and schema serve (it reads the declarations from the
schema the alpha serves, and stops if it declares no deletion). Its header says what each
stage does and what it leaves for a person to decide.

    gcloud builds submit . --config=migrate_dev/cloudbuild-trash-backfill.yaml \
      --project=joblideploy --region=australia-southeast1 --substitutions=_MODE=report

then `_MODE=apply`, then `_MODE=verify` (the build fails if anything is left). `report` and
`verify` read only. For production add `_PROJECT=jobliprod,_CLUSTER=prod-jbox`, and run the
type names apart, slowly, watching page loads (`_STAGES=types,_PAUSE=1`, a workspace at a time
with `_ONLY`), after the other five stages (`_STAGES="dangling audit stamps deletions items"`):
281,000 names took 6 s on a copy of dev's largest workspace with list pages unaffected, and
that says nothing about a workspace a hundred times the size.

Locally, against the playground (`web_stack.py up`):

    MIGRATE_ALPHA=http://localhost:8780 DGRAPH_GROOT_PASSWORD=... python3 migrate_dev/trash_backfill.py report
    python3 softdelete/backfill_api.py <callers.json>      # the Trash through the API, afterwards

Run on three untouched copies of dev's data (made with a new `SPIKE_PLAYGROUND` name, and
removed afterwards): the figures are in the design, section 11.
