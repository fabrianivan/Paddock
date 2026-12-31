// Package models holds the data shapes shared across alchemica.
package models

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/code-alchemica/alchemica/internal/pystr"
)

// Sources of work.
const (
	SourceJira   = "jira"
	SourceGitHub = "github"
	SourceAdhoc  = "adhoc"
)

// githubIssue is owner/repo#123 as the Python version's GH_ISSUE_RE matched it whole: its \w and \d
// took letters and digits of any script, and its \b asked for a letter, digit or _ first.
var githubIssue = regexp.MustCompile(`^([` + pystr.WordChars + `][` + pystr.WordChars + `.-]*/[` + pystr.WordChars + `.-]+)#(` + pystr.Digit + `+)$`)

// ParseGitHubIssue splits owner/repo#123 into the repo and the issue number (in ASCII digits,
// without leading zeros: any script's digits count, as Python's int() read them).
func ParseGitHubIssue(ref string) (repo, number string, ok bool) {
	m := githubIssue.FindStringSubmatch(ref)
	if m == nil {
		return "", "", false
	}
	var digits []byte
	for _, r := range m[2] {
		v, _ := pystr.DigitValue(r)
		if len(digits) == 0 && v == 0 {
			continue
		}
		digits = append(digits, byte('0'+v))
	}
	if len(digits) == 0 {
		digits = []byte{'0'}
	}
	return m[1], string(digits), true
}

// List is a slice that is [] in JSON when empty, never null: the Python version always sent
// lists there. The method is on the field's type, so a struct that embeds WorkItem keeps its own
// fields when it's encoded.
type List[T any] []T

// MarshalJSON writes [] for an empty list.
func (l List[T]) MarshalJSON() ([]byte, error) {
	if l == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]T(l))
}

// Comment is one comment on a ticket.
type Comment struct {
	Author  string `json:"author"`
	Body    string `json:"body"`
	Created string `json:"created"`
}

// WorkItem is a unit of work assigned to you: a Jira ticket, a GitHub issue, or an ad-hoc task.
type WorkItem struct {
	Source      string        `json:"source"`
	Key         string        `json:"key"` // "WEB-123", "code-alchemica/api#42", or "task-<id>"
	Title       string        `json:"title"`
	URL         string        `json:"url"`
	Status      string        `json:"status"`
	Description string        `json:"description"`
	IssueType   string        `json:"issue_type"`
	Priority    string        `json:"priority"`
	Project     string        `json:"project"`
	Labels      List[string]  `json:"labels"`
	Components  List[string]  `json:"components"`
	Comments    List[Comment] `json:"comments"`
	// RepoHint: GitHub issues know their repo; Jira may carry a `repo:<name>` label instead.
	RepoHint  *string `json:"repo_hint"`
	Updated   string  `json:"updated"`
	Workspace string  `json:"workspace"` // which company (workspace id) this came from
}

// JobSpec is what the user asked for. It is stored with the job so it can be retried.
type JobSpec struct {
	Source       string  `json:"source"`
	Ref          string  `json:"ref"`          // ticket key / issue ref; empty for ad-hoc tasks
	Workspace    *string `json:"workspace"`    // company; nil = work it out from the ref / repo
	Repo         *string `json:"repo"`         // override the repo mapping
	BaseBranch   *string `json:"base_branch"`  //
	Instructions string  `json:"instructions"` // extra guidance, or the whole task for ad-hoc jobs
	AutoPublish  *bool   `json:"auto_publish"` // nil = use the config default
}

var nonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]+`)

// Slugify turns text into a short lower-case slug for branch names.
func Slugify(text string, maxLen int) string {
	s := strings.ToLower(strings.Trim(nonAlnum.ReplaceAllString(text, "-"), "-"))
	if len(s) > maxLen {
		s = strings.TrimRight(s[:maxLen], "-")
	}
	if s == "" {
		return "work"
	}
	return s
}
