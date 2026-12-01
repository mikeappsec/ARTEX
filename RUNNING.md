# Running ARTEX (macOS & Windows)

A practical quickstart for running ARTEX from this checkout with Docker — the
execution layer in a Kali Linux container, the UI on `http://localhost:8787`, and
(optionally) the Claude **subscription** driving the agents.

> This guide covers the Docker Compose stack. For the one-click installer and
> prebuilt-binary options, see **Installation** in [README.md](README.md).

## Prerequisites

- **Docker Desktop** (macOS or Windows), running.
- A **Claude subscription** (Pro/Max) if you want the `claude-cli` provider — or an
  API key / other provider you configure in the UI instead.
- ~5 GB free for the image. On **Windows**, Docker stores its image/cache in the
  WSL2 disk (usually on `C:`); if `C:` is tight, move it in Docker Desktop →
  Settings → Resources → Disk image location.

## One-time setup (both OSes)

```bash
git clone https://github.com/mikeappsec/ARTEX.git
cd ARTEX
cp .env.example .env          # then edit .env:
```

In `.env` set at least:

```ini
POSTGRES_PASSWORD=<something-strong>
ANTHROPIC_API_KEY=            # leave EMPTY to use the Claude subscription
CLAUDE_CREDS_DIR=./claude-creds
```

`./claude-creds`, `./keys`, and `./data` are created on first run and are
git-ignored — your credentials, keys, and session data never get committed.

---

## macOS

A helper script, `artex.sh`, wraps everything:

```bash
./artex.sh start --build      # build the image (native arm64 on Apple Silicon) + start
./artex.sh login              # one-time Claude subscription login (see below)
./artex.sh verify             # confirms the subscription works
```

Then open **http://localhost:8787**.

`artex.sh` commands: `start [--build]`, `stop`, `restart`, `down`, `status`,
`logs [service]`, `shell`, `login`, `verify`, `build`.

> You do **not** need Claude Code installed on the Mac — the `claude` CLI is baked
> into the image.

---

## Windows

A PowerShell helper, `artex-kali.ps1`, wraps the stack:

```powershell
.\artex-kali.ps1 start -Build   # build + start
.\artex-kali.ps1 status         # container status + health
.\artex-kali.ps1 logs           # follow backend logs
```

Then open **http://localhost:8787**.

`artex-kali.ps1` commands: `start [-Build]`, `stop`, `restart`, `down`, `status`,
`logs`, `build`, `shell`, `probe`. It copies `keys/secret.key` + `keys/jwt.key`
into place and refuses to start if the old native `artex-pg` is still running
(they'd fight over the same Postgres volume).

For the subscription login on Windows, either mount your host config
(`CLAUDE_CREDS_DIR=C:/Users/<you>/.claude` in `.env`, if you've already run Claude
Code there) **or** log in inside the container (next section).

---

## First login to the ARTEX UI (both OSes)

On first visit, `http://localhost:8787/setup` sets the admin password (username is
always `ARTEX`). It asks for a one-time **setup token** the backend prints at
startup:

```bash
docker compose logs artex | grep "Setup token"
```

## Claude subscription login (both OSes)

The `claude` CLI runs **inside the container**, which has no browser, so use the
token flow — it prints a URL you open on your host, you authorize, and paste the
code back:

```bash
# macOS:   ./artex.sh login
# any OS:   docker compose exec -it artex claude setup-token
docker compose exec artex claude -p 'say ok'    # verify (returns a completion)
```

The token is written to the mounted `./claude-creds`, so you log in once — it
survives restarts and rebuilds. The browser sign-in itself can use email one-time
code, Google SSO, or password. Keep `ANTHROPIC_API_KEY` empty so the subscription
(not a metered key) is used.

---

## Everyday commands

| Task | macOS | Windows | Portable |
|---|---|---|---|
| Start | `./artex.sh start` | `.\artex-kali.ps1 start` | `docker compose up -d` |
| Rebuild + start | `./artex.sh start --build` | `.\artex-kali.ps1 start -Build` | `docker compose up -d --build` |
| Stop | `./artex.sh stop` | `.\artex-kali.ps1 stop` | `docker compose stop` |
| Status | `./artex.sh status` | `.\artex-kali.ps1 status` | `docker compose ps` |
| Logs | `./artex.sh logs` | `.\artex-kali.ps1 logs` | `docker compose logs -f artex` |
| Shell in container | `./artex.sh shell` | `.\artex-kali.ps1 shell` | `docker compose exec artex bash` |

## Good to know

- **Prompt caching is on by default.** Agents run through persistent Claude Code
  sessions whose history is served from the prompt cache; session state lives under
  the mounted `./data`, so it survives restarts. No configuration needed.
- **Your data persists.** The knowledge graph is in a Postgres volume; transcripts,
  task files, keys, and skills are under `./data`, `./keys`, and `./skills`.
- **Moving an existing graph to another machine** (e.g. Windows → Mac): copy
  `./keys` across and `pg_dump` / restore the Postgres database. A fresh clone
  otherwise starts with an empty graph and a new encryption key.
