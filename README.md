# Центральный сервер «Умные мини-теплицы»

Центральный сервер учебной лаборатории мини-теплиц и симулятор теплиц.

```
[Arduino Mega] —serial— [Raspberry Pi: локальный backend] —WebSocket (исходящее)— [ЦЕНТРАЛЬНЫЙ СЕРВЕР] — браузер
```

Теплицы автономны: сервер собирает данные, показывает их, хранит архив, управляет пользователями
и пересылает команды, но не отвечает за безопасность теплиц. Соединение всегда открывает теплица.

Сейчас в репозитории:

- `cmd/server` — центральный сервер: REST, WebSocket для теплиц и браузеров, SQLite;
- `cmd/simulator` — симулятор N теплиц, подключается по тому же протоколу, что будущий backend на Pi;
- `web/demo` — временная демо-страница (настоящий интерфейс будет отдельным Vue-приложением).

## Демо одной командой

Нужен Go 1.26+ (cgo не нужен) или Docker.

**Windows (PowerShell):**

```bash
powershell -ExecutionPolicy Bypass -File scripts\demo.ps1
```

**Linux / macOS:**

```bash
make demo
```

**Docker:**

```bash
docker compose up --build
```

Затем откройте <http://localhost:8080/demo/>.

| Логин | Пароль | Роль | Что видит |
|---|---|---|---|
| `admin` | `admin12345` | ENGINEER | все 8 теплиц, всё управление |
| `teacher` | `teacher123` | TEACHER | все 8 теплиц, подтверждение аварий |
| `student` | `student123` | STUDENT | только «Теплица 1» |

Это демо-пароли. Для настоящей установки задайте свои `ADMIN_PASSWORD` и `JWT_SECRET`
и не запускайте симулятор с `-provision` (или отключите `SIM_DEMO_USERS`).

### Что показать

1. **Живые данные.** Карточки обновляются без перезагрузки; сутки в симуляторе ускорены (1 минута = 1 час).
2. **Команда на свет.** Откройте теплицу → режим `MANUAL` → подвиньте ползунок света.
   «Запрошено» меняется сразу, «подтверждено» догоняет за пару секунд, PPFD меняется следом.
   В режиме `AUTO` та же команда будет отклонена теплицей — причина видна в списке команд.
3. **Отказы по команде** (HTTP-управление симулятором, только с этой машины):

```bash
curl -X POST http://127.0.0.1:8090/GH-02/leak
```
```bash
curl -X POST http://127.0.0.1:8090/GH-02/leak-clear
```
```bash
curl -X POST "http://127.0.0.1:8090/GH-04/sensor-error?field=rh_in"
```
```bash
curl -X POST http://127.0.0.1:8090/GH-03/offline
```
```bash
curl -X POST http://127.0.0.1:8090/GH-03/online
```

   - протечка → красная авария, режим `ALARM`, команда насосу отклоняется;
   - ошибка датчика → вместо числа серая надпись «ошибка датчика»;
   - обрыв связи → через ~30 с статус `OFFLINE` и авария «Нет связи»; после `online` теплица возвращается,
     авария закрывается, пропущенные данные досылаются без дубликатов.

   Остальные действия: `sensor-ok`, `low-water`, `refill`, `brownout`, `brownout-clear`, `door-open`, `door-close`.
   Состояние симулятора: `GET http://127.0.0.1:8090/`. Небольшие случайные отказы происходят и сами
   (`SIM_FAULT_RATE=0` их выключает).
4. **Роли.** Войдите как `student` — видна одна теплица; запрос к чужой возвращает `403`.

## Запуск по частям

```bash
ADMIN_PASSWORD=admin12345 go run ./cmd/server
```
```bash
SIM_ADMIN_PASSWORD=admin12345 go run ./cmd/simulator -provision
```

Без `-provision` симулятор берёт токены из `SIM_TOKENS_FILE` (JSON `{"GH-01": "токен"}`) или
`SIM_TOKENS` (`GH-01=токен,GH-02=токен`). Токен выдаёт `POST /api/devices`.

## Конфигурация сервера

| Переменная | По умолчанию | Смысл |
|---|---|---|
| `HTTP_ADDR` | `:8080` | адрес HTTP |
| `DB_PATH` | `data/central.db` | файл SQLite |
| `JWT_SECRET` | случайный | секрет подписи токенов пользователей, не короче 32 символов (`openssl rand -hex 32`) |
| `JWT_TTL` | `24h` | срок жизни токена |
| `ADMIN_LOGIN` | `admin` | логин первого ENGINEER (создаётся, если пользователей нет) |
| `ADMIN_PASSWORD` | случайный, печатается в лог | пароль первого ENGINEER |
| `CORS_ORIGINS` | пусто | разрешённые origin через запятую, `*` — любой |
| `DEVICE_OFFLINE_TIMEOUT` | `30s` | тишина от теплицы до статуса OFFLINE |
| `COMMAND_TIMEOUT` | `10s` | ожидание ответа теплицы на команду |
| `RETENTION_DAYS` | `365` | срок хранения телеметрии |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `TLS_CERT_FILE`, `TLS_KEY_FILE` | — | включают HTTPS (и WSS для теплиц); задаются вместе |

При доступе к серверу из-за пределов лаборатории включите HTTPS (`TLS_CERT_FILE`/`TLS_KEY_FILE` или обратный прокси):
токены пользователей и теплиц передаются в каждом запросе.

## Конфигурация симулятора

| Переменная | По умолчанию | Смысл |
|---|---|---|
| `SIM_SERVER_URL` | `http://localhost:8080` | адрес центрального сервера |
| `SIM_COUNT` | `8` | число теплиц |
| `SIM_UID_PREFIX` | `GH-` | uid теплиц: `GH-01`, `GH-02`… |
| `SIM_TIME_SCALE` | `60` | ускорение времени (60: 1 реальная минута = 1 час) |
| `SIM_INTERVAL` | `2s` | период телеметрии |
| `SIM_FAULT_RATE` | `0.001` | вероятность случайного отказа теплицы в секунду, `0` — выключить |
| `SIM_SEED` | случайное | зерно генератора случайных чисел |
| `SIM_PROVISION` | — | `1` — то же, что флаг `-provision` |
| `SIM_ADMIN_LOGIN`, `SIM_ADMIN_PASSWORD` | `admin`, — | учётная запись ENGINEER для `-provision` |
| `SIM_DEMO_USERS` | `1` | создавать демо-пользователей `teacher` и `student` |
| `SIM_TOKENS_FILE`, `SIM_TOKENS` | — | токены теплиц без `-provision` |
| `SIM_CONTROL_ADDR` | `127.0.0.1:8090` | HTTP-управление отказами, `off` — выключить |

## Документация

- [docs/protocol.md](docs/protocol.md) — протокол теплица ↔ сервер (для backend на Pi);
- [docs/api.md](docs/api.md) — REST и WebSocket для фронтенда;
- [docs/spec_compliance.md](docs/spec_compliance.md) — соответствие технической спецификации по разделам;
- [docs/decisions.md](docs/decisions.md) — решения по неясным местам ТЗ и то, что не проверено.

## Структура

```
cmd/server, cmd/simulator   точки входа
pkg/protocol                типы протокола, поля телеметрии, масштабы — переиспользуется на Pi
internal/app                сборка сервера из частей
internal/config             переменные окружения
internal/storage            SQLite (WAL), миграции, репозитории
internal/auth               пароли, JWT, роли, токены устройств
internal/devicehub          подключения теплиц: seq/ack, ONLINE/OFFLINE
internal/livehub            WebSocket для браузеров
internal/telemetry          приём телеметрии, состояния, событий; retention
internal/commands           команды: проверка, отправка, статусы
internal/alarms             аварии: открыть, подтвердить, закрыть
internal/api                REST
internal/simulator          физика теплицы, досылка, регистрация, управление отказами
web/demo                    временная демо-страница
```

## Разработка

```bash
go vet ./...
```
```bash
go test ./...
```

Сборка под Linux (amd64 и arm64): `make build-linux`. CI — `.github/workflows/ci.yml`.
