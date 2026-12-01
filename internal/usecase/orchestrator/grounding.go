package orchestrator

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"yagent/internal/domain"
)

var repositoryPathClaimPattern = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.-])((?:internal|cmd|pkg|docs|testdata|\.yagent)/[A-Za-z0-9_./-]+)`)

func ungroundedRepositoryPaths(run *domain.RunState, response string) []string {
	known := groundedRepositoryPaths(run)
	claims := repositoryPathClaimPattern.FindAllStringSubmatch(response, -1)
	unknown := map[string]struct{}{}
	for _, match := range claims {
		if len(match) < 2 {
			continue
		}
		claim := normalizeGroundingPath(match[1])
		if claim == "" || groundedPathKnown(claim, known) {
			continue
		}
		unknown[claim] = struct{}{}
	}
	out := make([]string, 0, len(unknown))
	for path := range unknown {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func groundedRepositoryPaths(run *domain.RunState) []string {
	if run == nil {
		return nil
	}
	paths := []string{}
	for _, artifact := range run.Artifacts {
		switch artifact.Kind {
		case "tool_output":
			var payload domain.ToolOutputArtifactPayload
			if json.Unmarshal(artifact.Payload, &payload) == nil && payload.Success {
				paths = append(paths, payload.ObservedPaths...)
			}
		case "repo_map":
			if run.SingleWorker {
				continue
			} // Hints from earlier turns are not evidence for this workflow.
			var payload domain.RepoMapArtifactPayload
			if json.Unmarshal(artifact.Payload, &payload) != nil {
				continue
			}
			for _, entry := range payload.Entries {
				if entry.Source == "messages" {
					continue
				}
				paths = append(paths, normalizeGroundingPath(entry.Path))
			}
		case "change_set":
			var payload domain.ChangeSetArtifactPayload
			if json.Unmarshal(artifact.Payload, &payload) != nil {
				continue
			}
			for _, file := range payload.Files {
				paths = append(paths, normalizeGroundingPath(file.Path))
			}
		}
	}
	return compactPaths(paths)
}

// A denied or failed observation cannot support a completed repository inspection.
func missingObservation(artifacts []domain.RunArtifact, required bool) string {
	var failure string
	for _, artifact := range artifacts {
		if artifact.Kind != "tool_output" {
			continue
		}
		var payload domain.ToolOutputArtifactPayload
		if json.Unmarshal(artifact.Payload, &payload) != nil {
			continue
		}
		if payload.Success {
			return ""
		}
		failure = payload.ToolName
	}
	if failure == "" {
		if required {
			return "調査対象を確認したツールの実行記録がないため、結果を確認できませんでした。"
		}
		return ""
	}
	return "ツールによる確認がすべて失敗したため、依頼の結果を確認できませんでした。最後に失敗したツールは " + failure + " です。"
}

func missingCompletionEvidence(kind domain.TaskKind, artifacts []domain.RunArtifact) string {
	if reason := missingObservation(artifacts, kind == domain.TaskKindResearch || kind == domain.TaskKindReview); reason != "" {
		return reason
	}
	if kind == domain.TaskKindTest || kind == domain.TaskKindMutate {
		if check, ok := latestCommandEvidence(artifacts); !ok || !check.Success {
			return "現在の状態で成功した登録済み検査の実行記録がないため、テスト結果を確認できませんでした。"
		}
	}
	return ""
}

func groundedPathKnown(claim string, known []string) bool {
	for _, path := range known {
		if path == claim || strings.HasPrefix(path, claim+"/") {
			return true
		}
	}
	return false
}

func normalizeGroundingPath(value string) string {
	value = strings.Trim(value, "`'\"()[]{}<>,.;:!?")
	value = strings.TrimPrefix(value, "./")
	if value == "" {
		return ""
	}
	return filepath.ToSlash(filepath.Clean(value))
}
