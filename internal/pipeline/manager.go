// Package pipeline runs jobs: ticket → workspace → agent → checks → review → publish.
//
// Like a zrb task chain, each stage runs only if the one before it succeeded, and custom steps
// (internal/steps) plug in at hooks between stages. Everything a job does is recorded as an event,
// so the dashboard (or `alchemica logs -f`) can follow along. Every job belongs to one company
// (workspace): its Jira site, GitHub org and credentials.
//
// This is the "inline" role of personal mode: jobs run in this process. Group mode's split into a
// web process that queues jobs and workers that claim them arrives with phases P3 and P5.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sync"

	"github.com/code-alchemica/alchemica/internal/agent"
	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/gitops"
	"github.com/code-alchemica/alchemica/internal/principal"
	"github.com/code-alchemica/alchemica/internal/sandbox"
	"github.com/code-alchemica/alchemica/internal/store"
)

// Stages are a job's stages, in order.
var Stages = []string{"ticket", "workspace", "agent", "checks", "review", "publish"}

// idle are the statuses of a job that isn't doing anything.
var idle = []string{store.Awaiting, store.Done, store.Failed, store.Cancelled}

// jobEvents are the statuses people hear about.
var jobEvents = map[string]bool{store.Awaiting: true, store.Done: true, store.Failed: true}

// WorkerStopped is the error of a job whose process stopped under it.
const WorkerStopped = "The worker running this job was stopped (a restart or an upgrade). Retry to continue where it left off."

// Kind is what sort of refusal an Error is.
type Kind int

// The kinds of Error.
const (
	Bad        Kind = iota // the request can't be done (400)
	NotFound               // no such job, or not one the caller may see: we don't say which (404)
	Denied                 // the caller may not do that (403)
	OverBudget             // a monthly budget the job counts against is used up (402)
)

// Error is a refusal or failure with a message for people.
type Error struct {
	Kind Kind
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func fail(kind Kind, format string, args ...any) *Error {
	return &Error{Kind: kind, Msg: fmt.Sprintf(format, args...)}
}

// Overrun is a monthly budget that's used up.
type Overrun struct {
	Scope    string // group | company:<id> | person:<user id>
	Label    string
	LimitUSD float64
	SpentUSD float64
	Refusal  string // what to tell the person
}

// Budgets checks spending limits (phase P3 brings them to the Go version).
type Budgets interface {
	Exceeded(ctx context.Context, userID, workspace, email string) (*Overrun, error)
}

// Notifier tells people and channels about jobs (phase P4 brings it to the Go version).
type Notifier interface {
	JobEvent(event string, job *store.Job)
	BudgetRefused(ownerID, workspace, label string, spent, limit float64, what string)
}

// Message is what subscribers get: an event, or a job's new state.
type Message struct {
	Kind  string // "event" | "job"
	Event *store.Event
	Job   *store.Job
}

// Subscription receives messages about one job ("*": every job's state).
type Subscription struct {
	C   chan Message
	key string
}

type task struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Manager runs jobs.
type Manager struct {
	S        *config.Settings
	Store    *store.Store
	Conns    *conn.Factory
	Git      *gitops.Git
	Sandbox  sandbox.Sandbox
	Budgets  Budgets  // nil: no limits
	Notifier Notifier // nil: nobody is told
	// NewBackend makes the agent for each run (tests swap it).
	NewBackend func() agent.Backend

	local *principal.Principal
	sem   chan struct{}

	mu      sync.Mutex
	tasks   map[string]*task
	closing bool

	subMu sync.Mutex
	subs  map[string]map[*Subscription]bool

	writeMu sync.Mutex // a change and its announcement go out together, in order
}

// New builds a manager. conns nil: the company tokens of personal mode.
func New(s *config.Settings, st *store.Store, conns *conn.Factory) (*Manager, error) {
	if conns == nil {
		conns = conn.NewFactory(s, nil, conn.Transports{})
	}
	m := &Manager{
		S: s, Store: st, Conns: conns, Git: gitops.New(s), local: principal.Local(s),
		sem: make(chan struct{}, max(1, s.MaxConcurrentJobs)), tasks: map[string]*task{}, subs: map[string]map[*Subscription]bool{},
	}
	m.NewBackend = func() agent.Backend { return agent.New(&s.Agent) }
	box, err := sandbox.New(s, func() agent.Backend { return m.NewBackend() })
	if err != nil {
		return nil, err
	}
	m.Sandbox = box
	return m, nil
}

// bg is for the database: a job's own records are written even after it's told to stop, as the
// Python version's synchronous writes couldn't be interrupted either.
var bg = context.Background()

// ---- lifecycle -------------------------------------------------------------------------------------

// Start picks up after a restart: queued jobs run again, and jobs that were under way fail, ready
// to be retried.
func (m *Manager) Start() error {
	if _, err := m.Sandbox.Sweep(bg, func(id string) bool { return m.running(id) }); err != nil {
		log.Printf("alchemica: sweeping leftover job containers: %v", err)
	}
	m.pruneAudit()
	jobs, err := m.Store.ActiveJobs(bg)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.Status == store.Queued {
			m.spawn(job.ID, m.runFull)
			continue
		}
		failed, err := m.update(job.ID, store.Fields{"status": store.Failed, "error": "Interrupted by a server restart. Retry to resume."})
		if err != nil {
			return err
		}
		m.announceFailure(failed)
	}
	return nil
}

// pruneAudit drops audit entries older than [audit] retention_days (0: keep them forever).
func (m *Manager) pruneAudit() {
	if days := m.S.AuditRetentionDays; days > 0 {
		if n, err := m.Store.PruneAudit(bg, m.Store.Now()-float64(days)*86400); err != nil {
			log.Printf("alchemica: pruning the audit log: %v", err)
		} else if n > 0 {
			log.Printf("alchemica: pruned %d audit entries older than %d days", n, days)
		}
	}
}

// Shutdown stops every running job; each fails with WorkerStopped, ready to be retried.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closing = true
	tasks := make(map[string]*task, len(m.tasks))
	for id, t := range m.tasks {
		tasks[id] = t
	}
	m.mu.Unlock()
	for id, t := range tasks {
		m.interrupt(id)
		t.cancel()
	}
	for _, t := range tasks {
		<-t.done
	}
}

// Wait returns when the job stops running (or ctx ends).
func (m *Manager) Wait(ctx context.Context, jid string) error {
	m.mu.Lock()
	t := m.tasks[jid]
	m.mu.Unlock()
	if t == nil {
		return nil
	}
	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) running(jid string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tasks[jid] != nil
}

// ---- pub/sub ----------------------------------------------------------------------------------------

// Subscribe starts receiving messages about a job ("*": every job's new state). A subscriber
// that falls 5000 messages behind misses the newer ones.
func (m *Manager) Subscribe(key string) *Subscription {
	s := &Subscription{C: make(chan Message, 5000), key: key}
	m.subMu.Lock()
	defer m.subMu.Unlock()
	if m.subs[key] == nil {
		m.subs[key] = map[*Subscription]bool{}
	}
	m.subs[key][s] = true
	return s
}

// Unsubscribe stops a subscription.
func (m *Manager) Unsubscribe(s *Subscription) {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	delete(m.subs[s.key], s)
	if len(m.subs[s.key]) == 0 {
		delete(m.subs, s.key)
	}
}

func (m *Manager) publish(key string, msg Message) {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	for s := range m.subs[key] {
		select {
		case s.C <- msg:
		default:
		}
	}
}

// emit records an event and sends it to the job's subscribers. A status people hear about is also
// handed to the notifier. Events are the job's story, not its state: one that can't be written is
// logged, and the job goes on.
func (m *Manager) emit(jid, typ string, data map[string]any) {
	m.writeMu.Lock()
	ev, err := m.Store.AddEvent(bg, jid, typ, data)
	if err == nil {
		m.publish(jid, Message{Kind: "event", Event: ev})
	}
	m.writeMu.Unlock()
	if err != nil {
		log.Printf("alchemica: job %s: recording a %s event: %v", jid, typ, err)
		return
	}
	status, _ := data["status"].(string)
	if unchanged, _ := data["unchanged"].(bool); typ == "status" && jobEvents[status] && !unchanged && m.Notifier != nil {
		if job, err := m.Store.GetJob(bg, jid); err == nil && job != nil {
			m.Notifier.JobEvent(status, job)
		}
	}
}

// announceFailure tells the owner and the company about a job that failed outside its own run
// (a restart).
func (m *Manager) announceFailure(job *store.Job) {
	if job != nil && m.Notifier != nil {
		m.Notifier.JobEvent(store.Failed, job)
	}
}

// update changes a job and sends its new state to its subscribers and to everyone's.
func (m *Manager) update(jid string, fields store.Fields) (*store.Job, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	job, err := m.Store.UpdateJob(bg, jid, fields)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, fail(NotFound, "No job %s.", jid)
	}
	m.publish(jid, Message{Kind: "job", Job: job})
	m.publish("*", Message{Kind: "job", Job: job})
	return job, nil
}

func (m *Manager) stage(jid, stage, status, detail string) error {
	if status == "start" {
		if _, err := m.update(jid, store.Fields{"stage": stage}); err != nil {
			return err
		}
	}
	m.emit(jid, "stage", map[string]any{"stage": stage, "status": status, "detail": detail})
	return nil
}

func (m *Manager) logger(jid, stream string) gitops.LogFunc {
	return func(line string) { m.emit(jid, "log", map[string]any{"stream": stream, "line": line}) }
}

func (m *Manager) get(jid string) (*store.Job, error) {
	job, err := m.Store.GetJob(bg, jid)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, fail(NotFound, "No job %s.", jid)
	}
	return job, nil
}

// ---- running jobs ------------------------------------------------------------------------------

type runner func(ctx context.Context, jid string) error

func (m *Manager) spawn(jid string, fn runner) {
	ctx, cancel := context.WithCancel(context.Background())
	t := &task{cancel: cancel, done: make(chan struct{})}
	m.mu.Lock()
	m.tasks[jid] = t
	m.mu.Unlock()
	go m.run(ctx, jid, t, fn)
}

// run takes a turn (at most [pipeline] max_concurrent_jobs run at once), runs fn, and records how
// it ended: done or waiting (fn did that), failed, or cancelled.
func (m *Manager) run(ctx context.Context, jid string, t *task, fn runner) {
	defer func() {
		if job, err := m.Store.GetJob(bg, jid); err == nil && job != nil {
			if err := m.Sandbox.Close(bg, job); err != nil {
				log.Printf("alchemica: closing the sandbox of job %s: %v", jid, err)
			}
		}
		m.mu.Lock()
		if m.tasks[jid] == t {
			delete(m.tasks, jid)
		}
		m.mu.Unlock()
		t.cancel()
		close(t.done)
	}()
	err := func() error {
		select {
		case m.sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		defer func() { <-m.sem }()
		if _, err := m.update(jid, store.Fields{"status": store.Running, "error": nil}); err != nil {
			return err
		}
		m.emit(jid, "status", map[string]any{"status": store.Running})
		return fn(ctx, jid)
	}()
	if err == nil {
		return
	}
	job, _ := m.Store.GetJob(bg, jid)
	stage := ""
	if job != nil {
		stage = job.Stage
	}
	if ctx.Err() != nil { // stopped: by someone, or because this process is stopping
		m.mu.Lock()
		closing := m.closing
		m.mu.Unlock()
		if closing {
			if stage != "" {
				m.emit(jid, "stage", map[string]any{"stage": stage, "status": "fail", "detail": "worker stopped"})
			}
			m.update(jid, store.Fields{"status": store.Failed, "error": WorkerStopped})
			m.emit(jid, "error", map[string]any{"message": WorkerStopped})
			m.emit(jid, "status", map[string]any{"status": store.Failed})
			return
		}
		if stage != "" {
			m.emit(jid, "stage", map[string]any{"stage": stage, "status": "fail", "detail": "cancelled"})
		}
		m.update(jid, store.Fields{"status": store.Cancelled, "stage": nil})
		m.emit(jid, "status", map[string]any{"status": store.Cancelled})
		return
	}
	var pe *Error
	if errors.As(err, &pe) {
		log.Printf("alchemica: job %s failed: %v", jid, err) // an expected failure
	} else {
		log.Printf("alchemica: job %s failed unexpectedly: %v", jid, err)
	}
	msg := err.Error()
	if stage != "" {
		m.emit(jid, "stage", map[string]any{"stage": stage, "status": "fail", "detail": msg})
	}
	m.update(jid, store.Fields{"status": store.Failed, "error": msg})
	m.emit(jid, "error", map[string]any{"message": msg})
	m.emit(jid, "status", map[string]any{"status": store.Failed})
}

func (m *Manager) interrupt(jid string) {
	if job, err := m.Store.GetJob(bg, jid); err == nil && job != nil {
		m.Sandbox.Interrupt(job)
	}
}

// box is the job, with its sandbox open.
func (m *Manager) box(ctx context.Context, jid string) (*store.Job, error) {
	job, err := m.get(jid)
	if err != nil {
		return nil, err
	}
	var owner *store.User
	if job.OwnerID != "" {
		if owner, err = m.Store.GetUser(bg, job.OwnerID); err != nil {
			return nil, err
		}
	}
	return job, m.Sandbox.Open(ctx, job, owner)
}

func round4(f float64) float64 { return math.Round(f*1e4) / 1e4 }
