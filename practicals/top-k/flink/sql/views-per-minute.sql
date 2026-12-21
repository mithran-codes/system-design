-- Flink job: count views per video per minute and upsert into Postgres.
-- This is the batching step from the article's deep dive 2: Postgres gets one
-- row per (video, minute) instead of one write per view.
SET 'pipeline.name' = 'views-per-minute';
-- Checkpoints commit Kafka offsets and flush the JDBC sink. After a failure
-- the job rewinds to the last checkpoint and replays from Kafka.
SET 'execution.checkpointing.interval' = '10s';
-- Don't let an idle Kafka partition hold back the watermark forever.
SET 'table.exec.source.idle-timeout' = '10s';

CREATE TABLE view_events (
    videoId STRING,
    ts      TIMESTAMP(3),
    -- 30s allowed out-of-orderness, as in the article (under the 1-minute SLA).
    WATERMARK FOR ts AS ts - INTERVAL '30' SECOND
) WITH (
    'connector' = 'kafka',
    'topic' = 'view-events',
    'properties.bootstrap.servers' = 'kafka:9092',
    'properties.group.id' = 'topk-flink',
    'scan.startup.mode' = 'group-offsets',
    'properties.auto.offset.reset' = 'earliest',
    'format' = 'json',
    'json.timestamp-format.standard' = 'ISO-8601',
    'json.ignore-parse-errors' = 'true'
);

CREATE TABLE video_views_minute (
    video_id STRING,
    `minute` TIMESTAMP(3),
    `views`  BIGINT,   -- MINUTE and VIEWS are reserved words in Flink SQL
    PRIMARY KEY (video_id, `minute`) NOT ENFORCED  -- => INSERT ... ON CONFLICT upsert
) WITH (
    'connector' = 'jdbc',
    'url' = 'jdbc:postgresql://postgres:5432/topk',
    'table-name' = 'video_views_minute',
    'username' = 'topk',
    'password' = 'topk',
    'sink.buffer-flush.max-rows' = '5000',
    'sink.buffer-flush.interval' = '2s'
);

INSERT INTO video_views_minute
SELECT videoId, window_start, COUNT(*)
FROM TABLE(TUMBLE(TABLE view_events, DESCRIPTOR(ts), INTERVAL '1' MINUTE))
GROUP BY videoId, window_start, window_end;
