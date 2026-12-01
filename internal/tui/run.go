package tui

import (
	"context"
	"fmt"
	"os"

	tea "charm.land/bubbletea/v2"

	"yagent/internal/domain"
)

type Session struct {
	Runner          domain.Orchestrator
	WorkingDir      string
	DefaultModel    string
	RoutingProfiles []string
	Tools           interface {
		Definitions(domain.AgentSpec) []domain.ToolDefinition
	}
	Tasks interface {
		List(context.Context) []domain.TaskDefinition
	}
	MCPBindings   interface{ BoundTools() []domain.BoundMCPTool }
	Agents        interface{ List() []domain.AgentSpec }
	Conversations interface {
		ListConversationTurns(context.Context, int) ([]domain.ConversationTurnRecord, error)
	}
	Memory memoryReader
}

type memoryReader interface {
	LoadMemory(context.Context) (*domain.WorkspaceMemory, error)
}

func Run(session Session, bridge *RuntimeBridge) error {
	m := newModel(session)
	if m.cancelStatus != nil {
		defer m.cancelStatus()
	}
	program := tea.NewProgram(m)
	bridge.Attach(program)

	if observable, ok := session.Runner.(domain.ObservableOrchestrator); ok {
		observable.SetObserver(bridge)
		defer observable.SetObserver(nil)
	}

	if _, err := program.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "エラー: %v\n", err)
		return err
	}
	return nil
}
