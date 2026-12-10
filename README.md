<div align="center">

# geocheck-exporter

**В какой стране сервисы видят ваши ноды [Remnawave](https://github.com/remnawave) и когда это меняется**<br>
[geocheck](https://github.com/remnawave/geocheck) на каждой ноде → ClickHouse → дашборд в Grafana и сообщения в Telegram.

<img alt="Дашборд: регион у каждого сервиса, изменения, история, доступность" src="docs/screenshots/geocheck.png">

</div>

## Что умеет

- **Регион у каждого сервиса**: Google, YouTube, Netflix, ChatGPT, Gemini, Steam, TikTok и другие, по всем нодам в одной таблице. Чужая страна подсвечена.
- **Доступность**: пускают ли ноду ChatGPT, Claude, Netflix, NotebookLM, есть ли капча в Google. Регион может быть верным, а сервис всё равно закрыт.
- **Сообщения об изменениях** в Telegram (в том числе в ветку), Discord и на любой webhook. Адресатов может быть сколько угодно.
- **Без ложных тревог**: новое значение должно повториться в двух отчётах подряд, вторую проверку нода делает уже через 10 минут. Сбой проверки изменением не считается.
- **Всё остальное из geocheck**: базы GeoIP, репутация адреса, ASN, маршруты до крупных сетей, API нейросетей, перехват DNS.

Так выглядит сообщение:

```
🌍 fi-hel-1 · 🇫🇮 FI
198.51.100.12 · AS64496 EXAMPLE-AS

Сервисы
⚠️ Google: 🇫🇮 FI → 🇷🇺 RU
⚠️ YouTube: 🇫🇮 FI → 🇷🇺 RU

Доступность
⛔ Claude: доступен → заблокирован (Disallowed ISP)
```

## Как устроено

```
 ноды                              сервер панели
┌──────────────────────┐          ┌───────────────────────────────────┐
│ geocheck-agent       │  :9103   │ geocheck-hub ─► Telegram, Discord,│
│  └ geocheck раз в час├─────────►│      │         webhook            │
└──────────────────────┘          │      ▼                            │
                                  │ ClickHouse из remnanode-exporter ─┼─► Grafana
                                  └───────────────────────────────────┘
```

geocheck описывает адрес, с которого запущен, поэтому агент нужен на каждой ноде. Портов он не открывает, а токен бота хранится только на hub.

## Установка

Нужен работающий [remnanode-exporter](https://github.com/prettyleaf/remnanode-exporter): hub пишет в его ClickHouse, в свои таблицы `geo_*`.

**1. Hub** на сервере панели:

```bash
mkdir -p /opt/geocheck-hub && cd /opt/geocheck-hub
curl -o docker-compose.yml https://raw.githubusercontent.com/prettyleaf/geocheck-exporter/main/deploy/hub/docker-compose.yml
curl -o .env https://raw.githubusercontent.com/prettyleaf/geocheck-exporter/main/deploy/hub/.env.example
nano .env    # HUB_TOKEN, HUB_BIND, CLICKHOUSE_PASSWORD, TELEGRAM_*
docker compose up -d
docker compose run --rm geocheck-hub notify-test    # проверить адресатов
```

`HUB_BIND` — адрес сервера в NetBird или WireGuard. Без VPN оставьте `127.0.0.1` и опубликуйте hub через reverse proxy с HTTPS. С нод должен быть доступен TCP 9103.

**2. Агент** на каждой ноде:

```bash
mkdir -p /opt/geocheck-agent && cd /opt/geocheck-agent
curl -o docker-compose.yml https://raw.githubusercontent.com/prettyleaf/geocheck-exporter/main/deploy/agent/docker-compose.yml
curl -o .env https://raw.githubusercontent.com/prettyleaf/geocheck-exporter/main/deploy/agent/.env.example
nano .env    # HUB_URL, HUB_TOKEN, NODE_NAME
docker compose up -d
docker compose logs -f
```

Первый отчёт приходит сразу. Он становится точкой отсчёта и сообщений не вызывает.

**3. Дашборд**: импортируйте [`dashboards/geocheck.json`](dashboards/geocheck.json) в Grafana. Датасорс тот же, что у дашбордов remnanode-exporter ([как подключить](https://github.com/prettyleaf/remnanode-exporter/blob/main/docs/grafana.md)).

## Telegram и ветки

`TELEGRAM_CHATS` принимает список через запятую: `чат` или `чат:ветка`.

```env
TELEGRAM_CHATS=-1001234567890:42,123456789,@my_channel
```

Номера видны в ссылке на сообщение: для `https://t.me/c/1234567890/42/100` чат — `-1001234567890`, ветка — `42`. Бот должен состоять в группе и иметь право писать.

## Настройки

Все переменные с пояснениями: [hub](deploy/hub/.env.example), [агент](deploy/agent/.env.example). Чаще всего меняют:

| Переменная | Где | По умолчанию | Зачем |
|---|---|---|---|
| `EXPECTED_REGION` | агент | страна, которую называет большинство | с чем сравнивать регион сервисов |
| `CHECK_INTERVAL` | агент | `1h` | как часто проверять |
| `GEOCHECK_ARGS` | агент | — | `-4`, `--no-mtr` и другие флаги geocheck |
| `NOTIFY_CATEGORIES` | hub | `services,access,identity,consensus` | о чём писать; на дашборде видно всё |
| `CONFIRMATIONS` | hub | `2` | сколько отчётов подряд подтверждают изменение |

## Webhook

`POST` с JSON. `mismatch` — новый регион не совпадает с ожидаемым.

```json
{"event":"geo_changed","time":"2026-12-10T12:00:00Z","node":"fi-hel-1","ip":"198.51.100.12","asn":64496,"as_name":"EXAMPLE-AS","expected_region":"FI",
 "changes":[{"category":"services","id":"google","name":"Google","kind":"country","family":"ipv4","old":"FI","new":"RU","detail":"","mismatch":true}]}
```

## Разработка

`make test` — юнит-тесты, `make e2e` — неделя отчётов через настоящий ClickHouse и все запросы дашборда. Версия geocheck закреплена в [`Dockerfile`](Dockerfile) (`GEOCHECK_VERSION`).

## Лицензия

MIT. Измерения делает [geocheck](https://github.com/remnawave/geocheck) (MIT).
