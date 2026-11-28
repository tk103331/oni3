package osc7577

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"
)

// specToken is the token the specification uses in its examples.
const specToken = "dummy-token-replace-me"

// specTime is the report time the specification uses in its examples.
var specTime = time.Unix(1795543200, 0)

// withToken sets the resume token for the duration of a test.
func withToken(t *testing.T, token string) {
	t.Helper()
	t.Setenv(TokenEnv, token)
}

func TestMacMatchesSpecificationExamples(t *testing.T) {
	withToken(t, specToken)

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "clear",
			body: "pid=74877:time=1795543200:clear=1",
			want: "c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93",
		},
		{
			name: "editor session file",
			body: "pid=74877:time=1795543200:argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt",
			want: "9dbb99bfb856749a87563839d7ce9062818d78cf25909db93f309e0cd3b1909b",
		},
		{
			name: "working directory",
			body: "pid=74877:time=1795543200:argv=bGF6eWdpdA==:cwd=L2hvbWUvdXNlci9zcmMvcHJvamVjdA==",
			want: "35cb909805c380336efd3689a125acc774a9dec8422a1d21492ebec06ca758e1",
		},
		{
			name: "wrapper",
			body: "pid=90412:time=1795543200:argv=cmVzdW1lLXdyYXA=,c3No,ZGV2Ym94",
			want: "e76149d0ba54a83570ffab0583867dacdfa23928ba9d18604f0badea88b62b65",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mac(tc.body, specToken); got != tc.want {
				t.Fatalf("mac = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSequenceLayout(t *testing.T) {
	withToken(t, specToken)

	report := Report{
		PID:  74877,
		Time: specTime,
		Argv: []string{"nvim", "-S", "/home/user/.local/state/nvim/sessions/8f2c1d.vim"},
	}
	sequence, err := report.Sequence()
	if err != nil {
		t.Fatalf("Sequence: %v", err)
	}
	want := "\x1b]7577;pid=74877:time=1795543200:" +
		"argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt" +
		":mac=9dbb99bfb856749a87563839d7ce9062818d78cf25909db93f309e0cd3b1909b\x1b\\"
	if sequence != want {
		t.Fatalf("sequence =\n%q\nwant\n%q", sequence, want)
	}
}

func TestSequenceNeedsToken(t *testing.T) {
	t.Setenv(TokenEnv, "")

	if _, err := (Report{PID: 1, Argv: []string{"oni3"}}).Sequence(); err != ErrUnsupported {
		t.Fatalf("error = %v, want ErrUnsupported", err)
	}
	if Supported() {
		t.Fatal("Supported must be false without a token")
	}
}

func TestClearSequence(t *testing.T) {
	withToken(t, specToken)

	sequence, err := (Report{PID: 74877, Time: specTime, Clear: true}).Sequence()
	if err != nil {
		t.Fatalf("Sequence: %v", err)
	}
	want := "\x1b]7577;pid=74877:time=1795543200:clear=1:" +
		"mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93\x1b\\"
	if sequence != want {
		t.Fatalf("sequence =\n%q\nwant\n%q", sequence, want)
	}
}

func TestSequenceRejectsBadReports(t *testing.T) {
	withToken(t, specToken)

	cases := []struct {
		name   string
		report Report
	}{
		{"no pid", Report{Argv: []string{"oni3"}}},
		{"no command", Report{PID: 1}},
		{"relative program", Report{PID: 1, Argv: []string{"./run.sh"}}},
		{"option as program", Report{PID: 1, Argv: []string{"-oni3"}}},
		{"control character", Report{PID: 1, Argv: []string{"oni3", "a\nb"}}},
		{"relative working directory", Report{PID: 1, Argv: []string{"oni3"}, Cwd: "project"}},
		{"control character in working directory", Report{PID: 1, Argv: []string{"oni3"}, Cwd: "/tmp/a\x01b"}},
		{"too many arguments", Report{PID: 1, Argv: make([]string, MaxArgv+1)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.report.Sequence(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestSequenceRejectsOversizedReport(t *testing.T) {
	withToken(t, specToken)

	report := Report{PID: 1, Argv: []string{"oni3", strings.Repeat("a", MaxReportLen)}}
	if _, err := report.Sequence(); err == nil {
		t.Fatal("expected an error for an oversized report")
	}
}

func TestWriteSendsSequence(t *testing.T) {
	withToken(t, specToken)

	var buf strings.Builder
	report := Report{PID: 42, Time: specTime, Argv: []string{"oni3", "resume", "abc"}}
	if err := Write(&buf, report); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !strings.HasPrefix(buf.String(), "\x1b]7577;pid=42:time=1795543200:argv=") {
		t.Fatalf("unexpected sequence: %q", buf.String())
	}
	if !strings.HasSuffix(buf.String(), "\x1b\\") {
		t.Fatalf("sequence is not terminated: %q", buf.String())
	}
}

func TestWriteWithoutTokenDoesNothing(t *testing.T) {
	t.Setenv(TokenEnv, "")

	var buf strings.Builder
	if err := Write(&buf, Report{PID: 42, Argv: []string{"oni3"}}); err != ErrUnsupported {
		t.Fatalf("error = %v, want ErrUnsupported", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("wrote %q", buf.String())
	}
}

func TestScrubEnvRemovesToken(t *testing.T) {
	withToken(t, specToken)

	env := ScrubEnv([]string{"PATH=/bin", TokenEnv + "=" + specToken, "HOME=/home/user"})
	for _, entry := range env {
		if strings.HasPrefix(entry, TokenEnv+"=") {
			t.Fatalf("token survived: %q", entry)
		}
	}
	if len(env) != 2 {
		t.Fatalf("env = %q, want two entries", env)
	}
}

func TestScrubEnvKeepsOtherEntries(t *testing.T) {
	t.Setenv(TokenEnv, "")

	env := ScrubEnv([]string{"PATH=/bin", "MY_VAR=1"})
	if len(env) != 2 || env[0] != "PATH=/bin" || env[1] != "MY_VAR=1" {
		t.Fatalf("env = %q", env)
	}
}

func TestTokenReadsEnvironment(t *testing.T) {
	withToken(t, "token-value")
	if Token() != "token-value" {
		t.Fatalf("token = %q", Token())
	}
	if !Supported() {
		t.Fatal("Supported must be true with a token")
	}
	if err := os.Unsetenv(TokenEnv); err != nil {
		t.Fatalf("Unsetenv: %v", err)
	}
	if Token() != "" {
		t.Fatalf("token = %q, want empty", Token())
	}
}

func TestArgvElementsAreBase64(t *testing.T) {
	withToken(t, specToken)

	report := Report{PID: 1, Time: specTime, Argv: []string{"oni3", "resume", "20260101-120000-abcdef"}}
	sequence, err := report.Sequence()
	if err != nil {
		t.Fatalf("Sequence: %v", err)
	}
	body := sequence[len("\x1b]7577;"):]
	body = body[:strings.Index(body, ":mac=")]
	prefix := "pid=1:time=1795543200:argv="
	if !strings.HasPrefix(body, prefix) {
		t.Fatalf("body = %q", body)
	}
	for _, element := range strings.Split(strings.TrimPrefix(body, prefix), ",") {
		decoded, err := base64.StdEncoding.DecodeString(element)
		if err != nil {
			t.Fatalf("element %q is not base64: %v", element, err)
		}
		if !validText(string(decoded)) {
			t.Fatalf("decoded element %q has control characters", decoded)
		}
	}
}
