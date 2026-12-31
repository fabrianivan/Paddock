package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/code-alchemica/alchemica/internal/commands"
	"github.com/code-alchemica/alchemica/internal/github"
	"github.com/code-alchemica/alchemica/internal/jira"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pipeline"
	"github.com/code-alchemica/alchemica/internal/principal"
	"github.com/code-alchemica/alchemica/internal/pystr"
	"github.com/code-alchemica/alchemica/internal/store"
)

// refuse answers an error from the job runner, the command language or a company's Jira or GitHub
// with the status and {"error": …} the web app shows, as the Python version did.
func refuse(w http.ResponseWriter, err error) {
	var pe *pipeline.Error
	var ce *commands.Error
	var je *jira.Error
	var ge *github.Error
	switch {
	case errors.As(err, &pe):
		status := map[pipeline.Kind]int{pipeline.Bad: 400, pipeline.NotFound: 404, pipeline.Denied: 403, pipeline.OverBudget: 402}[pe.Kind]
		body := map[string]any{"error": pe.Msg}
		if pe.Kind == pipeline.OverBudget {
			body["over_budget"] = true
		}
		writeJSON(w, status, body)
	case errors.As(err, &ce):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": ce.Error()})
	case errors.As(err, &je), errors.As(err, &ge):
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
	default:
		serverError(w, err)
	}
}

func serverError(w http.ResponseWriter, err error) {
	log.Printf("alchemica: %v", err)
	fail(w, http.StatusInternalServerError, "Internal Server Error")
}

// readBody decodes a JSON body into v. A body that isn't JSON, or holds a value of the wrong type,
// is refused (422) as FastAPI refused it.
func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "Too large")
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if err := d.Decode(v); err != nil {
		msg := "the body should be JSON"
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			msg = fmt.Sprintf("%s has the wrong type: %s", te.Field, te.Value)
		}
		fail(w, http.StatusUnprocessableEntity, msg)
		return false
	}
	return true
}

// ---- jobs ------------------------------------------------------------------------------------------

func (sv *Server) listJobs(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	limit, ok := intParam(w, r, "limit", 100)
	if !ok {
		return
	}
	jobs, err := sv.Store.ListJobs(r.Context(), min(max(limit, 0), 5000), visibility(p))
	if err != nil {
		serverError(w, err)
		return
	}
	workspace := r.URL.Query().Get("workspace")
	out := []*store.Job{}
	for _, j := range jobs {
		if workspace == "" || workspace == "all" || j.Workspace == workspace {
			out = append(out, j)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type jobIn struct {
	Source       *string `json:"source"`
	Ref          string  `json:"ref"`
	Workspace    *string `json:"workspace"`
	Repo         *string `json:"repo"`
	BaseBranch   *string `json:"base_branch"`
	Instructions string  `json:"instructions"`
	AutoPublish  *bool   `json:"auto_publish"`
}

func blankToNil(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}

func (sv *Server) createJob(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	var in jobIn
	if !readBody(w, r, &in) {
		return
	}
	if in.Source == nil {
		fail(w, http.StatusUnprocessableEntity, "source is required")
		return
	}
	switch *in.Source {
	case models.SourceJira, models.SourceGitHub, models.SourceAdhoc:
	default:
		fail(w, http.StatusBadRequest, "source must be jira, github or adhoc")
		return
	}
	spec := models.JobSpec{Source: *in.Source, Ref: pystr.Strip(in.Ref), Workspace: blankToNil(in.Workspace), Repo: blankToNil(in.Repo),
		BaseBranch: blankToNil(in.BaseBranch), Instructions: in.Instructions, AutoPublish: in.AutoPublish}
	job, err := sv.Jobs.Submit(r.Context(), spec, p)
	if err != nil {
		refuse(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (sv *Server) getJob(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	withEvents, ok := boolParam(w, r, "events", true)
	if !ok {
		return
	}
	job, err := sv.Jobs.GetJobFor(r.PathValue("id"), p)
	if err != nil {
		refuse(w, err)
		return
	}
	events := []*store.Event{}
	if withEvents {
		if events, err = sv.Store.Events(r.Context(), job.ID, 0, 2000); err != nil {
			serverError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job, "events": events})
}

func (sv *Server) jobDiff(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	d, err := sv.Jobs.Diff(r.Context(), r.PathValue("id"), p)
	if err != nil {
		refuse(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (sv *Server) jobSteps(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	job, err := sv.Jobs.GetJobFor(r.PathValue("id"), p)
	if err != nil {
		refuse(w, err)
		return
	}
	out := []map[string]any{}
	for _, s := range sv.S.Steps.Manual(job.Workspace, job.Repo) {
		out = append(out, s.Describe())
	}
	writeJSON(w, http.StatusOK, out)
}

// act answers with the job after an action on it.
func act(w http.ResponseWriter, job *store.Job, err error) {
	if err != nil {
		refuse(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (sv *Server) runStep(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	job, err := sv.Jobs.RunStep(r.Context(), r.PathValue("id"), r.PathValue("name"), p)
	act(w, job, err)
}

func (sv *Server) cancel(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	job, err := sv.Jobs.Cancel(r.Context(), r.PathValue("id"), p)
	act(w, job, err)
}

func (sv *Server) approve(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	job, err := sv.Jobs.Approve(r.Context(), r.PathValue("id"), p)
	act(w, job, err)
}

func (sv *Server) retry(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	job, err := sv.Jobs.Retry(r.Context(), r.PathValue("id"), p)
	act(w, job, err)
}

type textIn struct {
	Text *string `json:"text"`
}

func readText(w http.ResponseWriter, r *http.Request) (string, bool) {
	var in textIn
	if !readBody(w, r, &in) {
		return "", false
	}
	if in.Text == nil {
		fail(w, http.StatusUnprocessableEntity, "text is required")
		return "", false
	}
	return *in.Text, true
}

func (sv *Server) message(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	text, ok := readText(w, r)
	if !ok {
		return
	}
	if pystr.Strip(text) == "" {
		fail(w, http.StatusBadRequest, "Empty message")
		return
	}
	job, err := sv.Jobs.FollowUp(r.Context(), r.PathValue("id"), pystr.Strip(text), p)
	act(w, job, err)
}

// ---- the command bar ---------------------------------------------------------------------------------

func (sv *Server) command(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	text, ok := readText(w, r)
	if !ok {
		return
	}
	cmd, err := commands.Parse(text, sv.S)
	if err != nil {
		refuse(w, err)
		return
	}
	say := func(lines []string, none string) {
		msg := strings.Join(lines, "\n")
		if msg == "" {
			msg = none
		}
		writeJSON(w, http.StatusOK, map[string]any{"message": msg})
	}
	switch cmd.Action {
	case "help":
		writeJSON(w, http.StatusOK, map[string]any{"message": cmd.Text})
		return
	case "jobs":
		jobs, err := sv.Store.ListJobs(r.Context(), 20, visibility(p))
		if err != nil {
			serverError(w, err)
			return
		}
		var lines []string
		for _, j := range jobs {
			what := j.Ref
			if what == "" {
				what = j.Title
			}
			lines = append(lines, fmt.Sprintf("%s  %-18s %-12s %s", j.ID, j.Status, j.Workspace, what))
		}
		say(lines, "No jobs yet.")
		return
	case "steps":
		var lines []string
		for _, s := range sv.S.Steps.All() {
			what := s.Cmd
			if what == "" {
				what = pystr.Head(s.Message, 50)
			}
			lines = append(lines, fmt.Sprintf("%-14s %-15s %-4s %s", s.Name, s.Hook, s.Kind, what))
		}
		say(lines, "No custom steps defined. Add [[tasks]] to alchemica.toml.")
		return
	case "companies":
		c := sv.Conns.ForUser(p.UserID)
		mark := func(ok bool) string {
			if ok {
				return "✓"
			}
			return "–"
		}
		var lines []string
		for _, ws := range p.VisibleWorkspaces(sv.S) {
			lines = append(lines, fmt.Sprintf("%-14s %-24s jira:%s github:%s org:%s", ws.ID, ws.Name, mark(c.Jira[ws.ID] != nil), mark(c.GitHub[ws.ID] != nil), ws.Org))
		}
		say(lines, "You aren't a member of any company yet.")
		return
	case "build":
		job, err := sv.Jobs.Submit(r.Context(), *cmd.Spec, p)
		if err != nil {
			refuse(w, err)
			return
		}
		ws := sv.S.FindWorkspace(job.Workspace)
		if ws == nil {
			ws = sv.S.Default()
		}
		what := job.Ref
		if what == "" {
			what = job.Title
		}
		writeJSON(w, http.StatusOK, map[string]any{"message": fmt.Sprintf("Started job %s for %s (%s).", job.ID, what, ws.Name), "job": job})
		return
	}
	var job *store.Job
	switch cmd.Action {
	case "cancel":
		job, err = sv.Jobs.Cancel(r.Context(), cmd.Job, p)
	case "approve":
		job, err = sv.Jobs.Approve(r.Context(), cmd.Job, p)
	case "retry":
		job, err = sv.Jobs.Retry(r.Context(), cmd.Job, p)
	case "message":
		job, err = sv.Jobs.FollowUp(r.Context(), cmd.Job, cmd.Text, p)
	case "step":
		job, err = sv.Jobs.RunStep(r.Context(), cmd.Job, cmd.Text, p)
	default:
		fail(w, http.StatusBadRequest, "Unsupported command "+cmd.Action)
		return
	}
	if err != nil {
		refuse(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": fmt.Sprintf("%s: job %s is now %s.", cmd.Action, job.ID, job.Status), "job": job})
}

// ---- live updates (Server-Sent Events) ------------------------------------------------------------

const keepAlive = 15 * time.Second

func (sv *Server) jobStream(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	job, err := sv.Jobs.GetJobFor(r.PathValue("id"), p)
	if err != nil {
		refuse(w, err)
		return
	}
	after, ok := intParam(w, r, "after", 0)
	if !ok {
		return
	}
	if id, err := strconv.Atoi(strings.TrimSpace(r.Header.Get("Last-Event-ID"))); err == nil { // a browser reconnecting
		after = id
	}
	sub := sv.Jobs.Subscribe(job.ID) // before reading what happened so far: nothing falls in between
	defer sv.Jobs.Unsubscribe(sub)
	replay, err := sv.Store.Events(r.Context(), job.ID, int64(after), 2000)
	if err != nil {
		serverError(w, err)
		return
	}
	if job, err = sv.Store.GetJob(r.Context(), job.ID); err != nil || job == nil {
		serverError(w, fmt.Errorf("job %s vanished: %v", r.PathValue("id"), err))
		return
	}
	sv.pump(w, r, sub, replay, job, nil)
}

func (sv *Server) allStream(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	sub := sv.Jobs.Subscribe("*")
	defer sv.Jobs.Unsubscribe(sub)
	sv.pump(w, r, sub, nil, nil, func(j *store.Job) bool { return p.CanSee(j.OwnerID, j.Workspace) })
}

// pump streams the replay, then the job as it is now, then what happens next, until the browser
// goes away. A quiet stream gets a comment every 15 s, so proxies don't close it.
func (sv *Server) pump(w http.ResponseWriter, r *http.Request, sub *pipeline.Subscription, replay []*store.Event, snapshot *store.Job, allow func(*store.Job) bool) {
	rc := http.NewResponseController(w)
	// the server's read timeout guards slow requests, not open streams: past it the connection's
	// reads would fail, and with them this request
	rc.SetReadDeadline(time.Time{})
	rc.SetWriteDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(event string, data any, id int64) bool {
		raw, err := json.Marshal(data)
		if err != nil {
			log.Printf("alchemica: streaming a %s: %v", event, err)
			return true
		}
		var b strings.Builder
		if id > 0 {
			fmt.Fprintf(&b, "id: %d\n", id)
		}
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", event, raw)
		if _, err := io.WriteString(w, b.String()); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	var last int64
	for _, ev := range replay {
		last = ev.ID
		if !send("event", ev, ev.ID) {
			return
		}
	}
	if snapshot != nil && !send("job", snapshot, 0) {
		return
	}
	if len(replay) == 0 && snapshot == nil {
		rc.Flush() // the headers, so the browser knows the stream is open
	}
	idle := time.NewTimer(keepAlive)
	defer idle.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sv.stopping:
			return
		case <-idle.C:
			if _, err := io.WriteString(w, ": keep-alive\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		case msg := <-sub.C:
			ok := true
			switch {
			case msg.Kind == "event":
				if msg.Event.ID <= last {
					continue
				}
				last = msg.Event.ID
				ok = send("event", msg.Event, msg.Event.ID)
			case allow == nil || allow(msg.Job):
				ok = send("job", msg.Job, 0)
			}
			if !ok {
				return
			}
		}
		if !idle.Stop() {
			select {
			case <-idle.C:
			default:
			}
		}
		idle.Reset(keepAlive)
	}
}
