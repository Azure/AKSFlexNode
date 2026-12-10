package daemon

import (
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/AKSFlexNode/pkg/cmd/version"
	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/daemon"
	"github.com/Azure/AKSFlexNode/pkg/internal/agentdeployment"
	"github.com/Azure/AKSFlexNode/pkg/logger"
	agentdaemon "github.com/Azure/unbounded/pkg/agent/daemon"
)

// NewCommands returns all daemon runtime and internal lifecycle commands.
func NewCommands() []*cobra.Command {
	return []*cobra.Command{
		newCommand(),
		newHostAgentUpgradeCommand(),
		newAgentUpgradeRecoveryCommand(),
	}
}

func newCommand() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:     "daemon",
		Aliases: []string{"agent"},
		Short:   "Run the AKS Flex Node daemon",
		Long: "Run the long-lived AKS Flex Node daemon with automatic status tracking " +
			"and self-recovery. This command is intended to be launched by systemd after bootstrap.",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.LoadConfig(configPath)
			if err != nil {
				return fmt.Errorf("failed to load config from %s: %w", configPath, err)
			}
			if err := daemon.ValidateAgentDeployment(cfg.Bootstrap.Isolation, agentdeployment.Containerized()); err != nil {
				return err
			}
			logger := logger.CreateLogger(cfg.Agent.LogLevel, cfg.Agent.LogDir)

			return daemon.Run(cmd.Context(), cfg, logger, agentdaemon.NodeFactsOptions{
				AgentVersion:   "aks-flex-node/" + version.Version,
				ReportInterval: time.Minute,
			})
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "Path to configuration JSON file (required)")
	_ = cmd.MarkFlagRequired("config")
	return cmd
}
