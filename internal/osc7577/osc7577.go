// Package osc7577 implements the Program Resume Protocol (OSC 7577).
//
// A program tells the terminal how to bring it back after the terminal
// restarts, by writing one escape sequence:
//
//	OSC 7577 ; body ST
//
//	body := pair (":" pair)* ":mac=" hex
//
// The body carries the owning pid, the report time, the resume command
// (the argv elements, base64 encoded) and optionally the working
// directory. Its last key is the "mac": the SHA-256 hash of the body and
// the token the terminal put in the environment. The hash proves the report
// came from a program that inherited the token, and not from text that
// merely looks like a report.
//
// The protocol is available when the terminal sets OSC7577_TOKEN in the
// environment of the first process on the pseudo-terminal. A program
// without a token cannot compute a valid mac, so it sends nothing.
//
// See https://www.superlogical.com/rex/docs/build/program-resume
package osc7577

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TokenEnv is the environment variable a terminal sets to enable program
// resume. Its presence is the only feature detection the protocol has.
const TokenEnv = "OSC7577_TOKEN"

// Limits a terminal must accept. A report that does not fit is not sent:
// the terminal would ignore it and the older record would stay in place.
const (
	// MaxReportLen is the total length of the sequence, terminator included.
	MaxReportLen = 2048
	// MaxArgv is the number of resume command elements.
	MaxArgv = 64
)

// ErrUnsupported is returned when the terminal did not provide a token, so
// the protocol is not available.
var ErrUnsupported = errors.New("osc7577: the terminal does not support program resume")

// Token returns the terminal's resume token, or "" when the terminal does
// not support program resume.
//
// The environment is read on every call: the token is set once for the
// first process on the pseudo-terminal and never changes afterwards, but a
// program that reports must be able to see it late, after a tool or a
// plugin changed the environment.
func Token() string {
	return os.Getenv(TokenEnv)
}

// Supported reports whether the terminal supports program resume.
func Supported() bool {
	return Token() != ""
}

// ScrubEnv removes the resume token from an environment list. A program
// that reports removes the token from every program it starts, so a child
// cannot register a resume command of its own.
func ScrubEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, TokenEnv+"=") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// Report is one program resume report: either a resume command that
// replaces the terminal's record, or a request to drop the record.
type Report struct {
	// PID is the owning process, the one the resume command brings back.
	PID int
	// Argv is the resume command. Its first element is the program to
	// execute: a bare command name or an absolute path.
	Argv []string
	// Cwd is the working directory to resume the program in. Empty means
	// the terminal picks one.
	Cwd string
	// Clear removes the record instead of setting one.
	Clear bool
	// Time is the moment of the report. Zero means now.
	Time time.Time
}

// Sequence renders the report as an escape sequence, ready to be written to
// the terminal. It fails when the terminal does not support the protocol or
// when the report does not fit the limits a terminal has to accept.
func (r Report) Sequence() (string, error) {
	token := Token()
	if token == "" {
		return "", ErrUnsupported
	}
	body, err := r.body()
	if err != nil {
		return "", err
	}
	sequence := "\x1b]7577;" + body + ":mac=" + mac(body, token) + "\x1b\\"
	if len(sequence) > MaxReportLen {
		return "", fmt.Errorf("osc7577: report is %d bytes, the limit is %d", len(sequence), MaxReportLen)
	}
	return sequence, nil
}

// Write sends one report to w. A write error is not fatal: the terminal is
// going away and the caller has nothing to do about it.
func Write(w io.Writer, r Report) error {
	sequence, err := r.Sequence()
	if err != nil {
		return err
	}
	if w == nil {
		return nil
	}
	_, err = io.WriteString(w, sequence)
	return err
}

// body renders the key/value pairs of the report, without the mac.
func (r Report) body() (string, error) {
	if r.PID <= 0 {
		return "", errors.New("osc7577: the report needs a valid pid")
	}
	moment := r.Time
	if moment.IsZero() {
		moment = time.Now()
	}

	var b strings.Builder
	b.WriteString("pid=")
	b.WriteString(strconv.Itoa(r.PID))
	b.WriteString(":time=")
	b.WriteString(strconv.FormatInt(moment.Unix(), 10))

	switch {
	case r.Clear:
		b.WriteString(":clear=1")
	case len(r.Argv) == 0:
		return "", errors.New("osc7577: the report needs a resume command")
	default:
		if len(r.Argv) > MaxArgv {
			return "", fmt.Errorf("osc7577: %d resume command elements, the limit is %d", len(r.Argv), MaxArgv)
		}
		elements := make([]string, 0, len(r.Argv))
		for i, arg := range r.Argv {
			if err := checkArg(arg, i == 0); err != nil {
				return "", err
			}
			elements = append(elements, base64.StdEncoding.EncodeToString([]byte(arg)))
		}
		b.WriteString(":argv=")
		b.WriteString(strings.Join(elements, ","))

		if r.Cwd != "" {
			if !filepath.IsAbs(r.Cwd) {
				return "", fmt.Errorf("osc7577: the working directory %q is not absolute", r.Cwd)
			}
			if !validText(r.Cwd) {
				return "", fmt.Errorf("osc7577: the working directory %q contains control characters", r.Cwd)
			}
			b.WriteString(":cwd=")
			b.WriteString(base64.StdEncoding.EncodeToString([]byte(r.Cwd)))
		}
	}
	return b.String(), nil
}

// mac hashes the body and the token. The token comes last, so knowing one
// mac does not allow computing the mac of a longer body.
func mac(body, token string) string {
	sum := sha256.Sum256([]byte(body + ":" + token))
	return hex.EncodeToString(sum[:])
}

// checkArg validates one resume command element. The first element is the
// program to run: a bare command name or an absolute path, never a relative
// one. Every element must be text a terminal can pass on unchanged.
func checkArg(arg string, first bool) error {
	if first && arg == "" {
		return errors.New("osc7577: the resume command needs a program to run")
	}
	if first && !filepath.IsAbs(arg) {
		if strings.HasPrefix(arg, "-") {
			return fmt.Errorf("osc7577: %q cannot be a program name", arg)
		}
		if strings.ContainsRune(arg, filepath.Separator) {
			return fmt.Errorf("osc7577: %q is a relative path", arg)
		}
	}
	if !validText(arg) {
		return fmt.Errorf("osc7577: %q contains control characters", arg)
	}
	return nil
}

// validText reports whether s is text a terminal can store and pass on:
// no control characters, so it stays a single argument.
func validText(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return false
		}
	}
	return true
}
