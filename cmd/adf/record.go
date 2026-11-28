package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

var errRecordingNeedsDaemon = errors.New("recording runs in the adf daemon; unset ADF_DAEMON=off to record")

// localRecordings reads recordings from disk when the fleet runs in this process. Only the
// daemon records, since a recording outlives one adf command.
type localRecordings struct{ rec *recording.Recorder }

func (l localRecordings) StartRecording(context.Context, string, recording.StartOptions) (recording.Recording, error) {
	return recording.Recording{}, errRecordingNeedsDaemon
}

func (l localRecordings) StopRecording(context.Context, string) (recording.Recording, error) {
	return recording.Recording{}, errRecordingNeedsDaemon
}

func (l localRecordings) Recordings(context.Context) ([]recording.Recording, error) {
	return l.rec.List()
}

func (l localRecordings) Recording(_ context.Context, id string) (recording.Recording, []recording.Step, error) {
	return l.rec.Get(id)
}

func (l localRecordings) RecordingFrame(_ context.Context, id, frame string) ([]byte, error) {
	return l.rec.Frame(id, frame)
}

func (l localRecordings) DeleteRecording(_ context.Context, id string) error { return l.rec.Delete(id) }

func (l localRecordings) ExportRecording(_ context.Context, id string, w io.Writer) error {
	return l.rec.Export(id, w)
}

func (a *app) recordings() (service.Recordings, error) {
	if err := a.setup(); err != nil {
		return nil, err
	}
	if a.client != nil {
		return a.client, nil
	}
	dir, err := activity.Dir()
	if err != nil {
		return nil, err
	}
	return localRecordings{rec: &recording.Recorder{Dir: filepath.Join(dir, "recordings")}}, nil
}

func recordCommand(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:   "record",
		Short: "Record trajectories: every action on a desktop with the screen before and after it",
		Long: "While a desktop is recorded, every action on it is kept: clicks, typing, keys, scrolls,\n" +
			"screenshots, commands and browser actions, by agents, SDKs or a person in the console,\n" +
			"each with a frame of the screen before and after it. Export a recording as a zip to\n" +
			"replay it, review it or train on it.\n\n" +
			"  adf record start w1 --note \"book a flight\"\n" +
			"  adf record stop w1\n" +
			"  adf record export w1-20261128-101500",
	}
	var note string
	var redact bool
	start := &cobra.Command{
		Use:   "start DESKTOP...",
		Short: "Start recording desktops",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rs, err := a.recordings()
			if err != nil {
				return err
			}
			for _, d := range args {
				rec, err := rs.StartRecording(cmd.Context(), d, recording.StartOptions{Note: note, RedactText: redact})
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "recording %s as %s\n", d, rec.ID)
			}
			return nil
		},
	}
	start.Flags().StringVar(&note, "note", "", "what is being recorded, such as the task")
	start.Flags().BoolVar(&redact, "redact-text", false, "keep typed text out of the recording (its length is kept)")
	stop := &cobra.Command{
		Use:   "stop DESKTOP...",
		Short: "Stop recording desktops",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rs, err := a.recordings()
			if err != nil {
				return err
			}
			for _, d := range args {
				rec, err := rs.StopRecording(cmd.Context(), d)
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "stopped %s: %d steps, %d frames, %s\n", rec.ID, rec.Steps, rec.Frames, sizeText(rec.Bytes))
			}
			return nil
		},
	}
	var jsonOut bool
	ls := &cobra.Command{
		Use:   "ls",
		Short: "List recordings, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rs, err := a.recordings()
			if err != nil {
				return err
			}
			list, err := rs.Recordings(cmd.Context())
			if err != nil {
				return err
			}
			if jsonOut {
				return writeJSONOut(cmd, list)
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tDESKTOP\tSTATE\tSTEPS\tSIZE\tSTARTED\tNOTE")
			for _, r := range list {
				state := "stopped"
				switch {
				case r.Active:
					state = "recording"
				case r.Interrupted:
					state = "interrupted"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n", r.ID, r.Desktop, state, r.Steps, sizeText(r.Bytes),
					r.Started.Local().Format("2006-01-02 15:04"), r.Note)
			}
			return w.Flush()
		},
	}
	ls.Flags().BoolVar(&jsonOut, "json", false, "print JSON")
	var showJSON bool
	show := &cobra.Command{
		Use:   "show ID",
		Short: "Print a recording's steps",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rs, err := a.recordings()
			if err != nil {
				return err
			}
			rec, steps, err := rs.Recording(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if showJSON {
				return writeJSONOut(cmd, map[string]any{"recording": rec, "steps": steps})
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "N\tTIME\tSOURCE\tACTION\tPARAMS\tRESULT")
			for _, s := range steps {
				res := "ok"
				if !s.OK {
					res = "error: " + s.Error
				}
				params := string(s.Params)
				if len(params) > 60 {
					params = params[:57] + "..."
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s (%d ms)\n", s.N, s.Time.Local().Format("15:04:05.000"), s.Source,
					strings.TrimPrefix(s.Kind+" "+s.Action, "computer "), params, res, s.DurationMS)
			}
			return w.Flush()
		},
	}
	show.Flags().BoolVar(&showJSON, "json", false, "print JSON, with frame paths")
	var out string
	export := &cobra.Command{
		Use:   "export ID",
		Short: "Save a recording as a zip (steps.jsonl, recording.json and frames/)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rs, err := a.recordings()
			if err != nil {
				return err
			}
			path := out
			if path == "" {
				path = args[0] + ".zip"
			}
			f, err := os.Create(path)
			if err != nil {
				return err
			}
			if err := rs.ExportRecording(cmd.Context(), args[0], f); err != nil {
				f.Close()
				_ = os.Remove(path)
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "saved %s\n", path)
			return nil
		},
	}
	export.Flags().StringVarP(&out, "output", "o", "", "zip file to write (default ID.zip)")
	rm := &cobra.Command{
		Use:   "rm ID...",
		Short: "Delete recordings",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			rs, err := a.recordings()
			if err != nil {
				return err
			}
			for _, id := range args {
				if err := rs.DeleteRecording(cmd.Context(), id); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "deleted %s\n", id)
			}
			return nil
		},
	}
	root.AddCommand(start, stop, ls, show, export, rm)
	return root
}

func sizeText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
