package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/spf13/cobra"
)

var workerCmd = &cobra.Command{
	Use: "worker", Short: "Manage parallel workers on direct child items",
}

func init() {
	start := &cobra.Command{
		Use: "start <child-id>", Short: "Queue one child worker turn with an assignment from stdin",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			parent := strings.TrimSpace(os.Getenv("OSTRAKA_AGENT_ITEM_ID"))
			if parent == "" {
				return fmt.Errorf("worker start requires a parent dispatch")
			}
			assignment, err := contentFromStdin(cmd)
			if err != nil {
				return err
			}
			mode, err := cmd.Flags().GetString("mode")
			if err != nil {
				return err
			}
			child, err := mustStore().StartWorker(parent, args[0], assignment, models.AgentMode(mode))
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), child.ID)
			return nil
		},
	}
	start.Flags().String("mode", "chat", "worker execution mode (chat or code)")
	workerCmd.AddCommand(start, &cobra.Command{
		Use: "stop <child-id>", Short: "Stop a queued or running child worker request",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return mustStore().StopWorker(strings.TrimSpace(os.Getenv("OSTRAKA_AGENT_ITEM_ID")), args[0])
		},
	})
	rootCmd.AddCommand(workerCmd)
}
