-- Sign-in sessions for the login page (DESIGN section 15, decision D86).
--
-- The browser holds a random token; only its SHA-256 is kept here, so a
-- copy of the database signs no one in. Signing out deletes the row.
CREATE TABLE sessions (
    token_hash BLOB    PRIMARY KEY,
    created_at INTEGER NOT NULL,   -- Unix time, milliseconds, UTC
    expires_at INTEGER NOT NULL    -- moved forward with use (D87)
) STRICT, WITHOUT ROWID;

-- A slow, salted fingerprint of the username and password the sessions were
-- made under (PBKDF2-SHA256). When the login changes, every session ends.
-- One row at most; never the password itself.
CREATE TABLE login (
    id          INTEGER PRIMARY KEY CHECK (id = 1),
    salt        BLOB    NOT NULL,
    fingerprint BLOB    NOT NULL
) STRICT;
