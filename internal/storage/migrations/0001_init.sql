CREATE TABLE devices (
    uid              TEXT PRIMARY KEY,
    name             TEXT NOT NULL,
    token_hash       TEXT NOT NULL UNIQUE,
    sw_version       TEXT NOT NULL DEFAULT '',
    fw_version       TEXT NOT NULL DEFAULT '',
    protocol_version INTEGER NOT NULL DEFAULT 0,
    status           TEXT NOT NULL DEFAULT 'OFFLINE',
    last_seen_ms     INTEGER NOT NULL DEFAULT 0,
    last_seq         INTEGER NOT NULL DEFAULT 0,
    mode             TEXT NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL
);

CREATE TABLE users (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    login         TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    role          TEXT NOT NULL,
    full_name     TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL
);

-- одна теплица — один студент
CREATE TABLE assignments (
    device_uid TEXT PRIMARY KEY REFERENCES devices(uid) ON DELETE CASCADE,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE
);
CREATE INDEX assignments_user ON assignments(user_id);

-- одна строка на один кадр телеметрии; значения физические, NULL — нет достоверного значения
CREATE TABLE telemetry (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    device_uid    TEXT NOT NULL REFERENCES devices(uid) ON DELETE CASCADE,
    ts            INTEGER NOT NULL,
    seq           INTEGER NOT NULL,
    temp_in       REAL,
    rh_in         REAL,
    temp_out      REAL,
    rh_out        REAL,
    co2           REAL,
    o2            REAL,
    air_quality   REAL,
    ppfd          REAL,
    r_fr          REAL,
    soil_moisture REAL,
    soil_temp     REAL,
    soil_ph       REAL,
    soil_ec       REAL,
    water_level   REAL,
    leak          REAL,
    door_open     REAL,
    v_main        REAL,
    quality_json  TEXT NOT NULL DEFAULT '{}',
    UNIQUE (device_uid, seq)
);
CREATE INDEX telemetry_device_ts ON telemetry(device_uid, ts);

CREATE TABLE channel_state (
    device_uid TEXT NOT NULL REFERENCES devices(uid) ON DELETE CASCADE,
    channel    TEXT NOT NULL,
    requested  INTEGER NOT NULL DEFAULT 0,
    confirmed  INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (device_uid, channel)
);

CREATE TABLE events (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    device_uid TEXT NOT NULL REFERENCES devices(uid) ON DELETE CASCADE,
    ts         INTEGER NOT NULL,
    seq        INTEGER NOT NULL,
    kind       TEXT NOT NULL,
    data_json  TEXT NOT NULL DEFAULT '{}',
    UNIQUE (device_uid, seq)
);
CREATE INDEX events_device_ts ON events(device_uid, ts);

CREATE TABLE commands (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    device_uid      TEXT NOT NULL REFERENCES devices(uid) ON DELETE CASCADE,
    user_id         INTEGER REFERENCES users(id) ON DELETE SET NULL,
    channel         TEXT NOT NULL DEFAULT '',
    mode            TEXT NOT NULL DEFAULT '',
    value           INTEGER NOT NULL DEFAULT 0,
    status          TEXT NOT NULL,
    reason          TEXT NOT NULL DEFAULT '',
    confirmed_value INTEGER,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX commands_device ON commands(device_uid, id);
CREATE INDEX commands_status ON commands(status);

CREATE TABLE alarms (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    device_uid TEXT NOT NULL REFERENCES devices(uid) ON DELETE CASCADE,
    code       TEXT NOT NULL,
    severity   TEXT NOT NULL,
    message    TEXT NOT NULL DEFAULT '',
    opened_at  INTEGER NOT NULL,
    acked_at   INTEGER,
    acked_by   INTEGER REFERENCES users(id) ON DELETE SET NULL,
    closed_at  INTEGER
);
CREATE INDEX alarms_device ON alarms(device_uid, closed_at);

CREATE TABLE audit (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    ts           INTEGER NOT NULL,
    user_id      INTEGER,
    action       TEXT NOT NULL,
    details_json TEXT NOT NULL DEFAULT '{}'
);
