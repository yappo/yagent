package orchestrator

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"yagent/internal/domain"
)

// Only literal relative paths from the user's goal can become requested sources.
// The planner decides whether each is an input, an example, or an exclusion.
var sourceNamePattern = regexp.MustCompile("`[^`\r\n]+`|\"[^\"\r\n]+\"|「[^」\r\n]+」|" +
	`[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]*)+|[A-Za-z0-9_-][A-Za-z0-9_.-]*\.[A-Za-z0-9_-]+`)

func explicitSourceNames(goal string) []string {
	var names []string
	for _, pos := range sourceNamePattern.FindAllStringIndex(goal, -1) {
		token := goal[pos[0]:pos[1]]
		name := strings.TrimRight(token, ".")
		if strings.HasPrefix(token, "`") || strings.HasPrefix(token, "\"") || strings.HasPrefix(token, "「") {
			name = strings.Trim(token, "`\"「」")
			if !strings.ContainsAny(name, "/.") {
				continue
			}
		}
		if name == "" || !filepath.IsLocal(name) || strings.Contains(name, "://") || (pos[0] > 0 && (goal[pos[0]-1] == '/' || goal[pos[0]-1] == ':')) {
			continue
		}
		names = appendUnique(names, name)
	}
	return names
}

func requestedChecks(candidates []string, choices map[string]string) map[string]string {
	checks := make(map[string]string)
	for _, name := range candidates {
		if tool := choices[name]; tool == "fs_read" || tool == "fs_list" {
			checks[filepath.Clean(name)] = tool
		}
	}
	return checks
}

func sortedSourceNames(checks map[string]string) []string {
	return slices.Sorted(maps.Keys(checks))
}

// Narrow only the offered schema. Every call still passes through the normal
// tool executor, its permission checks, and the durable action ledger.
func toolsForSources(tools []domain.ToolDefinition, checks map[string]string) []domain.ToolDefinition {
	var offered []domain.ToolDefinition
	for _, tool := range tools {
		var paths []string
		for name, operation := range checks {
			if operation == tool.Name {
				paths = append(paths, name)
			}
		}
		if len(paths) == 0 {
			continue
		}
		slices.Sort(paths)
		props, ok := tool.Parameters["properties"].(map[string]any)
		if !ok {
			continue
		}
		props = maps.Clone(props)
		props["path"] = enumSchema(paths, "Source path explicitly requested for inspection.")
		tool.Parameters = maps.Clone(tool.Parameters)
		tool.Parameters["properties"] = props
		offered = append(offered, tool)
	}
	return offered
}

func markSourceAttempted(checks map[string]string, call domain.ToolCall) {
	if len(checks) == 0 {
		return
	}
	if name, ok := call.Arguments["path"].(string); ok && checks[filepath.Clean(name)] == call.Name {
		delete(checks, filepath.Clean(name))
	}
}

func uncheckedSources(checks map[string]string, artifacts []domain.RunArtifact) []string {
	if len(checks) == 0 {
		return nil
	}
	missing := maps.Clone(checks)
	for _, artifact := range artifacts {
		if artifact.Kind != "tool_output" {
			continue
		}
		var out domain.ToolOutputArtifactPayload
		if json.Unmarshal(artifact.Payload, &out) != nil || !out.Success {
			continue
		}
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal([]byte(out.NormalizedArgs), &args) != nil || args.Path == "" {
			continue
		}
		name := filepath.Clean(args.Path)
		if missing[name] == out.ToolName && slices.Contains(out.ObservedPaths, name) {
			delete(missing, name)
		}
	}
	return sortedSourceNames(missing)
}
