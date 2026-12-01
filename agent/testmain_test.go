package agent

import (
	"database/sql"
	"os"
	"testing"

	"github.com/Autumn-27/artex/db"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// TestMain acquires a PostgreSQL advisory lock (7337741002) for the entire
// agent test suite so cross-package DELETE cleanup races with db/server
// packages are avoided when running `go test ./...`.
func TestMain(m *testing.M) {
	// The claude-cli backend persists session state and learned prompt prefixes
	// under its sessions root; keep tests off the real one. (os.Exit skips
	// defers, so the temp root is removed by run itself.)
	run := m.Run
	if os.Getenv(claudeSessionsDirEnv) == "" {
		if dir, err := os.MkdirTemp("", "artex-test-sessions-"); err == nil {
			os.Setenv(claudeSessionsDirEnv, dir)
			run = func() int { code := m.Run(); os.RemoveAll(dir); return code }
		}
	}
	// Own database per package (#80): with separate databases, packages stop
	// contending on shared tables and the advisory lock below stops
	// serializing go test ./... across packages.
	db.SuffixTestDatabase("agent")
	dsn, _, err := db.DSN()
	if err != nil {
		os.Exit(run())
	}
	conn, err := sql.Open("pgx", dsn)
	if err != nil || conn.Ping() != nil {
		os.Exit(run())
	}
	defer conn.Close()
	if _, err := conn.Exec(`SELECT pg_advisory_lock(7337741002)`); err != nil {
		os.Exit(run())
	}
	defer conn.Exec(`SELECT pg_advisory_unlock(7337741002)`) //nolint:errcheck
	os.Exit(run())
}
