package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tk103331/oni3/config"
	"github.com/tk103331/oni3/session"
	"github.com/tk103331/oni3/ui/agent"
)

var resumeCmd = &cobra.Command{
	Use:   "resume [session-id]",
	Short: "Resume a saved session",
	Long: `Resume a saved conversation in the interactive interface.

Without an argument the most recent sessions are listed. With a session id
(or a unique prefix of one) the conversation is restored, together with the
agent, the model and the skill it was recorded with.

This is the command a terminal runs when it restores the program after a
restart, as reported through OSC 7577.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			fmt.Print(agent.SessionListText(session.KindAgent, 10))
			return nil
		}
		return resumeSavedSession(strings.TrimSpace(args[0]))
	},
}

// resumeSavedSession restores a saved conversation in the interactive
// interface.
func resumeSavedSession(id string) error {
	cfg := config.GetConfig()
	if cfg == nil {
		return fmt.Errorf("global configuration not initialized")
	}
	s, err := session.Find(session.KindAgent, id)
	if err != nil {
		return err
	}

	app, err := agent.NewAgentApp(sessionAgent(cfg, s))
	if err != nil {
		return fmt.Errorf("failed to create Agent application: %w", err)
	}
	if err := app.RestoreSession(s); err != nil {
		return fmt.Errorf("failed to resume session %s: %w", s.ID, err)
	}

	fmt.Printf("Resumed session %s (%d messages)\n", s.ID, s.TurnCount())
	fmt.Println("Use 'Ctrl+C' to exit")
	return app.Run()
}

// sessionAgent returns the agent a session was recorded with, falling back
// to the default agent when that agent no longer exists.
func sessionAgent(cfg *config.Config, s *session.Session) string {
	if s != nil && s.Agent != "" {
		if _, ok := cfg.Agents[s.Agent]; ok {
			return s.Agent
		}
	}
	name, err := resolveDefaultAgent(cfg)
	if err != nil {
		return builtinAgentName
	}
	return name
}

func init() {
	RootCmd.AddCommand(resumeCmd)
}
