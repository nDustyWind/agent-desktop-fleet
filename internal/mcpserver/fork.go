package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

type createIn struct {
	Name    string `json:"name" jsonschema:"desktop name: 1 to 40 lowercase letters, digits or dashes"`
	Profile string `json:"profile,omitempty" jsonschema:"start from this saved profile (its files, logins and open windows) instead of a fresh desktop; see list_profiles"`
}

type forkIn struct {
	Desktop string   `json:"desktop" jsonschema:"the running desktop to copy"`
	Names   []string `json:"names" jsonschema:"names for the new desktops, one per copy"`
}

type saveProfileIn struct {
	Desktop string `json:"desktop" jsonschema:"the desktop to save, for example after the user logged in to a site in it"`
	Profile string `json:"profile" jsonschema:"name for the profile: lowercase letters, digits or dashes"`
}

type profileIn struct {
	Profile string `json:"profile" jsonschema:"name of the profile"`
}

func (t *tools) addForks(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "fork_desktop",
		Description: "Copy a running desktop into new running desktops, about a second each: open windows, browser tabs, " +
			"logins and files as they are now. Use it to try several paths from one point (each copy goes its own way) " +
			"or to spread work that needs the same setup. The source keeps running. Desktops with strict egress cannot be forked.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, recorded(t, "fork_desktop", func(in forkIn) string { return in.Desktop }, func(in forkIn) string { return strings.Join(in.Names, ",") }, t.forkDesktop))
	mcp.AddTool(s, &mcp.Tool{
		Name: "save_profile",
		Description: "Save a running desktop as a profile, so new desktops (create_desktop with profile) start exactly " +
			"as it is now: logged in, with its files and open windows. Typical use: the user logs in once in the console, " +
			"you save the profile, then create many desktops from it. The desktop keeps running.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), OpenWorldHint: ptr(false)},
	}, recorded(t, "save_profile", func(in saveProfileIn) string { return in.Desktop }, func(in saveProfileIn) string { return in.Profile }, t.saveProfile))
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_profiles",
		Description: "List saved profiles: the desktop each came from, when it was saved, and how many desktops use it.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, t.listProfiles)
	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_profile",
		Description: "Delete a saved profile. Desktops created from it keep working.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), IdempotentHint: false, OpenWorldHint: ptr(false)},
	}, t.deleteProfile)
}

func (t *tools) forkDesktop(ctx context.Context, req *mcp.CallToolRequest, in forkIn) (*mcp.CallToolResult, any, error) {
	ctx, stop := withProgress(ctx, req)
	defer stop()
	ds, err := t.fleet.Fork(ctx, in.Desktop, in.Names...)
	if err != nil {
		if len(ds) > 0 {
			return nil, nil, fmt.Errorf("created %s, then: %w", desktopNames(ds), err)
		}
		return nil, nil, explain(in.Desktop, err)
	}
	return textResult(fmt.Sprintf("forked %q into %s; each copy is a desktop of its own now", in.Desktop, desktopNames(ds))), nil, nil
}

func desktopNames(ds []fleet.Desktop) string {
	var out []string
	for _, d := range ds {
		out = append(out, fmt.Sprintf("%q", d.Name))
	}
	return strings.Join(out, ", ")
}

func (t *tools) saveProfile(ctx context.Context, req *mcp.CallToolRequest, in saveProfileIn) (*mcp.CallToolResult, any, error) {
	ctx, stop := withProgress(ctx, req)
	defer stop()
	p, err := t.fleet.SaveProfile(ctx, in.Desktop, in.Profile)
	if err != nil {
		return nil, nil, explain(in.Desktop, err)
	}
	return textResult(fmt.Sprintf("saved %q as profile %q; create desktops from it with create_desktop and profile %q",
		in.Desktop, p.Name, p.Name)), nil, nil
}

func (t *tools) listProfiles(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
	ps, err := t.fleet.Profiles(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(ps) == 0 {
		return textResult("no profiles yet; save one with save_profile"), nil, nil
	}
	lines := make([]string, 0, len(ps))
	for _, p := range ps {
		l := fmt.Sprintf("%s: from desktop %q, %d desktops", p.Name, p.From, p.Desktops)
		if !p.Saved.IsZero() {
			l += ", saved " + p.Saved.Local().Format("2006-01-02 15:04")
		}
		lines = append(lines, l)
	}
	return textResult(lines...), nil, nil
}

func (t *tools) deleteProfile(ctx context.Context, _ *mcp.CallToolRequest, in profileIn) (*mcp.CallToolResult, any, error) {
	if err := t.fleet.DeleteProfile(ctx, in.Profile); err != nil {
		return nil, nil, err
	}
	return textResult(fmt.Sprintf("deleted profile %q", in.Profile)), nil, nil
}
