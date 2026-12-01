package orchestrator

import (
	"slices"
	"testing"

	"yagent/internal/domain"
)

func TestRequestedSourceChecksStayWithinUserNamedInputs(t *testing.T) {
	if names := explicitSourceNames("「docs/設計 資料.md」と `./src/入力.go` を確認"); !slices.Equal(names, []string{"docs/設計 資料.md", "./src/入力.go"}) {
		t.Fatalf("literal quoted paths were split: %v", names)
	}
	names := explicitSourceNames("README.md と internal/ を確認。docs/example.md は例で読まない。")
	checks := requestedChecks(names, map[string]string{
		"README.md": "fs_read", "internal/": "fs_list", "docs/example.md": "omit", "unmentioned.txt": "fs_read",
	})
	if len(checks) != 2 || checks["README.md"] != "fs_read" || checks["internal"] != "fs_list" {
		t.Fatalf("candidates=%v checks=%v", names, checks)
	}
	props := map[string]any{"path": map[string]any{"type": "string"}}
	tools := []domain.ToolDefinition{{Name: "fs_read", Parameters: map[string]any{"properties": props}}, {Name: "fs_list", Parameters: map[string]any{"properties": props}}, {Name: "fs_write"}}
	offered := toolsForSources(tools, checks)
	if len(offered) != 2 || len(props["path"].(map[string]any)) != 1 {
		t.Fatal("source-specific tools changed the registry or exposed a write tool")
	}
	for _, tool := range offered {
		paths := tool.Parameters["properties"].(map[string]any)["path"].(map[string]any)["enum"].([]string)
		if len(paths) != 1 || checks[paths[0]] != tool.Name {
			t.Fatalf("%s: %v", tool.Name, paths)
		}
	}
	markSourceAttempted(checks, domain.ToolCall{Name: "fs_list", Arguments: map[string]any{"path": "README.md"}})
	if len(checks) != 2 {
		t.Fatal("wrong operation satisfied a source")
	}
	markSourceAttempted(checks, domain.ToolCall{Name: "fs_read", Arguments: map[string]any{"path": "./README.md"}})
	if len(checks) != 1 {
		t.Fatal("source attempt not recorded")
	}
}

func TestCompletionRequiresSuccessfulOutputForEachNamedSource(t *testing.T) {
	checks := map[string]string{"README.md": "fs_read", "internal": "fs_list"}
	a := func(name, args string, success bool, paths ...string) domain.RunArtifact {
		return domain.RunArtifact{Kind: "tool_output", Payload: marshalArtifactPayload(domain.ToolOutputArtifactPayload{ToolName: name, NormalizedArgs: args, Success: success, ObservedPaths: paths})}
	}
	records := []domain.RunArtifact{a("fs_read", `{"path":"README.md"}`, true, "README.md"), a("fs_list", `{"path":"internal"}`, false)}
	if got := uncheckedSources(checks, records); !slices.Equal(got, []string{"internal"}) {
		t.Fatalf("missing: %v", got)
	}
	records = append(records, a("fs_list", `{"path":"./internal/"}`, true, "internal", "internal/config"))
	if got := uncheckedSources(checks, records); len(got) != 0 {
		t.Fatalf("missing: %v", got)
	}
}
