<#
.SYNOPSIS
    Start / stop / manage the ARTEX stack running in the Kali Linux container
    (docker compose). This is the PRIMARY, supported way to run ARTEX. The
    execution layer (the agents' Bash tool, interactive PTY sessions, PoC
    runners) runs INSIDE the Kali container, so it has the full Kali toolset.

.DESCRIPTION
    Thin wrapper around `docker compose` for day-to-day use:
      - ensures Docker Desktop is running,
      - makes sure the at-rest keys (secret.key / jwt.key) are in ./keys so the
        container can decrypt the database's stored secrets,
      - refuses to start while the LEGACY native Postgres container (artex-pg)
        is running, because both bind the same volume (artex_pgdata) and two
        Postgres on one data directory corrupts it,
      - the Postgres graph lives in the reused `artex_pgdata` volume and the
        session files in ./data (bind mount) — both survive restarts/rebuilds.

    Do NOT run artex-stack.ps1 (the native Windows fallback) at the same time.

.EXAMPLE
    .\artex-kali.ps1 start           # build if needed, then start (detached)
    .\artex-kali.ps1 start -Build    # force an image rebuild first
    .\artex-kali.ps1 status          # containers + health
    .\artex-kali.ps1 logs            # follow the backend log (Ctrl-C to stop)
    .\artex-kali.ps1 stop            # stop containers (data + volume preserved)
    .\artex-kali.ps1 restart         # restart the backend container
    .\artex-kali.ps1 down            # remove containers (volume + ./data kept)
    .\artex-kali.ps1 shell           # open a bash shell in the artex container
    .\artex-kali.ps1 probe           # test the Claude subscription in-container
#>
[CmdletBinding()]
param(
    [Parameter(Position = 0)]
    [ValidateSet('start', 'stop', 'restart', 'down', 'status', 'logs', 'build', 'shell', 'probe')]
    [string]$Action = 'status',
    [switch]$Build
)

# 'Continue', not 'Stop': native tools (docker/curl) can write to stderr while
# still succeeding; failures are handled explicitly via exit codes below.
$ErrorActionPreference = 'Continue'
$Root = $PSScriptRoot
Set-Location $Root

$BackendUrl = 'http://127.0.0.1:8787'
$NativePg   = 'artex-pg'   # the legacy native-stack Postgres container name

function Docker-Up {
    docker ps *> $null
    return ($LASTEXITCODE -eq 0)
}

function Ensure-Docker {
    if (Docker-Up) { return }
    Write-Host '[docker] engine not reachable; starting Docker Desktop...'
    $dd = Join-Path $env:ProgramFiles 'Docker\Docker\Docker Desktop.exe'
    if (Test-Path $dd) { Start-Process $dd | Out-Null }
    for ($i = 0; $i -lt 60; $i++) {
        Start-Sleep -Seconds 2
        if (Docker-Up) { Write-Host '[docker] engine ready'; return }
    }
    throw 'Docker engine did not become ready (start Docker Desktop manually and retry)'
}

# docker compose (v2) vs legacy docker-compose. Prefer v2.
function Compose {
    param([Parameter(ValueFromRemainingArguments = $true)][string[]]$Args)
    & docker compose @Args
}

function Assert-Env {
    if (-not (Test-Path (Join-Path $Root '.env'))) {
        throw '.env not found. Copy .env.example to .env and set POSTGRES_* (to match the artex_pgdata volume) and CLAUDE_CREDS_DIR.'
    }
}

# The container looks for the at-rest key in /app/keys (mounted ./keys). The
# native run wrote secret.key/jwt.key to the project root; copy them in so the
# container can decrypt the DB's stored secrets and keep sessions valid.
function Ensure-Keys {
    $keysDir = Join-Path $Root 'keys'
    New-Item -ItemType Directory -Force -Path $keysDir | Out-Null
    foreach ($k in 'secret.key', 'jwt.key') {
        $dst = Join-Path $keysDir $k
        $src = Join-Path $Root $k
        if ((-not (Test-Path $dst)) -and (Test-Path $src)) {
            Copy-Item $src $dst
            Write-Host "[keys] copied $k into ./keys (needed by the container to decrypt stored secrets)"
        }
    }
}

# Guard: the legacy native Postgres must not run alongside the compose stack.
function Assert-NoNativePg {
    $running = (docker ps --filter "name=^$NativePg$" --format '{{.Names}}')
    if ($running -eq $NativePg) {
        throw "The legacy native Postgres container '$NativePg' is RUNNING. It shares the artex_pgdata volume with this stack; running both corrupts the database. Stop it first:  .\artex-stack.ps1 stop   (or: docker stop $NativePg)"
    }
}

function Show-Status {
    Ensure-Docker
    Write-Host 'ARTEX (Kali container) status'
    Write-Host '-----------------------------'
    Compose ps
    $health = $null
    try { $health = (Invoke-WebRequest -UseBasicParsing -TimeoutSec 5 "$BackendUrl/api/health").Content } catch {}
    if ($health -match '"ok"\s*:\s*true') {
        Write-Host ''
        Write-Host "  backend : UP   $BackendUrl/api/health"
        Write-Host "  ui      : UP   $BackendUrl   (login: user ARTEX)"
    } else {
        Write-Host ''
        Write-Host "  backend : down/starting  ($BackendUrl/api/health not OK yet — try: .\artex-kali.ps1 logs)"
    }
}

function Start-Stack {
    Ensure-Docker
    Assert-Env
    Assert-NoNativePg
    Ensure-Keys
    if ($Build) {
        Write-Host '[build] rebuilding the artex image (docker compose build)...'
        Compose build artex
        if ($LASTEXITCODE -ne 0) { throw 'image build failed' }
    }
    Write-Host '[start] docker compose up -d (builds on first run)...'
    Compose up -d --build
    if ($LASTEXITCODE -ne 0) { throw 'docker compose up failed (see output above)' }

    # Wait for the backend health endpoint (schema migrates on startup).
    Write-Host '[start] waiting for the backend to become healthy...'
    for ($i = 0; $i -lt 60; $i++) {
        try {
            $h = (Invoke-WebRequest -UseBasicParsing -TimeoutSec 3 "$BackendUrl/api/health").Content
            if ($h -match '"ok"\s*:\s*true') { break }
        } catch {}
        Start-Sleep -Seconds 2
    }
    Write-Host ''
    Show-Status
}

switch ($Action) {
    'start'   { Start-Stack }
    'build'   { Ensure-Docker; Assert-Env; Write-Host '[build] docker compose build artex...'; Compose build artex }
    'stop'    { Ensure-Docker; Write-Host '[stop] docker compose stop (data + volume preserved)...'; Compose stop }
    'restart' { Ensure-Docker; Assert-NoNativePg; Ensure-Keys; Write-Host '[restart] restarting the artex container...'; Compose restart artex; Start-Sleep -Seconds 2; Show-Status }
    'down'    { Ensure-Docker; Write-Host '[down] docker compose down (containers removed; artex_pgdata volume + ./data kept)...'; Compose down }
    'status'  { Show-Status }
    'logs'    { Ensure-Docker; Write-Host '[logs] following artex backend (Ctrl-C to stop)...'; Compose logs -f artex }
    'shell'   { Ensure-Docker; Write-Host '[shell] bash in the artex container (exit to leave)...'; Compose exec artex bash }
    'probe'   { Ensure-Docker; Write-Host '[probe] testing the Claude subscription inside the container...'; Compose exec -T artex claude -p 'reply with exactly: OK' }
}
