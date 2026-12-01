package cli

import (
	"yagent/internal/app"
	"yagent/internal/tui"
)

func runTUI(configPath string, logPath string) error {
	bridge := tui.NewRuntimeBridge()
	container, err := app.Build(configPath, bridge, app.BuildOptions{LogPath: logPath})
	if err != nil {
		return err
	}
	defer container.Close()
	return tui.Run(tui.Session{
		Runner:          container.Orchestrator,
		WorkingDir:      container.WorkingDir,
		DefaultModel:    container.DefaultModel,
		RoutingProfiles: container.RoutingProfiles,
		Tools:           container.Tools,
		Tasks:           container.TaskCatalog,
		MCPBindings:     container.MCPBindings,
		Agents:          container.AgentCatalog,
		Conversations:   container.Conversations,
		Memory:          container.MemoryStore,
	}, bridge)
}
