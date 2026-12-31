package cli

import (
	"fmt"
	"io"
	"text/tabwriter"

	v1 "NYCU-SDC/caravanserai/api/v1"

	"github.com/spf13/cobra"
)

func newProjectGroupCmd(action string) *cobra.Command {
	cmd := &cobra.Command{
		Use: "projectgroup <name>", Aliases: []string{"projectgroups"},
		Short: action + " ProjectGroup policy", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			server, _ := cmd.Root().PersistentFlags().GetString("server")
			format, _ := cmd.Root().PersistentFlags().GetString("output")
			client := NewClient(server)
			ctx := cmd.Context()
			printer := &Printer{Format: format, Out: cmd.OutOrStdout()}
			if action == "delete" {
				if err := client.DeleteProjectGroup(ctx, args[0]); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "projectgroup %q deleted\n", args[0])
				return nil
			}
			if len(args) == 0 {
				list, err := client.GetProjectGroups(ctx)
				if err != nil {
					return err
				}
				return printer.PrintProjectGroupList(list)
			}
			group, err := client.GetProjectGroup(ctx, args[0])
			if err != nil {
				return err
			}
			if action == "get" {
				return printer.PrintProjectGroup(group)
			}
			projects, err := client.GetProjects(ctx, "")
			if err != nil {
				return fmt.Errorf("count projectgroup references: %w", err)
			}
			count := 0
			for _, project := range projects.Items {
				if project.Spec.GroupRef == group.Name {
					count++
				}
			}
			describeProjectGroup(cmd.OutOrStdout(), &group, count)
			return nil
		},
	}
	if action == "get" {
		cmd.Use = "projectgroup [name]"
		cmd.Args = cobra.MaximumNArgs(1)
	}
	return cmd
}

func describeProjectGroup(w io.Writer, group *v1.ProjectGroup, references int) {
	printField(w, "Name", group.Name)
	printField(w, "UID", group.UID)
	printField(w, "Namespace", group.Namespace)
	printField(w, "Kind", group.Kind)
	printField(w, "Resource Version", fmt.Sprint(group.ResourceVersion))
	printField(w, "Created", formatTimestamp(group.CreatedAt))
	printField(w, "Updated", formatTimestamp(group.UpdatedAt))
	printMapField(w, "Labels", group.Labels)
	printMapField(w, "Annotations", group.Annotations)
	printField(w, "Base Domain", group.Spec.BaseDomain)
	printField(w, "Default Ingress Scope", stringOrNone(string(group.Spec.Defaults.IngressScope)))
	printMapField(w, "TTL by Environment", group.Spec.Lifecycle.TTLByEnvironment)
	printField(w, "Referencing Projects", fmt.Sprint(references))
}

func (p *Printer) PrintProjectGroup(group v1.ProjectGroup) error {
	if p.Format == "json" {
		return printJSON(p.Out, group)
	}
	if p.Format == "yaml" {
		return printYAML(p.Out, group)
	}
	return p.printProjectGroupTable([]v1.ProjectGroup{group})
}

func (p *Printer) PrintProjectGroupList(list v1.ProjectGroupList) error {
	if p.Format == "json" {
		return printJSON(p.Out, list)
	}
	if p.Format == "yaml" {
		return printYAML(p.Out, list)
	}
	return p.printProjectGroupTable(list.Items)
}

func (p *Printer) printProjectGroupTable(groups []v1.ProjectGroup) error {
	w := tabwriter.NewWriter(p.Out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tBASE DOMAIN\tAGE")
	for _, group := range groups {
		fmt.Fprintf(w, "%s\t%s\t%s\n", group.Name, group.Spec.BaseDomain, humanAge(group.CreatedAt))
	}
	return w.Flush()
}
