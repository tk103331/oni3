package agent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tk103331/oni3/internal/osc7577"
	"github.com/tk103331/oni3/logger"
	"github.com/tk103331/oni3/session"
)

// OSC 7577 (Program Resume Protocol) tells the terminal how to bring the
// program back after the terminal restarts.
//
//	OSC 7577 ; pid=<pid>:time=<unix>:argv=<base64,...>:cwd=<base64>:mac=<hex> ST
//
// The terminal keeps the report as a record and runs the command again when
// it comes back. A program that reports must report again whenever its
// resume command changes, and must drop the record when the user ends it.
// The protocol is only available when the terminal sets OSC7577_TOKEN, so
// there is nothing to send on a terminal that does not know it.
//
// See https://www.superlogical.com/rex/docs/build/program-resume

// resumeWriter is where resume reports are written. Replaceable in tests.
var resumeWriter = struct {
	sync.Mutex
	w io.Writer
}{w: os.Stdout}

// reportResume tells the terminal how to bring a session back and reports
// whether the report was sent.
func reportResume(sessionID string) bool {
	if !osc7577.Supported() {
		return false
	}
	argv, err := resumeCommand(sessionID)
	if err != nil {
		logger.Warn("UI-AGENT", fmt.Sprintf("failed to build the resume command: %v", err))
		return false
	}
	cwd, err := os.Getwd()
	if err != nil {
		// The working directory is optional: the terminal picks one when
		// the report does not name it.
		cwd = ""
	}
	return writeResume(osc7577.Report{PID: os.Getpid(), Argv: argv, Cwd: cwd})
}

// clearResume asks the terminal to drop the resume record and reports
// whether the request was sent.
func clearResume() bool {
	if !osc7577.Supported() {
		return false
	}
	return writeResume(osc7577.Report{PID: os.Getpid(), Clear: true})
}

// writeResume sends one report to the terminal.
func writeResume(report osc7577.Report) bool {
	resumeWriter.Lock()
	defer resumeWriter.Unlock()
	if resumeWriter.w == nil {
		return false
	}
	// The sequence occupies no grid cells, so writing it between frames
	// cannot corrupt the layout. A write error is not the program's
	// business: the terminal is going away.
	if err := osc7577.Write(resumeWriter.w, report); err != nil {
		logger.Warn("UI-AGENT", fmt.Sprintf("failed to report the resume command: %v", err))
		return false
	}
	return true
}

// resumeCommand builds the command that brings a session back: the running
// executable with the session id.
//
// The program is reported by its absolute path, so the terminal runs the
// same binary that is running now. A relative path cannot be reported, so
// a program that was started through a relative path is reported by its
// bare name and looked up on PATH when it is resumed.
func resumeCommand(sessionID string) ([]string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, errors.New("empty session id")
	}
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		exe = os.Args[0]
	}
	exe = strings.TrimSpace(exe)
	if exe == "" {
		return nil, errors.New("cannot determine the program path")
	}
	if !filepath.IsAbs(exe) {
		exe = filepath.Base(exe)
	}
	return []string{exe, "resume", sessionID}, nil
}

// syncResumeReport keeps the terminal's resume record in step with the
// active session: it reports the resume command of a session that is saved
// on disk, and drops a stale record when the session changed to one that
// cannot be resumed yet.
//
// The session is passed in because the caller may already hold the session
// lock. A session that is no longer the current one is ignored: the
// conversation it belongs to is gone.
func (app *AgentApp) syncResumeReport(sess *session.Session) {
	if sess == nil {
		return
	}
	app.sessionMu.Lock()
	defer app.sessionMu.Unlock()
	if app.sess != sess {
		return
	}

	app.resumeMu.Lock()
	defer app.resumeMu.Unlock()

	if sess.ID == app.resumeReported {
		return
	}
	if !sess.Persisted() {
		// The session is not on disk yet, so there is nothing to resume.
		// The old record would bring back the conversation the user just
		// left, so it goes away with it.
		if app.resumeReported != "" {
			clearResume()
			app.resumeReported = ""
		}
		return
	}
	if reportResume(sess.ID) {
		app.resumeReported = sess.ID
	}
}

// clearResumeRecord drops the terminal's resume record: the user ended the
// program on purpose, so there is nothing left to resume.
func (app *AgentApp) clearResumeRecord() {
	app.resumeMu.Lock()
	defer app.resumeMu.Unlock()
	if app.resumeReported == "" {
		return
	}
	clearResume()
	app.resumeReported = ""
}
