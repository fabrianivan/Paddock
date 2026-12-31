package store

import (
	"context"
	"encoding/json"

	"github.com/code-alchemica/alchemica/internal/pystr"
)

// Actor is who did something worth an audit entry. A nil *Actor is alchemica itself.
type Actor struct {
	UserID string
	Email  string // or, for someone who isn't a user (yet), whatever names them
	Name   string
}

// AuditEntry is what Audit records besides who and what.
type AuditEntry struct {
	Workspace string
	Target    string
	Detail    map[string]any
	IP        string
}

// Audit appends to the audit log.
func (s *Store) Audit(ctx context.Context, actor *Actor, action string, e AuditEntry) error {
	var actorID any
	email := ""
	if actor != nil {
		if actor.UserID != "" {
			actorID = actor.UserID
		}
		email = actor.Email
		if email == "" {
			email = actor.Name
		}
	}
	detail := e.Detail
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, "INSERT INTO audit (at, actor_id, actor_email, action, workspace, target, detail, ip) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		s.Now(), actorID, pystr.Head(email, 320), action, e.Workspace, pystr.Head(e.Target, 200), string(raw), pystr.Head(e.IP, 64))
	return err
}

// PruneAudit drops audit entries older than a moment (Unix seconds) and says how many.
func (s *Store) PruneAudit(ctx context.Context, olderThan float64) (int64, error) {
	res, err := s.exec(ctx, "DELETE FROM audit WHERE at < ?", olderThan)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
