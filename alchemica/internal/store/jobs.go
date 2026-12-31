package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pystr"
)

// Job statuses.
const (
	Queued     = "queued"
	Running    = "running"
	Publishing = "publishing"
	Awaiting   = "awaiting_approval"
	Done       = "done"
	Failed     = "failed"
	Cancelled  = "cancelled"
)

// Active are the statuses of a job that is under way (or about to be).
var Active = []string{Queued, Running, Publishing}

// Checks is the outcome of a job's test command.
type Checks struct {
	Command  string `json:"command"`
	Passed   bool   `json:"passed"`
	ExitCode int    `json:"exit_code"`
	Tail     string `json:"tail"`
}

// StepResult is how one custom step went.
type StepResult struct {
	Name     string `json:"-"`
	Status   string `json:"status"` // done | warn | fail | skip
	Hook     string `json:"hook"`
	Kind     string `json:"kind"`
	ExitCode *int   `json:"exit_code"`
}

// Steps are a job's step results in the order they first ran. In JSON they are an object
// {name: result} that keeps that order, as the Python version's dict did.
type Steps []StepResult

// Get returns the result of the step with that name, or nil.
func (s Steps) Get(name string) *StepResult {
	for i := range s {
		if s[i].Name == name {
			return &s[i]
		}
	}
	return nil
}

// With returns the results with r recorded: in its place if the step ran before, else last.
func (s Steps) With(r StepResult) Steps {
	out := slices.Clone(s)
	if i := slices.IndexFunc(out, func(x StepResult) bool { return x.Name == r.Name }); i >= 0 {
		out[i] = r
		return out
	}
	return append(out, r)
}

// MarshalJSON writes {name: result, …} in order.
func (s Steps) MarshalJSON() ([]byte, error) {
	if s == nil {
		return []byte("null"), nil
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for i, r := range s {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(r.Name)
		v, err := json.Marshal(r)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// UnmarshalJSON reads {name: result, …}, keeping the order.
func (s *Steps) UnmarshalJSON(raw []byte) error {
	if string(bytes.TrimSpace(raw)) == "null" {
		*s = nil
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return fmt.Errorf("steps: not an object")
	}
	out := Steps{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return err
		}
		var r StepResult
		if err := d.Decode(&r); err != nil {
			return err
		}
		r.Name, _ = t.(string)
		out = out.With(r)
	}
	*s = out
	return nil
}

// Job is one piece of work alchemica does: a ticket, an issue or an ad-hoc task, built in a branch.
// Text that the database holds as NULL is "" here.
type Job struct {
	ID              string
	CreatedAt       float64
	UpdatedAt       float64
	Source          string
	Workspace       string
	OwnerID         string
	Ref             string
	Title           string
	URL             string
	Repo            string
	BaseBranch      string
	Branch          string
	Worktree        string
	Status          string
	Stage           string
	SessionID       string
	CostUSD         float64
	Turns           int
	Checks          *Checks
	Steps           Steps
	PRURL           string
	Summary         string
	Error           string
	Spec            models.JobSpec
	Action          string
	ActionArg       any
	ClaimedBy       string
	HeartbeatAt     *float64
	CancelRequested bool
}

// jobJSON is a job as the API shows it: the Python version's shape, with null for unset text.
type jobJSON struct {
	ID              string         `json:"id"`
	CreatedAt       float64        `json:"created_at"`
	UpdatedAt       float64        `json:"updated_at"`
	Source          string         `json:"source"`
	Workspace       string         `json:"workspace"`
	OwnerID         string         `json:"owner_id"`
	Ref             string         `json:"ref"`
	Title           string         `json:"title"`
	URL             string         `json:"url"`
	Repo            *string        `json:"repo"`
	BaseBranch      *string        `json:"base_branch"`
	Branch          *string        `json:"branch"`
	Worktree        *string        `json:"worktree"`
	Status          string         `json:"status"`
	Stage           *string        `json:"stage"`
	SessionID       *string        `json:"session_id"`
	CostUSD         float64        `json:"cost_usd"`
	Turns           int            `json:"turns"`
	Checks          *Checks        `json:"checks"`
	Steps           Steps          `json:"steps"`
	PRURL           *string        `json:"pr_url"`
	Summary         *string        `json:"summary"`
	Error           *string        `json:"error"`
	Spec            models.JobSpec `json:"spec"`
	Action          *string        `json:"action"`
	ActionArg       any            `json:"action_arg"`
	ClaimedBy       *string        `json:"claimed_by"`
	HeartbeatAt     *float64       `json:"heartbeat_at"`
	CancelRequested bool           `json:"cancel_requested"`
}

func opt(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func val(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// MarshalJSON writes the job as the API shows it.
func (j Job) MarshalJSON() ([]byte, error) {
	return json.Marshal(jobJSON{
		ID: j.ID, CreatedAt: j.CreatedAt, UpdatedAt: j.UpdatedAt, Source: j.Source, Workspace: j.Workspace, OwnerID: j.OwnerID,
		Ref: j.Ref, Title: j.Title, URL: j.URL, Repo: opt(j.Repo), BaseBranch: opt(j.BaseBranch), Branch: opt(j.Branch),
		Worktree: opt(j.Worktree), Status: j.Status, Stage: opt(j.Stage), SessionID: opt(j.SessionID), CostUSD: j.CostUSD,
		Turns: j.Turns, Checks: j.Checks, Steps: j.Steps, PRURL: opt(j.PRURL), Summary: opt(j.Summary), Error: opt(j.Error),
		Spec: j.Spec, Action: opt(j.Action), ActionArg: j.ActionArg, ClaimedBy: opt(j.ClaimedBy), HeartbeatAt: j.HeartbeatAt,
		CancelRequested: j.CancelRequested,
	})
}

// UnmarshalJSON reads a job as the API shows it (the command line reads the server's answers).
func (j *Job) UnmarshalJSON(raw []byte) error {
	var w jobJSON
	if err := json.Unmarshal(raw, &w); err != nil {
		return err
	}
	*j = Job{
		ID: w.ID, CreatedAt: w.CreatedAt, UpdatedAt: w.UpdatedAt, Source: w.Source, Workspace: w.Workspace, OwnerID: w.OwnerID,
		Ref: w.Ref, Title: w.Title, URL: w.URL, Repo: val(w.Repo), BaseBranch: val(w.BaseBranch), Branch: val(w.Branch),
		Worktree: val(w.Worktree), Status: w.Status, Stage: val(w.Stage), SessionID: val(w.SessionID), CostUSD: w.CostUSD,
		Turns: w.Turns, Checks: w.Checks, Steps: w.Steps, PRURL: val(w.PRURL), Summary: val(w.Summary), Error: val(w.Error),
		Spec: w.Spec, Action: val(w.Action), ActionArg: w.ActionArg, ClaimedBy: val(w.ClaimedBy), HeartbeatAt: w.HeartbeatAt,
		CancelRequested: w.CancelRequested,
	}
	return nil
}

const jobColumns = "id, created_at, updated_at, source, workspace, owner_id, ref, title, url, repo, base_branch, branch, worktree, " +
	"status, stage, session_id, cost_usd, turns, checks, steps, pr_url, summary, error, spec, action, action_arg, claimed_by, " +
	"heartbeat_at, cancel_requested"

func scanJob(row scanner) (*Job, error) {
	var j Job
	var repo, base, branch, wt, stage, session, checks, steps, pr, summary, errText, spec, action, arg, claimed sql.NullString
	var heartbeat sql.NullFloat64
	if err := row.Scan(&j.ID, &j.CreatedAt, &j.UpdatedAt, &j.Source, &j.Workspace, &j.OwnerID, &j.Ref, &j.Title, &j.URL,
		&repo, &base, &branch, &wt, &j.Status, &stage, &session, &j.CostUSD, &j.Turns, &checks, &steps, &pr, &summary, &errText,
		&spec, &action, &arg, &claimed, &heartbeat, &j.CancelRequested); err != nil {
		return nil, err
	}
	j.Repo, j.BaseBranch, j.Branch, j.Worktree, j.Stage, j.SessionID = repo.String, base.String, branch.String, wt.String, stage.String, session.String
	j.PRURL, j.Summary, j.Error, j.Action, j.ClaimedBy = pr.String, summary.String, errText.String, action.String, claimed.String
	if heartbeat.Valid {
		j.HeartbeatAt = &heartbeat.Float64
	}
	for _, c := range []struct {
		src sql.NullString
		dst any
	}{{checks, &j.Checks}, {steps, &j.Steps}, {spec, &j.Spec}, {arg, &j.ActionArg}} {
		if err := fromJSON(c.src, c.dst); err != nil {
			return nil, fmt.Errorf("job %s: %w", j.ID, err)
		}
	}
	return &j, nil
}

func (s *Store) jobs(ctx context.Context, query string, args ...any) ([]*Job, error) {
	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Job{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// CreateJob adds a queued job for owner. Its id is 8 random hex digits.
func (s *Store) CreateJob(ctx context.Context, source, ref string, spec models.JobSpec, title, workspace, ownerID string) (*Job, error) {
	if ownerID == "" {
		ownerID = LocalUserID
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	now := s.Now()
	for range 5 {
		b := make([]byte, 4)
		rand.Read(b)
		id := hex.EncodeToString(b)
		_, err := s.exec(ctx, "INSERT INTO jobs (id, created_at, updated_at, source, workspace, owner_id, ref, title, status, spec) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", id, now, now, source, workspace, ownerID, ref, title, Queued, string(raw))
		if err == nil {
			return s.GetJob(ctx, id)
		}
		if !IsUnique(err) { // an owner who doesn't exist, above all
			return nil, err
		}
	}
	return nil, errors.New("could not allocate a job id")
}

// Fields are the columns UpdateJob may change. Text columns that may be NULL take "" (or nil) for
// NULL; checks, steps and action_arg are stored as JSON.
type Fields map[string]any

var updatable = map[string]bool{
	"action": true, "action_arg": true, "claimed_by": true, "heartbeat_at": true, "cancel_requested": true, "workspace": true,
	"steps": true, "title": true, "url": true, "repo": true, "base_branch": true, "branch": true, "worktree": true, "status": true,
	"stage": true, "session_id": true, "cost_usd": true, "turns": true, "checks": true, "pr_url": true, "summary": true, "error": true,
}

// nullable are the text columns where "" is stored as NULL.
var nullable = map[string]bool{
	"repo": true, "base_branch": true, "branch": true, "worktree": true, "stage": true, "session_id": true, "pr_url": true,
	"summary": true, "error": true, "action": true, "claimed_by": true,
}

func column(name string, v any) (any, error) {
	switch name {
	case "checks":
		if c, ok := v.(*Checks); ok && c == nil {
			return nil, nil
		}
		return toJSON(v)
	case "steps":
		if st, ok := v.(Steps); ok && st == nil {
			return nil, nil
		}
		return toJSON(v)
	case "action_arg":
		return toJSON(v)
	case "heartbeat_at":
		if p, ok := v.(*float64); ok {
			if p == nil {
				return nil, nil
			}
			return *p, nil
		}
		return v, nil
	}
	if nullable[name] {
		if s, ok := v.(string); ok && s == "" {
			return nil, nil
		}
	}
	return v, nil
}

// UpdateJob changes some of a job's columns (and its updated_at) and returns the job.
func (s *Store) UpdateJob(ctx context.Context, id string, fields Fields) (*Job, error) {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		if !updatable[k] {
			return nil, fmt.Errorf("unknown job field %q", k)
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	sets := make([]string, 0, len(keys)+1)
	args := make([]any, 0, len(keys)+2)
	for _, k := range keys {
		v, err := column(k, fields[k])
		if err != nil {
			return nil, err
		}
		sets = append(sets, k+" = ?")
		args = append(args, v)
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, s.Now(), id)
	if _, err := s.exec(ctx, "UPDATE jobs SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...); err != nil {
		return nil, err
	}
	return s.GetJob(ctx, id)
}

var jobID = regexp.MustCompile(`^[0-9a-f]{1,16}$`)

// GetJob returns the job with that id, or with a unique id prefix (like git), or nil.
func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	if !jobID.MatchString(id) {
		return nil, nil
	}
	j, err := scanJob(s.queryRow(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id = ?", id))
	if !errors.Is(err, sql.ErrNoRows) {
		return j, err
	}
	matches, err := s.jobs(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id LIKE ? LIMIT 2", id+"%")
	if err != nil || len(matches) != 1 {
		return nil, err
	}
	return matches[0], nil
}

// Visibility limits a job list to what one person may see: their own jobs, and every job of
// the companies they administer. A nil Visibility sees everything (as a group admin does).
type Visibility struct {
	UserID  string
	AdminOf []string // company (workspace) ids, in any case
}

func (v *Visibility) where() (string, []any) {
	if v == nil {
		return "", nil
	}
	cond, args := "owner_id = ?", []any{v.UserID}
	if len(v.AdminOf) > 0 {
		// ids as configured, and lowered both ways: SQLite's lower() only knows ASCII
		var ids []any
		for _, w := range v.AdminOf {
			ids = append(ids, w, pystr.Lower(w))
		}
		marks := strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")
		cond = "(" + cond + " OR workspace IN (" + marks + ") OR lower(workspace) IN (" + marks + "))"
		args = append(append(args, ids...), ids...)
	}
	return " WHERE " + cond, args
}

// ListJobs returns the newest jobs first.
func (s *Store) ListJobs(ctx context.Context, limit int, visible *Visibility) ([]*Job, error) {
	where, args := visible.where()
	return s.jobs(ctx, "SELECT "+jobColumns+" FROM jobs"+where+" ORDER BY created_at DESC LIMIT ?", append(args, limit)...)
}

// ActiveJobs returns the jobs under way, oldest first.
func (s *Store) ActiveJobs(ctx context.Context) ([]*Job, error) {
	return s.jobs(ctx, "SELECT "+jobColumns+" FROM jobs WHERE status IN (?, ?, ?) ORDER BY created_at", Queued, Running, Publishing)
}

// OpenJobForRef returns the newest job for this ticket that is still under way or waiting for
// its owner, or nil.
func (s *Store) OpenJobForRef(ctx context.Context, workspace, ref string) (*Job, error) {
	found, err := s.jobs(ctx, "SELECT "+jobColumns+" FROM jobs WHERE lower(workspace) = lower(?) AND lower(ref) = lower(?) AND status IN (?, ?, ?, ?) "+
		"ORDER BY created_at DESC LIMIT 1", workspace, ref, Queued, Running, Publishing, Awaiting)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return found[0], nil
}

// ---- the job queue (group mode: the web process enqueues, workers claim) ---------------------------

// Enqueue queues an action on a job for a worker: full | followup | publish | step.
func (s *Store) Enqueue(ctx context.Context, id, action string, arg any) (*Job, error) {
	return s.UpdateJob(ctx, id, Fields{"status": Queued, "action": action, "action_arg": arg, "claimed_by": "", "cancel_requested": false, "error": ""})
}

// ClaimNext claims the oldest queued action for worker. Safe with many workers: the conditional
// update succeeds for one of them.
func (s *Store) ClaimNext(ctx context.Context, worker string) (*Job, error) {
	rows, err := s.query(ctx, "SELECT id FROM jobs WHERE status = ? AND action IS NOT NULL AND claimed_by IS NULL ORDER BY updated_at LIMIT 10", Queued)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	now := s.Now()
	for _, id := range ids {
		res, err := s.exec(ctx, "UPDATE jobs SET claimed_by = ?, heartbeat_at = ?, updated_at = ? WHERE id = ? AND status = ? AND claimed_by IS NULL",
			worker, now, now, id, Queued)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return s.GetJob(ctx, id)
		}
	}
	return nil, nil
}

// Heartbeat keeps worker's claim on a job alive; false when the claim was lost.
func (s *Store) Heartbeat(ctx context.Context, id, worker string) (bool, error) {
	res, err := s.exec(ctx, "UPDATE jobs SET heartbeat_at = ? WHERE id = ? AND claimed_by = ?", s.Now(), id, worker)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// Release ends worker's claim on a job.
func (s *Store) Release(ctx context.Context, id, worker string) error {
	_, err := s.exec(ctx, "UPDATE jobs SET claimed_by = NULL, action = NULL, action_arg = NULL, cancel_requested = ?, updated_at = ? "+
		"WHERE id = ? AND claimed_by = ?", false, s.Now(), id, worker)
	return err
}

// CancelUnclaimed cancels a queued job no worker has picked up yet; false if one has it.
func (s *Store) CancelUnclaimed(ctx context.Context, id string) (bool, error) {
	res, err := s.exec(ctx, "UPDATE jobs SET status = ?, stage = NULL, action = NULL, action_arg = NULL, updated_at = ? "+
		"WHERE id = ? AND claimed_by IS NULL AND status = ?", Cancelled, s.Now(), id, Queued)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// StaleClaims returns claimed jobs whose worker hasn't been heard from for olderThan seconds.
func (s *Store) StaleClaims(ctx context.Context, olderThan float64) ([]*Job, error) {
	return s.jobs(ctx, "SELECT "+jobColumns+" FROM jobs WHERE claimed_by IS NOT NULL AND heartbeat_at < ?", s.Now()-olderThan)
}

// JobsUpdatedSince returns jobs changed after ts, oldest change first.
func (s *Store) JobsUpdatedSince(ctx context.Context, ts float64, limit int) ([]*Job, error) {
	return s.jobs(ctx, "SELECT "+jobColumns+" FROM jobs WHERE updated_at > ? ORDER BY updated_at LIMIT ?", ts, limit)
}
