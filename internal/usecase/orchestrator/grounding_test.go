package orchestrator

import (
	"context"
	"strings"
	"testing"

	"yagent/internal/domain"
)

func TestLocalFinalAnswerRepairsUnsupportedPathWithoutTools(t *testing.T) {
	for _, repair := range []string{"README.md", "internal/missing.go"} {
		t.Run(repair, func(t *testing.T) {
			responses := []domain.ModelResponse{}
			for _, finding := range []string{"internal/missing.go", repair} {
				responses = append(responses, domain.ModelResponse{Message: domain.Message{
					Role: domain.RoleAssistant, Content: `{"findings":[{"finding":"` + finding + `","source":"fs_read README.md (1)"}]}`,
				}})
			}
			calls := 0
			model := &fakeModelClient{responses: map[string][]domain.ModelResponse{"manager": responses}, inspect: func(r domain.ModelRequest) {
				calls++
				if len(r.Tools) > 0 || r.ResponseFormat == nil {
					t.Fatal("correction must be tool-free and structured")
				}
			}}
			service := newTestService(Dependencies{Model: model, Tools: &fakeToolExecutor{}, Agents: fakeCatalog{agents: map[string]domain.AgentSpec{"manager": {ID: "manager"}}}}, Config{})
			run := &domain.RunState{ID: "run", RootRunID: "run", SingleWorker: true, Artifacts: []domain.RunArtifact{
				{ID: "read", Kind: "tool_output", Payload: marshalArtifactPayload(domain.ToolOutputArtifactPayload{ToolName: "fs_read", Success: true, ObservedPaths: []string{"README.md"}, Output: "ok"})},
			}}
			plan := &domain.ExecutionPlan{TaskKind: domain.TaskKindResearch, Finalize: &domain.PlannedAgentAssignment{AgentID: "manager"}}
			out := service.executeFinalizeUnit(context.Background(), run, plan, domain.TurnRequest{}, domain.WorkUnit{Kind: "finalize", Phase: domain.RunPhaseFinalize}, graphExecutionState{}, domain.LeaseCredential{})
			if out.err != nil || calls != 2 || (out.needsAttention != "") != (repair != "README.md") {
				t.Fatalf("calls=%d reason=%q err=%v", calls, out.needsAttention, out.err)
			}
		})
	}
}

func TestUngroundedRepositoryPathsRejectsUnobservedClaims(t *testing.T) {
	run := &domain.RunState{Artifacts: []domain.RunArtifact{newRepoMapArtifact(&domain.RunState{ID: "run"}, domain.RunPhaseExecute, "coder", []domain.RepoMapEntry{
		{Path: "internal/usecase/orchestrator/work_graph.go", Source: "observation:fs_read"},
		{Path: "internal/untrusted.go", Source: "messages"},
	})}}
	unknown := ungroundedRepositoryPaths(run, "The runner is internal/usecase/orchestrator/work_graph.go, but internal/imaginary/agent.go is also present.")
	if len(unknown) != 1 || unknown[0] != "internal/imaginary/agent.go" {
		t.Fatalf("ungrounded paths = %+v", unknown)
	}
}

func TestUngroundedRepositoryPathsAllowsObservedDirectoriesAndChanges(t *testing.T) {
	run := &domain.RunState{Artifacts: []domain.RunArtifact{
		newRepoMapArtifact(&domain.RunState{ID: "run"}, domain.RunPhaseExecute, "coder", []domain.RepoMapEntry{{Path: "internal/usecase/orchestrator/work_graph.go", Source: "observation:fs_read"}}),
		newChangeSetArtifact(&domain.RunState{ID: "run"}, domain.RunPhaseExecute, "coder", domain.ChangeSetArtifactPayload{Files: []domain.ChangeSetFile{{Path: "docs/runtime.md"}}}),
	}}
	if unknown := ungroundedRepositoryPaths(run, "See internal/usecase and docs/runtime.md."); len(unknown) != 0 {
		t.Fatalf("unexpected ungrounded paths = %+v", unknown)
	}
}

func TestValidateGroundedClaimsRequiresExistingEvidence(t *testing.T) {
	run := &domain.RunState{Artifacts: []domain.RunArtifact{{ID: "exec-1", Kind: "execution"}}}
	valid := domain.FinalResponseArtifactPayload{Claims: []domain.GroundedClaim{{Claim: "the execution completed", EvidenceRefs: []string{"exec-1"}}}}
	if issue := validateGroundedClaims(run, valid); issue != "" {
		t.Fatalf("valid claim rejected: %s", issue)
	}
	unknown := valid
	unknown.Claims = []domain.GroundedClaim{{Claim: "the execution completed", EvidenceRefs: []string{"missing"}}}
	if issue := validateGroundedClaims(run, unknown); issue == "" {
		t.Fatal("unknown evidence reference was accepted")
	}
	missing := valid
	missing.Claims = []domain.GroundedClaim{{Claim: "the execution completed", EvidenceRefs: nil}}
	if issue := validateGroundedClaims(run, missing); issue == "" {
		t.Fatal("claim without evidence was accepted")
	}
}

func TestFinalResponseGroundingRequiresStructuredContract(t *testing.T) {
	run := &domain.RunState{Artifacts: []domain.RunArtifact{{ID: "exec-1", Kind: "execution"}}}
	if issue := finalResponseGroundingIssue(run, domain.Message{Content: "plain final response"}); issue == "" {
		t.Fatal("plain final response bypassed the grounding contract")
	}
	valid := domain.Message{Metadata: map[string]string{
		finalResponseRawJSONMetadataKey: `{"response":"done","claims":[{"claim":"the execution completed","evidence_refs":["exec-1"]}]}`,
	}}
	if issue := finalResponseGroundingIssue(run, valid); issue != "" {
		t.Fatalf("valid structured final response rejected: %s", issue)
	}
}

func TestSingleWorkerGroundsPathsFromSuccessfulProviderResults(t *testing.T) {
	artifact := func(success bool, paths ...string) domain.RunArtifact {
		return domain.RunArtifact{Kind: "tool_output", Payload: marshalArtifactPayload(domain.ToolOutputArtifactPayload{ToolName: "fs_list", Success: success, ObservedPaths: paths, Output: "internal/invented.go"})}
	}
	run := &domain.RunState{SingleWorker: true, Artifacts: []domain.RunArtifact{
		newRepoMapArtifact(&domain.RunState{ID: "run"}, domain.RunPhasePlan, "planner", []domain.RepoMapEntry{{Path: "internal/stale.go", Source: "memory"}}),
		artifact(false, "internal/failed.go"),
	}}
	if reason := missingObservation(run.Artifacts, true); reason == "" {
		t.Fatal("failed inspection was treated as successful")
	}
	run.Artifacts = append(run.Artifacts, artifact(true, "internal/app/bootstrap.go"))
	if reason := missingObservation(run.Artifacts, true); reason != "" {
		t.Fatal(reason)
	}
	unknown := ungroundedRepositoryPaths(run, "internal/app, internal/failed.go, internal/invented.go, internal/stale.go")
	if strings.Join(unknown, ",") != "internal/failed.go,internal/invented.go,internal/stale.go" {
		t.Fatalf("unobserved paths: %q", unknown)
	}
}

func TestLocalAnswerUsesOnlyPresentedSources(t *testing.T) {
	sources := []answerSource{{id: "tool-123", label: "fs_read README.md (1)", excerpt: "actual output"}}
	msg, err := localAnswerMessage(domain.Message{Content: `{"findings":[{"finding":"確認できた。","source":"fs_read README.md (1)"}]}`}, sources)
	if err != nil || msg.Content != "確認できた。" {
		t.Fatalf("reply=%+v err=%v", msg, err)
	}
	parsed, ok := parseFinalResponseJSON(msg.Metadata[finalResponseRawJSONMetadataKey])
	if !ok || len(parsed.Claims) != 1 || parsed.Claims[0].EvidenceRefs[0] != "tool-123" {
		t.Fatalf("lost evidence: %+v", parsed)
	}
	for _, text := range []string{`{"findings":[]}`, `{"findings":[{"finding":" ","source":"fs_read README.md (1)"}]}`, `{"findings":[{"finding":"x","source":"2"}]}`, `{"findings":[{"finding":"x","source":"fs_read README.md (1)"},{"finding":"y","source":"fs_read README.md (1)"}]}`} {
		if _, err := localAnswerMessage(domain.Message{Content: text}, sources); err == nil {
			t.Fatalf("accepted %s", text)
		}
	}
}

func TestResearchCannotCompleteOnUnexecutedToolLikeText(t *testing.T) {
	artifacts := []domain.RunArtifact{{Kind: "execution", Text: "<tool_call>fs_read README.md</tool_call>"}}
	if missingCompletionEvidence(domain.TaskKindResearch, artifacts) == "" || missingCompletionEvidence(domain.TaskKindCasual, artifacts) != "" {
		t.Fatal("research needs an actual observation; conversation can answer directly")
	}
}

func TestCompactListingPreservesEntryKindsAndObservedPaths(t *testing.T) {
	output := `{"entries":[{"path":"cli","type":"directory"},{"path":"main.go","type":"file"},{"path":"unreturned","type":"file"}]}`
	got := modelToolEvidence("fs_list", output, []string{"internal", "internal/cli", "internal/main.go"})
	if !strings.Contains(got, "directory internal/cli") || !strings.Contains(got, "file internal/main.go") || strings.Contains(got, "unreturned") {
		t.Fatalf("compact listing: %s", got)
	}
}
