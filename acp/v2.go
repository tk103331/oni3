package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/schema"
	acpsdk "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp2"
	"github.com/tk103331/oni3/agent"
	"github.com/tk103331/oni3/config"
	"github.com/tk103331/oni3/logger"
	sessiondata "github.com/tk103331/oni3/session"
	"github.com/tk103331/oni3/tools"
	"github.com/tk103331/oni3/tools/approval"
	"github.com/tk103331/oni3/version"
)

// V2Service implements the ACP v2 preview lifecycle. It shares the existing
// conversation files with the v1 service and adapts their events to v2 updates.
type V2Service struct {
	*acp2.SessionManager[*v2Session]
	name                string
	cfg                 *config.Config
	client              acp2.Client
	agentOptionEnabled  bool
	clientSkillCommands bool
}

type v2Session struct {
	cwd              acp2.AbsolutePath
	store            *sessionStore
	agent            agent.Agent
	agentName        string
	modelOverride    string
	modelIsOverride  bool
	skillOverride    string
	approvalOverride string
	title            *string
	updatedAt        *string
	cfg              *config.Config
	agentSelect      bool
	commands         []acp2.AvailableCommand

	mu       sync.Mutex
	pending  []v2Prompt
	history  []*schema.Message
	keys     map[string]acp2.MessageID
	running  bool
	closed   bool
	turnDone chan struct{}
}

type v2Prompt struct {
	id    acp2.MessageID
	text  string
	skill string
}

type v2ReplayContentBlock struct {
	Type        string  `json:"type"`
	Text        string  `json:"text,omitempty"`
	Name        string  `json:"name,omitempty"`
	URI         string  `json:"uri,omitempty"`
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
}

func (s *v2Session) SessionInfo() acp2.SessionInfo {
	info := acp2.SessionInfo{Cwd: s.cwd, Title: s.title, UpdatedAt: s.updatedAt}
	if s.store != nil && s.store.sess != nil {
		if info.Title == nil {
			if last := s.store.sess.LastUserMessage(); last != "" {
				title := s.store.agent() + " · " + firstLine(last)
				info.Title = &title
			}
		}
		if info.UpdatedAt == nil && !s.store.sess.Updated.IsZero() {
			updated := s.store.sess.Updated.UTC().Format(time.RFC3339)
			info.UpdatedAt = &updated
		}
	}
	return info
}

func (s *v2Session) SessionConfigOptions() []acp2.SessionConfigOption {
	return v2ConfigOptions(s.cfg, s.agentSelect, s.agentName, s.modelOverride, s.approvalOverride)
}

func (s *v2Session) AvailableCommands() []acp2.AvailableCommand {
	return s.commands
}

// NewV2Service creates an ACP v2 implementation using the shared session
// store. V2 session ids are the same persisted ids used by the v1 lifecycle.
func NewV2Service(agentName string, cfg *config.Config, client acp2.Client) *V2Service {
	s := &V2Service{name: agentName, cfg: cfg, client: client, agentOptionEnabled: true}
	s.SessionManager = acp2.NewSessionManager[*v2Session](acp2.NewMemoryStore[*v2Session](),
		func(_ context.Context, params *acp2.NewSessionRequest) (acp2.SessionID, *v2Session, error) {
			if err := validateSessionRoots(params.AdditionalDirectories, params.MCPServers); err != nil {
				return "", nil, err
			}
			selectedAgent, model, modelIsOverride, approvalMode, configErr := v2InitialConfig(cfg, agentName, s.agentOptionEnabled, params.ConfigOptions)
			if configErr != nil {
				return "", nil, configErr
			}
			store := newSessionStore(selectedAgent, model, string(params.Cwd))
			if approvalMode != "" {
				store.setApproval(approvalMode)
			}
			factory := agent.NewFactory(cfg)
			if model != "" {
				factory = factory.WithModel(model)
			}
			if approvalMode != "" {
				factory = factory.WithApprovalMode(approvalMode)
			}
			einoAgent, err := factory.CreateAgent(selectedAgent)
			if err != nil {
				return "", nil, fmt.Errorf("create agent: %w", err)
			}
			if err := store.persist(); err != nil {
				return "", nil, fmt.Errorf("persist new session: %w", err)
			}
			state := &v2Session{cwd: params.Cwd, store: store, agent: einoAgent, agentName: selectedAgent, modelOverride: model, modelIsOverride: modelIsOverride, approvalOverride: approvalMode, keys: make(map[string]acp2.MessageID), cfg: cfg, agentSelect: s.agentOptionEnabled, commands: v2AvailableCommands(cfg, s.clientSkillCommands)}
			return acp2.SessionID(store.id()), state, nil
		},
		acp2.WithAutoSave(func(id acp2.SessionID, err error) {
			if err != nil {
				logger.Error("ACP v2", fmt.Sprintf("session save failed: %s: %v", id, err))
			}
		}),
	)
	s.restoreListedSessions()
	return s
}

func validateSessionRoots(directories []acp2.AbsolutePath, servers []acp2.MCPServer) error {
	if len(directories) > 0 {
		return acpsdk.InvalidParams("additionalDirectories are not supported")
	}
	if len(servers) > 0 {
		return acpsdk.InvalidParams("client-provided mcpServers are not supported")
	}
	return nil
}

// SetAgentOptionEnabled mirrors the v1 flag behavior. An explicit --agent
// pins the agent and hides the agent selector from ACP clients.
func (s *V2Service) SetAgentOptionEnabled(enabled bool) {
	s.agentOptionEnabled = enabled
	stored, err := sessiondata.List(sessiondata.KindAgent, 0)
	if err != nil {
		return
	}
	for _, item := range stored {
		state, err := s.Lookup(context.Background(), acp2.SessionID(item.ID))
		if err == nil {
			state.mu.Lock()
			state.agentSelect = enabled
			state.mu.Unlock()
		}
	}
}

func (s *V2Service) restoreListedSessions() {
	stored, err := sessiondata.List(sessiondata.KindAgent, 0)
	if err != nil {
		logger.Error("ACP v2", fmt.Sprintf("restore sessions: %v", err))
		return
	}
	for _, item := range stored {
		if item.Cwd == "" {
			continue
		}
		store := loadSessionStore(item.ID)
		if store == nil {
			continue
		}
		name := store.agent()
		if _, ok := s.cfg.Agents[name]; !ok {
			name = s.name
		}
		model := store.model()
		approvalMode := store.approval()
		state := &v2Session{
			cwd: acp2.AbsolutePath(store.cwd()), store: store, agentName: name,
			modelOverride: model, modelIsOverride: model != cfgModel(s.cfg, name), skillOverride: store.sess.Skill,
			approvalOverride: approvalMode, cfg: s.cfg,
			agentSelect: s.agentOptionEnabled, commands: v2AvailableCommands(s.cfg, s.clientSkillCommands),
			history: store.history(), keys: make(map[string]acp2.MessageID),
		}
		for _, event := range store.events() {
			if event.Type == sessiondata.EventUser && event.IdempotencyKey != "" && event.MessageID != "" {
				state.keys[event.IdempotencyKey] = acp2.MessageID(event.MessageID)
			}
		}
		factory := agent.NewFactory(s.cfg)
		if model != "" {
			factory = factory.WithModel(model)
		}
		if state.skillOverride != "" {
			factory = factory.WithSkill(state.skillOverride)
		}
		if approvalMode != "" {
			factory = factory.WithApprovalMode(approvalMode)
		}
		state.agent, err = factory.CreateAgent(name)
		if err != nil {
			logger.Error("ACP v2", fmt.Sprintf("restore session %s: %v", item.ID, err))
			continue
		}
		if err := s.SessionManager.Store().Set(context.Background(), acp2.SessionID(item.ID), state); err != nil {
			logger.Error("ACP v2", fmt.Sprintf("restore session %s: %v", item.ID, err))
		}
	}
}

func cfgModel(cfg *config.Config, agentName string) string {
	if ac, ok := cfg.Agents[agentName]; ok && ac.Model != "" {
		return ac.Model
	}
	return cfg.DefaultModelName()
}

func v2InitialConfig(cfg *config.Config, defaultAgent string, allowAgent bool, values []acp2.InitialSessionConfigOption) (string, string, bool, string, error) {
	agentName, model := defaultAgent, cfgModel(cfg, defaultAgent)
	modelIsOverride := false
	approvalMode := ""
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		v, ok := value.As[acp2.InitialSessionConfigOptionID]()
		if !ok {
			continue
		}
		if seen[string(v.ConfigID)] {
			return "", "", false, "", acpsdk.InvalidParams("duplicate initial configuration option: " + string(v.ConfigID))
		}
		seen[string(v.ConfigID)] = true
		switch string(v.ConfigID) {
		case configOptionAgent:
			if !allowAgent {
				continue
			}
			if _, exists := cfg.Agents[string(v.Value)]; !exists {
				continue
			}
			agentName = string(v.Value)
			if !modelIsOverride {
				model = cfgModel(cfg, agentName)
			}
		case configOptionModel:
			if _, exists := cfg.Models[string(v.Value)]; !exists {
				continue
			}
			model = string(v.Value)
			modelIsOverride = true
		case configOptionApproval:
			if mode := string(v.Value); validApprovalMode(mode) {
				approvalMode = mode
			}
		}
	}
	return agentName, model, modelIsOverride, approvalMode, nil
}

func v2ConfigOptions(cfg *config.Config, includeAgent bool, agentName, model, approvalMode string) []acp2.SessionConfigOption {
	options := make([]acp2.SessionConfigOption, 0, 3)
	if includeAgent {
		choices := make([]acp2.SessionConfigSelectOption, 0, len(cfg.Agents))
		for _, name := range sortedKeys(cfg.Agents) {
			choices = append(choices, acp2.SessionConfigSelectOption{Value: acp2.SessionConfigValueID(name), Name: cfg.AgentDisplayName(name)})
		}
		if len(choices) > 0 {
			options = append(options, acp2.NewSessionConfigOption(acp2.SessionConfigOptionSelect{
				ConfigID: acp2.SessionConfigID(configOptionAgent), Name: "Agent",
				CurrentValue: acp2.SessionConfigValueID(agentName), Options: acp2.SelectOptions(choices...),
			}))
		}
	}
	choices := make([]acp2.SessionConfigSelectOption, 0, len(cfg.Models))
	for _, name := range sortedModelNames(cfg) {
		choices = append(choices, acp2.SessionConfigSelectOption{Value: acp2.SessionConfigValueID(name), Name: name})
	}
	if len(choices) > 0 {
		category := acp2.SessionConfigOptionCategoryModel
		options = append(options, acp2.NewSessionConfigOption(acp2.SessionConfigOptionSelect{
			ConfigID: acp2.SessionConfigID(configOptionModel), Name: "模型",
			CurrentValue: acp2.SessionConfigValueID(model), Options: acp2.SelectOptions(choices...), Category: &category,
		}))
	}
	approvalChoices := []acp2.SessionConfigSelectOption{
		{Value: acp2.SessionConfigValueID(approval.ModeOff), Name: "关闭审批"},
		{Value: acp2.SessionConfigValueID(approval.ModeDangerous), Name: "危险操作时审批"},
		{Value: acp2.SessionConfigValueID(approval.ModeAll), Name: "所有工具调用均审批"},
	}
	options = append(options, acp2.NewSessionConfigOption(acp2.SessionConfigOptionSelect{
		ConfigID: acp2.SessionConfigID(configOptionApproval), Name: "审批模式",
		CurrentValue: acp2.SessionConfigValueID(approvalModeOrDefault(cfg, approvalMode)),
		Options:      acp2.SelectOptions(approvalChoices...),
	}))
	return options
}

func promptTextV2(blocks []acp2.ContentBlock, cfg *config.Config) (string, string, error) {
	var text strings.Builder
	skill := ""
	for index, block := range blocks {
		if value, ok := block.As[acp2.ContentBlockText](); ok {
			text.WriteString(value.Text)
			continue
		}
		if value, ok := block.As[acp2.ContentBlockResourceLink](); ok {
			text.WriteString("\n\n[Referenced resource: ")
			text.WriteString(value.Name)
			text.WriteString(" — ")
			text.WriteString(value.URI)
			if value.Description != nil && *value.Description != "" {
				text.WriteString("\n")
				text.WriteString(*value.Description)
			}
			text.WriteString("]")
			continue
		}
		if value, ok := block.As[acp2.ContentBlockSkill](); ok {
			if index != 0 || skill != "" {
				return "", "", fmt.Errorf("a skill block must be the first and only skill block")
			}
			if _, exists := cfg.Skills[value.Name]; !exists {
				return "", "", fmt.Errorf("unknown skill: %s", value.Name)
			}
			skill = value.Name
			continue
		}
		return "", "", fmt.Errorf("unsupported prompt content block: %s", block.Tag())
	}
	return text.String(), skill, nil
}

func replayContentV2(raw string, fallback string) []acp2.ContentBlock {
	var saved []v2ReplayContentBlock
	if err := json.Unmarshal([]byte(raw), &saved); err != nil || len(saved) == 0 {
		return []acp2.ContentBlock{acp2.TextBlock(fallback)}
	}
	blocks := make([]acp2.ContentBlock, 0, len(saved))
	for _, block := range saved {
		switch block.Type {
		case "text":
			blocks = append(blocks, acp2.NewContentBlock(acp2.ContentBlockText{Text: block.Text}))
		case "resource_link":
			blocks = append(blocks, acp2.NewContentBlock(acp2.ContentBlockResourceLink{
				Name: block.Name, URI: block.URI, Title: block.Title, Description: block.Description,
			}))
		case "skill":
			blocks = append(blocks, acp2.NewContentBlock(acp2.ContentBlockSkill{Name: block.Name}))
		default:
			return []acp2.ContentBlock{acp2.TextBlock(fallback)}
		}
	}
	return blocks
}

func persistContentV2(blocks []acp2.ContentBlock) (string, error) {
	saved := make([]v2ReplayContentBlock, 0, len(blocks))
	for _, block := range blocks {
		if text, ok := block.As[acp2.ContentBlockText](); ok {
			saved = append(saved, v2ReplayContentBlock{Type: "text", Text: text.Text})
			continue
		}
		if link, ok := block.As[acp2.ContentBlockResourceLink](); ok {
			saved = append(saved, v2ReplayContentBlock{Type: "resource_link", Name: link.Name, URI: link.URI, Title: link.Title, Description: link.Description})
			continue
		}
		if skill, ok := block.As[acp2.ContentBlockSkill](); ok {
			saved = append(saved, v2ReplayContentBlock{Type: "skill", Name: skill.Name})
			continue
		}
		return "", fmt.Errorf("unsupported replay content block: %s", block.Tag())
	}
	data, err := json.Marshal(saved)
	return string(data), err
}

func v2AvailableCommands(cfg *config.Config, skillCommands bool) []acp2.AvailableCommand {
	commands := []acp2.AvailableCommand{
		acp2.SlashCommand("model", "切换模型（不带参数列出可用模型）"),
		acp2.SlashCommand("tools", "列出当前 agent 可用的工具"),
		acp2.SlashCommand("status", "显示当前会话状态"),
	}
	input := acp2.NewAvailableCommandInput(acp2.AvailableCommandInputText{Hint: "模型名"})
	model := acp2.NewAvailableCommand(acp2.AvailableCommandCommand{Name: "model", Description: "切换模型（不带参数列出可用模型）", Input: input})
	commands[0] = model
	if len(cfg.Skills) > 0 {
		commands = append(commands, acp2.NewAvailableCommand(acp2.AvailableCommandCommand{
			Name: "skill", Description: "列出可用 skill（使用 /skill:{skillName} 选择，/skill:off 取消）",
			Input: acp2.NewAvailableCommandInput(acp2.AvailableCommandInputText{Hint: "skill 名称或 off"}),
		}))
		for _, name := range sortedKeys(cfg.Skills) {
			if skillCommands {
				if strings.ContainsAny(name, " \t\r\n") {
					continue
				}
				description := cfg.Skills[name].Description
				if description == "" {
					description = "选择 skill: " + name
				}
				commands = append(commands, acp2.NewAvailableCommand(acp2.AvailableCommandSkill{Name: name, Description: description}))
				continue
			}
			description := cfg.Skills[name].Description
			if description == "" {
				description = "选择 skill: " + name
			}
			commands = append(commands, acp2.SlashCommand("skill:"+name, description))
		}
	}
	return commands
}

func (s *V2Service) Initialize(_ context.Context, params *acp2.InitializeRequest) (*acp2.InitializeResponse, error) {
	logger.Info("ACP v2", fmt.Sprintf("initialize: client=%s requested version=%d", clientNameV2(params), params.ProtocolVersion))
	s.clientSkillCommands = false
	if params.Capabilities != nil && params.Capabilities.Session != nil && params.Capabilities.Session.Commands != nil {
		s.clientSkillCommands = params.Capabilities.Session.Commands.Skill != nil
	}
	if stored, err := sessiondata.List(sessiondata.KindAgent, 0); err == nil {
		for _, item := range stored {
			state, err := s.Lookup(context.Background(), acp2.SessionID(item.ID))
			if err != nil {
				continue
			}
			state.mu.Lock()
			state.commands = v2AvailableCommands(s.cfg, s.clientSkillCommands)
			state.mu.Unlock()
		}
	}
	caps := acp2.CapabilitiesOf(s)
	if len(s.cfg.Skills) > 0 {
		caps.Session.Prompt = &acp2.PromptCapabilities{Skill: &acp2.PromptSkillCapabilities{}}
	}
	return &acp2.InitializeResponse{
		ProtocolVersion: acp2.ProtocolVersion,
		Info:            acp2.Implementation{Name: "oni3", Version: version.Version},
		Capabilities:    caps,
	}, nil
}

func (s *V2Service) GetSessionOptions(_ context.Context, params *acp2.SessionOptionsRequest) (*acp2.SessionOptionsResponse, error) {
	if len(params.AdditionalDirectories) > 0 {
		return nil, acpsdk.InvalidParams("additionalDirectories are not supported")
	}
	name, model, approvalMode := s.name, cfgModel(s.cfg, s.name), ""
	if params.SessionID != nil {
		store := loadSessionStore(string(*params.SessionID))
		if store == nil {
			return nil, acpsdk.SessionNotFound(*params.SessionID)
		}
		if store.cwd() != "" && store.cwd() != string(params.Cwd) {
			return nil, acpsdk.InvalidParams("session working directory mismatch")
		}
		name = store.agent()
		if _, exists := s.cfg.Agents[name]; !exists {
			name = s.name
		}
		model = store.model()
		approvalMode = store.approval()
	}
	return &acp2.SessionOptionsResponse{
		ConfigOptions:     v2ConfigOptions(s.cfg, s.agentOptionEnabled, name, model, approvalMode),
		AvailableCommands: v2AvailableCommands(s.cfg, s.clientSkillCommands),
	}, nil
}

func clientNameV2(params *acp2.InitializeRequest) string {
	if params == nil || params.Info.Name == "" {
		return "unknown"
	}
	return params.Info.Name
}

func (s *V2Service) Prompt(ctx context.Context, params *acp2.PromptRequest) (*acp2.PromptResponse, error) {
	state, err := s.Lookup(ctx, params.SessionID)
	if err != nil {
		return nil, err
	}
	text, skill, contentErr := promptTextV2(params.Prompt, s.cfg)
	if contentErr != nil {
		return nil, acpsdk.InvalidParams(contentErr.Error())
	}
	if strings.TrimSpace(text) == "" {
		if skill == "" {
			return nil, acpsdk.InvalidParams("prompt contains no text content")
		}
	}
	key := ""
	if params.IdempotencyKey != nil {
		key = string(*params.IdempotencyKey)
	}
	content, err := persistContentV2(params.Prompt)
	if err != nil {
		return nil, acpsdk.InvalidParams(err.Error())
	}
	state.mu.Lock()
	if state.closed {
		state.mu.Unlock()
		return nil, acpsdk.SessionNotFound(params.SessionID)
	}
	if key != "" {
		if existing, ok := state.keys[key]; ok {
			state.mu.Unlock()
			return &acp2.PromptResponse{MessageID: existing}, nil
		}
	}
	messageID := acp2.GenerateMessageID()
	if err := state.store.addACPUserContent(text, string(messageID), key, content); err != nil {
		state.mu.Unlock()
		return nil, err
	}
	if key != "" {
		if state.keys == nil {
			state.keys = make(map[string]acp2.MessageID)
		}
		state.keys[key] = messageID
	}
	state.pending = append(state.pending, v2Prompt{id: messageID, text: text, skill: skill})
	state.mu.Unlock()
	stream := acp2.NewSessionStream(s.client, params.SessionID)
	if err := stream.SendUserMessage(ctx, messageID, params.Prompt...); err != nil {
		return nil, err
	}
	if _, err := s.startV2Turn(ctx, params.SessionID, stream); err != nil {
		return nil, err
	}
	return &acp2.PromptResponse{MessageID: messageID}, nil
}

func (s *V2Service) SetSessionConfigOption(ctx context.Context, params *acp2.SetSessionConfigOptionRequest) (*acp2.SetSessionConfigOptionResponse, error) {
	change, ok := acp2.ConfigChangeOf(params)
	if !ok || change.Boolean != nil || change.Custom != nil {
		return nil, acpsdk.InvalidParams("expected a select configuration option")
	}
	state, err := s.Lookup(ctx, change.SessionID)
	if err != nil {
		return nil, err
	}
	value := string(change.Value)
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.running {
		return nil, acpsdk.InvalidParams("cannot change session configuration while a turn is running")
	}
	agentName, model := state.agentName, state.modelOverride
	approvalMode := state.approvalOverride
	switch string(change.ConfigID) {
	case configOptionAgent:
		if !state.agentSelect {
			return nil, acpsdk.InvalidParams("agent selection is disabled")
		}
		if _, exists := s.cfg.Agents[value]; !exists {
			return nil, acpsdk.InvalidParams("unknown agent: " + value)
		}
		agentName = value
		if !state.modelIsOverride {
			model = cfgModel(s.cfg, agentName)
		}
	case configOptionModel:
		if _, exists := s.cfg.Models[value]; !exists {
			return nil, acpsdk.InvalidParams("unknown model: " + value)
		}
		model = value
	case configOptionApproval:
		if !validApprovalMode(value) {
			return nil, acpsdk.InvalidParams("unknown approval mode: " + value)
		}
		approvalMode = value
	default:
		return nil, acpsdk.InvalidParams("unknown config option: " + string(change.ConfigID))
	}
	factory := agent.NewFactory(s.cfg)
	if model != "" {
		factory = factory.WithModel(model)
	}
	if state.skillOverride != "" {
		factory = factory.WithSkill(state.skillOverride)
	}
	if approvalMode != "" {
		factory = factory.WithApprovalMode(approvalMode)
	}
	newAgent, err := factory.CreateAgent(agentName)
	if err != nil {
		return nil, fmt.Errorf("rebuild agent: %w", err)
	}
	state.agent, state.agentName, state.modelOverride, state.approvalOverride = newAgent, agentName, model, approvalMode
	if string(change.ConfigID) == configOptionModel {
		state.modelIsOverride = true
	}
	state.store.setAgent(agentName, model)
	state.store.setSkill(state.skillOverride)
	if string(change.ConfigID) == configOptionApproval {
		state.store.setApproval(approvalMode)
	}
	if err := s.SessionManager.Save(ctx, change.SessionID, state); err != nil {
		return nil, err
	}
	return &acp2.SetSessionConfigOptionResponse{ConfigOptions: state.SessionConfigOptions()}, nil
}

func (s *V2Service) applyResumeConfigOptions(ctx context.Context, id acp2.SessionID, state *v2Session, values []acp2.InitialSessionConfigOption) error {
	if len(values) == 0 {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.running {
		return acpsdk.InvalidParams("cannot set session configuration while a turn is running")
	}
	agentName, model, modelOverride := state.agentName, state.modelOverride, state.modelIsOverride
	approvalMode := state.approvalOverride
	seen := make(map[string]bool, len(values))
	changed := false
	for _, value := range values {
		option, ok := value.As[acp2.InitialSessionConfigOptionID]()
		if !ok {
			continue
		}
		configID := string(option.ConfigID)
		if seen[configID] {
			return acpsdk.InvalidParams("duplicate initial configuration option: " + configID)
		}
		seen[configID] = true
		switch configID {
		case configOptionAgent:
			if !state.agentSelect {
				continue
			}
			if _, exists := s.cfg.Agents[string(option.Value)]; !exists {
				continue
			}
			agentName = string(option.Value)
			if !modelOverride {
				model = cfgModel(s.cfg, agentName)
			}
			changed = true
		case configOptionModel:
			if _, exists := s.cfg.Models[string(option.Value)]; !exists {
				continue
			}
			model = string(option.Value)
			modelOverride = true
			changed = true
		case configOptionApproval:
			if mode := string(option.Value); validApprovalMode(mode) {
				approvalMode = mode
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	factory := agent.NewFactory(s.cfg)
	if model != "" {
		factory = factory.WithModel(model)
	}
	if state.skillOverride != "" {
		factory = factory.WithSkill(state.skillOverride)
	}
	if approvalMode != "" {
		factory = factory.WithApprovalMode(approvalMode)
	}
	newAgent, err := factory.CreateAgent(agentName)
	if err != nil {
		return fmt.Errorf("rebuild agent for resume: %w", err)
	}
	state.agent, state.agentName, state.modelOverride, state.modelIsOverride, state.approvalOverride = newAgent, agentName, model, modelOverride, approvalMode
	state.store.setAgent(agentName, model)
	state.store.setSkill(state.skillOverride)
	state.store.setApproval(approvalMode)
	return s.SessionManager.Save(ctx, id, state)
}

func (s *V2Service) ListSessions(ctx context.Context, params *acp2.ListSessionsRequest) (*acp2.ListSessionsResponse, error) {
	return s.SessionManager.ListSessions(ctx, params)
}

func (s *V2Service) DeleteSession(ctx context.Context, params *acp2.DeleteSessionRequest) (*acp2.DeleteSessionResponse, error) {
	state, lookupErr := s.Lookup(ctx, params.SessionID)
	var finished chan struct{}
	var running bool
	if lookupErr == nil {
		state.mu.Lock()
		state.closed = true
	}
	response, err := s.SessionManager.DeleteSession(ctx, params)
	if err != nil {
		if lookupErr == nil {
			state.mu.Unlock()
		}
		return nil, err
	}
	if lookupErr == nil {
		finished, running = state.turnDone, state.running
		state.mu.Unlock()
	}
	if running && finished != nil {
		<-finished
	}
	if err := sessiondata.Delete(string(params.SessionID)); err != nil {
		return nil, fmt.Errorf("delete persisted session %s: %w", params.SessionID, err)
	}
	return response, nil
}

func (s *V2Service) runV2Turn(ctx context.Context, state *v2Session) (acp2.StopReason, error) {
	for {
		state.mu.Lock()
		if len(state.pending) == 0 {
			state.mu.Unlock()
			return acp2.StopReasonEndTurn, nil
		}
		prompt := state.pending[0]
		state.pending = state.pending[1:]
		state.mu.Unlock()

		state.mu.Lock()
		history := append([]*schema.Message(nil), state.history...)
		state.mu.Unlock()
		var answer strings.Builder
		var thought strings.Builder
		stream := acp2.NewSessionStream(s.client, acp2.SessionID(state.store.id()))
		updateCtx := context.WithoutCancel(ctx)
		answerID := acp2.GenerateMessageID()
		thoughtID := acp2.GenerateMessageID()
		if reply, handled, commandErr := s.runV2Command(ctx, state, prompt.text); handled {
			if commandErr != nil {
				return "", commandErr
			}
			if err := stream.SendText(updateCtx, answerID, reply); err != nil {
				return "", err
			}
			if err := stream.SendConfigUpdate(updateCtx, state.SessionConfigOptions()); err != nil {
				return "", err
			}
			state.store.addACPAssistant(reply, string(answerID))
			state.mu.Lock()
			state.history = append(state.history, schema.UserMessage(prompt.text), schema.AssistantMessage(reply, nil))
			state.mu.Unlock()
			continue
		}
		toolIDs := make(map[string]acp2.ToolCallID)
		var toolMu sync.Mutex
		var updateErr error
		recordUpdateErr := func(err error) {
			if err == nil {
				return
			}
			toolMu.Lock()
			if updateErr == nil {
				updateErr = err
			}
			toolMu.Unlock()
		}
		hostCtx := tools.WithHost(ctx, &v2Host{client: s.client, sessionID: acp2.SessionID(state.store.id()), store: state.store})
		hostCtx = tools.WithWorkingDir(hostCtx, string(state.cwd))
		turnAgent := state.agent
		if prompt.skill != "" {
			factory := agent.NewFactory(s.cfg)
			if state.modelOverride != "" {
				factory = factory.WithModel(state.modelOverride)
			}
			factory = factory.WithSkill(prompt.skill)
			var createErr error
			turnAgent, createErr = factory.CreateAgent(state.agentName)
			if createErr != nil {
				return "", createErr
			}
		}
		err := turnAgent.ChatStream(hostCtx, history, prompt.text, func(chunk *agent.StreamChunk) {
			switch chunk.Type {
			case "content":
				if chunk.Content != "" {
					answer.WriteString(chunk.Content)
					recordUpdateErr(stream.SendText(updateCtx, answerID, chunk.Content))
				}
			case "reasoning":
				if chunk.Content != "" {
					thought.WriteString(chunk.Content)
					recordUpdateErr(stream.SendThought(updateCtx, thoughtID, chunk.Content))
				}
			}
		}, func(raw any) {
			info, ok := raw.(agent.ToolCallInfo)
			if !ok {
				return
			}
			toolMu.Lock()
			id, exists := toolIDs[info.CallID]
			if info.Type == "start" {
				id = acp2.GenerateToolCallID()
				toolIDs[info.CallID] = id
			}
			toolMu.Unlock()
			if info.Type == "start" {
				kind := v2ToolKind(info.Name)
				var opts []acp2.ToolCallOption
				if json.Valid([]byte(info.Arguments)) {
					opts = append(opts, acp2.WithRawInput(json.RawMessage(info.Arguments)))
				}
				recordUpdateErr(stream.StartToolCall(updateCtx, id, buildToolTitle(info.Name, info.Arguments), kind, opts...))
				state.store.addToolStart(info.Name, info.Arguments)
				return
			}
			if !exists {
				return
			}
			if info.Type == "error" {
				recordUpdateErr(stream.FailToolCall(updateCtx, id, acp2.WithToolContent(acp2.ToolText(info.Error))))
				state.store.addToolEnd(info.Name, "error: "+info.Error, true)
			} else {
				recordUpdateErr(stream.CompleteToolCall(updateCtx, id, acp2.WithToolContent(acp2.ToolText(info.Result))))
				state.store.addToolEnd(info.Name, info.Result, false)
			}
		})
		toolMu.Lock()
		if err == nil {
			err = updateErr
		}
		toolMu.Unlock()
		state.store.flushThought(&thought)
		if err != nil {
			if acpsdk.TurnCancelled(ctx) {
				return acp2.StopReasonCancelled, nil
			}
			state.store.addACPAssistant("error: "+err.Error(), string(answerID))
			state.mu.Lock()
			state.history = append(state.history, schema.UserMessage(prompt.text))
			state.mu.Unlock()
			return "", err
		}
		state.mu.Lock()
		state.history = append(state.history, schema.UserMessage(prompt.text))
		if reply := answer.String(); strings.TrimSpace(reply) != "" {
			state.store.addACPAssistant(reply, string(answerID))
			state.history = append(state.history, schema.AssistantMessage(reply, nil))
		}
		state.mu.Unlock()
	}
}

func (s *V2Service) startV2Turn(ctx context.Context, id acp2.SessionID, stream *acp2.SessionStream) (bool, error) {
	state, err := s.Lookup(ctx, id)
	if err != nil {
		return false, err
	}
	state.mu.Lock()
	if state.closed {
		state.mu.Unlock()
		return true, nil
	}
	turn, done, joined := s.JoinTurn(ctx, id)
	if joined {
		state.mu.Unlock()
		return true, nil
	}
	state.running = true
	finished := make(chan struct{})
	state.turnDone = finished
	state.mu.Unlock()
	reportCtx := context.WithoutCancel(turn)
	if err := stream.Running(reportCtx); err != nil {
		state.mu.Lock()
		state.running = false
		state.mu.Unlock()
		done()
		close(finished)
		return false, err
	}
	go func() {
		var reason acp2.StopReason
		var failure error
		for {
			reason, failure = runV2Work(turn, state, s.runV2Turn)
			if failure != nil {
				break
			}
			if acpsdk.TurnCancelled(turn) {
				reason = acp2.StopReasonCancelled
				break
			}
			if s.SettleTurn(id) {
				break
			}
		}
		if failure != nil {
			_ = stream.IdleError(reportCtx, failure)
		} else {
			_ = stream.Idle(reportCtx, reason)
		}
		state.mu.Lock()
		state.running = false
		state.mu.Unlock()
		done()
		close(finished)
	}()
	return false, nil
}

func runV2Work(ctx context.Context, state *v2Session, work func(context.Context, *v2Session) (acp2.StopReason, error)) (reason acp2.StopReason, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic in ACP v2 turn: %v", recovered)
		}
	}()
	return work(ctx, state)
}

func (s *V2Service) runV2Command(ctx context.Context, state *v2Session, prompt string) (string, bool, error) {
	trimmed := strings.TrimSpace(prompt)
	if !strings.HasPrefix(trimmed, "/") {
		return "", false, nil
	}
	body := strings.TrimSpace(strings.TrimPrefix(trimmed, "/"))
	name, arg := body, ""
	if i := strings.IndexAny(body, " \t:"); i >= 0 {
		name, arg = body[:i], strings.TrimSpace(body[i+1:])
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	switch strings.ToLower(name) {
	case "model":
		if arg == "" {
			return "可用模型：" + strings.Join(sortedModelNames(s.cfg), ", "), true, nil
		}
		if _, ok := s.cfg.Models[arg]; !ok {
			return "模型不存在: " + arg + "\n可用模型：" + strings.Join(sortedModelNames(s.cfg), ", "), true, nil
		}
		factory := agent.NewFactory(s.cfg).WithModel(arg)
		if state.skillOverride != "" {
			factory = factory.WithSkill(state.skillOverride)
		}
		if state.approvalOverride != "" {
			factory = factory.WithApprovalMode(state.approvalOverride)
		}
		updated, err := factory.CreateAgent(state.agentName)
		if err != nil {
			return "", true, err
		}
		state.agent, state.modelOverride, state.modelIsOverride = updated, arg, true
		state.store.setModel(arg)
		return "已切换模型: " + arg, true, nil
	case "skill":
		if arg == "" {
			return "可用 skill：" + strings.Join(append([]string{optionOff}, sortedKeys(s.cfg.Skills)...), ", "), true, nil
		}
		skill := arg
		if skill == optionOff {
			skill = ""
		} else if _, ok := s.cfg.Skills[skill]; !ok {
			return "skill 不存在: " + skill + "\n可用 skill：" + strings.Join(sortedKeys(s.cfg.Skills), ", "), true, nil
		}
		factory := agent.NewFactory(s.cfg)
		if state.modelOverride != "" {
			factory = factory.WithModel(state.modelOverride)
		}
		if skill != "" {
			factory = factory.WithSkill(skill)
		}
		if state.approvalOverride != "" {
			factory = factory.WithApprovalMode(state.approvalOverride)
		}
		updated, err := factory.CreateAgent(state.agentName)
		if err != nil {
			return "", true, err
		}
		state.agent, state.skillOverride = updated, skill
		state.store.setSkill(skill)
		if skill == "" {
			return "已取消 skill 选择。", true, nil
		}
		return "已选择 skill: " + skill, true, nil
	case "tools":
		cfg, ok := s.cfg.Agents[state.agentName]
		if !ok {
			return "无法读取当前 agent 配置", true, nil
		}
		toolNames := append([]string(nil), cfg.Tools...)
		if state.skillOverride != "" {
			toolNames = append(toolNames, s.cfg.Skills[state.skillOverride].Tools...)
		}
		if len(toolNames) == 0 {
			return "当前工具：（无）", true, nil
		}
		return "当前工具：\n  · " + strings.Join(toolNames, "\n  · "), true, nil
	case "status":
		skill := state.skillOverride
		if skill == "" {
			skill = optionOff
		}
		return fmt.Sprintf("当前状态：\n  agent: %s\n  model: %s\n  skill: %s\n  approval: %s\n  工作目录: %s", state.agentName, state.modelOverride, skill, approvalModeOrDefault(s.cfg, state.approvalOverride), state.cwd), true, nil
	default:
		return "未知命令：/" + name, true, nil
	}
}

type v2Host struct {
	client    acp2.Client
	sessionID acp2.SessionID
	store     *sessionStore
}

var _ tools.Host = (*v2Host)(nil)

func (h *v2Host) AskUser(ctx context.Context, question string, options []string) (string, error) {
	choices := make([]acp2.PermissionOption, 0, len(options))
	for i, option := range options {
		choices = append(choices, acp2.NewPermissionOption(acp2.PermissionOptionKindAllowOnce, option))
		choices[i].OptionID = acp2.PermissionOptionID(fmt.Sprintf("answer-%d", i))
	}
	if len(choices) == 0 {
		choices = append(choices, acp2.NewPermissionOption(acp2.PermissionOptionKindAllowOnce, "回答"))
		choices[0].OptionID = "answer-0"
	}
	stream := acp2.NewSessionStream(h.client, h.sessionID)
	_ = stream.RequiresAction(ctx)
	choice, allowed, err := stream.RequestPermission(ctx, question, acp2.RequestPermissionSubject{}, choices...)
	if ctx.Err() == nil {
		_ = stream.Running(ctx)
	}
	answer := ""
	if err != nil || !allowed {
		h.store.addQuestion(question, answer)
		return "", err
	}
	var index int
	if _, err := fmt.Sscanf(string(choice.OptionID), "answer-%d", &index); err == nil && index >= 0 && index < len(options) {
		answer = options[index]
	} else {
		answer = string(choice.OptionID)
	}
	h.store.addQuestion(question, answer)
	return answer, nil
}

func (h *v2Host) UpdateTodos(ctx context.Context, items []tools.TodoItem) error {
	entries := make([]acp2.PlanEntry, 0, len(items))
	for _, item := range items {
		entries = append(entries, acp2.PlanEntry{Content: item.Content, Priority: acp2.PlanEntryPriorityMedium, Status: planStatusV2(item.Status)})
	}
	persisted := make([]sessiondata.TodoItem, 0, len(items))
	for _, item := range items {
		persisted = append(persisted, sessiondata.TodoItem{Content: item.Content, Status: item.Status})
	}
	h.store.addTodos(persisted)
	return acp2.NewSessionStream(h.client, h.sessionID).SendPlan(ctx, acp2.PlanID("plan-"+string(h.sessionID)), entries)
}

func (h *v2Host) ApproveTool(ctx context.Context, request approval.Request) (bool, error) {
	title := request.Tool
	if request.Summary != "" {
		title += " " + request.Summary
	} else if request.Detail != "" {
		title += " " + request.Detail
	}
	options := []acp2.PermissionOption{
		acp2.NewPermissionOption(acp2.PermissionOptionKindAllowOnce, "允许本次"),
		acp2.NewPermissionOption(acp2.PermissionOptionKindRejectOnce, "拒绝本次"),
	}
	stream := acp2.NewSessionStream(h.client, h.sessionID)
	_ = stream.RequiresAction(ctx)
	_, allowed, err := stream.RequestPermission(ctx, title, acp2.RequestPermissionSubject{}, options...)
	if ctx.Err() == nil {
		_ = stream.Running(ctx)
	}
	return allowed, err
}

func (s *V2Service) NewSession(ctx context.Context, params *acp2.NewSessionRequest) (*acp2.NewSessionResponse, error) {
	if params.SystemPrompt != nil {
		return nil, acpsdk.InvalidParams("systemPrompt is not supported")
	}
	return s.SessionManager.NewSession(ctx, params)
}

func (s *V2Service) ResumeSession(ctx context.Context, params *acp2.ResumeSessionRequest) (*acp2.ResumeSessionResponse, error) {
	if params.SystemPrompt != nil {
		return nil, acpsdk.InvalidParams("systemPrompt is not supported")
	}
	if err := validateSessionRoots(params.AdditionalDirectories, params.MCPServers); err != nil {
		return nil, err
	}
	state, err := s.Lookup(ctx, params.SessionID)
	if err != nil {
		store := loadSessionStore(string(params.SessionID))
		if store == nil {
			return nil, err
		}
		if store.cwd() != "" && store.cwd() != string(params.Cwd) {
			return nil, acpsdk.InvalidParams("session working directory mismatch")
		}
		name := store.agent()
		if _, ok := s.cfg.Agents[name]; !ok {
			name = s.name
		}
		model := store.model()
		approvalMode := store.approval()
		state = &v2Session{cwd: params.Cwd, store: store, history: store.history(), keys: make(map[string]acp2.MessageID), agentName: name, modelOverride: model, modelIsOverride: model != cfgModel(s.cfg, name), skillOverride: store.sess.Skill, approvalOverride: approvalMode, cfg: s.cfg, agentSelect: s.agentOptionEnabled, commands: v2AvailableCommands(s.cfg, s.clientSkillCommands)}
		for _, event := range store.events() {
			if event.Type == sessiondata.EventUser && event.IdempotencyKey != "" && event.MessageID != "" {
				state.keys[event.IdempotencyKey] = acp2.MessageID(event.MessageID)
			}
		}
		factory := agent.NewFactory(s.cfg)
		if model := store.model(); model != "" {
			factory = factory.WithModel(model)
		}
		if state.skillOverride != "" {
			factory = factory.WithSkill(state.skillOverride)
		}
		if approvalMode != "" {
			factory = factory.WithApprovalMode(approvalMode)
		}
		einoAgent, createErr := factory.CreateAgent(name)
		if createErr != nil {
			return nil, createErr
		}
		state.agent = einoAgent
		if err := s.SessionManager.Store().Set(ctx, params.SessionID, state); err != nil {
			return nil, err
		}
	}
	if string(state.cwd) != string(params.Cwd) {
		return nil, acpsdk.InvalidParams("session working directory mismatch")
	}
	if err := s.applyResumeConfigOptions(ctx, params.SessionID, state, params.ConfigOptions); err != nil {
		return nil, err
	}
	stream := acp2.NewSessionStream(s.client, params.SessionID)
	if !params.ReplayFrom.IsZero() {
		if _, ok := params.ReplayFrom.As[acp2.ReplayFromStart](); !ok {
			return nil, acpsdk.InvalidParams("unsupported replayFrom cursor")
		}
		if err := replayV2Events(ctx, stream, state.store.events()); err != nil {
			return nil, err
		}
		if err := stream.ReplayComplete(ctx); err != nil {
			return nil, err
		}
	}
	state.mu.Lock()
	if state.closed && state.running {
		state.mu.Unlock()
		return nil, acpsdk.InvalidParams("session is closing")
	}
	if !state.running {
		state.closed = false
	}
	running := state.running
	options := state.SessionConfigOptions()
	commands := append([]acp2.AvailableCommand(nil), state.commands...)
	state.mu.Unlock()
	if running {
		if err := stream.Running(ctx); err != nil {
			return nil, err
		}
	} else if err := stream.Idle(ctx, ""); err != nil {
		return nil, err
	}
	return &acp2.ResumeSessionResponse{ConfigOptions: options, AvailableCommands: commands}, nil
}

func (s *V2Service) CancelSession(ctx context.Context, params *acp2.CancelSessionNotification) error {
	return s.SessionManager.CancelSession(ctx, params)
}

func (s *V2Service) CloseSession(ctx context.Context, params *acp2.CloseSessionRequest) (*acp2.CloseSessionResponse, error) {
	state, err := s.Lookup(ctx, params.SessionID)
	if err != nil {
		return nil, err
	}
	state.mu.Lock()
	state.closed = true
	response, err := s.SessionManager.CloseSession(ctx, params)
	finished, running := state.turnDone, state.running
	state.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if running && finished != nil {
		select {
		case <-finished:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return response, nil
}

func (s *V2Service) replayV2Events(ctx context.Context, stream *acp2.SessionStream, events []sessiondata.Event) error {
	return replayV2Events(ctx, stream, events)
}

func replayV2Events(ctx context.Context, stream *acp2.SessionStream, events []sessiondata.Event) error {
	pending := make(map[string][]acp2.ToolCallID)
	toolSeq := 0
	for _, event := range events {
		id := acp2.GenerateMessageID()
		switch event.Type {
		case sessiondata.EventUser:
			if event.MessageID != "" {
				id = acp2.MessageID(event.MessageID)
			}
			blocks := replayContentV2(event.ACPContent, event.Content)
			if err := stream.SendUserMessage(ctx, id, blocks...); err != nil {
				return err
			}
		case sessiondata.EventAssistant:
			if event.MessageID != "" {
				id = acp2.MessageID(event.MessageID)
			}
			if err := stream.SendText(ctx, id, event.Content); err != nil {
				return err
			}
		case sessiondata.EventReasoning:
			if err := stream.SendThought(ctx, id, event.Content); err != nil {
				return err
			}
		case sessiondata.EventQuestion:
			text := "问题：" + event.Content
			if event.Result != "" {
				text += "\n回答：" + event.Result
			}
			if err := stream.SendThought(ctx, id, text); err != nil {
				return err
			}
		case sessiondata.EventTool:
			if event.Status == sessiondata.ToolStart {
				toolSeq++
				toolID := acp2.ToolCallID(fmt.Sprintf("replay-%d", toolSeq))
				pending[event.Name] = append(pending[event.Name], toolID)
				var opts []acp2.ToolCallOption
				if json.Valid([]byte(event.Arguments)) {
					opts = append(opts, acp2.WithRawInput(json.RawMessage(event.Arguments)))
				}
				if err := stream.StartToolCall(ctx, toolID, buildToolTitle(event.Name, event.Arguments), v2ToolKind(event.Name), opts...); err != nil {
					return err
				}
				continue
			}
			ids := pending[event.Name]
			if len(ids) == 0 {
				continue
			}
			toolID := ids[0]
			pending[event.Name] = ids[1:]
			if event.Status == sessiondata.ToolError {
				err := stream.FailToolCall(ctx, toolID, acp2.WithToolContent(acp2.ToolText(event.Result)))
				if err != nil {
					return err
				}
			} else {
				err := stream.CompleteToolCall(ctx, toolID, acp2.WithToolContent(acp2.ToolText(event.Result)))
				if err != nil {
					return err
				}
			}
		case sessiondata.EventTodo:
			entries := make([]acp2.PlanEntry, 0, len(event.Todos))
			for _, item := range event.Todos {
				entries = append(entries, acp2.PlanEntry{Content: item.Content, Priority: acp2.PlanEntryPriorityMedium, Status: planStatusV2(item.Status)})
			}
			if len(entries) > 0 {
				if err := stream.SendPlan(ctx, acp2.PlanID("plan-"+string(stream.SessionID())), entries); err != nil {
					return err
				}
			}
		}
	}
	for _, ids := range pending {
		for _, id := range ids {
			if err := stream.FailToolCall(ctx, id, acp2.WithToolContent(acp2.ToolText("interrupted before completion"))); err != nil {
				return err
			}
		}
	}
	return nil
}

func v2ToolKind(name string) acp2.ToolKind {
	switch {
	case strings.Contains(name, "search"):
		return acp2.ToolKindSearch
	case strings.Contains(name, "read") || strings.Contains(name, "list"):
		return acp2.ToolKindRead
	case strings.Contains(name, "edit") || strings.Contains(name, "write"):
		return acp2.ToolKindEdit
	case strings.Contains(name, "command") || strings.Contains(name, "shell") || strings.Contains(name, "execute"):
		return acp2.ToolKindExecute
	default:
		return acp2.ToolKindOther
	}
}

func planStatusV2(status string) acp2.PlanEntryStatus {
	switch status {
	case "in_progress":
		return acp2.PlanEntryStatusInProgress
	case "completed":
		return acp2.PlanEntryStatusCompleted
	default:
		return acp2.PlanEntryStatusPending
	}
}

var _ acp2.Agent = (*V2Service)(nil)
