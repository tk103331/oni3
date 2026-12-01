package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/cloudwego/eino-ext/callbacks/langfuse"
	"github.com/cloudwego/eino/callbacks"
	acpsdk "github.com/coder/acp-go-sdk"
	acpv2sdk "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp2"
	"github.com/spf13/cobra"
	"github.com/tk103331/oni3/acp"
	"github.com/tk103331/oni3/config"
	"github.com/tk103331/oni3/logger"
)

var acpCmd = &cobra.Command{
	Use:   "acp",
	Short: "Run Oni3 as an Agent Client Protocol (ACP) agent over stdio",
	Long: `Run Oni3 as an Agent Client Protocol (ACP) agent.

ACP (https://agentclientprotocol.com) lets editors such as Zed drive Oni3
through a standardized JSON-RPC 2.0 protocol over stdio. The configured agent,
including its tools and MCP servers, is exposed to the client as ACP sessions.

Without --agent the built-in OniThree agent is served.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg := config.GetConfig()

		if cfg.Settings.Langfuse != nil {
			handler, flusher := langfuse.NewLangfuseHandler(cfg.Settings.Langfuse.SDKConfig())
			defer flusher()
			callbacks.AppendGlobalHandlers(handler)
		}

		agentName, _ := cmd.Flags().GetString("agent")
		agentOptionEnabled := agentName == ""

		if agentName == "" {
			// Without --agent, serve the built-in OniThree agent so `oni3 acp`
			// works as soon as a model is configured.
			name, err := ensureBuiltinAgent(cfg)
			if err != nil {
				return err
			}
			agentName = name
			// ask_user and todo_list work over ACP now: the service bridges
			// them to session/request_permission and agent plan updates.
		}

		if _, ok := cfg.Agents[agentName]; !ok {
			names := make([]string, 0, len(cfg.Agents))
			for name := range cfg.Agents {
				names = append(names, name)
			}
			return fmt.Errorf("Agent configuration does not exist: %s (configured agents: %s)",
				agentName, strings.Join(names, ", "))
		}

		// stdout/stderr of this process carries the JSON-RPC protocol and
		// diagnostics respectively; all application logging goes to a file.
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}

		return serveACP(ctx, agentName, agentOptionEnabled, cfg)
	},
}

// serveACP reads initialize once to route the connection to the v1 or v2
// protocol implementation. Both SDKs continue reading the same buffered
// stream, with the initialize line replayed to the selected connection.
func serveACP(ctx context.Context, agentName string, agentOptionEnabled bool, cfg *config.Config) error {
	reader := bufio.NewReader(os.Stdin)
	first, err := reader.ReadBytes('\n')
	if err != nil && len(first) == 0 {
		return err
	}
	var initialize struct {
		Method string `json:"method"`
		Params struct {
			ProtocolVersion int `json:"protocolVersion"`
		} `json:"params"`
	}
	if json.Unmarshal(first, &initialize) != nil || initialize.Method != "initialize" {
		return fmt.Errorf("first ACP message must be initialize")
	}
	input := io.MultiReader(bytes.NewReader(first), reader)
	logger.Debug("ACP", fmt.Sprintf("Serving ACP protocol v%d over stdio", initialize.Params.ProtocolVersion))
	if initialize.Params.ProtocolVersion >= 2 {
		transport := acpv2sdk.NewStdioTransport(input, os.Stdout)
		conn := acp2.NewAgentSideConnection(func(c *acp2.AgentSideConnection) acp2.Agent {
			svc := acp.NewV2Service(agentName, cfg, c.Client())
			svc.SetAgentOptionEnabled(agentOptionEnabled)
			return svc
		}, transport)
		return conn.Start(ctx)
	}
	svc := acp.NewService(agentName, cfg)
	svc.SetAgentOptionEnabled(agentOptionEnabled)
	conn := acpsdk.NewAgentSideConnection(svc, os.Stdout, input)
	svc.SetAgentConnection(conn)
	<-conn.Done()
	return nil
}

func init() {
	RootCmd.AddCommand(acpCmd)
	acpCmd.Flags().StringP("agent", "a", "", "Specify the Agent name to expose over ACP (default: the built-in OniThree agent)")
}
