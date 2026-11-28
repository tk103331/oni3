package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"github.com/tk103331/oni3/config"
	"github.com/tk103331/oni3/internal/osc7577"
	"gopkg.in/yaml.v3"
)

// newCommandLineTestTool builds a command_line tool with the given config.
func newCommandLineTestTool(t *testing.T, cfg config.Tool) tool.InvokableTool {
	t.Helper()
	tl, err := NewCommandLineTool("command_line", cfg)
	if err != nil {
		t.Fatalf("NewCommandLineTool: %v", err)
	}
	return tl
}

// TestCommandLineHidesTheResumeToken checks that the terminal's resume token
// does not reach a child process: a program that can write to the terminal
// must not be able to register a resume command of its own.
func TestCommandLineHidesTheResumeToken(t *testing.T) {
	t.Setenv(osc7577.TokenEnv, "secret-token")

	var b strings.Builder
	b.WriteString("type: command_line\n")
	var cfg config.Tool
	if err := yaml.Unmarshal([]byte(b.String()), &cfg); err != nil {
		t.Fatalf("cannot parse test config: %v", err)
	}
	tl := newCommandLineTestTool(t, cfg)

	out, err := tl.InvokableRun(context.Background(), `{"command":"printenv OSC7577_TOKEN || true"}`)
	if err != nil {
		t.Fatalf("unexpected tool error: %v", err)
	}
	if strings.Contains(out, "secret-token") {
		t.Fatalf("the token reached the child process: %q", out)
	}
}

// TestCommandLineKeepsTheEnvironment checks that scrubbing the token does not
// empty the environment of a child process.
func TestCommandLineKeepsTheEnvironment(t *testing.T) {
	t.Setenv(osc7577.TokenEnv, "secret-token")
	t.Setenv("ONI3_TEST_MARKER", "marker-value")

	var b strings.Builder
	b.WriteString("type: command_line\n")
	var cfg config.Tool
	if err := yaml.Unmarshal([]byte(b.String()), &cfg); err != nil {
		t.Fatalf("cannot parse test config: %v", err)
	}
	tl := newCommandLineTestTool(t, cfg)

	out, err := tl.InvokableRun(context.Background(), `{"command":"printenv ONI3_TEST_MARKER"}`)
	if err != nil {
		t.Fatalf("unexpected tool error: %v", err)
	}
	if !strings.Contains(out, "marker-value") {
		t.Fatalf("the environment was lost: %q", out)
	}
}
