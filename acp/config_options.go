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

	approvalValues := acp.SessionConfigSelectOptionsUngrouped{
		{Name: "关闭审批", Value: acp.SessionConfigValueId(approval.ModeOff)},
		{Name: "危险操作时审批", Value: acp.SessionConfigValueId(approval.ModeDangerous)},
		{Name: "所有工具调用均审批", Value: acp.SessionConfigValueId(approval.ModeAll)},
	}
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

// SetSessionConfigOption applies a session agent or model switch.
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
	s.mu.Unlock()

	switch configID {
	case configOptionAgent:
		if !s.agentOptionEnabled {
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
				"error": "agent selection is disabled when --agent is specified",
			})
		}
		if _, exists := s.cfg.Agents[value]; !exists {
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
				"error": fmt.Sprintf("Agent 不存在: %s", value),
			})
		}
		if err := s.rebuildSessionAgent(session, value, session.modelOverride, session.skillOverride); err != nil {
			return acp.SetSessionConfigOptionResponse{}, fmt.Errorf("switch agent failed: %w", err)
		}
		session.agentName = value
		session.store.setAgent(value, s.sessionModel(session))
		logger.Info("ACP", fmt.Sprintf("agent switched: session=%s agent=%s", sid, value))
	case configOptionModel:
		if _, exists := s.cfg.Models[value]; !exists {
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
				"error": fmt.Sprintf("模型不存在: %s", value),
			})
		}
		if err := s.rebuildSessionAgent(session, s.sessionAgentName(session), value, session.skillOverride); err != nil {
			return acp.SetSessionConfigOptionResponse{}, fmt.Errorf("switch model failed: %w", err)
		}
		session.modelOverride = value
		session.store.setModel(value)
		logger.Info("ACP", fmt.Sprintf("model switched: session=%s model=%s", sid, value))
	case configOptionApproval:
		switch value {
		case approval.ModeOff, approval.ModeDangerous, approval.ModeAll:
		default:
			return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{"error": fmt.Sprintf("unknown approval mode: %s", value)})
		}
		if err := s.rebuildSessionAgentWithApproval(session, s.sessionAgentName(session), session.modelOverride, session.skillOverride, value); err != nil {
			return acp.SetSessionConfigOptionResponse{}, fmt.Errorf("switch approval mode failed: %w", err)
		}
		session.approvalOverride = value
		logger.Info("ACP", fmt.Sprintf("approval mode switched: session=%s mode=%s", sid, value))
	default:
		return acp.SetSessionConfigOptionResponse{}, acp.NewInvalidParams(map[string]any{
			"error": fmt.Sprintf("unknown config option: %s", configID),
		})
	}

	// Acknowledge with the full option state so the client UI stays in sync.
	s.mu.Lock()
	out := s.sessionConfigOptions(session)
	s.mu.Unlock()
	return acp.SetSessionConfigOptionResponse{ConfigOptions: out}, nil
}

// rebuildSessionAgent recreates the eino agent with the given overrides.
// It swaps the agent only on success, so a failed rebuild keeps the old one.
func (s *Service) rebuildSessionAgent(session *acpSession, agentName, model, skill string) error {
	return s.rebuildSessionAgentWithApproval(session, agentName, model, skill, session.approvalOverride)
}

func (s *Service) rebuildSessionAgentWithApproval(session *acpSession, agentName, model, skill, approvalMode string) error {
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
	s.mu.Lock()
	session.agent = newAgent
	s.mu.Unlock()
	return nil
}

func (s *Service) sessionApprovalMode(session *acpSession) string {
	if session != nil && session.approvalOverride != "" {
		return session.approvalOverride
	}
	mode := ""
	if s.cfg != nil && s.cfg.Settings.Approval != nil {
		mode = s.cfg.Settings.Approval.Mode
	}
	return (approval.Policy{Mode: mode}).ModeOrDefault()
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
