-- Offline only. Run against a restored v6 copy before enabling ClientV1.
-- A rollback to an old DB also rolls back the history of revocations.
PRAGMA foreign_keys = ON;
BEGIN IMMEDIATE;
DELETE FROM client_grants;
SELECT (SELECT count(*) FROM client_grants),
       (SELECT count(*) FROM client_used_refresh),
       (SELECT count(*) FROM client_cursors);
COMMIT;
