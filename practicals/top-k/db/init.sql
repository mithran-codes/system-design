-- Schema for the Top-K Postgres path (Hello Interview "YouTube Top K").
-- All timestamps are UTC `timestamp` (without time zone).

-- Written by Flink: one row per (video, minute) with that minute's view count.
-- This is the batched write from deep dive 2 (one row per video per minute
-- instead of one write per view) and the source of truth for verification.
CREATE TABLE video_views_minute (
    video_id TEXT      NOT NULL,
    minute   TIMESTAMP NOT NULL,
    views    BIGINT    NOT NULL,
    PRIMARY KEY (video_id, minute)
);

-- Per-window aggregate tables (deep dive 3, "great" option). Each is indexed
-- on views so the top-K query reads straight off the index.
-- UNLOGGED skips the WAL for faster bulk writes (the article's Postgres
-- tuning). Trade-off: they are truncated after a crash, and can be rebuilt
-- from video_views_minute with rebuild_window_tables() below.
CREATE UNLOGGED TABLE video_views_hour (
    video_id TEXT      NOT NULL,
    bucket   TIMESTAMP NOT NULL,   -- start of the hour
    views    BIGINT    NOT NULL,
    PRIMARY KEY (video_id, bucket)
);
CREATE UNLOGGED TABLE video_views_day   (LIKE video_views_hour INCLUDING ALL);
CREATE UNLOGGED TABLE video_views_month (LIKE video_views_hour INCLUDING ALL);

CREATE UNLOGGED TABLE video_views_all (
    video_id TEXT   PRIMARY KEY,
    views    BIGINT NOT NULL
);

CREATE INDEX ON video_views_hour  (bucket, views DESC);
CREATE INDEX ON video_views_day   (bucket, views DESC);
CREATE INDEX ON video_views_month (bucket, views DESC);
CREATE INDEX ON video_views_all   (views DESC);

-- Fan each minute row out into every window table.
--
-- Flink's JDBC sink upserts (INSERT ... ON CONFLICT DO UPDATE). On replay
-- after a failure it re-writes minute rows it already wrote. Applying the
-- *delta* (NEW - OLD) rather than NEW.views makes that idempotent: a replayed
-- row has delta 0, so nothing is double counted and counts stay exact.
CREATE FUNCTION apply_minute_delta() RETURNS trigger AS $$
DECLARE
    d BIGINT := NEW.views - CASE WHEN TG_OP = 'UPDATE' THEN OLD.views ELSE 0 END;
BEGIN
    IF d = 0 THEN
        RETURN NULL;
    END IF;

    INSERT INTO video_views_hour VALUES (NEW.video_id, date_trunc('hour', NEW.minute), d)
        ON CONFLICT (video_id, bucket) DO UPDATE SET views = video_views_hour.views + EXCLUDED.views;
    INSERT INTO video_views_day VALUES (NEW.video_id, date_trunc('day', NEW.minute), d)
        ON CONFLICT (video_id, bucket) DO UPDATE SET views = video_views_day.views + EXCLUDED.views;
    INSERT INTO video_views_month VALUES (NEW.video_id, date_trunc('month', NEW.minute), d)
        ON CONFLICT (video_id, bucket) DO UPDATE SET views = video_views_month.views + EXCLUDED.views;
    INSERT INTO video_views_all VALUES (NEW.video_id, d)
        ON CONFLICT (video_id) DO UPDATE SET views = video_views_all.views + EXCLUDED.views;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER video_views_minute_fanout
    AFTER INSERT OR UPDATE ON video_views_minute
    FOR EACH ROW EXECUTE FUNCTION apply_minute_delta();

-- Recovery helper: rebuild all window tables from the minute rows.
CREATE FUNCTION rebuild_window_tables() RETURNS void AS $$
BEGIN
    TRUNCATE video_views_hour, video_views_day, video_views_month, video_views_all;
    INSERT INTO video_views_hour  SELECT video_id, date_trunc('hour',  minute), SUM(views) FROM video_views_minute GROUP BY 1, 2;
    INSERT INTO video_views_day   SELECT video_id, date_trunc('day',   minute), SUM(views) FROM video_views_minute GROUP BY 1, 2;
    INSERT INTO video_views_month SELECT video_id, date_trunc('month', minute), SUM(views) FROM video_views_minute GROUP BY 1, 2;
    INSERT INTO video_views_all   SELECT video_id, SUM(views) FROM video_views_minute GROUP BY 1;
END;
$$ LANGUAGE plpgsql;
