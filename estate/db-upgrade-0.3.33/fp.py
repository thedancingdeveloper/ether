import sqlite3, sys, hashlib
# usage: fp.py db [seed.sql]  -> prints per-table row count + content hash
db = sqlite3.connect(sys.argv[1])
if len(sys.argv) > 2:
    db.executescript(open(sys.argv[2]).read()); db.commit()
for t in ["library_monitors", "library_episode_monitors", "validated_releases", "validation_queue",
          "indexer_budget_usage", "search_candidate_history", "library_monitor_tags",
          "arr_source_libraries", "arr_source_items", "plugin_managed_libraries",
          "auth_users", "state_watch", "state_history", "newznab_budget"]:
    cols = [r[1] for r in db.execute(f"PRAGMA table_info({t})")]
    if not cols:
        print(f"{t}: MISSING"); continue
    rows = sorted(map(repr, db.execute(f"SELECT * FROM {t}")))
    print(f"{t}: rows={len(rows)} cols={len(cols)} sha={hashlib.sha256(''.join(rows).encode()).hexdigest()[:12]}")
print("schema_migrations:", db.execute("SELECT COUNT(*) FROM schema_migrations").fetchone()[0])
