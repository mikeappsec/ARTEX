<#
.SYNOPSIS
    LEGACY / FALLBACK: native-Windows run of the ARTEX stack. The primary, supported
    way to run ARTEX is now the Kali-based container: `docker compose up -d --build`
    (see README "Run with Docker"). This script is kept only as a Windows fallback;
    it runs the backend natively, so the agents' Bash tool degrades to Git
    Bash/PowerShell and interactive PTY sessions are unavailable.

    Start / stop / restart the full ARTEX local stack (Postgres + backend + frontend)
    with all state persisted across restarts.

.DESCRIPTION
    - Postgres runs in Docker with its data in a named volume (PG_VOLUME). "stop"
      only stops the container (never removes it), so the admin account and the
      active LLM profile survive restarts.
    - The backend runs natively (artex-dev.exe) so the Claude subscription CLI is
      reachable; ANTHROPIC_API_KEY is cleared for it so it uses the subscription,
      not a metered key.
    - The frontend runs as "next dev" on a fixed port.
    - All launched processes are detached, so they outlive the shell that started
      them. Config is read from artex-stack.env next to this script.

.EXAMPLE
    .\artex-stack.ps1 start
    .\artex-stack.ps1 stop
    .\artex-stack.ps1 restart
    .\artex-stack.ps1 status
    .\artex-stack.ps1 start -Build   # force a backend rebuild first
#>
[CmdletBinding()]
param(
    [Parameter(Position = 0)]
    [ValidateSet('start', 'stop', 'restart', 'status')]
    [string]$Action = 'status',
    [switch]$Build
)

# 'Continue', not 'Stop': in Windows PowerShell 5.1, stderr from a native command
# (taskkill on a stale PID, docker while the engine is down) becomes a terminating
# NativeCommandError under 'Stop' even when redirected. Failures are handled
# explicitly below via exit codes and throw.
$ErrorActionPreference = 'Continue'
$Root     = $PSScriptRoot
$StateDir = Join-Path $Root '.stack'
$LogDir   = Join-Path $StateDir 'logs'
$PidDir   = Join-Path $StateDir 'pids'
$EnvFile  = Join-Path $Root 'artex-stack.env'

function Load-Config {
    $cfg = @{
        POSTGRES_USER = 'artex'; POSTGRES_PASSWORD = 'artexdev'; POSTGRES_DB = 'artex'
        PG_PORT = '5432'; PG_CONTAINER = 'artex-pg'; PG_VOLUME = 'artex_pgdata'; PG_IMAGE = 'postgres:16-alpine'
        BACKEND_ADDR = '127.0.0.1:8787'; PROXY_ADDR = '127.0.0.1:8788'; FRONTEND_PORT = '3001'
        FRONTEND_MODE = 'embedded'
        CLAUDE_CLI_PATH = ''
    }
    if (Test-Path $EnvFile) {
        foreach ($line in Get-Content $EnvFile) {
            $t = $line.Trim()
            if ($t -eq '' -or $t.StartsWith('#')) { continue }
            $i = $t.IndexOf('=')
            if ($i -lt 1) { continue }
            $cfg[$t.Substring(0, $i).Trim()] = $t.Substring($i + 1).Trim()
        }
    }
    return $cfg
}

function Port-Of([string]$addr) { return ($addr -split ':')[-1] }

function Resolve-Claude([string]$configured) {
    if ($configured -and (Test-Path $configured)) { return $configured }
    $glob = Join-Path $env:USERPROFILE '.vscode\extensions\anthropic.claude-code-*\resources\native-binary\claude.exe'
    $hit = Get-ChildItem $glob -ErrorAction SilentlyContinue | Sort-Object LastWriteTime -Descending | Select-Object -First 1
    if ($hit) { return $hit.FullName }
    $cmd = Get-Command claude.exe -ErrorAction SilentlyContinue
    if ($cmd) { return $cmd.Source }
    return ''
}

function Test-Port([int]$port) {
    try {
        $c = New-Object System.Net.Sockets.TcpClient
        $c.Connect('127.0.0.1', $port); $c.Close(); return $true
    } catch { return $false }
}

function Wait-Port([int]$port, [int]$timeoutSec) {
    for ($i = 0; $i -lt $timeoutSec; $i++) {
        if (Test-Port $port) { return $true }
        Start-Sleep -Seconds 1
    }
    return $false
}

function Free-Port([int]$port) {
    $conns = Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue
    foreach ($c in $conns) {
        if ($c.OwningProcess) { cmd /c "taskkill /T /F /PID $($c.OwningProcess)" *> $null }
    }
}

function Kill-PidFile([string]$name) {
    $pf = Join-Path $PidDir $name
    if (Test-Path $pf) {
        $savedPid = (Get-Content $pf -ErrorAction SilentlyContinue | Select-Object -First 1)
        if ($savedPid) { cmd /c "taskkill /T /F /PID $savedPid" *> $null }
        Remove-Item $pf -ErrorAction SilentlyContinue
    }
}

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

function Start-Postgres($cfg) {
    $exists = (docker ps -a --filter "name=^$($cfg.PG_CONTAINER)$" --format '{{.Names}}')
    if ($exists -eq $cfg.PG_CONTAINER) {
        docker start $cfg.PG_CONTAINER *> $null
    } else {
        Write-Host "[pg] creating container $($cfg.PG_CONTAINER) on volume $($cfg.PG_VOLUME)"
        docker run -d --name $cfg.PG_CONTAINER `
            -e "POSTGRES_USER=$($cfg.POSTGRES_USER)" `
            -e "POSTGRES_PASSWORD=$($cfg.POSTGRES_PASSWORD)" `
            -e "POSTGRES_DB=$($cfg.POSTGRES_DB)" `
            -p "127.0.0.1:$($cfg.PG_PORT):5432" `
            -v "$($cfg.PG_VOLUME):/var/lib/postgresql/data" `
            $cfg.PG_IMAGE *> $null
    }
    for ($i = 0; $i -lt 30; $i++) {
        docker exec $cfg.PG_CONTAINER pg_isready -U $cfg.POSTGRES_USER -d $cfg.POSTGRES_DB *> $null
        if ($LASTEXITCODE -eq 0) { return $true }
        Start-Sleep -Seconds 1
    }
    return $false
}

function Embedded($cfg) { return ($cfg.FRONTEND_MODE -ne 'dev') }

# Builds the static UI (next export) and a backend binary that embeds it, so the
# backend serves the UI itself and no dev server is needed. Slow once; then instant.
function Build-Embedded {
    $web = Join-Path $Root 'web'
    if (-not (Test-Path (Join-Path $web 'node_modules'))) {
        Write-Host '[ui] installing web dependencies (first run)...'
        Push-Location $web
        try { cmd /c 'npm install' | Out-Null } finally { Pop-Location }
    }
    Write-Host '[ui] building static frontend (one-time, can take several minutes)...'
    # Dev-server artifacts (.next/dev) are not used by the build, but their generated
    # types are type-checked by it; a file left half-written by a killed dev server
    # breaks the build. Clear them first.
    $devArtifacts = Join-Path $web '.next\dev'
    if (Test-Path $devArtifacts) { Remove-Item $devArtifacts -Recurse -Force }
    Push-Location $web
    try {
        $env:NEXT_EXPORT = '1'
        cmd /c 'npx --no-install next build' | Out-Host
        if ($LASTEXITCODE -ne 0) { throw 'static frontend build failed' }
    } finally { Remove-Item Env:NEXT_EXPORT -ErrorAction SilentlyContinue; Pop-Location }
    $dist = Join-Path $Root 'server\webui\dist'
    if (Test-Path $dist) { Remove-Item $dist -Recurse -Force }
    New-Item -ItemType Directory -Force -Path (Split-Path $dist) | Out-Null
    Copy-Item (Join-Path $web 'out') $dist -Recurse
    Write-Host '[ui] building backend with embedded UI (artex-ui.exe)...'
    Push-Location $Root
    try {
        go build -tags embedui -o artex-ui.exe ./cmd/artex
        if ($LASTEXITCODE -ne 0) { throw 'embedded backend build failed' }
    } finally { Pop-Location }
}

function Start-Backend($cfg, $claude) {
    if (Embedded $cfg) {
        $exe = Join-Path $Root 'artex-ui.exe'
        if ($Build -or -not (Test-Path $exe)) { Build-Embedded }
    } else {
        $exe = Join-Path $Root 'artex-dev.exe'
        if ($Build -or -not (Test-Path $exe)) {
            Write-Host '[backend] building artex-dev.exe ...'
            Push-Location $Root
            try { go build -o artex-dev.exe ./cmd/artex } finally { Pop-Location }
        }
    }
    $env:ARTEX_PG_DSN  = "postgres://$($cfg.POSTGRES_USER):$($cfg.POSTGRES_PASSWORD)@127.0.0.1:$($cfg.PG_PORT)/$($cfg.POSTGRES_DB)?sslmode=disable"
    $env:CLAUDE_CLI_PATH = $claude
    if ($cfg.CLAUDECLI_DEBUG -and $cfg.CLAUDECLI_DEBUG -ne '0') { $env:ARTEX_CLAUDECLI_DEBUG = '1' }
    else { Remove-Item Env:ARTEX_CLAUDECLI_DEBUG -ErrorAction SilentlyContinue }
    # Shell for the agents' Bash tool (vendored norma patch): blank = Git Bash if
    # installed, "powershell" = Windows PowerShell 5.1, or a path to a bash.exe.
    if ($cfg.NORMA_SHELL) { $env:NORMA_SHELL = $cfg.NORMA_SHELL }
    else { Remove-Item Env:NORMA_SHELL -ErrorAction SilentlyContinue }
    Remove-Item Env:ANTHROPIC_API_KEY -ErrorAction SilentlyContinue   # force the subscription path
    $p = Start-Process -FilePath $exe `
        -ArgumentList @('-addr', $cfg.BACKEND_ADDR, '-proxy', $cfg.PROXY_ADDR) `
        -WorkingDirectory $Root -WindowStyle Hidden -PassThru `
        -RedirectStandardOutput (Join-Path $LogDir 'backend.out.log') `
        -RedirectStandardError  (Join-Path $LogDir 'backend.err.log')
    $p.Id | Out-File (Join-Path $PidDir 'backend.pid') -Encoding ascii
}

function Start-Frontend($cfg) {
    $web = Join-Path $Root 'web'
    if (-not (Test-Path (Join-Path $web 'node_modules'))) {
        Write-Host '[frontend] installing web dependencies (first run)...'
        Push-Location $web
        try { cmd /c 'npm install' | Out-Null } finally { Pop-Location }
    }
    $env:AUTOPENTEST_API = "http://localhost:$(Port-Of $cfg.BACKEND_ADDR)"
    $npm = (Get-Command npm.cmd -ErrorAction SilentlyContinue).Source
    if (-not $npm) { $npm = 'npm.cmd' }
    $p = Start-Process -FilePath $npm `
        -ArgumentList @('run', 'dev', '--', '-p', $cfg.FRONTEND_PORT) `
        -WorkingDirectory $web -WindowStyle Hidden -PassThru `
        -RedirectStandardOutput (Join-Path $LogDir 'frontend.out.log') `
        -RedirectStandardError  (Join-Path $LogDir 'frontend.err.log')
    $p.Id | Out-File (Join-Path $PidDir 'frontend.pid') -Encoding ascii
}

function Start-Stack($cfg) {
    New-Item -ItemType Directory -Force -Path $LogDir, $PidDir | Out-Null
    $claude = Resolve-Claude $cfg.CLAUDE_CLI_PATH
    if ($claude) { Write-Host "[claude] subscription CLI: $claude" }
    else { Write-Warning 'claude binary not found; the claude-cli LLM profile will fail until CLAUDE_CLI_PATH is set in artex-stack.env' }

    Ensure-Docker
    Write-Host '[clean] freeing fixed ports...'
    Free-Port ([int](Port-Of $cfg.BACKEND_ADDR))
    Free-Port ([int](Port-Of $cfg.PROXY_ADDR))
    Free-Port ([int]$cfg.FRONTEND_PORT)

    Write-Host '[pg] starting postgres...'
    if (-not (Start-Postgres $cfg)) { throw 'postgres did not become ready' }

    Write-Host '[backend] starting...'
    Start-Backend $cfg $claude
    if (-not (Wait-Port ([int](Port-Of $cfg.BACKEND_ADDR)) 90)) {
        throw "backend did not open $(Port-Of $cfg.BACKEND_ADDR) (see $LogDir\backend.err.log)"
    }

    if (-not (Embedded $cfg)) {
        Write-Host '[frontend] starting dev server...'
        Start-Frontend $cfg
        if (-not (Wait-Port ([int]$cfg.FRONTEND_PORT) 120)) {
            Write-Warning "frontend not listening yet on $($cfg.FRONTEND_PORT); it may still be compiling (see $LogDir\frontend.out.log)"
        }
    }
    Write-Host ''
    Show-Status $cfg
}

function Stop-Stack($cfg) {
    Write-Host '[stop] stopping frontend + backend...'
    Kill-PidFile 'frontend.pid'
    Kill-PidFile 'backend.pid'
    Free-Port ([int]$cfg.FRONTEND_PORT)
    Free-Port ([int](Port-Of $cfg.BACKEND_ADDR))
    Free-Port ([int](Port-Of $cfg.PROXY_ADDR))
    Get-Process artex-dev, artex-ui -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
    if (Docker-Up) {
        Write-Host '[stop] stopping postgres (data preserved in the volume)...'
        docker stop $cfg.PG_CONTAINER *> $null
    } else {
        Write-Host '[stop] docker engine not running; postgres already stopped'
    }
    Write-Host '[stop] done.'
}

function Show-Status($cfg) {
    $bePort = [int](Port-Of $cfg.BACKEND_ADDR)
    $pg = 'down'
    if (Docker-Up) {
        $st = (docker ps --filter "name=^$($cfg.PG_CONTAINER)$" --format '{{.Status}}')
        if ($st) { $pg = $st }
    } else { $pg = 'down (docker engine not running)' }
    $beUp = if (Test-Port $bePort) { 'UP' } else { 'down' }
    Write-Host ("ARTEX stack status  (frontend mode: {0})" -f $(if (Embedded $cfg) { 'embedded' } else { 'dev' }))
    Write-Host '------------------'
    Write-Host ("  postgres : {0}" -f $pg)
    Write-Host ("  backend  : {0,-4} http://{1}/api/health" -f $beUp, $cfg.BACKEND_ADDR)
    if (Embedded $cfg) {
        $uiUrl = "http://localhost:$bePort"; $uiUp = $beUp
        Write-Host ("  ui       : {0,-4} {1}  (served by the backend)" -f $uiUp, $uiUrl)
    } else {
        $uiUrl = "http://localhost:$($cfg.FRONTEND_PORT)"
        $uiUp = if (Test-Port ([int]$cfg.FRONTEND_PORT)) { 'UP' } else { 'down' }
        Write-Host ("  ui       : {0,-4} {1}  (next dev)" -f $uiUp, $uiUrl)
    }
    if ($uiUp -eq 'UP') {
        Write-Host ''
        Write-Host ("  Open {0}  (login: user ARTEX)" -f $uiUrl)
    }
}

$cfg = Load-Config
switch ($Action) {
    'start'   { Start-Stack $cfg }
    'stop'    { Stop-Stack $cfg }
    'restart' { Stop-Stack $cfg; Start-Sleep -Seconds 2; Start-Stack $cfg }
    'status'  { Show-Status $cfg }
}
