-- Optional prep before booting stock Ether v0.3.33 on a fork 0.3.30 ether.db.
-- Idempotent. Run on a COPY with Ether stopped.
-- The fork registered libraries/17 (table plugin_managed_libraries); upstream
-- v0.3.33 stops at libraries/16. Left alone, a future upstream libraries/17
-- would look applied already and be skipped silently. Forget the fork's
-- version row so upstream's numbering is free. The table itself stays; stock
-- Ether ignores it.
DELETE FROM schema_migrations WHERE component = 'libraries' AND version = 17;
