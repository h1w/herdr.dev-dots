# herdr.dev-dots — Usage Streamers + Herdr Footer Bar

Максимально легковесные Podman-контейнеры (`usage-streamer-1`, `usage-streamer-2`, `usage-streamer-3`), которые опрашивают 5-часовые и недельные лимиты аккаунтов (`agy usage --json`) и отдают их в реальном времени в кастомный footbar-мод **Herdr App**.

## Архитектура

- **Контейнеры (`usage-streamer-1..3`)**:
  - Один общий минимальный образ (`debian:bookworm-slim` + `ca-certificates` + статический Go-демон ~5 MB RAM).
  - Бинарник `agy` монтируется с хоста в режиме read-only (`:ro`), поэтому не дублируется в образах.
  - Безопасность и минимализм: `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, публикация только на `127.0.0.1:18701..18703`.
  - **Микро-вольюмы** (`usage_streamer_1`, `usage_streamer_2`, `usage_streamer_3` → `/data`, < 1 MB): хранят файловые OAuth-токены каждого аккаунта отдельно; старые логи `agy` автоматически чистятся, чтобы вольюмы не разрастались.
- **Herdr Mod (`herdr/mods/usage-bar`) + Layout (`herdr/layouts/main-usage.json`)**:
  - Отображает 5-часовой (`5h`) и недельный (`W`) остаток лимитов всех аккаунтов в нижнем footbar в цветах текущей темы Herdr.
  - По клику на любой аккаунт открывается popup с деталями по группам моделей (*Gemini* и *Claude & GPT*), таймерами сброса и кнопкой обновления.
  - Автоматически приостанавливает опрос, когда окно Herdr скрыто.

## Быстрый старт

### 1. Поднять контейнеры
```bash
podman-compose up -d --build
```
*(Опционально: скопируй `.env.example` в `.env`, чтобы переименовать аккаунты или поменять порты/интервал опроса.)*

### 2. Авторизоваться в каждом аккаунте (прямо из Herdr в 1 клик)
Просто нажми на нужную кнопку в нижнем footbar (`AGY 1 sign in`, `AGY 2 sign in`, `AGY 3 sign in`):
1. Контейнер запустит `agy` во встроенном PTY и вернёт OAuth-ссылку.
2. Herdr автоматически откроет её в браузере (также доступны кнопки **Open link again** и **Copy link** для инкогнито/другого профиля).
3. Логинишься в браузере, копируешь код и вставляешь прямо в поле ввода в диалоге Herdr (`Ctrl+V` → `Enter`).
4. Токен сохраняется в микро-вольюм `usage_streamer_N`, и лимиты сразу появляются в footbar.

*(При желании можно по-прежнему логиниться из терминала через `./scripts/login.sh 1|2|3` или `podman exec -it usage-streamer-1 agy`.)*

### 3. Установить плагин и layout в Herdr
```bash
./scripts/install-herdr.sh
```
Скрипт создаст симлинки в `~/.config/herdr-app/`, прогонит `herdr-app check` и переключит Herdr на layout `main-usage` (**Herdr + Usage**).

## Полезные команды

```bash
# Проверить статус и RAM контейнеров
podman stats --no-stream usage-streamer-1 usage-streamer-2 usage-streamer-3

# Посмотреть JSON-ответ вручную (или принудительно обновить через ?refresh=1)
curl -s http://127.0.0.1:18701/usage
curl -s "http://127.0.0.1:18701/usage?refresh=1"

# Остановить контейнеры (микро-вольюмы с авторизацией сохраняются!)
podman-compose down
```

## Добавление новых стримеров (`usage-streamer-4` и т.д.)
1. Добавь новый сервис `usage-streamer-4` и volume `usage_streamer_4` в `podman-compose.yml` (на порт `18704`).
2. Добавь его URL в массив `streamers` в `herdr/layouts/main-usage.json`.
