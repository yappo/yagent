package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"yagent/internal/domain"
)

func (s *Service) RunTurn(ctx context.Context, request domain.TurnRequest) (domain.TurnResult, error) {
	if s.workflows.store == nil {
		return domain.TurnResult{}, fmt.Errorf("run turn requires a durable workflow store")
	}
	return s.runNewWorkflowTurn(ctx, newRunState(request), request)
}

func (s *Service) ContinueConversation(ctx context.Context, request domain.ConversationTurnRequest) (domain.TurnResult, error) {
	if s.workflows.store == nil {
		return domain.TurnResult{}, fmt.Errorf("conversation continuation requires a durable workflow store")
	}
	if request.ConversationID == "" {
		return domain.TurnResult{}, fmt.Errorf("conversation id is required")
	}
	if len(request.Messages) == 0 || strings.TrimSpace(latestUserMessage(request.Messages)) == "" {
		return domain.TurnResult{}, fmt.Errorf("conversation continuation requires a new user message")
	}
	history, profile, err := s.loadConversationHistory(ctx, request.ConversationID)
	if err != nil {
		return domain.TurnResult{}, err
	}
	turn := request.TurnRequest
	turn.Profile = fallbackString(turn.Profile, profile)
	run := newRunState(turn)
	run.ConversationID = request.ConversationID
	run.Messages = append(history, run.Messages...)
	return s.runNewWorkflowTurn(ctx, run, turn)
}

func (s *Service) RecoverWorkflow(ctx context.Context, request domain.WorkflowRecoveryRequest) (domain.TurnResult, error) {
	if s.workflows.store == nil {
		return domain.TurnResult{}, fmt.Errorf("workflow recovery requires a durable workflow store")
	}
	if request.WorkflowID == "" {
		return domain.TurnResult{}, fmt.Errorf("workflow id is required")
	}
	run := &domain.RunState{WorkflowID: request.WorkflowID}
	snapshot, err := s.workflows.store.LoadWorkflowSnapshot(ctx, request.WorkflowID)
	if err != nil {
		return domain.TurnResult{Run: run}, err
	}
	final, events, err := s.runDurableWorkGraph(ctx, run, snapshot)
	if err != nil {
		return domain.TurnResult{Events: events, Run: run}, err
	}
	if err := s.completeRun(ctx, run, final.Message); err != nil {
		return domain.TurnResult{Events: events, Run: run}, err
	}
	return domain.TurnResult{Message: final.Message, Events: events, Run: run}, nil
}

func newRunState(request domain.TurnRequest) *domain.RunState {
	now := time.Now()
	runID := newRuntimeID("run")
	workflowID := "workflow-" + runID
	messages := normalizeConversationMessages(request.Messages)
	messages = append(messages, provenanceMessages(request.Provenance)...)
	run := &domain.RunState{
		ID:                 workflowID,
		RootRunID:          workflowID,
		ConversationID:     domain.ConversationID("conversation-" + runID),
		ConversationTurnID: domain.ConversationTurnID("turn-" + runID),
		WorkflowID:         domain.WorkflowID(workflowID),
		Status:             domain.RunStatusRunning,
		CurrentPhase:       domain.RunPhaseIntake,
		Attempt:            1,
		Profile:            request.Profile,
		UserGoal:           latestUserMessage(request.Messages),
		Messages:           messages,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	run.Checkpoints = append(run.Checkpoints, checkpoint(run, domain.RunPhaseIntake, run.UserGoal))
	return run
}

func (s *Service) runNewWorkflowTurn(ctx context.Context, run *domain.RunState, request domain.TurnRequest) (turnResult domain.TurnResult, turnErr error) {
	run.SingleWorker = s.config.SingleWorker
	if err := validateProvenance(request.Provenance); err != nil {
		return domain.TurnResult{}, err
	}
	startedAt := time.Now()
	var allEvents []domain.ExecutionEvent
	if err := s.recordConversationTurn(ctx, run, request, domain.Message{}, nil, nil, startedAt); err != nil {
		return domain.TurnResult{}, fmt.Errorf("conversation turn intent could not be saved: %w", err)
	}
	defer func() {
		if err := s.recordConversationTurn(ctx, run, request, turnResult.Message, allEvents, turnErr, startedAt); err != nil {
			s.reportProjectionDegradation(run, "conversation turn", err)
		}
	}()
	if err := s.checkpointRun(ctx, run, "turn-start"); err != nil {
		return domain.TurnResult{}, err
	}

	inventory := s.buildAgentInventory()
	run.Artifacts = append(run.Artifacts, newInventoryArtifact(run, domain.RunPhaseIntake, "planner", inventory))
	if err := s.checkpointRun(ctx, run, "agent-inventory"); err != nil {
		return domain.TurnResult{}, err
	}
	snapshot, err := s.createWorkflowIntent(ctx, run, request)
	if err != nil {
		return domain.TurnResult{}, err
	}
	final, allEvents, err := s.runDurableWorkGraph(ctx, run, snapshot)
	if err != nil {
		return domain.TurnResult{}, s.failRun(ctx, run, err)
	}
	if err := s.completeRun(ctx, run, final.Message); err != nil {
		return domain.TurnResult{}, err
	}
	return domain.TurnResult{Message: final.Message, Events: allEvents, Run: run}, nil
}

func (s *Service) completeRun(ctx context.Context, run *domain.RunState, message domain.Message) error {
	if s.workflows.store == nil || run == nil || run.WorkflowID == "" {
		return fmt.Errorf("durable workflow state is required for completion")
	}
	snapshot, err := s.workflows.store.LoadWorkflowSnapshot(ctx, run.WorkflowID)
	if err != nil {
		return fmt.Errorf("completed workflow %q could not be loaded: %w", run.WorkflowID, err)
	}
	final := durableFinalResult(snapshot)
	if !durableWorkflowTerminal(snapshot) || final.Message.Content == "" || final.Message.Content != message.Content {
		return fmt.Errorf("workflow %q is not durably settled with the returned final response", run.WorkflowID)
	}
	run.Status = projectedRunStatus(snapshot.Workflow.Status)
	run.WorkflowRevision = snapshot.Workflow.Revision
	run.Messages = evidenceMessages(run.Messages, "Final response from the runtime:\n"+message.Content)
	run.Checkpoints = append(run.Checkpoints, checkpoint(run, run.CurrentPhase, message.Content))
	_ = s.rememberRun(ctx, run)
	if err := s.checkpointRun(ctx, run, "turn-complete"); err != nil {
		s.reportProjectionDegradation(run, "run", err)
	}
	return nil
}
