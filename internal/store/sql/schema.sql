-- Applied on every start; every statement is idempotent. The geo_ prefix keeps
-- these tables apart from the remnanode-exporter ones in the same database.

-- One row per report: who the node is to the outside world.
CREATE TABLE IF NOT EXISTS {db}.geo_reports
(
    ts              DateTime64(3, 'UTC') CODEC(Delta, ZSTD(1)),
    node            LowCardinality(String),
    report_id       String CODEC(ZSTD(1)),
    agent_version   LowCardinality(String),
    geocheck        LowCardinality(String),
    duration_ms     UInt32,
    ipv4            String CODEC(ZSTD(1)),
    ipv6            String CODEC(ZSTD(1)),
    asn             UInt32,
    as_name         LowCardinality(String),
    org             LowCardinality(String),
    expected        LowCardinality(String),
    country         LowCardinality(String),
    country_percent Float32,
    rep_type        LowCardinality(String),
    rep_risk        UInt8,
    rep_flags       Array(LowCardinality(String)),
    alerts          Array(LowCardinality(String)),
    path_score      UInt8,
    floor_ms        Float32
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY (node, ts)
TTL toDateTime(ts) + INTERVAL 180 DAY;

-- Every measured value of every report.
CREATE TABLE IF NOT EXISTS {db}.geo_checks
(
    ts       DateTime64(3, 'UTC') CODEC(Delta, ZSTD(1)),
    node     LowCardinality(String),
    category LowCardinality(String),
    check_id LowCardinality(String),
    name     LowCardinality(String),
    kind     LowCardinality(String),
    family   LowCardinality(String),
    value    LowCardinality(String),
    detail   String CODEC(ZSTD(1)),
    error    String CODEC(ZSTD(1)),
    rtt_ms   Float32
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(ts)
ORDER BY (category, check_id, node, family, ts)
TTL toDateTime(ts) + INTERVAL 90 DAY;

-- The confirmed value of every check; also what the hub resumes from.
CREATE TABLE IF NOT EXISTS {db}.geo_state
(
    node          LowCardinality(String),
    category      LowCardinality(String),
    check_id      LowCardinality(String),
    kind          LowCardinality(String),
    family        LowCardinality(String),
    name          LowCardinality(String),
    value         String,
    detail        String,
    error         String,
    mismatch      UInt8,
    since         DateTime64(3, 'UTC'),
    last_seen     DateTime64(3, 'UTC'),
    pending       String,
    pending_count UInt8
)
ENGINE = ReplacingMergeTree(last_seen)
ORDER BY (node, category, check_id, kind, family)
TTL toDateTime(last_seen) + INTERVAL 30 DAY;

-- Confirmed changes. Small, so it is kept for good.
CREATE TABLE IF NOT EXISTS {db}.geo_changes
(
    ts        DateTime64(3, 'UTC') CODEC(Delta, ZSTD(1)),
    node      LowCardinality(String),
    category  LowCardinality(String),
    check_id  LowCardinality(String),
    name      LowCardinality(String),
    kind      LowCardinality(String),
    family    LowCardinality(String),
    old_value String,
    new_value String,
    detail    String,
    mismatch  UInt8
)
ENGINE = MergeTree
ORDER BY (ts, node);

-- What the dashboard calls "now": checks seen in the last two days, so a
-- removed node disappears by itself.
CREATE OR REPLACE VIEW {db}.v_geo_current AS
SELECT *
FROM {db}.geo_state FINAL
WHERE last_seen > now() - INTERVAL 2 DAY;

CREATE OR REPLACE VIEW {db}.v_geo_nodes AS
SELECT *
FROM {db}.geo_reports
WHERE ts > now() - INTERVAL 2 DAY
ORDER BY ts DESC
LIMIT 1 BY node
