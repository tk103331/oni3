package acp

import (
	"context"
	"fmt"
	"sort"

	"github.com/coder/acp-go-sdk"
	"github.com/tk103331/oni3/agent"
	"github.com/tk103331/oni3/config"
	"github.com/tk103331/oni3/logger"
	"github.com/tk103331/oni3/tools/approval"
)

// Session config options exposed to ACP clients. Skill selection is handled
// by the /skill:{skillName} slash commands.
const (
	configOptionAgent    = "agent"
	configOptionModel    = "model"
	configOptionApproval = "approval"
)

const optionOff = "off"

// sessionConfigOptions renders the current options for one session.
func (s *Service) sessionConfigOptions(session *acpSession) []acp.SessionConfigOption {
	var agentOptions acp.SessionConfigSelectOptionsUngrouped
	if s.agentOptionEnabled {
		agentOptions = make(acp.SessionConfigSelectOptionsUngrouped, 0, len(s.cfg.Agents))
		for _, name := range sortedKeys(s.cfg.Agents) {
			displayName := s.cfg.AgentDisplayName(name)
			agentOptions = append(agentOptions, acp.SessionConfigSelectOption{
				Name:  displayName,
				Value: acp.SessionConfigValueId(name),
			})
		}
	}

	modelOptions := make(acp.SessionConfigSelectOptionsUngrouped, 0, len(s.cfg.Models))
	for _, name := range sortedModelNames(s.cfg) {
		modelOptions = append(modelOptions, acp.SessionConfigSelectOption{
			Name:  name,
			Value: acp.SessionConfigValueId(name),
		})
	}
	currentModel := s.sessionModel(session)

	approvalValues := approvalSelectOptions()
	options := make([]acp.SessionConfigOption, 0, 3)
	if s.agentOptionEnabled {
		options = append(options, acp.SessionConfigOption{Select: &acp.SessionConfigOptionSelect{
			Type:         "select",
			Id:           acp.SessionConfigId(configOptionAgent),
			Name:         "Agent",
			CurrentValue: acp.SessionConfigValueId(s.sessionAgentName(session)),
			Options:      acp.SessionConfigSelectOptions{Ungrouped: &agentOptions},
		}})
	}
	options = append(options, acp.SessionConfigOption{Select: &acp.SessionConfigOptionSelect{
		Type:         "select",
		Id:           acp.SessionConfigId(configOptionModel),
		Name:         "模型",
		CurrentValue: acp.SessionConfigValueId(currentModel),
		Options:      acp.SessionConfigSelectOptions{Ungrouped: &modelOptions},
	}})
	options = append(options, acp.SessionConfigOption{Select: &acp.SessionConfigOptionSelect{
		Type: "select", Id: acp.SessionConfigId(configOptionApproval), Name: "审批模式",
		CurrentValue: acp.SessionConfigValueId(s.sessionApprovalMode(session)),
		Options:      acp.SessionConfigSelectOptions{Ungrouped: &approvalValues},
	}})
	return options
}

// validApprovalMode reports whether mode is one of the selectable policies.
func validApprovalMode(mode string) bool {
	switch mode {
	case approval.ModeOff, approval.ModeDangerous, approval.ModeAll:
		return true
	default:
		return false
	}
}

// approvalSelectOptions lists the approval choices exposed to ACP clients.
func approvalSelectOptions() acp.SessionConfigSelectOptionsUngrouped {
	return acp.SessionConfigSelectOptionsUngrouped{
		{Name: "关闭审批", Value: acp.SessionConfigValueId(approval.ModeOff)},
		{Name: "危险操作时审批", Value: acp.SessionConfigValueId(approval.ModeDangerous)},
		{Name: "所有工具调用均审批", Value: acp.SessionConfigValueId(approval.ModeAll)},
	}
}

// approvalModeOrDefault resolves a session override against settings.approval.
func approvalModeOrDefault(cfg *config.Config, override string) string {
	if validApprovalMode(override) {
		return override
	}
	mode := ""
	if cfg != nil && cfg.Settings.Approval != nil {
		mode = cfg.Settings.Approval.Mode
	}
	return (approval.Policy{Mode: mode}).ModeOrDefault()
}

// SetSessionConfigOption applies a session agent, model or approval switch.
// Updates are serialized per session and rejected while a prompt is running so
// the active turn and the reported option state cannot diverge.
func (s *Service) SetSessionConfigOption(ctx context.Context, params acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	var configID, value, sid string
	switch {
	case params.ValueId != nil:
		configID = string(params.ValueId.ConfigId)
		value = string(params.ValueId.Value)
		sid = string(params.ValueId.SessionId)
	case params.Boolean != nil:
		// oni3 has no boolean session options yet.
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
			"error": fmt.Sprintf("unknown config option: %s", string(params.Boolean.ConfigId)),
		})
	default:
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
			"error": "missing config option payload",
		})
	}

	s.mu.Lock()
	session, ok := s.sessions[sid]
	if !ok {
		s.mu.Unlock()
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
			"error": fmt.Sprintf("unknown session: %s", sid),
		})
	}
	session.updateMu.Lock()
	defer session.updateMu.Unlock()
	if session.running {
		s.mu.Unlock()
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
			"error": "cannot change session configuration while a prompt is running",
		})
	}

	agentName, model, skill := s.sessionAgentName(session), session.modelOverride, session.skillOverride
	approvalMode := session.approvalOverride
	var persist func()

	switch configID {
	case configOptionAgent:
		if !s.agentOptionEnabled {
			s.mu.Unlock()
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
				"error": "agent selection is disabled when --agent is specified",
			})
		}
		if _, exists := s.cfg.Agents[value]; !exists {
			s.mu.Unlock()
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
				"error": fmt.Sprintf("Agent 不存在: %s", value),
			})
		}
		agentName = value
		persist = func() { session.store.setAgent(agentName, model) }
	case configOptionModel:
		if _, exists := s.cfg.Models[value]; !exists {
			s.mu.Unlock()
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
				"error": fmt.Sprintf("模型不存在: %s", value),
			})
		}
		model = value
		persist = func() { session.store.setModel(model) }
	case configOptionApproval:
		if !validApprovalMode(value) {
			s.mu.Unlock()
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
				"error": fmt.Sprintf("unknown approval mode: %s", value),
			})
		}
		approvalMode = value
		persist = func() { session.store.setApproval(approvalMode) }
	default:
		s.mu.Unlock()
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
			"error": fmt.Sprintf("unknown config option: %s", configID),
		})
	}

	// Rebuild under s.mu so a prompt cannot start between the running check
	// and the agent swap.
	if err := s.rebuildSessionAgentLocked(session, agentName, model, skill, approvalMode); err != nil {
		s.mu.Unlock()
		return acp.SetSessionConfigOptionResponse{}, fmt.Errorf("switch %s failed: %w", configID, err)
	}
	session.agentName, session.modelOverride, session.approvalOverride = agentName, model, approvalMode
	out := s.sessionConfigOptions(session)
	s.mu.Unlock()

	// Persist outside the lock; updateMu keeps writes ordered per session.
	persist()
	logger.Info("ACP", fmt.Sprintf("config option switched: session=%s option=%s value=%s", sid, configID, value))
	return acp.SetSessionConfigOptionResponse{ConfigOptions: out}, nil
}

// rebuildSessionAgent recreates the eino agent with the given overrides.
// It swaps the agent only on success, so a failed rebuild keeps the old one.
func (s *Service) rebuildSessionAgent(session *acpSession, agentName, model, skill string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rebuildSessionAgentLocked(session, agentName, model, skill, session.approvalOverride)
}

// rebuildSessionAgentLocked is the same as rebuildSessionAgent but expects
// s.mu to be held, keeping the running check and the agent swap atomic.
func (s *Service) rebuildSessionAgentLocked(session *acpSession, agentName, model, skill, approvalMode string) error {
	factory := agent.NewFactory(s.cfg)
	if model != "" {
		factory = factory.WithModel(model)
	}
	if skill != "" {
		factory = factory.WithSkill(skill)
	}
	if approvalMode != "" {
		factory = factory.WithApprovalMode(approvalMode)
	}
	newAgent, err := factory.CreateAgent(agentName)
	if err != nil {
		return err
	}
	session.agent = newAgent
	return nil
}

func (s *Service) sessionApprovalMode(session *acpSession) string {
	override := ""
	if session != nil {
		override = session.approvalOverride
	}
	return approvalModeOrDefault(s.cfg, override)
}

func (s *Service) sessionAgentName(session *acpSession) string {
	if session != nil && session.agentName != "" {
		return session.agentName
	}
	return s.agentName
}

// sortedModelNames lists the configured models alphabetically.
func sortedModelNames(cfg *config.Config) []string {
	names := make([]string, 0, len(cfg.Models))
	for name := range cfg.Models {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// sortedKeys lists the keys of a map alphabetically.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
