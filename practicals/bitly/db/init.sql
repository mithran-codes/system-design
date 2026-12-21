-- Source of truth: short code -> long URL.
-- The primary key is a B-tree, so a lookup is O(log n), and it also enforces uniqueness,
-- the final safety net behind both code strategies.
-- COLLATE "C" gives byte-wise, case-sensitive comparison: "abc" and "ABC" are different codes.
CREATE TABLE IF NOT EXISTS urls (
    short_code  text COLLATE "C" PRIMARY KEY,
    long_url    text        NOT NULL,
    is_custom   boolean     NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz
);

-- For a cleanup job (out of scope here) to find expired rows without a full scan.
CREATE INDEX IF NOT EXISTS urls_expires_at_idx ON urls (expires_at) WHERE expires_at IS NOT NULL;
