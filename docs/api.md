# REST и WebSocket для фронтенда

Базовый адрес — адрес сервера, например `http://localhost:8080`.

- Все ответы — JSON. Ошибка: `{ "error": "текст" }` с соответствующим HTTP-кодом.
- Все времена — Unix миллисекунды, UTC.
- Авторизация: заголовок `Authorization: Bearer <jwt>` (кроме `/api/auth/login` и `/api/health`).
- Коды: `400` — некорректный запрос, `401` — нет, неверный, просроченный или отозванный токен,
  `403` — нет прав или чужая теплица, `404` — не найдено, `409` — конфликт,
  `429` — слишком часто (заголовок `Retry-After` — через сколько секунд повторить).
- CORS: origin фронтенда нужно указать в `CORS_ORIGINS` сервера.
- Токен отзывается при смене пароля или роли пользователя: все запросы с ним получают `401`,
  открытое `/ws/live` закрывается. Клиент должен в этом случае отправить пользователя на вход.

## Ограничения частоты

| Что | Ограничение |
|---|---|
| Неудачный вход: адрес + логин | 5 попыток, затем 1 в минуту |
| Неудачный вход: адрес | 30 попыток, затем 10 в минуту |
| Команды теплицам: пользователь | 5 в секунду, всплеск до 20 |

Пока лимит неудачных входов исчерпан, отклоняется и правильный пароль (`429`).

## Роли

| Роль | Что может |
|---|---|
| `STUDENT` | видит только назначенную теплицу, отправляет ей команды |
| `TEACHER` | видит все теплицы, отправляет команды, назначает студентов, подтверждает аварии |
| `ENGINEER` | всё, что `TEACHER`, плюс устройства, пользователи, журнал действий |

Запрос студента к чужой теплице → `403`.

## Сводка маршрутов

| Метод | Путь | Роль |
|---|---|---|
| GET | `/api/health` | без авторизации |
| POST | `/api/auth/login` | все |
| GET | `/api/auth/me` | все |
| GET | `/api/meta` | все |
| GET | `/api/greenhouses` | все (STUDENT — только свои) |
| GET | `/api/greenhouses/{uid}` | доступ к теплице |
| GET | `/api/greenhouses/{uid}/telemetry` | доступ к теплице |
| GET | `/api/greenhouses/{uid}/events` | доступ к теплице |
| GET | `/api/greenhouses/{uid}/dli` | доступ к теплице |
| GET | `/api/greenhouses/{uid}/journal` | доступ к теплице |
| GET | `/api/greenhouses/{uid}/limits` | доступ к теплице |
| PUT | `/api/greenhouses/{uid}/limits` | TEACHER, ENGINEER |
| GET | `/api/greenhouses/{uid}/commands` | доступ к теплице |
| POST | `/api/greenhouses/{uid}/commands` | доступ к теплице |
| GET | `/api/greenhouses/{uid}/export` | доступ к теплице |
| PUT | `/api/greenhouses/{uid}/assignment` | TEACHER, ENGINEER |
| GET | `/api/alarms` | все (STUDENT — только свои) |
| POST | `/api/alarms/{id}/ack` | TEACHER, ENGINEER |
| POST | `/api/devices` | ENGINEER |
| PATCH | `/api/devices/{uid}` | ENGINEER |
| POST | `/api/devices/{uid}/token` | ENGINEER |
| GET, POST | `/api/users` | ENGINEER |
| PATCH, DELETE | `/api/users/{id}` | ENGINEER |
| GET | `/api/audit` | ENGINEER |
| GET, PATCH | `/api/settings` | ENGINEER |
| WS | `/ws/live?token=<jwt>` | все |

## Вход

### POST /api/auth/login

```json
{ "login": "admin", "password": "…" }
```

```json
{ "token": "eyJ…", "expires_at": 1731486400000,
  "user": { "id": 1, "login": "admin", "role": "ENGINEER", "full_name": "Администратор", "created_at": 1731400000000 } }
```

Неверный логин или пароль → `401`.

### GET /api/auth/me

```json
{ "user": { "id": 3, "login": "student", "role": "STUDENT", "full_name": "…", "created_at": 0 },
  "assigned_greenhouses": ["GH-01"] }
```

### GET /api/meta

Справочник: поля телеметрии (`name`, `title`, `unit`, `type`: `number` | `bool`, `min`, `max` — правдоподобный
диапазон), производные величины (`derived`: VPD), каналы (`id`, `title`, `min`, `max`), режимы, коды аварий,
значения quality. Удобно для построения таблиц и ползунков без констант во фронтенде.

## Теплицы

### GET /api/greenhouses

Список теплиц, доступных пользователю.

```json
[
  {
    "uid": "GH-01", "name": "Теплица 1",
    "status": "ONLINE", "mode": "AUTO", "last_seen": 1731400000000, "last_seq": 5120,
    "sw_version": "sim-0.1.0", "fw_version": "sim-fw-0.1.0", "protocol_version": 1, "created_at": 1731300000000,
    "active_alarms": [
      { "id": 7, "device_uid": "GH-01", "code": "LEAK", "severity": "CRITICAL", "message": "…",
        "opened_at": 1731399990000, "acked_at": null, "acked_by": null, "closed_at": null }
    ],
    "latest": {
      "ts": 1731400000000, "seq": 5120,
      "values": {
        "temp_in": { "value": 23.45, "quality": "VALID" },
        "co2":     { "value": null,  "quality": "SENSOR_ERROR" },
        "leak":    { "value": true,  "quality": "VALID" }
      }
    },
    "student": { "id": 3, "login": "student", "full_name": "…" }
  }
]
```

- Значения уже **физические** (°C, %, ppm, В…), единицы — в `/api/meta`.
- `value` и `quality` всегда раздельно. При `quality` ≠ `VALID` значение `null`: показывать его числом нельзя.
- `latest` — `null`, если телеметрии ещё не было; `student` — `null`, если теплица никому не назначена.
- У офлайн-теплицы `latest` — последние полученные данные; их возраст виден по `latest.ts`.
- `latest.derived.vpd` — VPD, кПа, вычисляется сервером из `temp_in` и `rh_in`; достоверен, только если
  достоверны оба измерения.
- `latest_stale: true` — теплица не на связи: `latest` — последние полученные значения, они устарели, даже если
  у каждого `quality: VALID`. Показывать их как текущие нельзя (спецификация, разделы 9.1, 17).
- `channels_stale: true` — теплица не на связи: состояние каналов последнее известное, а не текущее
  (так требует спецификация: недоступный модуль не показывается как выполняющий команду).

### GET /api/greenhouses/{uid}

То же, плюс состояние каналов:

```json
"channels": {
  "LIGHT_W":  { "requested": 500, "confirmed": 430, "updated_at": 1731400000000 },
  "PUMP_IRR": { "requested": 0,   "confirmed": 0,   "updated_at": 1731400000000 }
}
```

`requested` — что попросили, `confirmed` — что теплица подтвердила. Показывать раздельно.

### GET /api/greenhouses/{uid}/telemetry

Параметры: `from`, `to` (мс; по умолчанию последний час), `fields` (через запятую; по умолчанию все),
`step` (мс, прореживание).

```json
{ "device_uid": "GH-01", "from": 1731396400000, "to": 1731400000000, "step": 0,
  "fields": [ { "name": "temp_in", "title": "Температура внутри", "unit": "°C" } ],
  "count": 2,
  "points": [
    { "ts": 1731396402000, "seq": 3301, "values": { "temp_in": { "value": 23.4, "quality": "VALID" } } },
    { "ts": 1731396404000, "seq": 3302, "values": { "temp_in": { "value": 23.5, "quality": "VALID" } } }
  ] }
```

- Прореживание: из каждого интервала `step` берётся один настоящий кадр. Значения не усредняются, quality сохраняется.
- Если `step` не задан, а кадров за период больше 5000, шаг выбирается автоматически (около 2000 точек);
  применённый шаг возвращается в `step`.
- Пропуски (теплица была офлайн и не дослала данные) остаются пропусками, сервер их не заполняет.
- В ответе не больше 5000 точек; `truncated: true` — показано только начало периода, увеличьте `step`
  или сузьте период.
- `from` ≥ 0 и `from` ≤ `to`, иначе `400`.

### GET /api/greenhouses/{uid}/dli

Суточный интеграл света (DLI) по валидному PPFD за период. Параметры `from`, `to` (по умолчанию последние сутки).

```json
{ "device_uid": "GH-01", "from": 1731313600000, "to": 1731400000000,
  "dli_mol_m2": 14.2, "covered_ms": 82080000, "coverage": 0.95, "complete": true }
```

- Интеграл считается методом трапеций по соседним валидным кадрам. Промежуток длиннее 60 с между кадрами
  и кадры с quality ≠ `VALID` — пропуск: он **не** заполняется последним значением.
- `dli_mol_m2` — интеграл по покрытой части периода; `coverage` — доля периода с данными;
  `complete` — покрыто не меньше 95 %. Неполный интеграл интерфейс должен показывать как неполный.

### GET /api/greenhouses/{uid}/events

Параметры: `from`, `to`, `limit` (по умолчанию 200, максимум 1000). Новые первыми.

```json
[ { "id": 91, "device_uid": "GH-01", "ts": 1731400000000, "seq": 5119, "kind": "pump_start", "data": { "reason": "auto" } } ]
```

### GET /api/greenhouses/{uid}/export

Параметры: `from`, `to` (по умолчанию последние сутки), `fields`, `format` = `csv` (по умолчанию) или `json`.
Ответ — файл (`Content-Disposition: attachment`).

- CSV: колонки `ts_ms`, `time_utc`, затем для каждого поля `<поле>` и `<поле>_quality`.
  При quality ≠ `VALID` ячейка значения пустая.
- JSON: `{ "device", "from", "to", "exported_at", "fields", "rows": [ { "ts", "seq", "values" } ] }`.

### PUT /api/greenhouses/{uid}/assignment

```json
{ "user_id": 3 }
```

Назначает теплицу студенту (у теплицы один студент; пользователь должен иметь роль `STUDENT`).
`{ "user_id": null }` снимает назначение.

### GET /api/greenhouses/{uid}/journal

Общий журнал теплицы на одной шкале времени, новые первыми: события теплицы (полив, дверь, смена режима),
команды пользователей и все этапы аварий. По нему восстанавливается причина изменения — например, что падение
влажности началось после открытия двери (спецификация, раздел 18). Параметры: `from`, `to` (по умолчанию
последние сутки), `limit` (по умолчанию 200, максимум 1000).

```json
[ { "ts": 1731400100000, "type": "alarm_cleared", "data": { "id": 7, "code": "LEAK", … } },
  { "ts": 1731400050000, "type": "command", "data": { "id": 42, "channel": "PUMP_IRR", "status": "REJECTED", … } },
  { "ts": 1731400000000, "type": "event", "data": { "kind": "door_open", … } } ]
```

`type`: `event`, `command`, `alarm_opened`, `alarm_cleared`, `alarm_acked`, `alarm_closed`.

### GET /api/greenhouses/{uid}/limits, PUT /api/greenhouses/{uid}/limits

Пределы команд студента, которые задаёт преподаватель (спецификация, разделы 1, 17, 21, 27).

```json
{ "LIGHT_W": { "min": 0, "max": 600, "custom": true },
  "PUMP_IRR": { "min": 0, "max": 1, "custom": false }, … }
```

- `GET` — всем с доступом к теплице (интерфейс студента ограничивает ползунки). `custom: false` — предел не задан,
  действует полный диапазон канала.
- `PUT` — TEACHER, ENGINEER. Тело: `{ "LIGHT_W": { "min": 0, "max": 600 }, "PUMP_IRR": null }`; `null` снимает
  предел, не упомянутые каналы не меняются. Нужно `min_канала ≤ min ≤ max ≤ max_канала`.
- Пределы действуют только на команды студентов. Изменение пишется в аудит со старым и новым значением.
- Это учебные границы; аппаратные safety-лимиты (максимум PWM, время насоса) проверяет сама теплица.

## Команды

### POST /api/greenhouses/{uid}/commands

Команда каналу или смена режима:

```json
{ "channel": "LIGHT_W", "value": 500 }
```
```json
{ "mode": "MANUAL" }
```

Ответ `202`:

```json
{ "id": 42, "device_uid": "GH-01", "user_id": 3, "channel": "LIGHT_W", "value": 500,
  "status": "SENT", "confirmed_value": null, "created_at": 1731400000000, "updated_at": 1731400000000 }
```

| status | Смысл |
|---|---|
| `SENT` | отправлена теплице, ответа ещё нет |
| `APPLIED` | теплица применила (`confirmed_value` — принятое значение) |
| `REJECTED` | теплица отклонила, причина в `reason` |
| `TIMEOUT` | теплица не ответила за 10 с |
| `PENDING_OFFLINE` | теплица была офлайн, команда **не отправлена** |
| `EXPIRED` | теплица вернулась, устаревшая команда не доставлена |

- `202` означает только «сервер принял». Итог приходит по `/ws/live` (`command_update`) или в списке команд.
- `PENDING_OFFLINE` и `EXPIRED` нельзя показывать как выполненное действие.
- Сервер проверяет диапазоны (`400`): свет и вентилятор 0…1000, насос 0 или 1. Режим `ALARM` задать нельзя.
- Режимы по ролям (`403` при нарушении): `STUDENT` — `IDLE`, `MANUAL`, `AUTO`; `TEACHER` — плюс `EXPERIMENT`;
  `ENGINEER` — плюс `SERVICE` (калибровка и тест оборудования).
- Команда офлайн-теплице не меняет `requested` канала: недоставленное намерение не выглядит как состояние.
- После переподключения теплицы команды не отправляются, пока она не сообщит текущее состояние (`state`):
  до этого команда получает `PENDING_OFFLINE`, а после — `EXPIRED` (спецификация, раздел 16).
- Студенту действуют пределы преподавателя (`/limits`): команда вне них — `403` с объяснением.
- Окончательное решение за теплицей. Симулятор, как будущая теплица, принимает ручные команды только в `MANUAL`
  (и `SERVICE`), а насос отклоняет при протечке и низком уровне воды.

### GET /api/greenhouses/{uid}/commands

Параметр `limit` (по умолчанию 100). Новые первыми, формат как выше.

## Аварии

### GET /api/alarms

Параметр `active=true` — только незакрытые. Новые первыми.

```json
{ "id": 7, "device_uid": "GH-01", "code": "LEAK", "severity": "CRITICAL", "message": "…",
  "opened_at": 1731399990000, "cleared_at": 1731400100000, "acked_at": null, "acked_by": null,
  "closed_at": null, "requires_ack": true }
```

Жизненный цикл (спецификация, раздел 20):

| Этап | Поле | Кто |
|---|---|---|
| авария возникла | `opened_at` | теплица (`active: true`) или сервер (`DEVICE_OFFLINE`) |
| причина устранена | `cleared_at` | теплица (`active: false`) или сервер (теплица снова на связи) |
| подтверждена | `acked_at`, `acked_by` | TEACHER или ENGINEER |
| закрыта | `closed_at` | сервер, когда условия выполнены |

- `requires_ack: true` (любая `CRITICAL` и протечка `LEAK`) — авария закрывается только когда причина устранена
  **и** пользователь подтвердил, в любом порядке. После перезапуска сервера или теплицы она остаётся открытой.
- `requires_ack: false` (предупреждения, в том числе `DEVICE_OFFLINE`) — закрывается, как только причина устранена;
  факт остаётся в истории аварий и в журнале теплицы.
- Если причина вернулась до закрытия, та же авария снова активна (`cleared_at` сбрасывается).

### POST /api/alarms/{id}/ack

Без тела. Возвращает аварию с заполненными `acked_at`, `acked_by`; если причина уже устранена — и `closed_at`.
Повторное подтверждение ничего не меняет.

## Устройства (ENGINEER)

### POST /api/devices

```json
{ "uid": "GH-09", "name": "Теплица 9" }
```

```json
{ "device": { "uid": "GH-09", "name": "Теплица 9", "status": "OFFLINE" }, "device_token": "9f3c…" }
```

`device_token` возвращается **один раз**: сервер хранит только его хэш. `uid` — 1–64 символа: латиница, цифры, `_ . -`.

### PATCH /api/devices/{uid}

`{ "name": "Томаты" }` — переименовать.

### POST /api/devices/{uid}/token

Выдаёт новый токен (тоже один раз). Старый перестаёт действовать сразу, текущее соединение теплицы закрывается.

## Пользователи (ENGINEER)

- `GET /api/users` — список.
- `POST /api/users` — `{ "login", "password", "role", "full_name" }` → `201`. Пароль не короче 6 символов.
- `PATCH /api/users/{id}` — любые из `{ "password", "role", "full_name" }`.
- `DELETE /api/users/{id}` → `204`. Нельзя удалить себя и последнего `ENGINEER` (`409`).

Хэш пароля в ответы не попадает. Удалённый пользователь теряет доступ сразу.

## Журнал действий (ENGINEER)

### GET /api/audit

Параметр `limit` (по умолчанию 200). Новые первыми.

```json
[ { "id": 12, "ts": 1731400000000, "user_id": 2, "login": "teacher", "action": "alarm.ack",
    "details": { "id": 7, "device_uid": "GH-01", "code": "LEAK" } } ]
```

Действия: `device.register`, `device.rename`, `device.token_rotate`, `user.create`, `user.update`, `user.delete`,
`assignment.set`, `alarm.ack`, `command.create`, `telemetry.export`, `limits.set`, `settings.update`.
Изменения назначений, имён, ролей, пределов и настроек записываются со старым и новым значением (спецификация, раздел 21).

## Настройки (ENGINEER)

### GET /api/settings, PATCH /api/settings

```json
{ "retention_days": 365 }
```

Срок хранения телеметрии, суток (спецификация, раздел 18: «может быть изменён администратором»).
`0` — хранить бессрочно, максимум 3650. Значение сохраняется в БД и важнее переменной `RETENTION_DAYS`;
очистка запускается сразу после изменения. Изменение пишется в аудит.

## Служебное

### GET /api/health

```json
{ "status": "ok", "version": "dev", "time": 1731400000000, "uptime_s": 120 }
```

## Живые данные: /ws/live

`GET /ws/live?token=<jwt>` — WebSocket. Сервер только присылает сообщения; от браузера ничего не ждёт.
Приходят события только по теплицам, доступным пользователю; при смене назначения доступ меняется без переподключения.

```json
{ "type": "telemetry", "device_uid": "GH-01", "ts": 1731400000050, "data": { } }
```

`ts` — время сервера. `data` по типам:

| type | data |
|---|---|
| `hello` | `user`, `all_greenhouses`, `greenhouses` — первое сообщение после подключения |
| `device_status` | `{ "status": "ONLINE" \| "OFFLINE", "last_seen": … }` |
| `telemetry` | `{ "ts", "seq", "values": { "temp_in": { "value", "quality" }, … } }` — физические значения |
| `state` | `{ "ts", "mode", "channels": { "LIGHT_W": { "requested", "confirmed" }, … } }` |
| `alarm` | авария целиком; `closed_at` ≠ `null` — авария закрыта |
| `command_update` | команда целиком с новым `status` |
| `event` | событие журнала теплицы |

Рекомендации клиенту:

- после подключения и после каждого переподключения перечитать `GET /api/greenhouses` — пропущенные сообщения
  сервер не досылает;
- `telemetry` с `ts` меньше уже показанного — досланные после обрыва старые кадры: их не нужно показывать
  как последнее значение;
- код закрытия `1008` — токен истёк или отозван: переподключаться бессмысленно, нужен новый вход;
- переподключаться с нарастающей задержкой;
- если клиент не успевает читать, сервер закрывает соединение.
