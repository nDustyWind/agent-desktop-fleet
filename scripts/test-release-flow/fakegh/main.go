// Command gh is a fake GitHub CLI for scripts/test-release-flow.ps1. It implements, against a
// directory acting as the release store, exactly the `gh release` forms that
// .github/workflows/release.yml uses, and fails (exit 2, "fake gh: ...") on any command or flag
// it does not know, so a workflow change that uses something new cannot slip through unchecked.
//
// Environment: FAKE_GH_STORE (release store directory), FAKE_GH_REPO (the only owner/name
// accepted by --repo), FAKE_GH_ORIGIN (bare git repository that holds the tags, for
// --verify-tag), GH_TOKEN (required, like the real CLI).
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type release struct {
	Tag        string `json:"tag"`
	Title      string `json:"title"`
	Notes      string `json:"notes"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

type flagKind int

const (
	boolFlag flagKind = iota
	strFlag
	strListFlag
)

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "fake gh: "+format+"\n", a...)
	os.Exit(2)
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "gh: "+format+"\n", a...)
	os.Exit(1)
}

type parsed struct {
	pos   []string
	str   map[string]string
	list  map[string][]string
	bools map[string]bool
	isSet map[string]bool
}

func parse(args []string, spec map[string]flagKind) parsed {
	p := parsed{str: map[string]string{}, list: map[string][]string{}, bools: map[string]bool{}, isSet: map[string]bool{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				die("unsupported short flag %q", a)
			}
			p.pos = append(p.pos, a)
			continue
		}
		name, val, hasVal := strings.Cut(a[2:], "=")
		kind, ok := spec[name]
		if !ok {
			die("unsupported flag --%s (known: %s)", name, knownFlags(spec))
		}
		p.isSet[name] = true
		switch kind {
		case boolFlag:
			if !hasVal {
				p.bools[name] = true
			} else if val == "true" || val == "false" {
				p.bools[name] = val == "true"
			} else {
				die("--%s=%s is not a boolean", name, val)
			}
		case strFlag, strListFlag:
			if !hasVal {
				i++
				if i >= len(args) {
					fail("flag needs an argument: --%s", name)
				}
				val = args[i]
			}
			if kind == strFlag {
				p.str[name] = val
			} else {
				p.list[name] = append(p.list[name], val)
			}
		}
	}
	return p
}

func knownFlags(spec map[string]flagKind) string {
	var n []string
	for k := range spec {
		n = append(n, "--"+k)
	}
	sort.Strings(n)
	return strings.Join(n, " ")
}

var store string

func relDir(tag string) string { return filepath.Join(store, "releases", tag) }

func load(tag string) *release {
	b, err := os.ReadFile(filepath.Join(relDir(tag), "release.json"))
	if err != nil {
		return nil
	}
	var r release
	if json.Unmarshal(b, &r) != nil {
		die("corrupt store for %s", tag)
	}
	return &r
}

func save(r *release) {
	if err := os.MkdirAll(filepath.Join(relDir(r.Tag), "assets"), 0o755); err != nil {
		die("%v", err)
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	if err := os.WriteFile(filepath.Join(relDir(r.Tag), "release.json"), b, 0o644); err != nil {
		die("%v", err)
	}
}

func setLatest(tag string) {
	if err := os.WriteFile(filepath.Join(store, "latest.txt"), []byte(tag), 0o644); err != nil {
		die("%v", err)
	}
}

func repoCheck(p parsed) {
	repo, ok := p.str["repo"]
	if !ok {
		die("--repo is required here: the workflow must say which repository it means")
	}
	if want := os.Getenv("FAKE_GH_REPO"); repo != want {
		fail("HTTP 404: Not Found (repository %q, the fake store serves %q)", repo, want)
	}
}

func logCall(args []string) {
	f, err := os.OpenFile(filepath.Join(store, "gh-calls.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		die("%v", err)
	}
	defer f.Close()
	fmt.Fprintf(f, "%s\t%s\n", time.Now().UTC().Format(time.RFC3339), strings.Join(args, "\t"))
}

func main() {
	store = os.Getenv("FAKE_GH_STORE")
	if store == "" {
		die("FAKE_GH_STORE is not set")
	}
	args := os.Args[1:]
	logCall(args)
	if len(args) == 1 && args[0] == "--version" {
		fmt.Println("gh version 0.0.0-fake")
		return
	}
	if len(args) < 2 || args[0] != "release" {
		die("unsupported command %q (only `gh release create|download|upload|edit` is implemented)", strings.Join(args, " "))
	}
	if os.Getenv("GH_TOKEN") == "" && os.Getenv("GITHUB_TOKEN") == "" {
		fail("To use GitHub CLI in a GitHub Actions workflow, set the GH_TOKEN environment variable.")
	}
	switch args[1] {
	case "create":
		create(args[2:])
	case "download":
		download(args[2:])
	case "upload":
		upload(args[2:])
	case "edit":
		edit(args[2:])
	default:
		die("unsupported subcommand `gh release %s`", args[1])
	}
}

func tagExists(tag string) bool {
	origin := os.Getenv("FAKE_GH_ORIGIN")
	if origin == "" {
		die("FAKE_GH_ORIGIN is not set")
	}
	return exec.Command("git", "--git-dir", origin, "rev-parse", "-q", "--verify", "refs/tags/"+tag+"^{commit}").Run() == nil
}

func create(args []string) {
	p := parse(args, map[string]flagKind{
		"repo": strFlag, "title": strFlag, "notes-file": strFlag,
		"draft": boolFlag, "prerelease": boolFlag, "latest": boolFlag, "verify-tag": boolFlag,
	})
	repoCheck(p)
	if len(p.pos) < 1 {
		fail("accepts at least 1 arg(s), received 0")
	}
	tag, files := p.pos[0], p.pos[1:]
	if !p.bools["verify-tag"] {
		die("`release create` without --verify-tag could create the tag %s from the default branch; the workflow must pass --verify-tag", tag)
	}
	if !tagExists(tag) {
		fail("tag %s doesn't exist in the repository, and --verify-tag is set", tag)
	}
	if p.str["title"] == "" {
		die("--title is required: the workflow always sets one")
	}
	nf, ok := p.str["notes-file"]
	if !ok {
		die("--notes-file is required: the workflow always sets one")
	}
	notes, err := os.ReadFile(nf)
	if err != nil {
		fail("open %s: no such file or directory", nf)
	}
	if load(tag) != nil {
		fail("HTTP 422: Validation Failed (release for tag %s already exists)", tag)
	}
	if p.bools["prerelease"] && p.isSet["latest"] && p.bools["latest"] {
		fail("a prerelease cannot be the latest release")
	}
	seen := map[string]bool{}
	for _, f := range files {
		if strings.Contains(f, "#") {
			die("asset labels (file#label) are not implemented: %q", f)
		}
		if st, err := os.Stat(f); err != nil || st.IsDir() {
			fail("open %s: no such file or directory (an unmatched glob is passed through literally)", f)
		}
		if seen[filepath.Base(f)] {
			fail("HTTP 422: duplicate asset name %s", filepath.Base(f))
		}
		seen[filepath.Base(f)] = true
	}
	r := &release{Tag: tag, Title: p.str["title"], Notes: string(notes), Draft: p.bools["draft"], Prerelease: p.bools["prerelease"]}
	save(r)
	for _, f := range files {
		copyFile(f, filepath.Join(relDir(tag), "assets", filepath.Base(f)))
	}
	// Creating a public release makes it latest unless it is a prerelease or --latest=false.
	if !r.Draft {
		maybeLatest(r, p.isSet["latest"], p.bools["latest"])
	}
	fmt.Printf("https://github.com/%s/releases/tag/%s\n", os.Getenv("FAKE_GH_REPO"), tag)
}

func maybeLatest(r *release, explicit, want bool) {
	if r.Prerelease || (explicit && !want) {
		return
	}
	setLatest(r.Tag)
}

func edit(args []string) {
	p := parse(args, map[string]flagKind{"repo": strFlag, "draft": boolFlag, "latest": boolFlag})
	repoCheck(p)
	if len(p.pos) != 1 {
		fail("accepts 1 arg(s), received %d", len(p.pos))
	}
	r := load(p.pos[0])
	if r == nil {
		fail("HTTP 404: release not found (%s)", p.pos[0])
	}
	if p.isSet["latest"] && p.bools["latest"] && r.Prerelease {
		fail("HTTP 422: a prerelease cannot be the latest release")
	}
	wasDraft := r.Draft
	if p.isSet["draft"] {
		r.Draft = p.bools["draft"]
	}
	save(r)
	if wasDraft && !r.Draft {
		maybeLatest(r, p.isSet["latest"], p.bools["latest"])
	} else if !r.Draft && p.isSet["latest"] && p.bools["latest"] {
		setLatest(r.Tag)
	}
}

func upload(args []string) {
	p := parse(args, map[string]flagKind{"repo": strFlag, "clobber": boolFlag})
	repoCheck(p)
	if len(p.pos) < 2 {
		fail("accepts at least 2 arg(s), received %d", len(p.pos))
	}
	r := load(p.pos[0])
	if r == nil {
		fail("HTTP 404: release not found (%s)", p.pos[0])
	}
	files := p.pos[1:]
	for _, f := range files {
		if strings.Contains(f, "#") {
			die("asset labels (file#label) are not implemented: %q", f)
		}
		if st, err := os.Stat(f); err != nil || st.IsDir() {
			fail("open %s: no such file or directory", f)
		}
		dst := filepath.Join(relDir(r.Tag), "assets", filepath.Base(f))
		if _, err := os.Stat(dst); err == nil && !p.bools["clobber"] {
			fail("HTTP 422: a release asset named %s already exists (use --clobber to replace it)", filepath.Base(f))
		}
	}
	for _, f := range files {
		dst := filepath.Join(relDir(r.Tag), "assets", filepath.Base(f))
		os.Remove(dst)
		copyFile(f, dst)
	}
}

func download(args []string) {
	p := parse(args, map[string]flagKind{"repo": strFlag, "pattern": strListFlag, "dir": strFlag, "clobber": boolFlag})
	repoCheck(p)
	if len(p.pos) != 1 {
		die("`release download` is only implemented with a tag argument")
	}
	if len(p.list["pattern"]) == 0 {
		die("`release download` without --pattern is not implemented (the workflow always passes one)")
	}
	r := load(p.pos[0])
	if r == nil {
		fail("HTTP 404: release not found (%s)", p.pos[0])
	}
	ents, _ := os.ReadDir(filepath.Join(relDir(r.Tag), "assets"))
	var matched []string
	for _, e := range ents {
		for _, pat := range p.list["pattern"] {
			ok, err := path.Match(pat, e.Name())
			if err != nil {
				fail("bad pattern %q", pat)
			}
			if ok {
				matched = append(matched, e.Name())
				break
			}
		}
	}
	if len(matched) == 0 {
		fail("no assets match the file pattern")
	}
	dir := p.str["dir"]
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fail("%v", err)
	}
	for _, n := range matched {
		dst := filepath.Join(dir, n)
		if _, err := os.Stat(dst); err == nil && !p.bools["clobber"] {
			fail("%s already exists (use `--clobber` to overwrite file)", dst)
		}
	}
	for _, n := range matched {
		copyFile(filepath.Join(relDir(r.Tag), "assets", n), filepath.Join(dir, n))
	}
}

func copyFile(src, dst string) {
	in, err := os.Open(src)
	if err != nil {
		die("%v", err)
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		die("%v", err)
	}
	if _, err := io.Copy(out, in); err != nil {
		die("%v", err)
	}
	if err := out.Close(); err != nil {
		die("%v", err)
	}
}
