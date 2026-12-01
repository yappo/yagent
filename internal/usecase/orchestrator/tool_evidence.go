package orchestrator

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"yagent/internal/domain"
)

// Keep the original tool output in the durable action. Only the model-facing
// view is shortened, so recovery and audit can use the same source again.
func modelToolEvidence(name, output string, paths []string) string {
	if name == "fs_list" && len(paths) > 0 {
		var listing struct {
			Entries []struct {
				Path string `json:"path"`
				Type string `json:"type"`
			} `json:"entries"`
			Summary struct {
				Truncated bool `json:"truncated"`
			} `json:"summary"`
		}
		if json.Unmarshal([]byte(output), &listing) == nil {
			// Keep the entry types when dropping sizes and scan statistics.
			// The model needs them to choose fs_read versus fs_list.
			kinds := map[string]string{paths[0]: "directory"}
			for _, entry := range listing.Entries {
				kinds[path.Join(paths[0], entry.Path)] = entry.Type
			}
			var lines []string
			for _, name := range paths {
				lines = append(lines, strings.TrimSpace(kinds[name]+" "+name))
			}
			output = "Listed entries (type and workspace path):\n" + strings.Join(lines, "\n")
			if listing.Summary.Truncated {
				output += "\n[partial listing]"
			}
		}
	}
	return evidenceExcerpt(output, 4608)
}

func evidenceExcerpt(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit] + "\n[excerpt]"
}

// Source labels identify observations within one invocation. Stable artifact IDs stay in the
// workflow and are restored when the model's answer is recorded.
type answerSource struct {
	id      string
	label   string
	paths   []string
	excerpt string
}

// Only carry a command result across phases while subsequent observations
// preserve the workspace. Missing side-effect metadata is treated conservatively.
func latestCommandEvidence(artifacts []domain.RunArtifact) (domain.ToolOutputArtifactPayload, bool) {
	for i := len(artifacts) - 1; i >= 0; i-- {
		if artifacts[i].Kind != "tool_output" {
			continue
		}
		var out domain.ToolOutputArtifactPayload
		if json.Unmarshal(artifacts[i].Payload, &out) != nil {
			break
		}
		if out.ToolName == "task_run" {
			return out, true
		}
		if !out.RejectedBeforeExecution && out.SideEffectClass != domain.SideEffectNone {
			break
		}
	}
	return domain.ToolOutputArtifactPayload{}, false
}

func answerSources(artifacts []domain.RunArtifact) []answerSource {
	var sources []answerSource
	remaining := 12000
	for i := len(artifacts) - 1; i >= 0 && remaining > 256; i-- {
		artifact := artifacts[i]
		var text, label string
		var paths []string
		switch artifact.Kind {
		case "tool_output":
			var result domain.ToolOutputArtifactPayload
			if json.Unmarshal(artifact.Payload, &result) != nil || !result.Success {
				continue
			}
			label = result.ToolName
			paths = result.ObservedPaths
			if len(paths) > 0 {
				label += " " + paths[0]
			}
			text = result.ToolName
			if len(result.ObservedPaths) > 0 && result.ToolName != "fs_list" {
				text += " " + result.ObservedPaths[0]
			}
			text += "\n" + modelToolEvidence(result.ToolName, result.Output, result.ObservedPaths)
		case "test_report", "change_set", "review_findings":
			label = artifact.Kind
			text = artifact.Kind + "\n" + artifact.Text
		default:
			continue
		}
		excerpt := evidenceExcerpt(text, min(remaining, 2400))
		sources = append(sources, answerSource{id: artifact.ID, label: fmt.Sprintf("%s (%d)", label, len(sources)+1), paths: paths, excerpt: excerpt})
		remaining -= len(excerpt) + 16
	}
	if len(sources) == 0 {
		if item, ok := latestArtifactOfKind(artifacts, "execution"); ok {
			sources = append(sources, answerSource{id: item.ID, label: "execution", excerpt: evidenceExcerpt(item.Text, 2400)})
		}
	}
	return sources
}

func configureLocalAnswer(invocation *domain.AgentInvocation, sources []answerSource) {
	var lines []string
	var ids []string
	for _, source := range sources {
		ids = append(ids, source.label)
		lines = append(lines, source.label+"\n"+source.excerpt)
	}
	invocation.Messages = evidenceMessages(invocation.Messages, strings.Join(lines, "\n\n"))
	invocation.Context.ExpectedOutput = map[string]any{"goal": "Answer the original request in its language and at the requested length. Group related facts into complete sentences. Include a source only when it supports the finding; you need not use every source. Mention only exact observed paths or their parents. Put the source label only in the source field."}
	item := map[string]any{"type": "object", "properties": map[string]any{"finding": map[string]any{"type": "string", "minLength": 1}, "source": enumSchema(ids, "Exact label of the source supporting the finding.")}, "required": []string{"finding", "source"}, "additionalProperties": false}
	invocation.ResponseFormat = &domain.ResponseFormat{Type: "json_schema", Name: "findings", Strict: true, Schema: map[string]any{"type": "object", "properties": map[string]any{"findings": map[string]any{"type": "array", "minItems": 1, "maxItems": len(sources), "items": item}}, "required": []string{"findings"}, "additionalProperties": false}}
}

func localAnswerMessage(message domain.Message, sources []answerSource) (domain.Message, error) {
	var answer struct {
		Findings []struct {
			Text   string `json:"finding"`
			Source string `json:"source"`
		} `json:"findings"`
	}
	if err := json.Unmarshal([]byte(message.Content), &answer); err != nil || len(answer.Findings) == 0 {
		return message, fmt.Errorf("根拠付きの回答を生成できませんでした。")
	}
	if len(answer.Findings) > len(sources) {
		return message, fmt.Errorf("関連する所見をまとめて、提示した証拠 %d 件以内で回答してください。", len(sources))
	}
	var lines []string
	var claims []domain.GroundedClaim
	byLabel := make(map[string]answerSource, len(sources))
	for _, source := range sources {
		byLabel[source.label] = source
	}
	for _, finding := range answer.Findings {
		text := strings.TrimSpace(finding.Text)
		source, ok := byLabel[finding.Source]
		if text == "" || !ok {
			return message, fmt.Errorf("回答と照合できる根拠がありませんでした。")
		}
		refs := []string{source.id}
		// Bind explicit repository paths to the provider that saw them, even
		// when the model cites another observation as support for the prose.
		for _, match := range repositoryPathClaimPattern.FindAllStringSubmatch(text, -1) {
			path := normalizeGroundingPath(match[1])
			if groundedPathKnown(path, source.paths) {
				continue
			}
			for _, candidate := range sources {
				if groundedPathKnown(path, candidate.paths) {
					refs = appendUnique(refs, candidate.id)
					break
				}
			}
		}
		lines = append(lines, text)
		claims = append(claims, domain.GroundedClaim{Claim: text, EvidenceRefs: refs})
	}
	message.Content = strings.Join(lines, "\n\n")
	if message.Metadata == nil {
		message.Metadata = map[string]string{}
	}
	message.Metadata[finalResponseRawJSONMetadataKey] = string(marshalArtifactPayload(domain.FinalResponseArtifactPayload{Response: message.Content, Claims: claims}))
	return message, nil
}
