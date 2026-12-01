package app

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"yagent/internal/config"
	"yagent/internal/domain"
	agentcatalog "yagent/internal/infra/agents/catalog"
	"yagent/internal/infra/audit"
	infraLLM "yagent/internal/infra/llm"
	"yagent/internal/infra/logging"
	mcpstdio "yagent/internal/infra/mcp/stdio"
	"yagent/internal/infra/policy"
	"yagent/internal/infra/processisolation"
	"yagent/internal/infra/state"
	fstools "yagent/internal/infra/tools/fs"
	gittools "yagent/internal/infra/tools/git"
	mcptools "yagent/internal/infra/tools/mcp"
	patchtools "yagent/internal/infra/tools/patch"
	"yagent/internal/infra/tools/registry"
	searchtools "yagent/internal/infra/tools/search"
	tasktools "yagent/internal/infra/tools/task"
	"yagent/internal/usecase/contextengine"
	"yagent/internal/usecase/orchestrator"
	"yagent/internal/usecase/taskcatalog"
)

type Container struct {
	Orchestrator    domain.Orchestrator
	Tools           domain.ToolExecutor
	TaskCatalog     domain.TaskCatalog
	MCPBindings     domain.MCPConnectionManager
	AgentCatalog    domain.AgentCatalog
	Conversations   domain.ConversationStore
	MemoryStore     domain.RepoMemoryStore
	WorkingDir      string
	DefaultModel    string
	RoutingProfiles []string
	logger          *logging.Logger
}

type BuildOptions struct {
	LogPath           string
	WorkingDir        string
	IsolatedWorkspace bool
}

func Build(configPath string, approver domain.Approver, options BuildOptions) (*Container, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	return BuildFromConfig(cfg, approver, options)
}

func BuildFromConfig(cfg config.Config, approver domain.Approver, options BuildOptions) (_ *Container, err error) {
	server, err := cfg.ResolveServer()
	if err != nil {
		return nil, err
	}

	pwd, err := resolveWorkingDir(options.WorkingDir)
	if err != nil {
		return nil, err
	}

	var logger *logging.Logger
	if options.LogPath != "" {
		logger, err = logging.NewFileLogger(options.LogPath)
		if err != nil {
			return nil, fmt.Errorf("ログファイルのオープンに失敗しました: %w", err)
		}
		defer func() {
			if err != nil {
				_ = logger.Close()
			}
		}()
		approver = logging.LoggingApprover{Base: approver, Logger: logger}
	}

	allowPaths := append([]string{pwd}, cfg.File.AllowPaths...)
	pathPolicy := policy.NewPathPolicyWithRules(pwd, allowPaths, pathRulesFromConfig(cfg.File))
	policyEngine := policy.NewEngine(policyRulesFromConfig(cfg.Permission.Rules)...)
	runStore, err := OpenStateStore(cfg.Memory, pwd)
	if err != nil {
		return nil, err
	}
	if approver != nil {
		approver = audit.PermissionAuditApprover{Base: approver, Store: runStore}
	}
	memoryStore := domain.RepoMemoryStore(nil)
	if cfg.Memory.Enabled && cfg.Features.RepoMemory {
		memoryStore = runStore
	}
	contextCfg := cfg.Context
	if !cfg.Features.AdaptiveCompaction {
		contextCfg.CompactAfterTurns = 1 << 30
		contextCfg.CompactAfterToolCalls = 1 << 30
		contextCfg.CompactAfterEstTokens = 1 << 30
		contextCfg.CompactAfterVerifyCycles = 1 << 30
	}
	contextEngine := contextengine.New(contextCfg, memoryStore, runStore, cfg.Memory.MaxFacts)

	taskCatalog, err := taskcatalog.NewWithOptions(pwd, taskcatalog.LoadOptions{
		IncludeUserTasks: !options.IsolatedWorkspace,
		ConfineToWorkDir: options.IsolatedWorkspace,
	})
	if err != nil {
		return nil, err
	}
	isolation, err := processisolation.New(cfg.Execution.ProcessIsolation)
	if err != nil {
		return nil, err
	}
	mcpBindings := taskcatalog.NewMCPBindings(mcpstdio.NewFactoryWithIsolation(logger, isolation))

	tools := registry.New(
		fstools.NewReadTool(pathPolicy, policyEngine, approver),
		fstools.NewWriteTool(pathPolicy, policyEngine, approver),
		fstools.NewListTool(pathPolicy, policyEngine, approver),
		fstools.NewStatTool(pathPolicy, policyEngine, approver),
		fstools.NewRemoveTool(pathPolicy, policyEngine, approver),
		fstools.NewMoveTool(pathPolicy, policyEngine, approver),
		searchtools.NewTextTool(pathPolicy, policyEngine, approver),
		searchtools.NewFilesTool(pathPolicy, policyEngine, approver),
		gittools.NewStatusTool(pathPolicy, policyEngine, approver),
		gittools.NewDiffTool(pathPolicy, policyEngine, approver),
		gittools.NewLogTool(pathPolicy, policyEngine, approver),
		gittools.NewShowTool(pathPolicy, policyEngine, approver),
		gittools.NewBranchTool(pathPolicy, policyEngine, approver),
		gittools.NewBlameTool(pathPolicy, policyEngine, approver),
		gittools.NewFileHistoryTool(pathPolicy, policyEngine, approver),
		tasktools.NewListTool(taskCatalog, mcpBindings),
		tasktools.NewRunToolWithOptions(taskCatalog, policyEngine, approver, memoryStore, tasktools.ExecutionOptions{AllowProcessExecution: !options.IsolatedWorkspace || isolation != nil, Isolation: isolation}),
		tasktools.NewBindToolWithOptions(taskCatalog, mcpBindings, policyEngine, approver, tasktools.ExecutionOptions{AllowProcessExecution: !options.IsolatedWorkspace || isolation != nil}),
		patchtools.New(pathPolicy, policyEngine, approver),
	)
	tools.RegisterProvider(mcptools.NewProvider(mcpBindings, policyEngine, approver))
	tools.SetDurableActionGuard(state.NewDurableActionGuard(runStore))

	agents := agentcatalog.New(cfg.Agents)
	if err := agents.LoadUserAgents(cfg.AgentCatalog.Paths); err != nil {
		return nil, err
	}

	client, err := infraLLM.NewRouter(cfg)
	if err != nil {
		return nil, err
	}
	client.SetAuditStore(runStore)

	return &Container{
		Orchestrator: orchestrator.New(orchestrator.Dependencies{
			Model:             client,
			Tools:             tools,
			Agents:            agents,
			TraceSink:         logger,
			Approver:          approver,
			ContextEngine:     contextEngine,
			RunStore:          runStore,
			MemoryStore:       memoryStore,
			RuntimeStore:      runStore,
			ConversationStore: runStore,
			WorkflowStore:     runStore,
		}, orchestrator.Config{
			MaxParallelAgents:       cfg.Execution.MaxParallelAgents,
			MaxHandoffDepth:         cfg.Execution.MaxHandoffDepth,
			SingleWorker:            cfg.Harness.SingleWorker,
			MaxVerificationAttempts: cfg.Harness.MaxVerificationAttempts,
			DefaultTimeout:          cfg.Execution.DefaultTimeout.Duration,
			DefaultModel:            server.Model,
			DisablePhaseHarness:     !cfg.Features.PhaseHarness,
			ContinuationPolicy:      cfg.Harness.ContinuationPolicy,
			WorkerID:                fmt.Sprintf("worker-%d-%d", os.Getpid(), time.Now().UnixNano()),
			WorkflowLeaseDuration:   workflowLeaseDuration(cfg),
		}),
		Tools:           tools,
		TaskCatalog:     taskCatalog,
		MCPBindings:     mcpBindings,
		AgentCatalog:    agents,
		Conversations:   runStore,
		MemoryStore:     memoryStore,
		WorkingDir:      pwd,
		DefaultModel:    server.Model,
		RoutingProfiles: routingProfileNames(cfg.Routing.Profiles),
		logger:          logger,
	}, nil
}

func (c *Container) Close() error {
	return c.logger.Close()
}

// OpenStateStore opens the configured directory without starting the model or tools.
// An empty workingDir uses the caller's current directory.
func OpenStateStore(memory config.MemoryConfig, workingDir string) (*state.FileStore, error) {
	dir := memory.StateDir
	if !filepath.IsAbs(dir) {
		if workingDir == "" {
			pwd, err := os.Getwd()
			if err != nil {
				return nil, err
			}
			workingDir = pwd
		}
		dir = filepath.Join(workingDir, dir)
	}
	return state.NewFileStore(dir)
}

func resolveWorkingDir(override string) (string, error) {
	workingDir := override
	if workingDir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("カレントディレクトリの取得に失敗しました: %w", err)
		}
		workingDir = cwd
	}
	abs, err := filepath.Abs(workingDir)
	if err != nil {
		return "", fmt.Errorf("作業ディレクトリの解決に失敗しました: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("作業ディレクトリの確認に失敗しました: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("作業ディレクトリはディレクトリである必要があります: %s", abs)
	}
	return abs, nil
}

func workflowLeaseDuration(cfg config.Config) time.Duration {
	const minimum = 5 * time.Minute
	// A live worker renews its lease during inference. A longer model
	// timeout on a laptop should not also delay recovery after a crash.
	if cfg.Harness.SingleWorker {
		return minimum
	}
	return max(minimum, 2*cfg.Execution.DefaultTimeout.Duration)
}

func routingProfileNames(profiles map[string]config.RoutingProfileConfig) []string {
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		if name == "" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func pathRulesFromConfig(cfg config.FileConfig) []policy.PathRule {
	rules := make([]policy.PathRule, 0, len(cfg.DenyPaths)+len(cfg.Rules))
	for _, path := range cfg.DenyPaths {
		if path == "" {
			continue
		}
		rules = append(rules, policy.PathRule{
			Decision: policy.PathDecisionDeny,
			Patterns: []string{path},
		})
	}
	for _, item := range cfg.Rules {
		patterns := append([]string(nil), item.Paths...)
		if item.Path != "" {
			patterns = append(patterns, item.Path)
		}
		decision := policy.PathDecisionDeny
		if item.Decision == "allow" {
			decision = policy.PathDecisionAllow
		}
		rules = append(rules, policy.PathRule{
			Decision: decision,
			Patterns: patterns,
		})
	}
	return rules
}

func policyRulesFromConfig(items []config.PermissionRuleConfig) []policy.Rule {
	rules := make([]policy.Rule, 0, len(items))
	for _, item := range items {
		resources := append([]string(nil), item.Resources...)
		if item.Resource != "" {
			resources = append(resources, item.Resource)
		}
		sideEffects := append([]string(nil), item.SideEffects...)
		if item.SideEffect != "" {
			sideEffects = append(sideEffects, item.SideEffect)
		}
		rules = append(rules, policy.Rule{
			Decision:     domain.PolicyDecision(item.Decision),
			Tool:         item.Tool,
			Action:       item.Action,
			ResourceKind: item.ResourceKind,
			Risk:         item.Risk,
			Resources:    resources,
			Agent:        item.Agent,
			SideEffects:  sideEffects,
		})
	}
	return rules
}
