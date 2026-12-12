-- Installed transactionally only in the opt-in test instance. Preserve changes
-- from writers outside v1, including the archive engine and legacy Web flags.
CREATE TABLE IF NOT EXISTS client_events(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, account TEXT NOT NULL, kind TEXT NOT NULL,
 object TEXT NOT NULL, version INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS client_feed ON client_events(account,seq);
CREATE INDEX IF NOT EXISTS client_versions ON client_events(account,object,version);
CREATE TRIGGER IF NOT EXISTS client_insert AFTER INSERT ON messages BEGIN
 INSERT INTO client_events(account,kind,object,version)
 VALUES(NEW.account_id,'message.upsert',NEW.id,
 (SELECT coalesce(max(version),0)+1 FROM client_events WHERE account=NEW.account_id AND object=NEW.id));
END;
CREATE TRIGGER IF NOT EXISTS client_update AFTER UPDATE ON messages BEGIN
 INSERT INTO client_events(account,kind,object,version)
 SELECT OLD.account_id,'message.remove',OLD.id,coalesce(max(version),1)+1
 FROM client_events WHERE account=OLD.account_id AND object=OLD.id HAVING OLD.account_id<>NEW.account_id;
 INSERT INTO client_events(account,kind,object,version)
 VALUES(NEW.account_id,'message.upsert',NEW.id,
 (SELECT coalesce(max(version),1)+1 FROM client_events WHERE account=NEW.account_id AND object=NEW.id));
END;
CREATE TRIGGER IF NOT EXISTS client_delete AFTER DELETE ON messages BEGIN
 INSERT INTO client_events(account,kind,object,version)
 SELECT OLD.account_id,'message.remove',OLD.id,coalesce(max(version),1)+1
 FROM client_events WHERE account=OLD.account_id AND object=OLD.id;
END;
CREATE TABLE IF NOT EXISTS client_replay(
 device TEXT, account TEXT, op TEXT, key TEXT, hash TEXT, status INTEGER, result BLOB, expires INTEGER,
 PRIMARY KEY(device,account,op,key));
CREATE TABLE IF NOT EXISTS client_drafts(
 id TEXT PRIMARY KEY, account TEXT REFERENCES accounts(id) ON DELETE CASCADE, data BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS client_files(
 id TEXT PRIMARY KEY,draft TEXT REFERENCES client_drafts(id) ON DELETE CASCADE,data BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS client_sends(
 id TEXT PRIMARY KEY,account TEXT,draft TEXT REFERENCES client_drafts(id) ON DELETE CASCADE,
 version INTEGER,state TEXT, UNIQUE(account,draft,version));
CREATE TABLE IF NOT EXISTS client_folders(
 id TEXT PRIMARY KEY,account TEXT REFERENCES accounts(id) ON DELETE CASCADE,name TEXT,parent TEXT,version INTEGER);
CREATE TABLE IF NOT EXISTS client_members(
 message TEXT REFERENCES messages(id) ON DELETE CASCADE,folder TEXT REFERENCES client_folders(id) ON DELETE CASCADE,
 PRIMARY KEY(message,folder));
-- Interrupted simulations must remain locked and must never be retried.
UPDATE client_sends SET state='unknown' WHERE state IN ('queued','sending');
