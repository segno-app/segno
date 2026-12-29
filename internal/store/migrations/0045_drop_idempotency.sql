-- Connect v2 cleanup: playlist writes are last-write-wins; drop unused idempotency table.
DROP TABLE IF EXISTS idempotency;
