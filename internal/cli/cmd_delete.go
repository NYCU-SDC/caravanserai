package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
)

// NewDeleteCmd returns the "delete" subcommand tree.
//
// Usage:
//
//	caractl delete node <name>
//	caractl delete project <name>
func NewDeleteCmd() *cobra.Command {
	deleteCmd := &cobra.Command{
		Use:   "delete <resource> <name>",
		Short: "Delete a resource by name",
	}

	deleteCmd.AddCommand(newDeleteNodeCmd())
	deleteCmd.AddCommand(newDeleteProjectCmd())
	deleteCmd.AddCommand(newDeleteSecretCmd())
	deleteCmd.AddCommand(newProjectGroupCmd("delete"))
	return deleteCmd
}

func newDeleteSecretCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "secret <name>",
		Short:   "Delete a secret",
		Aliases: []string{"secrets"},
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			serverURL, _ := cmd.Root().PersistentFlags().GetString("server")
			name := args[0]

			client := NewClient(serverURL)
			ctx := context.Background()

			if err := client.DeleteSecret(ctx, name); err != nil {
				return fmt.Errorf("delete secret %q: %w", name, err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "secret %q deleted\n", name)
			return nil
		},
	}
}

func newDeleteNodeCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "node <name>",
		Short:   "Delete a node",
		Aliases: []string{"nodes"},
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			serverURL, _ := cmd.Root().PersistentFlags().GetString("server")
			name := args[0]

			client := NewClient(serverURL)
			ctx := context.Background()

			if err := client.DeleteNode(ctx, name); err != nil {
				return fmt.Errorf("delete node %q: %w", name, err)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "node %q deleted\n", name)
			return nil
		},
	}
}

func newDeleteProjectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "project <name>",
		Short:   "Delete a project",
		Aliases: []string{"projects"},
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			serverURL, _ := cmd.Root().PersistentFlags().GetString("server")
			force, _ := cmd.Flags().GetBool("force")
			name := args[0]

			client := NewClient(serverURL)
			ctx := context.Background()

			deleted, err := client.DeleteProject(ctx, name, force)
			if err != nil {
				return fmt.Errorf("delete project %q: %w", name, err)
			}

			if deleted {
				fmt.Fprintf(cmd.OutOrStdout(), "project %q deleted\n", name)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "project %q is being deleted\n", name)
			}
			return nil
		},
	}

	cmd.Flags().Bool("force", false, "Immediately hard-delete the project, bypassing graceful termination. Docker resources on the node may be orphaned.")

	return cmd
}
