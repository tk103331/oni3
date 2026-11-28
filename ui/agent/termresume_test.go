package agent

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/tk103331/oni3/config"
	"github.com/tk103331/oni3/internal/osc7577"
	"github.com/tk103331/oni3/session"
	"gopkg.in/yaml.v3"
)

// captureResume redirects resume reports to a buffer for the test's duration.
func captureResume(t *testing.T) *strings.Builder {
	t.Helper()
	buf := &strings.Builder{}
	resumeWriter.Lock()
	old := resumeWriter.w
	resumeWriter.w = buf
	resumeWriter.Unlock()
	t.Cleanup(func() {
		resumeWriter.Lock()
		resumeWriter.w = old
		resumeWriter.Unlock()
	})
	return buf
}

// lastResumeReport decodes the newest OSC 7577 report into its key=value
// pairs.
func lastResumeReport(t *testing.T, buf *strings.Builder) map[string]string {
	t.Helper()
	raw := buf.String()
	idx := strings.LastIndex(raw, "\x1b]7577;")
	if idx < 0 {
		t.Fatal("no OSC 7577 report was written")
	}
	body := raw[idx+len("\x1b]7577;"):]
	if end := strings.Index(body, "\x1b\\"); end >= 0 {
		body = body[:end]
	}
	pairs := map[string]string{}
	for _, pair := range strings.Split(body, ":") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		pairs[key] = value
	}
	return pairs
}

// resumeArgv decodes the argv elements of a report.
func resumeArgv(t *testing.T, pairs map[string]string) []string {
	t.Helper()
	raw, ok := pairs["argv"]
	if !ok {
		t.Fatal("report has no argv")
	}
	var out []string
	for _, element := range strings.Split(raw, ",") {
		decoded, err := base64.StdEncoding.DecodeString(element)
		if err != nil {
			t.Fatalf("element %q is not base64: %v", element, err)
		}
		out = append(out, string(decoded))
	}
	return out
}

func TestResumeCommandBuildsTheRestoreCommand(t *testing.T) {
	argv, err := resumeCommand("20260101-000000-abcdef")
	if err != nil {
		t.Fatalf("resumeCommand: %v", err)
	}
	if len(argv) != 3 {
		t.Fatalf("argv = %q, want three elements", argv)
	}
	if argv[1] != "resume" || argv[2] != "20260101-000000-abcdef" {
		t.Fatalf("argv = %q", argv)
	}
	if !filepath.IsAbs(argv[0]) {
		t.Fatalf("program %q is not an absolute path", argv[0])
	}
	if _, err := resumeCommand("  "); err == nil {
		t.Fatal("an empty session id must be rejected")
	}
}

func TestSessionReportsResumeCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(osc7577.TokenEnv, "test-token")
	buf := captureResume(t)

	app := &AgentApp{agentName: "builtin"}

	// A session that is not on disk yet cannot be resumed: nothing is sent.
	app.syncResumeReport(app.sess)
	if buf.Len() != 0 {
		t.Fatalf("wrote %q before the session was saved", buf.String())
	}

	app.recordTurn(session.RoleUser, "hello")

	pairs := lastResumeReport(t, buf)
	if pairs["pid"] != strconv.Itoa(os.Getpid()) {
		t.Fatalf("pid = %q", pairs["pid"])
	}
	if pairs["time"] == "" {
		t.Fatal("report has no time")
	}
	if pairs["clear"] != "" {
		t.Fatal("a resume report must not clear the record")
	}
	argv := resumeArgv(t, pairs)
	if len(argv) != 3 || argv[1] != "resume" {
		t.Fatalf("argv = %q", argv)
	}
	if argv[2] != app.currentSessionID() {
		t.Fatalf("argv = %q, want the current session %q", argv, app.currentSessionID())
	}
	if pairs["cwd"] == "" {
		t.Fatal("report has no working directory")
	}
	cwd, err := base64.StdEncoding.DecodeString(pairs["cwd"])
	if err != nil {
		t.Fatalf("cwd is not base64: %v", err)
	}
	if !filepath.IsAbs(string(cwd)) {
		t.Fatalf("cwd = %q, want an absolute path", cwd)
	}

	// The mac proves the report knows the token: it is the hash of the body
	// and the token.
	body := buf.String()
	body = body[strings.LastIndex(body, "\x1b]7577;")+len("\x1b]7577;"):]
	body = body[:strings.Index(body, ":mac=")]
	sum := sha256.Sum256([]byte(body + ":" + "test-token"))
	if want := hex.EncodeToString(sum[:]); pairs["mac"] != want {
		t.Fatalf("mac = %q, want %q", pairs["mac"], want)
	}
}

func TestNothingIsReportedWithoutAToken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(osc7577.TokenEnv, "")
	buf := captureResume(t)

	app := &AgentApp{agentName: "builtin"}
	app.recordTurn(session.RoleUser, "hello")

	if buf.Len() != 0 {
		t.Fatalf("wrote %q without a token", buf.String())
	}
}

func TestClearDropsTheResumeRecord(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(osc7577.TokenEnv, "test-token")
	buf := captureResume(t)

	app := &AgentApp{agentName: "builtin"}
	app.recordTurn(session.RoleUser, "hello")
	if buf.Len() == 0 {
		t.Fatal("the session was not reported")
	}

	// /clear starts a new conversation, which is not on disk yet: the old
	// record would bring back the conversation the user just left.
	buf.Reset()
	app.startNewSession()

	pairs := lastResumeReport(t, buf)
	if pairs["clear"] != "1" {
		t.Fatalf("clear = %q, want 1", pairs["clear"])
	}
	if _, ok := pairs["argv"]; ok {
		t.Fatal("a clear report must not carry a resume command")
	}

	// The new conversation is reported once it is saved.
	buf.Reset()
	app.recordTurn(session.RoleUser, "again")
	pairs = lastResumeReport(t, buf)
	argv := resumeArgv(t, pairs)
	if argv[2] != app.currentSessionID() {
		t.Fatalf("argv = %q, want the new session %q", argv, app.currentSessionID())
	}
}

func TestQuitDropsTheResumeRecord(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(osc7577.TokenEnv, "test-token")
	buf := captureResume(t)

	app := &AgentApp{agentName: "builtin"}
	app.recordTurn(session.RoleUser, "hello")
	buf.Reset()

	app.clearResumeRecord()
	pairs := lastResumeReport(t, buf)
	if pairs["clear"] != "1" {
		t.Fatalf("clear = %q, want 1", pairs["clear"])
	}

	// A second quit does not send another report.
	buf.Reset()
	app.clearResumeRecord()
	if buf.Len() != 0 {
		t.Fatalf("wrote %q", buf.String())
	}
}

func TestQuitNotifiesTheHost(t *testing.T) {
	m := NewViewModel(func(string) error { return nil })
	m = drive(m, tea.WindowSizeMsg{Width: 100, Height: 30})

	quit := 0
	m.SetOnQuit(func() { quit++ })

	// The first Ctrl+C only arms the confirmation.
	m = drive(m, tea.KeyMsg{Type: tea.KeyCtrlC})
	if quit != 0 {
		t.Fatalf("quit was notified %d times before the confirmation", quit)
	}
	m = drive(m, tea.KeyMsg{Type: tea.KeyCtrlC})
	if quit != 1 {
		t.Fatalf("quit was notified %d times, want 1", quit)
	}

	// Ctrl+D ends the program as well.
	m = drive(m, tea.KeyMsg{Type: tea.KeyCtrlD})
	if quit != 2 {
		t.Fatalf("quit was notified %d times, want 2", quit)
	}
}

// newResumeTestApp builds an AgentApp with a minimal configuration.
func newResumeTestApp(t *testing.T) *AgentApp {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()

	previous := config.GetConfig()
	if previous == nil {
		previous = &config.Config{}
	}
	before, err := yaml.Marshal(previous)
	if err != nil {
		t.Fatal(err)
	}
	restore := filepath.Join(dir, "restore.yml")
	if err := os.WriteFile(restore, before, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := config.LoadConfig(restore); err != nil {
			t.Error(err)
		}
	})

	cfg := config.Config{Agents: map[string]config.Agent{"OniThree": {System: "Help the user"}}}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(dir, "fixture.yml")
	if err := os.WriteFile(filename, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadConfig(filename); err != nil {
		t.Fatal(err)
	}
	app, err := NewAgentApp("OniThree")
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// TestQuittingTheAppDropsTheResumeRecord checks the whole path: the
// interface notifies the app when the user quits, and the app drops the
// record the terminal holds.
func TestQuittingTheAppDropsTheResumeRecord(t *testing.T) {
	t.Setenv(osc7577.TokenEnv, "test-token")
	buf := captureResume(t)

	app := newResumeTestApp(t)
	app.recordTurn(session.RoleUser, "hello")
	if buf.Len() == 0 {
		t.Fatal("the session was not reported")
	}

	buf.Reset()
	app.model = drive(app.model, tea.KeyMsg{Type: tea.KeyCtrlC})
	app.model = drive(app.model, tea.KeyMsg{Type: tea.KeyCtrlC})

	pairs := lastResumeReport(t, buf)
	if pairs["clear"] != "1" {
		t.Fatalf("clear = %q, want 1", pairs["clear"])
	}
}
