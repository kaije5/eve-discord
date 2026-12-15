# Backup and restore

Authoritative source for SQLite backup and restore procedures and recovery verification.

Status: planned, filled in Phase 7.

## WAL note (Phase 2)
The database runs in WAL mode, so a consistent copy needs the `-wal` and `-shm` files or an online backup (`sqlite3 .backup`, or `VACUUM INTO`). Copying only `companion.db` while the app runs can lose recent commits. The tested procedure arrives in Phase 7.
