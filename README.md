# VGate Manager

Backend API server for **VGate** — admin/identity/billing management and the data plane that proxy nodes report into.
Written in Go. This is the **source of truth**
for the whole system: nodes, users, plans, orders, and traffic all live here, including per-user and per-node speed caps
that the proxy nodes enforce.

## Tech stack

- [Go 1.26](https://go.dev/)
- [Gin](https://github.com/gin-gonic/gin) — HTTP router/framework
- [GORM](https://gorm.io/) — ORM
- [SQLite](https://github.com/glebarez/sqlite) (default) or PostgreSQL
- [viper](https://github.com/spf13/viper) — config loading
- [cobra](https://github.com/spf13/cobra) — CLI
- [logrus](https://github.com/sirupsen/logrus) — structured logging
- [golang-jwt/jwt](https://github.com/golang-jwt/jwt) v5 — JWT signing/validation
- [telebot](https://github.com/tucnak/telebot) v4 (module `gopkg.in/telebot.v4`) — Telegram bot
- [google/uuid](https://github.com/google/uuid) + [oklog/ulid](https://github.com/oklog/ulid) v2 — ID generation
- [gorm.io/driver/postgres](https://gorm.io/docs/connecting_to_the_database.html) — PostgreSQL driver
- [gorm.io/datatypes](https://github.com/go-gorm/datatypes) — JSON config columns (nodes)
- [golang.org/x/crypto](https://pkg.go.dev/golang.org/x/crypto) — bcrypt password hashing
- [golang.org/x/time](https://pkg.go.dev/golang.org/x/time) — rate-limiting middleware
- [go.yaml.in/yaml/v3](https://pkg.go.dev/go.yaml.in/yaml/v3) — Clash YAML subscription rendering
- Payment / email SDKs: [stripe-go](https://github.com/stripe/stripe-go),
  [go-pay/gopay](https://github.com/go-pay/gopay), [resend-go](https://github.com/resend/resend-go)

## Prerequisites

- Go **1.26+**

## Build & run

```bash
# from this directory
go build -o vgate-manager .

# run with an explicit config file (defaults to ./config.yml)
./vgate-manager --config config.yml

# or just run the default:
./vgate-manager
```

On first start the database is auto-migrated and an initial admin is bootstrapped from `admin.bootstrap` in `config.yml`
(default **username `admin`**; the bundled
`docker-compose.yml` defaults the password to `change-me`, otherwise set
`admin.bootstrap.password` / `ADMIN_BOOTSTRAP_PASSWORD` explicitly). The admin is created **only once** on first start;
subsequent starts reuse the existing admin. GORM `AutoMigrate` runs automatically on startup (idempotent), and DB-backed
system-config overrides are merged on top of `config.yml`.

### Admin CLI

Create additional admin accounts from the command line:

```bash
./vgate-manager admin create --username alice --password s3cret --role super_admin
```

`--role` is one of `admin` (default) or `super_admin`. Super admins have access to the `/admins` and plan-management
endpoints.

### CLI flags

| Flag                | Type   | Default        | Description                                                                                                                                                 |
|---------------------|--------|----------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `--config`          | string | `./config.yml` | Path to the config file.                                                                                                                                    |
| `--captcha-enabled` | bool   | `false`        | Enable Cloudflare Turnstile captcha on auth endpoints (`/user/login`, `/user/register`, `/user/verify-email`, `/user/resend-verification`, `/admin/login`). |

The captcha toggle is normally a DB-backed, hot-reloadable setting (`captcha.turnstile_enabled`) that an admin flips
from the admin console. The
`--captcha-enabled` flag lets you force that switch at startup:

```bash
# turn captcha on at startup
./vgate-manager --captcha-enabled

# turn it off at startup
./vgate-manager --captcha-enabled=false
```

When the flag is **omitted**, the existing DB value is left untouched, so an admin can still toggle captcha live at
runtime. When the flag **is** passed (either
`true` or `false`), it overrides the DB value on each start. The flag only gates the Turnstile challenge — the widget's
`captcha.turnstile_site_key` and
`captcha.turnstile_secret_key` are still configured via system-config.

## Configuration (`config.yml`)

Two kinds of settings exist:

**File/env only — require a restart to change:**

| Key                        | Default                   | Notes                                                          |
|----------------------------|---------------------------|----------------------------------------------------------------|
| `server.port`              | `8081`                    | HTTP listener port                                             |
| `db.dialect`               | `sqlite`                  | `sqlite` \| `postgres`                                         |
| `db.dsn`                   | `vgate_manager.db`        | SQLite path or Postgres DSN                                    |
| `db.max_open_conns`        | `20`                      |                                                                |
| `db.max_idle_conns`        | `5`                       |                                                                |
| `jwt.secret`               | `change-me-in-production` | **Set this in production**                                     |
| `admin.bootstrap.username` | `admin`                   | used only on first run                                         |
| `admin.bootstrap.password` | _(unset)_                 | used only on first run; Docker Compose defaults to `change-me` |

**Managed in the database (hot-reloadable via `PUT /api/v1/admin/system-config`)**
— values for these in `config.yml` are **ignored**:

- **JWT:** `jwt.access_ttl_secs` (`7200`), `jwt.refresh_ttl_secs` (`604800`)
- **Logging:** `log.level` (`info`), `log.format` (`text` \| `json`)
- **CORS:** `cors.allowed_origins` (`["*"]`)
- **Server timeouts:** `server.read_timeout_secs` (`30`), `server.write_timeout_secs` (`30`)
- **Quota:** `quota.reset_day` (day-of-month the monthly usage counters reset)
- **Password policy:** `password.min_length`, `password.require_complexity`
- **Registration:** `user.register_enabled` (open registration), `user.register_require_invite`,
  `user.register_require_email_verify`, `user.register_email_suffix_whitelist`
- **Trial accounts:** `user.trial_enabled`, `user.trial_quota_bytes`, `user.trial_duration_days`
- **Invites:** `invite.default_user_quota`
- **Site / subscription:** `site.name`, `site.base_url`, `sub.base_urls` (per-node subscription base URLs),
  `payment.product_name_template`
- **Email:** `email.provider` (`smtp` \| `resend`), `email.enabled`, `email.from`, `email.from_name`, plus
  `email.smtp_*` / `email.resend_*` backend settings
- **Captcha:** `captcha.turnstile_enabled`, `captcha.turnstile_site_key`, `captcha.turnstile_secret_key`
- **Telegram:** `telegram.enabled`, `telegram.bot_token`, `telegram.bot_username`,
  `telegram.user_bot_enabled`, `telegram.alert_ticket`, `telegram.alert_announcement`,
  `telegram.alert_order_paid`, `telegram.alert_new_registration`, `telegram.alert_node_up`,
  `telegram.alert_node_down`, `telegram.alert_traffic_exceeded`
- **Payments:** `alipay.*`, `wechat.*`, `stripe.*`, `paypal.*` (client id/secret, notify/webhook urls,
  `currency`, `sandbox`), and `apple.*` (issuer id, key id, bundle id, private key, environment,
  `notify_url`, `product_map`) gateway credentials — configured from the admin console **System
  Config → Payment**
- **Traffic reminders:** `reminder.enabled`, `reminder.pct_threshold` (`80`),
  `reminder.days_threshold` (`3`), `reminder.cooldown_days` (`1`)

**Common defaults** (set on first start, overridable via system-config): `quota.reset_day` = `1`,
`password.min_length` = `8`, `invite.default_user_quota` = `5`, `user.trial_enabled` = `false`,
`user.trial_quota_bytes` = `1073741824` (1 GiB), `user.trial_duration_days` = `7`.

### Environment overrides

viper reads environment variables with `.` → `_` (uppercase), e.g.
`SERVER_PORT=9000`, `DB_DIALECT=postgres`, `JWT_SECRET=...`.

## Dashboard requests

| Client | Sign-in settings | Signed-in data |
| --- | --- | --- |
| [Admin console](https://vgate-project.github.io/components/admin-console) | `GET /api/v1/admin/config` | `GET /api/v1/admin/stats/overview` for metrics and `GET /api/v1/admin/reference` for node lists |
| [User portal](https://vgate-project.github.io/components/user-portal) | `GET /api/v1/user/config` | `GET /api/v1/user/dashboard` for profile, hourly usage, nodes, recent orders and notification state |

The admin overview accepts `node_id` to scope traffic to one entry point.
The other summary cards remain global. The user portal refreshes its shared
dashboard every 45 seconds while the signed-in layout is mounted.

## API overview

Use `/api/v1` for the routes below except the root health probe, `GET /health`. **Admin** login (`POST /admin/login`) returns an access token
plus a refresh token, and `POST /admin/refresh` rotates the session; **user** login (`POST /user/login`) returns only an
access token — users do not receive refresh tokens, so a `401` means re-login. Protected admin endpoints require
`Authorization: Bearer <token>`. Node endpoints use a separate node token (`node_auth` middleware).

**Public / user**

- `POST /user/login`
- `POST /user/register`
- `POST /user/verify-email`
- `GET  /user/config`, `GET /user/dashboard` — runtime config bundle / dashboard summary
- `GET  /sub/:sub_token` — client subscription authenticated by the URL token
- `POST /user/resend-verification` — resend the email-verification message (captcha-gated)
- `GET  /user/profile`, `PUT /user/profile`, `GET /user/subscribe`, `GET /user/subscribe-url`
- `GET  /user/plans`, `GET /user/nodes`
- `POST /user/regenerate-credential`, `POST /user/reset-sub-token`
- `GET  /user/traffic-packages`
- `POST /user/orders`, `GET /user/orders`, `GET /user/orders/:id`
- `POST /user/orders/:id/pay`, `POST /user/orders/:id/close`
- `POST /user/orders/:id/apple-verify` — verify an Apple App Store IAP receipt
- `GET  /user/payment-methods` — enabled payment channels for the current user
- `GET  /user/balance`, `POST /user/change-plan`, `GET /user/change-plan/preview`
  — wallet balance, prorated plan change, and proration preview
- `GET /user/traffic`, `GET /user/traffic/hourly`, `GET /user/traffic/stats`
- `POST /user/change-password`
- `GET/POST/DELETE /user/invites`, `GET /user/invites/status`
- `GET  /user/announcements`
- **Support tickets** — users open, reply to, and close their own tickets, and pick how they are notified of admin
  replies:
  `GET/POST /user/tickets`, `GET /user/tickets/:id`, `POST /user/tickets/:id/messages`,
  `POST /user/tickets/:id/close`
- `GET /user/tickets/unread` — count of unread admin replies on your tickets.
- **Redemption codes** — redeem an invite/redemption code and view your redemption history:
  `POST /user/redemption-codes/redeem`, `GET /user/redemption-codes/records`.
- `PUT /user/reminder-channel` — choose the channel (`none` / `email` / `telegram`)
  for traffic-reminder alerts.
- **Telegram link (self-service)** — bind/unbind a personal Telegram account and toggle announcement delivery:
  `GET /user/telegram/status`, `POST /user/telegram/bind`,
  `POST /user/telegram/unbind`, `PUT /user/telegram/notify`
- `POST /api/v1/billing/:platform/notify` — async payment callback (public, `POST`) for `alipay`,
  `wechat`, `stripe`, `paypal`, or `apple`

**Node (data plane)**

- `GET  /server/config`, `GET /server/users`, `GET /server/usage`, `POST /server/traffic`

Upgrade the manager before the nodes. Startup migrations add report receipts and
nullable billed-byte columns. Nodes send an immutable array with a unique
`X-Report-ID` per batch. Forward this header through any reverse proxy. Replays
of the same ID on the same node return success without another charge while the
receipt is retained (30 days). Requests without the header remain supported
and are charged on every delivery. Pending batches live in node memory only.

Hourly details show the last multiplier and the sum of individual charges.
Older rows without billed bytes use an estimate from the stored multiplier.
To exercise concurrent billing, set `VGATE_TEST_POSTGRES` to a test database URL
with schema creation privileges and run `go test ./internal/service -run TestPostgresConcurrentReports -count=1`.

**Admin (requires `Authorization: Bearer <token>`)**

- `POST /admin/login`, `POST /admin/refresh`
- `GET  /admin/config` (public, unauthenticated)
- Nodes: `GET/POST /admin/nodes`, `GET/PUT/DELETE /admin/nodes/:id`,
  `POST /admin/nodes/:id/regenerate-token`, `GET /admin/nodes/:id/users`
- Users: `GET/POST /admin/users`, `GET/PUT/DELETE /admin/users/:id`,
  `POST /admin/users/:id/regenerate-sub-token`,
  `POST /admin/users/:id/regenerate-credential`,
  `PUT /admin/users/:id/password`, `GET /admin/users/:id/nodes`,
  `PUT /admin/users/:id/nodes`, `POST /admin/change-password`
- `GET /admin/traffic`, `GET /admin/traffic/stats`, `GET /admin/traffic/aggregate`, `GET /admin/traffic/export`, `GET /admin/stats/overview`
- Zombie users (super-admin only): `POST /admin/users/zombies/preview`, `POST /admin/users/zombies/cleanup`
- `GET /admin/system-config`, `PUT /admin/system-config` (super-admin only)
- `POST /admin/utils/generate-x25519`
- Invites: `GET/POST/DELETE /admin/invites`
- Redemption codes: `GET/POST /admin/redemption-codes`, `GET /admin/redemption-codes/:id/records`,
  `DELETE /admin/redemption-codes/:id`
- Announcements: `GET/POST/PUT/DELETE /admin/announcements`
- Email: `POST /admin/email/send`, `POST /admin/email/test`
- Orders: `POST /admin/orders`, `GET /admin/orders`, `GET /admin/orders/:id`, `PUT /admin/orders/:id/status`
- Traffic packages: `GET/POST/PUT/DELETE /admin/traffic-packages[/:id]`
- Tickets: `GET/POST /admin/tickets`, `GET /admin/tickets/:id`,
  `POST /admin/tickets/:id/messages`, `PUT /admin/tickets/:id/status`, `GET /admin/tickets/unread`
- Telegram: `POST /admin/telegram/broadcast` (send to all linked users), and the admin self-link
  `GET/POST /admin/me/telegram/{status,bind,unbind}`
- Reference data: `GET /admin/reference` — static lookup lists for admin dialogs.
- Payment channels: `GET /admin/payment-methods` (super-admin) — enabled payment channels.
- Wallet: `GET/POST /admin/users/:id/balance` — read / adjust a user's wallet balance.
- Super-admin only: full admin CRUD `GET/POST/PUT/DELETE /admin/admins[/:id]`,
  `PUT /admin/admins/:id/password`, and plan **management** CRUD (`POST /admin/plans`,
  `PUT/DELETE /admin/plans/:id`). Any admin may `GET /admin/plans`, `GET /admin/plans/:id`,
  and `GET /admin/traffic-packages`.

**Health**

- `GET /health`

## Email

Outbound mail (registration verification, admin broadcasts) is configured entirely via DB-backed system config — no
restart required. Two backends are supported:

- `smtp` (default) — a traditional SMTP server (`email.smtp_host` / `email.smtp_port` /
  `email.smtp_security` / `email.smtp_user` / `email.smtp_pass`).
- `resend` — the Resend API (`email.resend_api_key`).

Shared settings (both backends): `email.enabled` (master switch), `email.from` (the sender address; for Resend it must
be a verified domain), and an optional `email.from_name`
(display name, e.g. `VGate` → `"VGate" <noreply@vgate.io>`).

Verify connectivity from the admin console (**System Config → Email → General → Test Email**)
or call the endpoint directly:

- `POST /admin/email/test` — body `{ "to": "you@example.com", "subject?": "...", "body?": "..." }`. Uses the **currently
  saved** configuration (save first if you just edited settings) and returns `{ "ok": true }` on success or
  `{ "ok": false, "error": "..." }` on delivery failure.

## Registration & email verification

Registration (`POST /user/register`) is open when `user.register_enabled` is true. When
`user.register_require_email_verify` is also true, the account is held pending and a verification email is sent;
otherwise it is active immediately.

Either way the API returns a session token and the client auto-logs-in:

- `201` — account active (verified, or verification not required).
- `202` — pending verification, but the user is **already logged in**.

Email verification gates **purchases and traffic only** — an unverified user can log in and browse, but cannot place
orders and the proxy nodes will not serve their traffic until
`email_verified` is true. Completing verification (clicking the emailed link, or using the in-app resend) flips that
flag and the restriction lifts on the next node sync.

## Traffic quota

A user's traffic cap is stored as `quota_bytes` with this sentinel convention:

- `-1` — unlimited.
- `0` — no quota (access blocked; the user cannot consume traffic until granted a plan).
- `>0` — capped at that many bytes.

The manager filters the authorized users it pushes to proxy nodes accordingly, so a node never serves traffic for a
blocked or over-quota user.

## Virtual nodes

Nodes live in a single table. A node with `parent_id IS NULL` is a **real node** — an actual
proxy server that polls the manager, carries the transport/security config, and owns liveness
(`last_seen_at`). A node with `parent_id` set is a **virtual child**: a metadata record that
inherits its parent's transport config and only carries its own display identity (`name`,
`address`, optional `port` override, `level`, `enabled`). Virtual children never poll and never
authenticate — the node-auth lookup only matches real nodes, and their token is a non-secret
placeholder (the node's own ID) rather than a minted credential.

Virtual children are the multi-IP story: each child is an alternate entry point onto the same
server, and every eligible user is served regardless of which entry they use.

**Reality short-ID attribution.** Every node carries exactly one `reality_sid` (1–16 hex chars,
up to the Reality protocol's 8 bytes) — real nodes and virtual children alike:

- **Auto-generated and unique.** Creating a reality node (real or virtual) with the field left
  empty mints a random, globally unique SID. A virtual child's sid has priority over its
  parent's: if a child takes the parent's own, the parent automatically re-issues a fresh one
  that avoids every child's sid; a real node cannot manually claim a sid a child holds.
- **Delivery combines all sids.** The `short_ids` whitelist delivered via `GET /server/config`
  is computed at config time: the real node's own sid first, then its legacy stored entries,
  then every virtual child's — deduplicated. Subscription links for each entry point advertise
  that entry point's own sid (`sid=` query param / Clash `short-id`), so clients connecting
  through it present it in the Reality handshake.
- **Per-entry attribution.** The config also carries a `traffic_sids` (SID → child ID) mapping;
  the node reads the handshake's short ID and reports traffic deltas tagged with the entry
  point's node ID. `POST /server/traffic` accepts a per-delta `node_id` but only honors IDs that
  are the reporting node itself or one of its direct children — anything else falls back to the
  real node (with a warning), so a buggy or hostile node cannot attribute traffic to arbitrary
  nodes.
- Traffic attributed to a virtual child inherits the parent's `traffic_multiplier` and lands in
  `user_node_traffic` under the child's ID, so the admin **Traffic** page can break usage down
  per entry point. Only the native `tcp` + reality path is attributable — `ws` / `xhttp`
  (xray-core terminated) and non-reality traffic always book to the real node.

Consistency rules enforced in code: a virtual node cannot be the parent of another virtual node
(one level only), a node cannot be its own parent, a node with virtual children cannot become a
virtual child, and parent links are re-validated on update, not only on create.

**Aggregates cover real nodes only.** Dashboard node counts (`GET /admin/stats/overview`) and
Telegram node-up/down alerts ignore virtual children — they never poll, so counting them would
only distort the numbers.

## Telegram integration

The manager can run a Telegram bot that delivers alerts and announcements and lets users and admins bind their personal
accounts for ticket notifications. It is enabled and configured via DB-backed system config (`TelegramConfig`):

| Key                           | Default | Meaning                                             |
|-------------------------------|---------|-----------------------------------------------------|
| `telegram.enabled`            | `false` | Master switch for the bot.                          |
| `telegram.bot_token`          | `""`    | BotFather token (secret).                           |
| `telegram.bot_username`       | `""`    | Bot `@username`, used to build `/start` deep links. |
| `telegram.user_bot_enabled`   | `false` | Allow users to self-bind via deep link.             |
| `telegram.alert_ticket`           | `false` | Notify linked admins on new tickets / user replies. |
| `telegram.alert_announcement`     | `false` | Forward announcements to linked users.              |
| `telegram.alert_order_paid`       | `false` | Notify on paid orders.                              |
| `telegram.alert_new_registration` | `false` | Notify on new user registrations.                   |
| `telegram.alert_node_up`          | `false` | Notify when a real node comes online.               |
| `telegram.alert_node_down`        | `false` | Notify when a real node goes offline.               |
| `telegram.alert_traffic_exceeded` | `false` | Notify when a user exceeds their traffic quota.     |

Binding uses a `/start <code>` deep link. The code carries a `u_` (user) or `a_`
(admin) prefix so the bot routes the bind to the right account: admins link from **Settings → Telegram** in the admin
console, users from **Settings** in the portal.

When an admin replies to a ticket, the owner is notified on the channel they chose when opening it (`none` / `email` /
`telegram`). Every admin with a linked Telegram account also receives an alert on each new ticket and user reply.

## Support tickets

Tickets are a lightweight support channel between users and admins.

- **Users** open tickets (`POST /user/tickets`), reply, and can **close their own ticket**
  (`POST /user/tickets/:id/close`). When opening one they pick a notification method (`notify_method`: `none` |
  `email` | `telegram`); if omitted it defaults to
  `telegram` when their account is Telegram-linked, else `none`.
- **Admins** list/view all tickets, reply (`POST /admin/tickets/:id/messages`), and move them through a status machine
  `open → in_progress → resolved → closed`
  (`PUT /admin/tickets/:id/status`). A later user reply reopens a closed ticket.

Admins can also broadcast a message to every linked Telegram user via
`POST /admin/telegram/broadcast` (optionally also published as an announcement).

## CORS

Cross-origin requests are controlled by the DB-backed `cors.allowed_origins` system config (default `["*"]`). When the
admin or user frontend is deployed on a separate origin, add that origin (e.g. `https://admin.example.com`) via the
system-config endpoint so the browser will allow credentialed requests.

## Database

Defaults to a local SQLite file `vgate_manager.db`. To use PostgreSQL set
`db.dialect: postgres` and `db.dsn` to a Postgres DSN. Tables are auto-migrated on startup (admins, nodes, users,
user_nodes, user_node_traffic, traffic hourly stats, refresh tokens, system config, invite codes, email verifications,
redemption codes and records, announcements, plans — plan prices are stored as a JSON column on the plan, so there is
no separate `plan_prices` write path (the legacy `plan_prices` table is read only as a fallback for historical order
reads and is not provisioned on a fresh install) — traffic packages,
traffic grants, balance transactions, orders, tickets, ticket messages, and ticket read states, …).
After `AutoMigrate`, idempotent data migrations run on every startup (`cmd/migrate.go`): orphaned
virtual nodes (missing parent) and their assignments are removed, virtual-node tokens are
normalized to their ID placeholder, a unique index `uk_nodes_sibling_address (parent_id, address,
port)` keeps sibling entry points distinct, and on PostgreSQL a foreign key `fk_nodes_parent`
(`parent_id → nodes.id ON DELETE CASCADE`) makes dangling parent links impossible.

## Background tasks

The Manager starts seven jobs from `internal/service/jobs.go`. Run one Manager per database.
A job cannot overlap itself. Failures retry with exponential backoff, capped at 32 minutes
or the next regular run, whichever comes first. SIGINT and SIGTERM cancel jobs and allow
up to 45 seconds for shutdown.

| Job | Schedule |
| --- | --- |
| Close expired pending orders | Startup and every minute |
| Prune statistics, report IDs and saved runs | Startup and 03:00 in the quota timezone, 30-day retention |
| Check monthly quota reset | Startup, configured local midnight on the reset day, config changes and traffic reports |
| Reconcile Telegram bot | Startup, configuration changes and every 5 minutes |
| Monitor real nodes | Startup and every minute |
| Check traffic alerts | Affected accounts after reports, full check every 15 minutes |
| Send usage reminders | Hourly, in batches of 100 eligible accounts |

Super admins can use **Scheduled Jobs** or `GET /api/v1/admin/jobs`,
`GET /api/v1/admin/jobs/:name/history` and `POST /api/v1/admin/jobs/:name/run`.
A manual request returns 202 when accepted, 409 when busy and 404 for unknown names.
The quota action only checks for a due reset. The most recent 20 runs per job are
available in memory. Manual runs, errors, scheduled quota checks, cleanup and reminder
runs are saved in `scheduler_runs`. A report-triggered reset is recorded by its
transactional watermark and Manager log.

Upgrade Manager before Server. Updated nodes send Unix minute buckets and should keep
their clocks synchronized. Legacy reports use Manager receipt time. A delayed previous-period
delta still contributes to historical statistics and eligible package consumption, without
debiting the new base quota. Reset and watermark updates commit together. The first run
without a valid watermark initializes it without clearing existing usage.

## Testing

```bash
go test ./...
go vet ./... && gofmt -l .
```
