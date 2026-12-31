// Package principal describes the person behind a request, and the access rules for jobs.
//
//   - Everyone sees and acts on their own jobs.
//   - A company (workspace) admin also sees every job in that company and can cancel them.
//   - A group admin sees and can act on everything.
//
// Personal mode runs as the built-in local user, a group admin of every company.
package principal

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/pystr"
	"github.com/code-alchemica/alchemica/internal/store"
)

// Membership is a person's role in one company.
type Membership struct {
	Workspace string // the workspace id
	Role      string // "member" | "admin"
}

// Roles are a person's company roles, in the order alchemica.toml lists the companies. As JSON
// they are an object {company: role} that keeps that order, as the Python version's dict did:
// the web app lists them as it gets them.
type Roles []Membership

// Role is the person's role in a company, or "".
func (r Roles) Role(workspace string) string {
	lowered := pystr.Lower(workspace)
	for _, m := range r {
		if m.Workspace == lowered {
			return m.Role
		}
	}
	return ""
}

// MarshalJSON writes {company: role, …} in order.
func (r Roles) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, m := range r {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(m.Workspace)
		v, _ := json.Marshal(m.Role)
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// Principal is who is asking.
type Principal struct {
	UserID       string
	Email        string // "" when unknown
	Name         string
	IsGroupAdmin bool
	roles        Roles // workspace ids in lower case
}

// New builds a principal. Workspace ids are matched without regard to case; a company listed
// twice keeps its first place and its last role.
func New(userID, email, name string, isGroupAdmin bool, roles ...Membership) *Principal {
	out := make(Roles, 0, len(roles))
	for _, m := range roles {
		if m.Role != "member" && m.Role != "admin" {
			panic("unknown role: " + m.Role)
		}
		id := pystr.Lower(m.Workspace)
		if i := slices.IndexFunc(out, func(x Membership) bool { return x.Workspace == id }); i >= 0 {
			out[i].Role = m.Role
			continue
		}
		out = append(out, Membership{Workspace: id, Role: m.Role})
	}
	return &Principal{UserID: userID, Email: email, Name: name, IsGroupAdmin: isGroupAdmin, roles: out}
}

// Memberships returns the person's explicit company roles (not what being a group admin implies).
func (p *Principal) Memberships() Roles { return slices.Clone(p.roles) }

// MemberOf reports whether the person may work in a company.
func (p *Principal) MemberOf(workspace string) bool {
	return p.IsGroupAdmin || p.roles.Role(workspace) != ""
}

// ExplicitMember reports whether the person belongs to a company in their own right, not merely
// through being a group admin.
func (p *Principal) ExplicitMember(workspace string) bool { return p.roles.Role(workspace) != "" }

// AdminOf reports whether the person administers a company.
func (p *Principal) AdminOf(workspace string) bool {
	return p.IsGroupAdmin || p.roles.Role(workspace) == "admin"
}

// AdminWorkspaces lists the companies the person explicitly administers, in config order.
func (p *Principal) AdminWorkspaces() []string {
	var out []string
	for _, m := range p.roles {
		if m.Role == "admin" {
			out = append(out, m.Workspace)
		}
	}
	return out
}

// IsAdmin reports whether the person administers anything (the admin page is for them).
func (p *Principal) IsAdmin() bool { return p.IsGroupAdmin || len(p.AdminWorkspaces()) > 0 }

// VisibleWorkspaces returns the companies the person may work in, in config order.
func (p *Principal) VisibleWorkspaces(s *config.Settings) []*config.Workspace {
	var out []*config.Workspace
	for _, ws := range s.Workspaces {
		if p.MemberOf(ws.ID) {
			out = append(out, ws)
		}
	}
	return out
}

// Owns reports whether a job with this owner belongs to the person.
func (p *Principal) Owns(ownerID string) bool {
	if ownerID == "" {
		ownerID = store.LocalUserID
	}
	return ownerID == p.UserID
}

// CanSee reports whether the person may look at a job.
func (p *Principal) CanSee(ownerID, workspace string) bool {
	return p.Owns(ownerID) || p.AdminOf(workspace)
}

// CanAct covers approve, retry, follow up and running steps: things that push or spend as the owner.
func (p *Principal) CanAct(ownerID string) bool { return p.Owns(ownerID) || p.IsGroupAdmin }

// CanCancel reports whether the person may stop a job.
func (p *Principal) CanCancel(ownerID, workspace string) bool {
	return p.CanAct(ownerID) || p.AdminOf(workspace)
}

// Describe is the person as the API shows them.
func (p *Principal) Describe() map[string]any {
	var email any
	if p.Email != "" {
		email = p.Email
	}
	return map[string]any{"id": p.UserID, "email": email, "name": p.Name, "is_group_admin": p.IsGroupAdmin, "memberships": p.Memberships()}
}

// Local is you in personal mode: admin of every configured company.
func Local(s *config.Settings) *Principal {
	var roles []Membership
	for _, ws := range s.Workspaces {
		roles = append(roles, Membership{ws.ID, "admin"})
	}
	return New(store.LocalUserID, "", "You", true, roles...)
}

// ForUser builds the principal of a signed-in person:
//   - group admin if listed in [group] admins;
//   - company roles from each workspace's email_domains / admins / members;
//   - member of every company in siteWorkspaces: the ones whose Jira site their connected
//     Atlassian account can open.
func ForUser(s *config.Settings, u *store.User, siteWorkspaces []string) *Principal {
	email := pystr.Lower(u.Email)
	var roles []Membership
	for _, ws := range s.Workspaces {
		role := ""
		if email != "" {
			role = ws.RoleFor(email)
		}
		if role == "" {
			for _, id := range siteWorkspaces {
				if pystr.EqualLower(id, ws.ID) {
					role = "member"
				}
			}
		}
		if role != "" {
			roles = append(roles, Membership{ws.ID, role})
		}
	}
	name := u.Name
	if name == "" {
		name = email
	}
	admin := false
	if email != "" {
		for _, a := range s.Group.Admins {
			if a == email {
				admin = true
			}
		}
	}
	return New(u.ID, email, name, admin, roles...)
}
