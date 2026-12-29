-- Connect v2: slim itemsVersion split, stable entry IDs, play_instance_id cursor,
-- activation_kind ('play' | 'transfer'), monotonic per-user live_revision, and
-- per-user play_instance_id deduplication.
ALTER TABLE queues ADD COLUMN items_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE queues ADD COLUMN entry_ids TEXT;
ALTER TABLE queues ADD COLUMN play_instance_id TEXT;
ALTER TABLE queues ADD COLUMN activation_kind TEXT;
ALTER TABLE live_state ADD COLUMN live_revision INTEGER NOT NULL DEFAULT 1;

UPDATE queues
SET play_instance_id = 'pi_' || id || '_' || current_index
WHERE play_instance_id IS NULL AND items != '[]';

UPDATE plays
SET play_id = play_id || '#m44_' || rowid
WHERE rowid NOT IN (SELECT min(rowid) FROM plays GROUP BY user_id, play_id);
CREATE UNIQUE INDEX plays_user_instance ON plays(user_id, play_id);
