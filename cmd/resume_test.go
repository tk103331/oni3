package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tk103331/oni3/config"
	"github.com/tk103331/oni3/session"
	"gopkg.in/yaml.v3"
)

// loadTestConfig publishes a configuration for the duration of a test.
func loadTestConfig(t *testing.T, source string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	previous := config.GetConfig()
	if previous == nil {
		previous = &config.Config{}
	}
	data, err := yaml.Marshal(previous)
	if err != nil {
		t.Fatal(err)
	}
	restore := filepath.Join(dir, "restore.yml")
	if err := os.WriteFile(restore, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := config.LoadConfig(restore); err != nil {
			t.Error(err)
		}
	})
	if _, err := config.LoadConfig(path); err != nil {
		t.Fatal(err)
	}
}

func TestResumeCommandIsRegistered(t *testing.T) {
	for _, c := range RootCmd.Commands() {
		if c.Name() == "resume" {
			return
		}
	}
	t.Fatal("the resume command is not registered")
}

func TestSessionAgentPrefersTheRecordedAgent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	cfg := &config.Config{
		Agents: map[string]config.Agent{"worker": {Model: "m"}},
		Models: map[string]config.Model{"m": {Provider: "p", Model: "m"}},
	}

	if got := sessionAgent(cfg, &session.Session{Agent: "worker"}); got != "worker" {
		t.Fatalf("agent = %q, want worker", got)
	}

	// An agent that no longer exists falls back to the default one.
	if got := sessionAgent(cfg, &session.Session{Agent: "gone"}); got != builtinAgentName {
		t.Fatalf("agent = %q, want %q", got, builtinAgentName)
	}
	if got := sessionAgent(cfg, &session.Session{}); got != builtinAgentName {
		t.Fatalf("agent = %q, want %q", got, builtinAgentName)
	}
}

func TestResumeSavedSessionFailsForAnUnknownSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	loadTestConfig(t, "agents:\n  helper:\n    model: base_model\nmodels:\n  base_model:\n    provider: mock\n    model: mock\n")

	err := resumeSavedSession("20260101-000000-abcdef")
	if err == nil {
		t.Fatal("an unknown session must fail")
	}
	if !strings.Contains(err.Error(), "session not found") {
		t.Fatalf("error = %v, want a session lookup failure", err)
	}
}
