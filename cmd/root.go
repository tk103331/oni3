package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tk103331/oni3/config"
	"github.com/tk103331/oni3/internal/datadir"
	"github.com/tk103331/oni3/logger"
	"github.com/tk103331/oni3/mcp"
	"github.com/tk103331/oni3/version"
)

var (
	configPath string
	workDir    string
)

// RootCmd represents the base command when called without any subcommands
var RootCmd = &cobra.Command{
	Use:   "oni3 [directory]",
	Short: "Oni3 — AI agent CLI",
	Long: `Oni3 is a command line interface for AI agents.

Optionally pass a working directory; tools resolve relative paths against it.
The same directory can be given with --cwd/-C.`,
	Version: version.Version,
	Args:    cobra.MaximumNArgs(1),
	// Running without a subcommand opens the interactive agent: the last used
	// agent when available, otherwise the built-in OniThree agent.
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg := config.GetConfig()
		name, err := resolveDefaultAgent(cfg)
		if err != nil {
			return err
		}
		return startAgentSession(name)
	},
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		// Enter the requested working directory first: tools resolve relative
		// paths against it, and skills are loaded after this point. Every
		// command accepts `[directory]` except the ones that keep their own
		// argument surface (run: --prompt/--agent, resume: a session id).
		dir := workDir
		if !cmdUsesOwnArgs(cmd.Name()) {
			d, err := workDirFromArgs(args, workDir)
			if err != nil {
				return err
			}
			dir = d
		}
		if err := enterWorkDir(dir); err != nil {
			return err
		}

		// Create a starter configuration on the first run, so a fresh install
		// opens the interface instead of failing on a missing file.
		created, err := config.EnsureConfigFile(configPath)
		if err != nil {
			return fmt.Errorf("failed to prepare configuration file: %w", err)
		}
		if created {
			fmt.Fprintf(os.Stderr, "Created a starter configuration at %s\n", configPath)
			fmt.Fprintln(os.Stderr, "Oni3 ships built-in providers: pick one in the provider list to enter an API key and import models. Edit the file only for custom endpoints.")
		}

		// Load configuration file
		cfg, err := config.LoadConfig(configPath)
		if err != nil {
			return fmt.Errorf("failed to load configuration file: %w", err)
		}

		// Register the built-in agent when possible so it is always selectable
		// (e.g. from the /agent palette). Failures are non-fatal here.
		if _, err := ensureBuiltinAgent(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "Note: built-in agent unavailable: %v\n", err)
		}

		// The MCP server and web modes resolve tools immediately and
		// initialize the manager themselves. Other commands keep the
		// non-blocking startup.
		if cmd.Name() != "mcp" && cmd.Name() != "web" && cmd.Name() != "serve" {
			go func() {
				// Use command context for cancellation when command ends
				ctx := cmd.Context()
				if ctx == nil {
					ctx = context.Background()
				}
				if err := mcp.InitializeGlobalManager(ctx, cfg); err != nil {
					// Everything else on this path is a TUI, which already owns the
					// terminal: a stderr write would land in the middle of a frame and
					// garble the layout. Log it and let the interface report per-server
					// failures from the manager's recorded state.
					logger.Error("MCP", fmt.Sprintf("Failed to initialize MCP manager: %v", err))
				}
			}()
		}

		return nil
	},
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {
	if err := RootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

// cmdUsesOwnArgs reports whether a command takes its own positional
// arguments instead of the optional working directory.
func cmdUsesOwnArgs(name string) bool {
	switch name {
	case "run", "resume":
		return true
	}
	return false
}

// workDirFromArgs merges the --cwd flag with the optional positional
// directory (`oni3 [directory]`). Specifying both is an error.
func workDirFromArgs(args []string, flagDir string) (string, error) {
	flagDir = strings.TrimSpace(flagDir)
	if len(args) > 1 {
		return "", fmt.Errorf("only one working directory can be given (got %d arguments)", len(args))
	}
	if len(args) == 0 {
		return flagDir, nil
	}
	if flagDir != "" {
		return "", fmt.Errorf("--cwd and a positional directory cannot be used together")
	}
	return args[0], nil
}

// enterWorkDir switches the process to dir when it is set. An empty value keeps
// the current directory; a leading "~" is expanded to the home directory.
func enterWorkDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("failed to resolve home directory: %w", err)
		}
		dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
	}
	if err := os.Chdir(dir); err != nil {
		return fmt.Errorf("failed to change working directory to %s: %w", dir, err)
	}
	return nil
}

func init() {
	// Add global parameters
	defaultConfigPath := ""
	if dir := datadir.Dir(); dir != "" {
		defaultConfigPath = filepath.Join(dir, "config.yml")
	}

	RootCmd.PersistentFlags().StringVar(&configPath, "config", defaultConfigPath, "Configuration file path")
	RootCmd.PersistentFlags().StringVarP(&workDir, "cwd", "C", "", "Run in this working directory (default: the current one)")
}
