"""A rehearsal of the migration in remote mode, on this machine.

The migration of dev runs against an alpha it does not start (web_migrate.py with
MIGRATE_ALPHA, from Cloud Build: see README.md). This runs the same code the same way,
against a local alpha started here from a new copy of the restored dev data, with the
flags dev's alpha has in `migrate` mode, and with the export written to a folder of this
machine instead of a bucket.

  python3 migrate_dev/rehearse_remote.py

The copy is SPIKE_PLAYGROUND (default rr), started on the playground's ports (its Raft
state names them), so stop the playground first. The result is compared by hand with design 12.45's rehearsal.
"""
import os
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))
os.environ.setdefault("SPIKE_PLAYGROUND", "rr")

import proof_real as P  # noqa: E402
import web_stack  # noqa: E402
from spikelib import Cluster  # noqa: E402

# The copy's Raft state records its alpha at the proof cluster's address (offset 700, the
# playground's): it is started there, so the playground is stopped while this runs.
OFFSET = 700


def main():
    web_stack.copy()
    work = os.path.join(web_stack.HOME, "migrate-remote")
    export = os.path.join(work, "alpha-export")
    os.makedirs(export, exist_ok=True)
    # dev's alpha in migrate mode: partitions on, named by a header, no ACL
    c = Cluster(web_stack.NAME, OFFSET, flags=P.HEADER_MODE, extra_alpha_args=P.ALPHA_ARGS, fresh=False)
    c.start(wait=False)
    try:
        c.wait_ready(0, timeout=900)
        env = dict(os.environ, MIGRATE_ALPHA=c.alpha_http(0), MIGRATE_WORK=work, MIGRATE_EXPORT_DEST=export,
                   MIGRATE_EXPORT_FETCH="")
        began = time.time()
        r = subprocess.run([sys.executable, "-u", os.path.join(os.path.dirname(HERE), "web_migrate.py")] + sys.argv[1:],
                           env=env)
        print("rehearsal: exit %d after %.0f s" % (r.returncode, time.time() - began), flush=True)
    finally:
        c.stop()
    sys.exit(r.returncode)


if __name__ == "__main__":
    main()
