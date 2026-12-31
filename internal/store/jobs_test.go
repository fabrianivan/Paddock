package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/code-alchemica/alchemica/internal/models"
)

var bg = context.Background()

func spec(ref string) models.JobSpec {
	return models.JobSpec{Source: models.SourceJira, Ref: ref}
}

// test_jobs_events_and_users
func TestJobsEventsAndUsers(t *testing.T) {
	Each(t, func(t *testing.T, st *Store) {
		if _, err := st.EnsureUser(bg, "alice", "alice@alchemica.test", "Alice", false); err != nil {
			t.Fatal(err)
		}
		ws := "alchemica"
		sp := models.JobSpec{Source: models.SourceJira, Ref: "WEB-1", Workspace: &ws}
		job, err := st.CreateJob(bg, "jira", "WEB-1", sp, "WEB-1", "alchemica", "alice")
		if err != nil {
			t.Fatal(err)
		}
		if job.OwnerID != "alice" || job.Spec.Ref != "WEB-1" || *job.Spec.Workspace != "alchemica" || job.Checks != nil || job.Status != Queued || len(job.ID) != 8 {
			t.Fatalf("%+v", job)
		}
		if got, _ := st.GetJob(bg, job.ID[:4]); got == nil || got.ID != job.ID {
			t.Error("a unique prefix finds the job, like git")
		}
		for _, bad := range []string{"zz'; drop table jobs; --", "", "ABC", job.ID + "0", strings.Repeat("a", 17)} {
			if got, err := st.GetJob(bg, bad); got != nil || err != nil {
				t.Errorf("%q: %v %v", bad, got, err)
			}
		}
		one := 1
		job, err = st.UpdateJob(bg, job.ID, Fields{
			"checks": &Checks{Command: "npm test", Passed: true, ExitCode: 0}, "cost_usd": 0.25, "turns": 3,
			"steps": Steps{{Name: "lint", Status: "done", Hook: "after_checks", Kind: "cmd", ExitCode: &one}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !job.Checks.Passed || job.Steps.Get("lint").Status != "done" || *job.Steps.Get("lint").ExitCode != 1 || job.CostUSD != 0.25 || job.Turns != 3 {
			t.Errorf("%+v", job)
		}
		if _, err := st.UpdateJob(bg, job.ID, Fields{"owner_id": "mallory"}); err == nil {
			t.Error("ownership is not an updatable field")
		}
		// "" and nil both clear a column that may be NULL
		job, _ = st.UpdateJob(bg, job.ID, Fields{"error": "boom", "stage": "agent", "branch": "alchemica/x"})
		job, _ = st.UpdateJob(bg, job.ID, Fields{"error": nil, "stage": ""})
		if job.Error != "" || job.Stage != "" || job.Branch != "alchemica/x" {
			t.Errorf("%+v", job)
		}
		raw, _ := json.Marshal(job)
		for _, want := range []string{`"error":null`, `"stage":null`, `"branch":"alchemica/x"`, `"pr_url":null`, `"action_arg":null`,
			`"steps":{"lint":{"status":"done","hook":"after_checks","kind":"cmd","exit_code":1}}`, `"cancel_requested":false`,
			`"spec":{"source":"jira","ref":"WEB-1","workspace":"alchemica","repo":null,"base_branch":null,"instructions":"","auto_publish":null}`} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("missing %s in %s", want, raw)
			}
		}
		var back Job
		if err := json.Unmarshal(raw, &back); err != nil || back.Branch != "alchemica/x" || back.Steps.Get("lint") == nil {
			t.Errorf("%+v %v", back, err)
		}

		var ids []int64
		for i := range 3 {
			e, err := st.AddEvent(bg, job.ID, "log", map[string]any{"line": "l" + string(rune('0'+i)), "n": i})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, e.ID)
		}
		evs, _ := st.Events(bg, job.ID, 0, 2000)
		if len(evs) != 3 || evs[0].ID != ids[0] || evs[0].Data["line"] != "l0" || evs[0].Data["n"] != 0.0 || evs[0].Type != "log" {
			t.Errorf("%+v", evs)
		}
		if after, _ := st.Events(bg, job.ID, ids[0], 2000); len(after) != 2 || after[0].Data["line"] != "l1" {
			t.Errorf("%+v", after)
		}
		if last, _ := st.LastEventID(bg); last != ids[2] {
			t.Errorf("last %d", last)
		}
		if since, _ := st.EventsSince(bg, ids[1], 10); len(since) != 1 || since[0].ID != ids[2] {
			t.Errorf("%+v", since)
		}
		if active, _ := st.ActiveJobs(bg); len(active) != 1 || active[0].ID != job.ID {
			t.Errorf("%v", active)
		}
		if open, _ := st.OpenJobForRef(bg, "ALCHEMICA", "web-1"); open == nil || open.ID != job.ID {
			t.Errorf("open job for a ref, in any case: %v", open)
		}
		st.UpdateJob(bg, job.ID, Fields{"status": Done})
		if open, _ := st.OpenJobForRef(bg, "alchemica", "WEB-1"); open != nil {
			t.Error("a finished job isn't open")
		}
	})
}

// test_visibility_filter
func TestVisibilityFilter(t *testing.T) {
	Each(t, func(t *testing.T, st *Store) {
		for _, u := range []string{"alice", "bob"} {
			st.EnsureUser(bg, u, u+"@x.test", u, false)
		}
		a1, _ := st.CreateJob(bg, "jira", "WEB-1", spec("WEB-1"), "", "alchemica", "alice")
		a2, _ := st.CreateJob(bg, "jira", "OPS-7", spec("OPS-7"), "", "Acme", "alice")
		b1, _ := st.CreateJob(bg, "jira", "WEB-2", spec("WEB-2"), "", "alchemica", "bob")
		ids := func(v *Visibility) map[string]bool {
			jobs, err := st.ListJobs(bg, 100, v)
			if err != nil {
				t.Fatal(err)
			}
			out := map[string]bool{}
			for _, j := range jobs {
				out[j.ID] = true
			}
			return out
		}
		same := func(got map[string]bool, want ...*Job) bool {
			if len(got) != len(want) {
				return false
			}
			for _, j := range want {
				if !got[j.ID] {
					return false
				}
			}
			return true
		}
		if !same(ids(&Visibility{UserID: "alice"}), a1, a2) || !same(ids(&Visibility{UserID: "bob"}), b1) {
			t.Error("people see their own jobs")
		}
		if !same(ids(&Visibility{UserID: "carol", AdminOf: []string{"acme"}}), a2) {
			t.Error("a company admin sees that company's jobs (its id in any case)")
		}
		if !same(ids(nil), a1, a2, b1) {
			t.Error("a group admin sees everything")
		}
		if jobs, _ := st.ListJobs(bg, 2, nil); len(jobs) != 2 || jobs[0].ID != b1.ID {
			t.Error("newest first, limited")
		}
	})
}

// test_unknown_owner_is_rejected
func TestUnknownOwnerIsRejected(t *testing.T) {
	Each(t, func(t *testing.T, st *Store) {
		if _, err := st.CreateJob(bg, "jira", "WEB-1", spec("WEB-1"), "", "", "nobody"); err == nil {
			t.Error("a job for someone who doesn't exist")
		}
		if job, err := st.CreateJob(bg, "adhoc", "", models.JobSpec{Source: models.SourceAdhoc}, "", "", ""); err != nil || job.OwnerID != LocalUserID {
			t.Errorf("no owner is the local user: %v %v", job, err)
		}
	})
}

// The group-mode queue: a queued action is claimed by one worker, kept alive by heartbeats, and
// released; a job no worker has yet can be cancelled outright.
func TestQueue(t *testing.T) {
	Each(t, func(t *testing.T, st *Store) {
		job, _ := st.CreateJob(bg, "jira", "WEB-1", spec("WEB-1"), "", "", "")
		if got, _ := st.ClaimNext(bg, "w1"); got != nil {
			t.Error("a job without an action isn't claimable")
		}
		st.Enqueue(bg, job.ID, "followup", map[string]any{"message": "also the README"})
		got, err := st.ClaimNext(bg, "w1")
		if err != nil || got == nil || got.ClaimedBy != "w1" || got.Action != "followup" || got.ActionArg.(map[string]any)["message"] != "also the README" || got.HeartbeatAt == nil {
			t.Fatalf("%+v %v", got, err)
		}
		if again, _ := st.ClaimNext(bg, "w2"); again != nil {
			t.Error("claimed twice")
		}
		if ok, _ := st.Heartbeat(bg, job.ID, "w2"); ok {
			t.Error("another worker's heartbeat")
		}
		if ok, _ := st.Heartbeat(bg, job.ID, "w1"); !ok {
			t.Error("heartbeat")
		}
		if stale, _ := st.StaleClaims(bg, -10); len(stale) != 1 {
			t.Error("stale claims")
		}
		if ok, _ := st.CancelUnclaimed(bg, job.ID); ok {
			t.Error("a claimed job can't be cancelled from the queue")
		}
		st.Release(bg, job.ID, "w1")
		job, _ = st.GetJob(bg, job.ID)
		if job.ClaimedBy != "" || job.Action != "" || job.ActionArg != nil {
			t.Errorf("%+v", job)
		}
		st.Enqueue(bg, job.ID, "full", nil)
		if ok, _ := st.CancelUnclaimed(bg, job.ID); !ok {
			t.Error("cancel an unclaimed job")
		}
		if job, _ = st.GetJob(bg, job.ID); job.Status != Cancelled || job.Action != "" {
			t.Errorf("%+v", job)
		}
		if since, _ := st.JobsUpdatedSince(bg, 0, 10); len(since) != 1 {
			t.Error("updated since")
		}
	})
}

func TestUsageAndAudit(t *testing.T) {
	Each(t, func(t *testing.T, st *Store) {
		st.EnsureUser(bg, "alice", "alice@x.test", "Alice", false)
		now := st.Now()
		st.RecordLocalUsage(bg, "j1", "alice", "Acme", "claude-opus-5-5", 0.5)
		st.RecordLocalUsage(bg, "j1", "alice", "Acme", "claude-opus-5-5", 0.25)
		st.RecordLocalUsage(bg, "j2", "local", "alchemica", "claude-opus-5-5", 1)
		st.RecordLocalUsage(bg, "j3", "local", "alchemica", "x", 0) // nothing spent: nothing recorded
		if spent, _ := st.JobSpent(bg, "j1"); spent != 0.75 {
			t.Errorf("job spent %v", spent)
		}
		if spent, _ := st.JobSpent(bg, "nope"); spent != 0 {
			t.Errorf("%v", spent)
		}
		if all, _ := st.Spent(bg, UsageFilter{Since: now - 60}); all != 1.75 {
			t.Errorf("%v", all)
		}
		if acme, _ := st.Spent(bg, UsageFilter{Since: now - 60, Workspaces: []string{"acme"}}); acme != 0.75 {
			t.Errorf("by company, in any case: %v", acme)
		}
		if none, _ := st.Spent(bg, UsageFilter{Since: now - 60, Workspaces: []string{}}); none != 0 {
			t.Errorf("no companies: %v", none)
		}
		if later, _ := st.Spent(bg, UsageFilter{Since: now + 60}); later != 0 {
			t.Errorf("%v", later)
		}
		by, err := st.SpendBy(bg, "user_id", UsageFilter{Since: now - 60})
		if err != nil || by["alice"].Cost != 0.75 || by["alice"].Calls != 2 || by["local"].Calls != 1 {
			t.Errorf("%v %v", by, err)
		}
		if _, err := st.SpendBy(bg, "cost_usd; drop table usage", UsageFilter{}); err == nil {
			t.Error("grouping by anything")
		}
		daily, err := st.DailySpend(bg, UsageFilter{Since: now - 60})
		if err != nil || daily[int64(now)/86400] != 1.75 {
			t.Errorf("%v %v", daily, err)
		}

		if err := st.Audit(bg, &Actor{UserID: "alice", Email: "alice@x.test"}, "job.submit", AuditEntry{Workspace: "acme", Target: strings.Repeat("t", 300),
			Detail: map[string]any{"ref": "OPS-7"}}); err != nil {
			t.Fatal(err)
		}
		if err := st.Audit(bg, nil, "job.published", AuditEntry{}); err != nil {
			t.Fatal(err)
		}
		var target, email string
		var actor *string
		st.queryRow(bg, "SELECT target, actor_email, actor_id FROM audit WHERE action = 'job.submit'").Scan(&target, &email, &actor)
		if len(target) != 200 || email != "alice@x.test" || actor == nil || *actor != "alice" {
			t.Errorf("%d %q %v", len(target), email, actor)
		}
		st.queryRow(bg, "SELECT actor_email, actor_id FROM audit WHERE action = 'job.published'").Scan(&email, &actor)
		if email != "" || actor != nil {
			t.Errorf("alchemica itself: %q %v", email, actor)
		}
		if n, _ := st.PruneAudit(bg, now+3600); n != 2 {
			t.Errorf("pruned %d", n)
		}
	})
}
