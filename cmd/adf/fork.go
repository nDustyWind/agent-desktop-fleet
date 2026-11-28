package main

import (
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

func forkCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "fork SOURCE NAME...",
		Short: "Copy a running desktop into new running desktops: windows, tabs, logins and files",
		Long: "Each copy starts in about a second with the source's memory and disk as they are now, then\n" +
			"goes its own way. The source keeps running. Desktops with strict egress cannot be forked.\n\n" +
			"  adf fork a b c       # b and c start as copies of a",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.setup(); err != nil {
				return err
			}
			start := time.Now()
			ds, err := a.fleet.Fork(a.progress(cmd.Context(), cmd.ErrOrStderr()), args[0], args[1:]...)
			for _, d := range ds {
				fmt.Fprintf(cmd.OutOrStdout(), "forked %s into %s\n", args[0], d.Name)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "done in %s\n", time.Since(start).Round(10*time.Millisecond))
			return nil
		},
	}
}

func profileCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:   "profile",
		Short: "Save a desktop as a profile and start new desktops from it (log in once, branch many)",
		Long: "A profile is a desktop saved as it is: its files, browser logins and open windows. Desktops\n" +
			"created from it start exactly that way, in about a second.\n\n" +
			"  adf create login && adf console      # log in to the sites you need in the console\n" +
			"  adf profile save login shop          # the login desktop keeps running\n" +
			"  adf create w1 w2 w3 --profile shop",
	}
	save := &cobra.Command{
		Use:   "save DESKTOP PROFILE",
		Short: "Save a running desktop as a profile",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.setup(); err != nil {
				return err
			}
			p, err := a.fleet.SaveProfile(a.progress(cmd.Context(), cmd.ErrOrStderr()), args[0], args[1])
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "saved %s as profile %s; 'adf create NAME --profile %s' starts from it\n", args[0], p.Name, p.Name)
			return nil
		},
	}
	ls := &cobra.Command{
		Use:   "ls",
		Short: "List profiles",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := a.setup(); err != nil {
				return err
			}
			ps, err := a.fleet.Profiles(cmd.Context())
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tFROM\tSAVED\tDESKTOPS")
			for _, p := range ps {
				saved := "-"
				if !p.Saved.IsZero() {
					saved = p.Saved.Local().Format("2006-01-02 15:04")
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\n", p.Name, p.From, saved, p.Desktops)
			}
			return w.Flush()
		},
	}
	rm := &cobra.Command{
		Use:   "rm PROFILE...",
		Short: "Delete profiles; desktops created from them keep working",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := a.setup(); err != nil {
				return err
			}
			for _, n := range args {
				if err := a.fleet.DeleteProfile(cmd.Context(), n); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "deleted profile %s\n", n)
			}
			return nil
		},
	}
	root.AddCommand(save, ls, rm)
	return root
}
