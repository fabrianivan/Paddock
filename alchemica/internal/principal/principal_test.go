package principal

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/store"
)

func settings() *config.Settings {
	s := config.New()
	alch, acme := config.NewWorkspace("alchemica"), config.NewWorkspace("Acme")
	alch.EmailDomains, alch.Admins = []string{"alchemica.test"}, []string{"lead@alchemica.test"}
	acme.Members = []string{"carol@acme.test"}
	s.Workspaces = []*config.Workspace{alch, acme}
	s.Group.Admins = []string{"gina@alchemica.test"}
	return s
}

func TestWhoCanSeeAndDoWhat(t *testing.T) {
	s := settings()
	alice := ForUser(s, &store.User{ID: "u-alice", Email: "Alice@alchemica.test", Name: "Alice"}, nil)
	lead := ForUser(s, &store.User{ID: "u-lead", Email: "lead@alchemica.test"}, nil)
	gina := ForUser(s, &store.User{ID: "u-gina", Email: "gina@alchemica.test", Name: "Gina"}, nil)
	erin := ForUser(s, &store.User{ID: "u-erin", Email: "erin@partners.test"}, []string{"acme"}) // her Atlassian account opens Acme's Jira
	nobody := ForUser(s, &store.User{ID: "u-x", Email: "x@elsewhere.test"}, nil)

	if !alice.MemberOf("ALCHEMICA") || alice.MemberOf("acme") || alice.AdminOf("alchemica") || alice.IsAdmin() || alice.Email != "alice@alchemica.test" {
		t.Errorf("alice: %+v", alice)
	}
	if !lead.AdminOf("alchemica") || lead.IsGroupAdmin || !lead.IsAdmin() || lead.Name != "lead@alchemica.test" {
		t.Errorf("lead: %+v", lead)
	}
	if !gina.IsGroupAdmin || !gina.MemberOf("acme") || gina.ExplicitMember("acme") || !gina.ExplicitMember("alchemica") {
		t.Errorf("gina: %+v", gina)
	}
	if !erin.MemberOf("Acme") || erin.MemberOf("alchemica") || len(nobody.Memberships()) != 0 {
		t.Errorf("erin: %+v nobody: %+v", erin, nobody)
	}
	if got := len(gina.VisibleWorkspaces(s)); got != 2 {
		t.Errorf("gina sees %d companies", got)
	}
	if got := alice.VisibleWorkspaces(s); len(got) != 1 || got[0].ID != "alchemica" {
		t.Errorf("alice sees %v", got)
	}

	// a job of Alice's in alchemica
	owner, ws := "u-alice", "alchemica"
	for name, c := range map[string]struct {
		p                *Principal
		see, act, cancel bool
	}{
		"owner":                    {alice, true, true, true},
		"company admin":            {lead, true, false, true},
		"group admin":              {gina, true, true, true},
		"another company's member": {erin, false, false, false},
		"outsider":                 {nobody, false, false, false},
	} {
		if c.p.CanSee(owner, ws) != c.see || c.p.CanAct(owner) != c.act || c.p.CanCancel(owner, ws) != c.cancel {
			t.Errorf("%s: see=%v act=%v cancel=%v", name, c.p.CanSee(owner, ws), c.p.CanAct(owner), c.p.CanCancel(owner, ws))
		}
	}
	d := alice.Describe()
	if d["id"] != "u-alice" || d["email"] != "alice@alchemica.test" || d["memberships"].(Roles).Role("alchemica") != "member" {
		t.Errorf("describe: %v", d)
	}
}

func TestPersonalModeIsAdminOfEverything(t *testing.T) {
	s := settings()
	you := Local(s)
	if you.UserID != store.LocalUserID || !you.IsGroupAdmin || !you.AdminOf("acme") || you.Describe()["email"] != nil || you.Name != "You" {
		t.Errorf("%+v", you)
	}
	if !you.Owns("") || !you.Owns("local") || you.Owns("u-alice") { // jobs without an owner are the local user's
		t.Error("Owns")
	}
}

// Memberships keep the order alchemica.toml lists the companies in, in JSON too, as the Python
// version's did: the header's "Admin · Zeta Co, Beta Co" and the people page follow it.
func TestMembershipsKeepConfigOrder(t *testing.T) {
	s := config.New()
	for _, id := range []string{"zeta", "Beta", "alpha"} {
		ws := config.NewWorkspace(id)
		s.Workspaces = append(s.Workspaces, ws)
	}
	s.Workspaces[0].Admins = []string{"a@x.test"}
	s.Workspaces[1].Admins = []string{"a@x.test"}
	s.Workspaces[2].EmailDomains = []string{"x.test"}
	p := ForUser(s, &store.User{ID: "u-a", Email: "a@x.test"}, nil)
	for range 50 { // a map would come back in a different order now and then
		if got := strings.Join(p.AdminWorkspaces(), ","); got != "zeta,beta" {
			t.Fatalf("admin workspaces: %s", got)
		}
	}
	raw, _ := json.Marshal(p.Describe())
	if !strings.Contains(string(raw), `"memberships":{"zeta":"admin","beta":"admin","alpha":"member"}`) {
		t.Errorf("describe: %s", raw)
	}
	if raw, _ := json.Marshal(New("u", "", "", false).Memberships()); string(raw) != "{}" {
		t.Errorf("no memberships: %s", raw)
	}
	// a company listed twice keeps its first place and its last role
	if got := New("u", "", "", false, Membership{"a", "member"}, Membership{"b", "member"}, Membership{"A", "admin"}).Memberships(); fmt.Sprint(got) != "[{a admin} {b member}]" {
		t.Errorf("repeated company: %v", got)
	}
}

// Company ids are lowered as Python and the web app lowered them, so a membership found by one
// is found by the other ("İstanbul" is "i\u0307stanbul", not "istanbul").
func TestMembershipsUseFullCaseMapping(t *testing.T) {
	s := config.New()
	ist := config.NewWorkspace("İstanbul")
	ist.Admins = []string{"ayse@ist.example"}
	s.Workspaces = []*config.Workspace{ist}
	p := ForUser(s, &store.User{ID: "u", Email: "Ayse@ist.example"}, nil)
	if !p.AdminOf("İstanbul") || !p.MemberOf("i\u0307stanbul") || len(p.VisibleWorkspaces(s)) != 1 {
		t.Errorf("%+v", p.Memberships())
	}
	raw, _ := json.Marshal(p.Describe())
	if !strings.Contains(string(raw), "\"memberships\":{\"i\u0307stanbul\":\"admin\"}") {
		t.Errorf("describe: %s", raw)
	}
}
