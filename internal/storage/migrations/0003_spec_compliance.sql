-- Спецификация, раздел 20: критическая авария не снимается сама, когда причина исчезла.
-- cleared_at — теплица сообщила, что причины больше нет; closed_at — авария закрыта
-- (для критических — только после подтверждения пользователем).
ALTER TABLE alarms ADD COLUMN cleared_at INTEGER;

-- Спецификация, разделы 1, 17, 21, 27: преподаватель задаёт допустимые пределы для команд студента.
CREATE TABLE channel_limits (
    device_uid TEXT NOT NULL REFERENCES devices(uid) ON DELETE CASCADE,
    channel    TEXT NOT NULL,
    min_value  INTEGER NOT NULL,
    max_value  INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    updated_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
    PRIMARY KEY (device_uid, channel)
);

-- Спецификация, раздел 18: срок хранения телеметрии меняет администратор.
CREATE TABLE settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE INDEX alarms_device_opened ON alarms(device_uid, opened_at);
CREATE INDEX commands_device_created ON commands(device_uid, created_at);
