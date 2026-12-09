import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
tables = ["library_monitors", "library_episode_monitors", "validated_releases", "validation_queue",
          "indexer_budget_usage", "search_candidate_history", "library_monitor_tags",
          "arr_source_libraries", "arr_source_items", "plugin_managed_libraries",
          "auth_users", "state_watch", "state_history", "newznab_budget"]
out = []
for t in tables:
    cols = db.execute(f"PRAGMA table_info({t})").fetchall()
    if not cols:
        print("missing", t, file=sys.stderr); continue
    for i in (1, 2):
        names, vals = [], []
        for _, name, typ, notnull, dflt, pk in cols:
            names.append(name)
            if "INT" in (typ or "").upper() or "REAL" in (typ or "").upper():
                vals.append(str(i * 7 + len(name)))
            else:
                vals.append(f"'seed-{t}-{name}-{i}'")
        out.append(f"INSERT INTO {t}({','.join(names)}) VALUES ({','.join(vals)});")
open(sys.argv[2], "w").write("\n".join(out) + "\n")
# counts / fingerprint query
chk = " UNION ALL ".join(f"SELECT '{t}', COUNT(*) FROM {t}" for t in tables)
open(sys.argv[3], "w").write(chk)
