#!/usr/bin/env bash
# ARTEX Docker stack helper for macOS / Linux.
# (Windows users: use artex-kali.ps1 instead.)
#
#   ./artex.sh start [--build]   start the stack (optionally rebuild the image)
#   ./artex.sh login             one-time Claude subscription login (writes ./claude-creds)
#   ./artex.sh verify            check the subscription works
#   ./artex.sh stop | restart | down | status | logs | shell | build
#
# First run:  ./artex.sh start --build   then   ./artex.sh login
set -euo pipefail
cd "$(dirname "$0")"

COMPOSE="docker compose"
UI_URL="http://localhost:8787"

ensure_env() {
  if [[ ! -f .env ]]; then
    cp .env.example .env
    echo "· created .env from .env.example — set POSTGRES_PASSWORD before real use."
  fi
  mkdir -p claude-creds keys data
}

cmd="${1:-help}"; shift || true
case "$cmd" in
  start|up)
    ensure_env
    build=""
    [[ "${1:-}" == "--build" || "${1:-}" == "-b" ]] && build="--build"
    $COMPOSE up -d $build
    echo "· ARTEX UI: ${UI_URL}  (login user: ARTEX)"
    echo "· if this is a fresh login, run: ./artex.sh login"
    ;;
  stop)      $COMPOSE stop ;;
  restart)   $COMPOSE restart ;;
  down)      $COMPOSE down ;;
  status|ps) $COMPOSE ps ;;
  logs)      $COMPOSE logs -f --tail=200 "${1:-artex}" ;;
  shell|sh)  $COMPOSE exec artex bash ;;
  login)     # headless subscription login: prints a URL to open on your Mac, you
             # authorize and paste the code back; token lands in ./claude-creds
             $COMPOSE exec -it artex claude setup-token ;;
  verify)    $COMPOSE exec artex claude -p 'say ok' ;;
  build)     $COMPOSE build ;;
  help|-h|--help|*)
    sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'
    ;;
esac
