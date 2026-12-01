package agent

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/mailbox"
	actool "github.com/Autumn-27/norma/tool"
)

// Mailbox tools: let a worker provision a throwaway inbox and read it, so it can
// complete a target's account-registration flow (confirmation link / OTP) end to
// end instead of asking the operator for credentials. The network calls happen in
// the backend (see package mailbox) — the worker's own egress is gated to the
// in-scope target, so an agent curl to the mail service would be blocked.

// Settings keys for the mailbox backends (also written by the server settings API).
const (
	SettingMailboxDisableDisposable = "mailbox_disable_disposable"  // "true" to turn mail.tm off
	SettingMailboxDisposableBaseURL = "mailbox_disposable_base_url" // override the temp-mail API base
	SettingMailboxIMAPHost          = "mailbox_imap_host"
	SettingMailboxIMAPPort          = "mailbox_imap_port"
	SettingMailboxIMAPUsername      = "mailbox_imap_username"
	SettingMailboxIMAPPassword      = "mailbox_imap_password" // secret (db/secrets.go)
	SettingMailboxDomain            = "mailbox_domain"        // catch-all domain for owned inboxes
)

// mailboxConfig reads the backend config from app settings.
func (t *ToolSet) mailboxConfig() mailbox.Config {
	get := func(key string) string {
		if t.ts == nil {
			return ""
		}
		v, ok, err := t.ts.GetSetting(key)
		if err != nil || !ok {
			return ""
		}
		return strings.TrimSpace(v)
	}
	port, _ := strconv.Atoi(get(SettingMailboxIMAPPort))
	return mailbox.Config{
		DisableDisposable: get(SettingMailboxDisableDisposable) == "true",
		DisposableBaseURL: get(SettingMailboxDisposableBaseURL),
		IMAPHost:          get(SettingMailboxIMAPHost),
		IMAPPort:          port,
		IMAPUsername:      get(SettingMailboxIMAPUsername),
		IMAPPassword:      get(SettingMailboxIMAPPassword),
		MailDomain:        get(SettingMailboxDomain),
	}
}

// requireTaskID resolves the task id, mirroring the credential tools' guard.
func (t *ToolSet) requireTaskID(tool string) (int64, *actool.Result) {
	if t.ts == nil {
		r := actool.Errorf(tool + " is not enabled: task store is not initialized")
		return 0, &r
	}
	taskID := t.taskID
	if taskID <= 0 {
		var err error
		taskID, err = t.ts.TaskID()
		if err != nil || taskID <= 0 {
			r := actool.Errorf(tool + " is only available inside a task")
			return 0, &r
		}
		t.taskID = taskID
	}
	return taskID, nil
}

func (t *ToolSet) createMailbox() actool.CoreTool {
	return writeTool(
		"create_mailbox",
		"Provision a throwaway email inbox for this task so you can register an account on the target and receive its confirmation link / OTP yourself (no need to ask the operator). Flow: read the target's official signup/docs → create_mailbox → submit the signup with the returned address → read_mailbox for the confirm link or code → complete it → save_task_credential.\n"+
			"kind: 'auto' (default — disposable temp-mail; falls back to the operator's owned domain if disposable is off), 'disposable' (temp-mail service), or 'owned' (operator catch-all domain over IMAP; use this when the target rejects disposable-email domains).\n"+
			"Returns: {mailbox_id, address, provider}. Poll it later with read_mailbox{mailbox_id}.",
		obj(map[string]any{
			"kind": str("'auto' (default), 'disposable', or 'owned'"),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Kind string `json:"kind"`
			}
			_ = json.Unmarshal(in, &a)
			taskID, bad := t.requireTaskID("create_mailbox")
			if bad != nil {
				return *bad, nil
			}
			cfg := t.mailboxConfig()
			h, err := mailbox.Create(ctx, cfg, a.Kind)
			if err != nil {
				return actool.Errorf("create_mailbox failed: " + err.Error()), nil
			}
			rec, err := t.ts.CreateTaskMailbox(taskID, h.Address, h.Provider, h.Auth)
			if err != nil {
				return actool.Errorf("create_mailbox: could not persist the mailbox: " + err.Error()), nil
			}
			return jsonResult(map[string]any{
				"mailbox_id": rec.ID,
				"address":    rec.Address,
				"provider":   rec.Provider,
				"note":       "register the target account with this address, then call read_mailbox{mailbox_id:" + strconv.FormatInt(rec.ID, 10) + "} to read the confirmation link/OTP",
			})
		})
}

func (t *ToolSet) readMailbox() actool.CoreTool {
	return writeTool(
		"read_mailbox",
		"Read a mailbox created with create_mailbox: returns received emails with their verification links and OTP codes already extracted. Identify the mailbox by mailbox_id (preferred) or address; if the task has exactly one mailbox, either may be omitted.\n"+
			"wait_seconds: how long to wait for a message to arrive (0 = check once; capped at 120). Use ~30–60s right after triggering a signup email.\n"+
			"Returns: {address, count, messages:[{from, subject, links[], codes[], text, received_at}]}.",
		obj(map[string]any{
			"mailbox_id":   intp("the mailbox id returned by create_mailbox"),
			"address":      str("the mailbox address (alternative to mailbox_id)"),
			"wait_seconds": intp("seconds to wait for a message (0 = once, max 120)"),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				MailboxID   int64  `json:"mailbox_id"`
				Address     string `json:"address"`
				WaitSeconds int    `json:"wait_seconds"`
			}
			_ = json.Unmarshal(in, &a)
			taskID, bad := t.requireTaskID("read_mailbox")
			if bad != nil {
				return *bad, nil
			}

			rec, errMsg := t.resolveMailbox(taskID, a.MailboxID, a.Address)
			if errMsg != "" {
				return actool.Errorf(errMsg), nil
			}
			cfg := t.mailboxConfig()
			h := mailbox.Handle{Address: rec.Address, Provider: rec.Provider, Auth: rec.Auth}

			wait := a.WaitSeconds
			if wait < 0 {
				wait = 0
			}
			if wait > 120 {
				wait = 120
			}
			deadline := time.Now().Add(time.Duration(wait) * time.Second)
			for {
				msgs, err := mailbox.Poll(ctx, cfg, h)
				if err != nil {
					return actool.Errorf("read_mailbox failed: " + err.Error()), nil
				}
				if len(msgs) > 0 || !time.Now().Before(deadline) {
					return jsonResult(map[string]any{
						"address":  rec.Address,
						"count":    len(msgs),
						"messages": msgs,
					})
				}
				select {
				case <-ctx.Done():
					return actool.Errorf("read_mailbox cancelled"), nil
				case <-time.After(5 * time.Second):
				}
			}
		})
}

// resolveMailbox picks the mailbox by id, by address, or (when the task has exactly
// one) implicitly. Returns an error message string when it cannot.
func (t *ToolSet) resolveMailbox(taskID, id int64, address string) (db.TaskMailbox, string) {
	address = strings.TrimSpace(address)
	switch {
	case id > 0:
		rec, err := t.ts.TaskMailbox(taskID, id)
		if err != nil {
			return db.TaskMailbox{}, "read_mailbox: " + err.Error()
		}
		return rec, ""
	case address != "":
		rec, err := t.ts.TaskMailboxByAddress(taskID, address)
		if err != nil {
			return db.TaskMailbox{}, "read_mailbox: " + err.Error()
		}
		return rec, ""
	default:
		list, err := t.ts.TaskMailboxes(taskID)
		if err != nil {
			return db.TaskMailbox{}, "read_mailbox: " + err.Error()
		}
		switch len(list) {
		case 0:
			return db.TaskMailbox{}, "read_mailbox: no mailbox exists for this task yet — call create_mailbox first"
		case 1:
			return list[0], ""
		default:
			return db.TaskMailbox{}, "read_mailbox: this task has several mailboxes — pass mailbox_id or address to choose one"
		}
	}
}
