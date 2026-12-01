package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yagent/internal/config"
	"yagent/internal/domain"
)

func TestLocalWorkerRenewsLeaseIndependentlyOfModelTimeout(t *testing.T) {
	cfg := config.Default()
	cfg.Execution.DefaultTimeout.Duration = 20 * time.Minute
	if got := workflowLeaseDuration(cfg); got != 40*time.Minute {
		t.Fatalf("default lease = %s", got)
	}
	cfg.Harness.SingleWorker = true
	if got := workflowLeaseDuration(cfg); got != 5*time.Minute {
		t.Fatalf("single worker lease = %s", got)
	}
}

func TestRegularWorkspaceRunsRegisteredCommandWithoutIsolationBackend(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".yagent")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	task := "[[tasks]]\nid = \"smoke\"\ncommand = \"go\"\nargs = [\"version\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "tasks.toml"), []byte(task), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Memory.StateDir = "state"
	cfg.Permission.Rules = []config.PermissionRuleConfig{{Tool: "task_run", Decision: "allow"}}
	container, err := BuildFromConfig(cfg, nil, BuildOptions{WorkingDir: root})
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	result := container.Tools.Execute(context.Background(), domain.AgentSpec{}, domain.ToolCall{
		ID: "run-command", Name: "task_run", Arguments: map[string]any{"task_id": "smoke"},
	})
	if !result.Success || !strings.Contains(result.Output, "go version") {
		t.Fatalf("registered command did not run: %+v", result)
	}
}

func TestIsolatedWorkspaceDisablesProcessLaunchingTools(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Memory.StateDir = "state"
	container, err := BuildFromConfig(cfg, nil, BuildOptions{WorkingDir: root, IsolatedWorkspace: true})
	if err != nil {
		t.Fatalf("BuildFromConfig() error = %v", err)
	}
	defer container.Close()

	for _, name := range []string{"task_run", "task_bind"} {
		result := container.Tools.Execute(context.Background(), domain.AgentSpec{}, domain.ToolCall{ID: name + "-1", Name: name, Arguments: map[string]any{"task_id": "irrelevant"}})
		if result.Success || !strings.Contains(result.Output, "process_execution_disabled") {
			t.Fatalf("%s result = %+v, want process_execution_disabled", name, result)
		}
	}
}
