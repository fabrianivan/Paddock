package store

import (
	"context"
	"database/sql"
	"errors"
)

// User is a person who can sign in (or the built-in local user of personal mode).
type User struct {
	ID           string         `json:"id"`
	Email        string         `json:"email"` // "" when unknown
	Name         string         `json:"name"`
	IsGroupAdmin bool           `json:"is_group_admin"`
	CreatedAt    float64        `json:"created_at"`
	OIDCIssuer   string         `json:"-"`
	OIDCSubject  string         `json:"-"`
	LastLoginAt  *float64       `json:"last_login_at"`
	Preferences  map[string]any `json:"preferences"`
}

const userColumns = "id, email, name, is_group_admin, created_at, oidc_issuer, oidc_subject, last_login_at, preferences"

type scanner interface{ Scan(dest ...any) error }

func scanUser(row scanner) (*User, error) {
	var u User
	var email, issuer, subject, prefs sql.NullString
	var lastLogin sql.NullFloat64
	if err := row.Scan(&u.ID, &email, &u.Name, &u.IsGroupAdmin, &u.CreatedAt, &issuer, &subject, &lastLogin, &prefs); err != nil {
		return nil, err
	}
	u.Email, u.OIDCIssuer, u.OIDCSubject = email.String, issuer.String, subject.String
	if lastLogin.Valid {
		u.LastLoginAt = &lastLogin.Float64
	}
	if err := fromJSON(prefs, &u.Preferences); err != nil {
		return nil, err
	}
	return &u, nil
}

// GetUser returns the user with that id, or nil.
func (s *Store) GetUser(ctx context.Context, id string) (*User, error) {
	u, err := scanUser(s.queryRow(ctx, "SELECT "+userColumns+" FROM users WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

// EnsureUser creates the user if missing, or refreshes their profile fields. The local user's
// profile is never changed.
func (s *Store) EnsureUser(ctx context.Context, id, email, name string, isGroupAdmin bool) (*User, error) {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		// insert-or-nothing in one statement: two sign-ins of a new person at once can't both insert
		res, err := tx.ExecContext(ctx, s.q("INSERT INTO users (id, email, name, is_group_admin, created_at) VALUES (?, ?, ?, ?, ?) "+
			"ON CONFLICT (id) DO NOTHING"), id, nullStr(email), name, isGroupAdmin, s.Now())
		if err != nil {
			return err
		}
		if added, _ := res.RowsAffected(); added == 1 || id == LocalUserID {
			return nil
		}
		_, err = tx.ExecContext(ctx, s.q("UPDATE users SET email = ?, name = ?, is_group_admin = ? WHERE id = ?"),
			nullStr(email), name, isGroupAdmin, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}
