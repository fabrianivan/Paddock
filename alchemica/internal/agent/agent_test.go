package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code-alchemica/alchemica/internal/config"
)

func TestDryRun(t *testing.T) {
	dir := t.TempDir()
	var types []string
	emit := func(typ string, data map[string]any) { types = append(types, typ) }
	c := Context{Org: "Acme", Repo: "acme/api", Branch: "alchemica/ops-7-x", Base: "main", Key: "OPS-7"}
	out, err := NewDryRun(0).Run(context.Background(), strings.Repeat("é", 2500), dir, c, emit, "")
	if err != nil || out.SessionID != "dry-alchemica-ops-7-x" || out.Subtype != "success" || out.Turns != 1 || out.IsError {
		t.Fatalf("%+v %v", out, err)
	}
	if strings.Join(types, ",") != "agent.init,agent.text,agent.tool,agent.tool,agent.tool_result,agent.text,agent.result" {
		t.Errorf("%v", types)
	}
	notes, _ := os.ReadFile(filepath.Join(dir, "ALCHEMICA_NOTES.md"))
	if !strings.HasPrefix(string(notes), "## OPS-7\n\nDry-run agent received this prompt:\n\n```\n") || strings.Count(string(notes), "é") != 2000 {
		t.Errorf("the first 2000 characters of the prompt: %d", strings.Count(string(notes), "é"))
	}
	// a resumed session keeps its id; a second run appends
	out, _ = NewDryRun(0).Run(context.Background(), "more", dir, c, emit, "s-1")
	notes, _ = os.ReadFile(filepath.Join(dir, "ALCHEMICA_NOTES.md"))
	if out.SessionID != "s-1" || strings.Count(string(notes), "## OPS-7") != 2 {
		t.Errorf("%+v", out)
	}
	// stopped mid-way
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewDryRun(1).Run(ctx, "x", dir, c, emit, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	// the real agent isn't here yet
	cfg := config.New().Agent
	if _, err := New(&cfg).Run(context.Background(), "x", dir, c, emit, ""); !errors.Is(err, ErrNotYet) {
		t.Errorf("%v", err)
	}
	cfg.Backend = "dry-run"
	if _, ok := New(&cfg).(*DryRun); !ok {
		t.Error("dry-run")
	}
}
