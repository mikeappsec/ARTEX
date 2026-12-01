package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// TaskMailbox is a throwaway inbox provisioned for a task so the agent can
// complete a target's registration flow (receive the confirmation link / OTP)
// without a human. See the mailbox package for the backends.
//
// Auth carries the provider's read credential (e.g. the mail.tm bearer token) so
// the inbox can be polled again after a context roll-over. It is a disposable
// per-inbox token, not operator/user data, and is cleared when the task is deleted.
type TaskMailbox struct {
	ID        int64           `json:"id"`
	TaskID    int64           `json:"task_id"`
	Address   string          `json:"address"`
	Provider  string          `json:"provider"`
	Auth      json.RawMessage `json:"-"` // never echoed to the UI
	CreatedAt time.Time       `json:"created_at"`
}

// CreateTaskMailbox records a provisioned mailbox. The (task_id, address) pair is
// unique; re-recording the same address updates its auth in place.
func (d *DB) CreateTaskMailbox(taskID int64, address, provider string, auth json.RawMessage) (TaskMailbox, error) {
	address = strings.TrimSpace(address)
	if taskID <= 0 || address == "" || provider == "" {
		return TaskMailbox{}, errors.New("task mailbox needs a task, address and provider")
	}
	if len(auth) == 0 {
		auth = json.RawMessage("{}")
	}
	var m TaskMailbox
	err := d.QueryRow(`
		INSERT INTO task_mailboxes (task_id, address, provider, auth)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (task_id, address) DO UPDATE
		SET auth = EXCLUDED.auth, provider = EXCLUDED.provider
		RETURNING id, task_id, address, provider, auth, created_at`,
		taskID, address, provider, []byte(auth)).
		Scan(&m.ID, &m.TaskID, &m.Address, &m.Provider, &m.Auth, &m.CreatedAt)
	return m, err
}

// TaskMailbox fetches one mailbox by id within a task (scoped so a stale id cannot
// cross tasks).
func (d *DB) TaskMailbox(taskID, id int64) (TaskMailbox, error) {
	var m TaskMailbox
	err := d.QueryRow(`
		SELECT id, task_id, address, provider, auth, created_at
		FROM task_mailboxes WHERE id = $1 AND task_id = $2`, id, taskID).
		Scan(&m.ID, &m.TaskID, &m.Address, &m.Provider, &m.Auth, &m.CreatedAt)
	if err == sql.ErrNoRows {
		return TaskMailbox{}, errors.New("mailbox not found")
	}
	return m, err
}

// TaskMailboxByAddress fetches one mailbox by address within a task.
func (d *DB) TaskMailboxByAddress(taskID int64, address string) (TaskMailbox, error) {
	var m TaskMailbox
	err := d.QueryRow(`
		SELECT id, task_id, address, provider, auth, created_at
		FROM task_mailboxes WHERE task_id = $1 AND address = $2`, taskID, strings.TrimSpace(address)).
		Scan(&m.ID, &m.TaskID, &m.Address, &m.Provider, &m.Auth, &m.CreatedAt)
	if err == sql.ErrNoRows {
		return TaskMailbox{}, errors.New("mailbox not found")
	}
	return m, err
}

// TaskMailboxes lists a task's mailboxes, oldest first.
func (d *DB) TaskMailboxes(taskID int64) ([]TaskMailbox, error) {
	rows, err := d.Query(`
		SELECT id, task_id, address, provider, auth, created_at
		FROM task_mailboxes WHERE task_id = $1 ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskMailbox
	for rows.Next() {
		var m TaskMailbox
		if err := rows.Scan(&m.ID, &m.TaskID, &m.Address, &m.Provider, &m.Auth, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Thin ExplorationStore wrappers (the ToolSet holds the task's exploration store,
// mirroring task_credentials.go) + a settings passthrough the mailbox tools use to
// read their backend config.

func (s *ExplorationStore) CreateTaskMailbox(taskID int64, address, provider string, auth json.RawMessage) (TaskMailbox, error) {
	return s.db.CreateTaskMailbox(taskID, address, provider, auth)
}

func (s *ExplorationStore) TaskMailbox(taskID, id int64) (TaskMailbox, error) {
	return s.db.TaskMailbox(taskID, id)
}

func (s *ExplorationStore) TaskMailboxByAddress(taskID int64, address string) (TaskMailbox, error) {
	return s.db.TaskMailboxByAddress(taskID, address)
}

func (s *ExplorationStore) TaskMailboxes(taskID int64) ([]TaskMailbox, error) {
	return s.db.TaskMailboxes(taskID)
}

// GetSetting exposes the app settings store to tool handlers (decrypts secret
// settings), so the mailbox tools can read their backend config.
func (s *ExplorationStore) GetSetting(key string) (string, bool, error) {
	return s.db.GetSetting(key)
}
