-- Версия токенов пользователя: растёт при смене пароля или роли, старые JWT перестают действовать.
ALTER TABLE users ADD COLUMN token_version INTEGER NOT NULL DEFAULT 0;

-- У теплицы не может быть двух открытых аварий с одним кодом (защита на уровне БД).
CREATE UNIQUE INDEX alarms_open_unique ON alarms(device_uid, code) WHERE closed_at IS NULL;

-- Активные аварии выбираются часто (список теплиц, live).
CREATE INDEX alarms_active ON alarms(closed_at) WHERE closed_at IS NULL;
