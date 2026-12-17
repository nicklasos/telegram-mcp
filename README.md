# telegram-mcp

An MCP server that lets AI apps (Claude, ChatGPT, Cursor, agents, ...) read the
Telegram chats you choose, hosted on your own server. It logs in as your
Telegram account (the user API, like Telegram Desktop), not as a bot, so it
sees your real chats.

- **Several users** on one server. Admins add them on the web Users page or
  from the console.
- **Several Telegram accounts per user**, linked from a web page with a QR code
  or a phone number (+ cloud password if the account has one).
- **Nothing is visible by default.** Each account shows only the chats you
  check on the web page. Chats you join later stay hidden until you check them.
- **Read-only.** Sending may come later, behind a setting and a per-chat switch.
- Telegram sessions are **encrypted at rest** (AES-256-GCM). Messages are never
  stored: every call reads Telegram live.

<p align="center"><img src="docs/screenshots/connect.png" alt="The Connect page: the connector address to copy, setup steps and connected apps" width="820"></p>

## How to use it

You need an account on a telegram-mcp server: an admin creates it on the
Users page (or with `telegram-mcp user create NAME`). Log in at the server's
address, then:

### 1. Link your Telegram account

On **Accounts**, click **Link a Telegram account** and scan the code with
Telegram on your phone (Settings → Devices → Link Desktop Device), or log in
with your phone number and the code Telegram sends. The server shows up in
Telegram's device list as **telegram-mcp**; ending that session there cuts the
server off. You can link several accounts.

| Scan the code with Telegram | The account is linked |
| --- | --- |
| ![Linking a Telegram account with a QR code](docs/screenshots/link.png) | ![The Accounts page with one linked account](docs/screenshots/accounts.png) |

### 2. Choose the chats AI apps may read

Click **Choose chats**, check the chats you want to share and click **Save**.
Nothing is shared until you do, and chats you join later stay hidden until you
check them here.

<p align="center"><img src="docs/screenshots/chats.png" alt="The chat picker: checkboxes next to each chat" width="820"></p>

### 3. Add the server to your AI app

Open **Connect** and copy the address: the server's `PUBLIC_URL` plus `/mcp`,
e.g. `https://tg.example.com/mcp`. It is the same for everyone on the server;
each person logs in as themselves when they connect, so an app only ever gets
that person's chats. There is no key to copy.

**Any MCP app** (chat apps, IDEs, agents): add a remote MCP server, often
called a *connector* or *integration*, with the address. If asked how to log
in, choose OAuth. The app registers itself.

**Example: Claude** (claude.ai, desktop and mobile apps): Settings →
Connectors → **Add custom connector**, name it *Telegram*, paste the address
and click **Connect**. On Team and Enterprise plans an owner adds the
connector first; then each person connects it.

**Example: Claude Code** (or another terminal agent):

```bash
claude mcp add --transport http telegram https://tg.example.com/mcp
```

Then run `/mcp`, pick *telegram* and log in.

### 4. Allow it

The app opens a page on your server. Log in, check the app name and where it
sends you back, and click **Allow**. The app chose its own name, so allow only
an app you just added.

<p align="center"><img src="docs/screenshots/consent.png" alt="The consent page: Allow My AI assistant?" width="640"></p>

### 5. Ask about your chats

The app now sees the tools below and picks them itself. For example:

- *What's new in my Telegram since this morning?*
- *Did anyone mention me or ask me something I haven't answered?*
- *Summarize today's discussion in Product team.*
- *Find the message where Alex sent the release date.*
- *What did Go Weekly post this week?*

Answers come from your checked chats only, read live from Telegram. Nothing
is marked as read, and nothing is sent.

**Disconnect** an app on the Connect page to end its access at once.
Changing a user's password disconnects all their apps.

## Tools

All read-only; nothing is marked as read.

| Tool | What it does |
| --- | --- |
| `list_accounts` | Your linked Telegram accounts and how many chats each allows |
| `list_chats` | The chats you allowed, with unread counts; filter by name, kind, unread |
| `read_messages` | Messages of one chat; page back with `before_id`, see context with `around_id` |
| `search_messages` | Search one chat or all allowed chats, optionally by date |
| `whats_new` | Unread messages in allowed chats, most recently active first |
| `aimed_at_me` | Unread direct messages, and group messages that mention or reply to you |

Chats are named by the id `list_chats` gives (`channel:123`), an
`@username` or their title. Tools look at all your accounts unless `account`
names one. Messages are text only; attachments are named ("photo", "voice
message", "file report.pdf").

## How it works

```
AI app ──MCP──▶ telegram-mcp ──MTProto──▶ Telegram
                   │
                   ├─ /mcp: the tools, behind OAuth
                   ├─ web pages: log in, link accounts, choose chats, connect apps
                   └─ SQLite: users, encrypted sessions, chosen chats, OAuth tokens
```

The server only reads. It waits between Telegram calls and keeps no copy of
your messages.

### How the login works

The server is its own OAuth 2.1 authorization server, as the MCP spec
describes: apps find it through `/.well-known/oauth-protected-resource`,
register themselves (dynamic client registration), and log in with
authorization code + PKCE. Access tokens last an hour; refresh tokens 60
days and change on every use. Tokens are random strings stored only as
SHA-256 hashes.

## Setup

You need Go 1.26+ and a Telegram API app.

1. Create the API app at <https://my.telegram.org> → API development tools.
   One app serves every user of the server.
2. Configure:

   ```bash
   cp .env.example .env
   make key          # paste the output into ENCRYPTION_KEY
   ```

   and fill in `TELEGRAM_APP_ID` and `TELEGRAM_API_HASH`.
3. Start the server and create the first admin, in either of two ways:

   - **Web:** run `make run`. With no users, the server logs a one-time setup
     link (`/setup?token=...`). Open it and create the admin. The token
     keeps strangers who find the URL first from taking the server; it stops
     working once any user exists.
   - **Console:** `telegram-mcp user create NAME --admin`, then `make run`.

4. Open <http://localhost:8080>, log in and link your account. Add other
   people on the **Users** page.

## Admins

Admins see a **Users** page (`/admin/users`) where they add users (as admins
or not), set passwords (which logs that user's browsers out), make or remove
admins, and delete users. Deleting a user logs the server out of their
Telegram accounts. The last admin cannot be removed or deleted, and admins
cannot demote or delete themselves on the web.

## Commands

```
telegram-mcp serve               run the HTTP server (web pages, OAuth, /mcp)
telegram-mcp mcp --user NAME     serve the tools on stdin/stdout for one user
                                 (for an MCP client on the server itself)
telegram-mcp health              check a running server (for Docker/monitoring)
telegram-mcp user create NAME [--admin]
                                 create a user (an admin with --admin);
                                 asks for the password
telegram-mcp user promote NAME   make a user an admin
telegram-mcp user demote NAME    take admin rights away (not from the last admin)
telegram-mcp user passwd NAME    change a password; logs out their browsers
telegram-mcp user delete NAME    delete a user; logs out their Telegram accounts
telegram-mcp user list           list users and their roles
```

Passwords are read from the terminal, or as one line from stdin when it is
not a terminal (`echo "$PW" | telegram-mcp user create nick`). They need at
least 10 characters.

## Configuration

All settings are environment variables, read from `.env` or from the file
named by `ENV_FILE`. See [.env.example](.env.example).

| Setting | Meaning |
| --- | --- |
| `PUBLIC_URL` | The exact URL people open, e.g. `https://tg.example.com`. Forms are refused if it does not match. `https` makes cookies Secure. |
| `ENCRYPTION_KEY` | 32 random bytes, base64. Changing it means everyone links again. |
| `TELEGRAM_APP_ID`, `TELEGRAM_API_HASH` | From my.telegram.org. |
| `TELEGRAM_RPS`, `TELEGRAM_BURST` | Calls per second to Telegram, per account (default 2, burst 3). |
| `TRUST_PROXY` | `true` behind nginx: the client address for login rate limits comes from `X-Real-IP`. |
| `DATABASE_PATH`, `HOST`, `PORT`, `LOG_LEVEL`, `LOG_FORMAT` | As usual. |

## Deploy

### With Ansible (server with nginx and supervisor)

`deploy/deploy.yml` installs or updates the server: it clones or pulls the
repository into `/var/www/telegram-mcp`, writes `.env` (creating the
encryption key on the first run and keeping it afterwards), builds the
binary, runs it under supervisor as `www-data`, adds an nginx site for the
domain and checks that it answers. It touches no other site or program. The
server needs git, make, Go (an older Go downloads the needed one), nginx and
supervisor.

```bash
cd deploy
cp inventory/hosts.example.yml inventory/hosts.yml       # server address, domain, port
cp secrets.example.yml group_vars/all/secrets.yml       # Telegram API id and hash
cd .. && make deploy-remote
```

Both copied files are ignored by git. Or skip `hosts.yml` and name the server
on the command line:

```bash
make deploy-remote DEPLOY_HOST=203.0.113.10 DEPLOY_DOMAIN=tg.example.com DEPLOY_PORT=7081
```

`make deploy-check` checks the playbook and lists the servers it would deploy
to. Run `make deploy-remote` again for every release, or `make deploy` on the
server itself (pull, build, restart). With `tls_mode: cloudflare` (default),
Cloudflare terminates TLS and nginx listens on port 80; `tls_mode: none` is
plain http.

The first deploy prints how to create the first admin: the one-time setup
link from the server log, or `user create NAME --admin` on the server.

### With Docker

```bash
cp .env.example .env        # PUBLIC_URL, ENCRYPTION_KEY (make key), TELEGRAM_APP_ID, TELEGRAM_API_HASH
docker compose up -d --build
docker compose logs | grep setup_url     # one-time link to create the first admin
```

The database lives in the `data` volume. The port is published on
`127.0.0.1:8080` only (`HOST_PORT` changes it): put a reverse proxy with TLS in
front and set `PUBLIC_URL` to its address. Console commands run inside the
container: `docker compose exec telegram-mcp /app/telegram-mcp user list`.

## Security

- Whoever runs the server can use every linked Telegram account: sessions are
  encrypted, but the key is on the same server. Only link accounts on a server
  you trust; anyone else should run their own copy.
- Login codes and cloud passwords go straight to Telegram and are never stored
  or logged.
- Web passwords are hashed with bcrypt. Logins are limited to 10 failures per
  15 minutes per username and per address. Sessions last 30 days and are
  stored as hashes.
- Every form carries a CSRF token, and cross-site POSTs are refused. Pages
  send a strict Content-Security-Policy and cannot be framed.
- Unlinking an account (or deleting a user) logs the server out of Telegram,
  so it disappears from the account's device list.
- Apps get access only after the user logs in and clicks Allow on a page that
  names the app and where it sends you back. Only registered redirect
  addresses are used; PKCE is required; codes work once and expire in 5
  minutes. Registration is limited to 30 per hour per address, and unused
  registrations are deleted after a day.
- The tools check every chat against the user's allowed list before asking
  Telegram, so a chat that is not checked can be neither read nor found.

### Telegram's rules

This uses the Telegram user API. Telegram bans accounts that spam or flood
it. The server only reads, waits between calls, sleeps through short
`FLOOD_WAIT`s and never loads all chats at start-up, which keeps the risk
low. A login from a server in another country can still trigger Telegram's
security checks, especially on new accounts.

## Development

```bash
make test        # unit tests (real SQLite, fake Telegram)
make test-race
make lint        # golangci-lint
make sqlc        # regenerate internal/db after changing queries or migrations
```

Code map:

| Path | What |
| --- | --- |
| `cmd/telegram-mcp` | Commands: `serve`, `mcp`, `health`, `user …` |
| `config` | Settings from the environment |
| `internal/users` | Users, bcrypt passwords, browser sessions |
| `internal/accounts` | Linked Telegram accounts, encrypted sessions, chosen chats |
| `internal/telegram` | gotd/td clients: login (QR, phone, 2FA), client pool, chat list, messages |
| `internal/tools` | The MCP tools, limited to allowed chats |
| `internal/oauth` | OAuth 2.1 server: registration, PKCE codes, tokens, `/mcp` guard |
| `internal/web` | Web pages (Go templates, no JS framework), first-run setup, Users, Connect and consent pages |
| `internal/httpserver` | HTTP server: `/healthz`, OAuth, `/mcp`, pages |
| `migrations` | goose migrations, run on start-up |

Thanks to [Prgebish/mcp-telegram](https://github.com/Prgebish/mcp-telegram)
for showing the way with gotd/td.
