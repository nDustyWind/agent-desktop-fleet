package fleet

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// Forking and profiles.
//
// A desktop runs as a branch source (Manager.Forkable), so smolvm can branch it into
// copy-on-write children that start with its memory, open windows and files.
//
// Where the runtime keeps a source running after a branch (macOS, Linux), a fork is one
// branch. Windows cannot: the source stays frozen as the children's base. So there a fork
// branches twice from the frozen desktop, the fork and a continuation that takes over the
// desktop's name, and the frozen machine becomes a hidden base (RoleBase). A profile is the
// same freeze on every host, with the frozen machine kept as RoleProfile for new desktops
// to branch from. Bases nobody branches from any more are deleted (collectBases).

// More labels on fork bases and profiles.
const (
	// LabelSaved is when a profile was saved, in Unix seconds.
	LabelSaved = "adf.saved"
)

// Errors for forks and profiles.
var (
	ErrNotForkable     = errors.New("desktop cannot be forked")
	ErrProfileNotFound = errors.New("no profile named")
	ErrProfileExists   = errors.New("profile already exists")
)

// Profile is a saved desktop state that new desktops can start from.
type Profile struct {
	Name    string    `json:"name"`
	Machine string    `json:"machine"`
	From    string    `json:"from"`  // the desktop it was saved from
	Saved   time.Time `json:"saved"` // zero when unknown
	// Desktops counts the machines branched from it that still exist.
	Desktops int `json:"desktops"`
}

func isFrozen(mc *smolvm.Machine) bool { return mc.State == "paused" || mc.State == "frozen" }

// desktopName is the user-facing name of a desktop machine.
func desktopName(mc smolvm.Machine) string {
	if n := mc.Labels[LabelName]; n != "" {
		return n
	}
	return strings.TrimPrefix(mc.Name, DesktopPrefix)
}

// startBranchable reports whether a stopped desktop should boot as a branch source.
func startBranchable(mc *smolvm.Machine) bool {
	return mc.Labels[LabelForkable] == "1" && mc.Labels[LabelAllowList] != "1"
}

func (m *Manager) desktopLabels(name string) map[string]string {
	forkable := "0"
	if m.Forkable {
		forkable = "1"
	}
	return map[string]string{LabelRole: RoleDesktop, LabelName: name, LabelForkable: forkable}
}

// findDesktop returns the machine of the desktop called name, or nil. A frozen machine that
// still carries the name (a fork that stopped half way) counts only when nothing else does.
func (m *Manager) findDesktop(ctx context.Context, name string) (*smolvm.Machine, error) {
	ms, err := m.machines(ctx)
	if err != nil {
		return nil, err
	}
	var found *smolvm.Machine
	for i := range ms {
		if !isDesktop(ms[i]) || desktopName(ms[i]) != name {
			continue
		}
		if found == nil || (isFrozen(found) && !isFrozen(&ms[i])) {
			found = &ms[i]
		}
	}
	return found, nil
}

// Machine returns the runtime machine of the desktop called name.
func (m *Manager) Machine(ctx context.Context, name string) (string, error) {
	mc, err := m.mustFind(ctx, name)
	if err != nil {
		return "", err
	}
	return mc.Name, nil
}

// DesktopName returns the desktop name of a runtime machine, or "" when it is not a desktop.
func (m *Manager) DesktopName(ctx context.Context, machine string) string {
	mc, err := m.find(ctx, machine)
	if err != nil || mc == nil {
		if strings.HasPrefix(machine, DesktopPrefix) {
			return strings.TrimPrefix(machine, DesktopPrefix) // best effort while the list fails
		}
		return ""
	}
	if !isDesktop(*mc) {
		return ""
	}
	return desktopName(*mc)
}

// freeMachineName returns a machine name for a new desktop called name: DesktopPrefix+name,
// or with "-N" appended (from 2) while another machine has that one. Desktops are found by
// their LabelName, so these never need to be parsed back, and smolvm refuses "--" in names.
func (m *Manager) freeMachineName(ctx context.Context, name string) (string, error) {
	ms, err := m.machines(ctx)
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, mc := range ms {
		taken[mc.Name] = true
	}
	base := DesktopPrefix + name
	if !taken[base] {
		return base, nil
	}
	for i := 1; ; i++ {
		if n := base + "-" + strconv.Itoa(i+1); !taken[n] {
			return n, nil
		}
	}
}

// forkSource returns the running, forkable machine of a desktop, waking it if needed.
func (m *Manager) forkSource(ctx context.Context, name string) (*smolvm.Machine, error) {
	mc, err := m.mustFind(ctx, name)
	if err != nil {
		return nil, err
	}
	if mc.State != "running" {
		if err := m.Start(ctx, name); err != nil {
			return nil, err
		}
		m.invalidate()
		if mc, err = m.mustFind(ctx, name); err != nil {
			return nil, err
		}
	}
	switch {
	case mc.Labels[LabelAllowList] == "1":
		return nil, fmt.Errorf("%w: %q has been in strict egress mode, and smolvm cannot branch a machine that has had an allow list, even after strict mode is turned off; fork desktops before turning strict mode on, or create a new desktop", ErrNotForkable, name)
	case !mc.Branchable && mc.Labels[LabelForkable] != "1":
		return nil, fmt.Errorf("%w: %q was created before adf could fork desktops (or with ADF_FORKABLE=0); create a new desktop to fork", ErrNotForkable, name)
	case !mc.Branchable:
		return nil, fmt.Errorf("%w: %q is not running as a branch source; stop and start it, then try again", ErrNotForkable, name)
	}
	return mc, nil
}

// Fork creates running desktops that are copies of a running desktop: its memory, open
// windows and files at this moment. The source keeps running (on Windows, as a new machine
// under the same name).
func (m *Manager) Fork(ctx context.Context, from string, names ...string) ([]Desktop, error) {
	if len(names) == 0 {
		return nil, errors.New("fork: name at least one new desktop")
	}
	seen := map[string]bool{}
	for _, n := range names {
		if err := ValidateName(n); err != nil {
			return nil, err
		}
		if n == from || seen[n] {
			return nil, fmt.Errorf("%w: %q", ErrExists, n)
		}
		seen[n] = true
		if d, err := m.findDesktop(ctx, n); err != nil {
			return nil, err
		} else if d != nil {
			return nil, fmt.Errorf("%w: %q", ErrExists, n)
		}
	}
	m.forkMu.Lock()
	defer m.forkMu.Unlock()
	src, err := m.forkSource(ctx, from)
	if err != nil {
		return nil, err
	}
	var releases []func()
	defer func() {
		for _, r := range releases {
			r()
		}
	}()
	for range names {
		r, err := m.reserve(ctx)
		if err != nil {
			return nil, err
		}
		releases = append(releases, r)
	}
	if m.FreezeSource {
		m.logf(ctx, "freezing %q as the fork base and continuing it", from)
		if _, err := m.continueDesktop(ctx, src, from, map[string]string{LabelRole: RoleBase}); err != nil {
			return nil, err
		}
	}
	var out []Desktop
	for _, n := range names {
		d, err := m.branchDesktop(ctx, src.Name, n, m.FreezeSource)
		if err != nil {
			return out, fmt.Errorf("fork %q into %q: %w", from, n, err)
		}
		out = append(out, d)
		if m.Forked != nil {
			m.Forked(from, n)
		}
	}
	return out, nil
}

// branchDesktop branches a new desktop called name from a machine.
func (m *Manager) branchDesktop(ctx context.Context, from, name string, freeze bool) (Desktop, error) {
	ports, portLabels, err := m.agentPortOpts(ctx)
	if err != nil {
		return Desktop{}, err
	}
	machine, err := m.freeMachineName(ctx, name)
	if err != nil {
		return Desktop{}, err
	}
	// Held shared like Create's branch, so a template restart never overlaps a fork.
	_, err = m.branchShared(ctx, smolvm.BranchOpts{From: from, Name: machine, Labels: merge(m.desktopLabels(name), portLabels),
		FreezeSource: freeze, Ports: ports, Branchable: m.Forkable})
	m.changed(from)
	m.changed(machine)
	if err != nil {
		return Desktop{}, err
	}
	m.warmAgent(machine)
	return Desktop{Name: name, Machine: machine, State: "running", Forkable: m.Forkable}, nil
}

// continueDesktop freezes src (if it runs), branches the desktop called name on from it as
// a new machine, and relabels src with base, which must change its role.
func (m *Manager) continueDesktop(ctx context.Context, src *smolvm.Machine, name string, base map[string]string) (Desktop, error) {
	if base == nil {
		base = map[string]string{LabelRole: RoleBase}
	}
	d, err := m.branchDesktop(ctx, src.Name, name, true)
	if err != nil {
		return Desktop{}, fmt.Errorf("continue %q after freezing it: %w (run 'adf start %s' to try again)", name, err, name)
	}
	if err := m.RT.Label(ctx, src.Name, base, nil); err != nil {
		m.logf(ctx, "could not relabel %s as a base: %v", src.Name, err)
	}
	m.changed(src.Name)
	return d, nil
}

// SaveProfile saves a running desktop as a profile: new desktops created from it start with
// its files, logins and open windows as they are now. The desktop keeps running, as a new
// machine under the same name.
func (m *Manager) SaveProfile(ctx context.Context, desktop, profile string) (Profile, error) {
	if err := ValidateName(profile); err != nil {
		return Profile{}, err
	}
	m.forkMu.Lock()
	defer m.forkMu.Unlock()
	if p, err := m.findProfile(ctx, profile); err != nil {
		return Profile{}, err
	} else if p != nil {
		return Profile{}, fmt.Errorf("%w: %q", ErrProfileExists, profile)
	}
	src, err := m.forkSource(ctx, desktop)
	if err != nil {
		return Profile{}, err
	}
	now := time.Now()
	m.logf(ctx, "saving %q as profile %q", desktop, profile)
	_, err = m.continueDesktop(ctx, src, desktop, map[string]string{
		LabelRole: RoleProfile, LabelProfile: profile, LabelSaved: strconv.FormatInt(now.Unix(), 10)})
	if err != nil {
		return Profile{}, err
	}
	return Profile{Name: profile, Machine: src.Name, From: desktop, Saved: now.Truncate(time.Second)}, nil
}

func isProfile(mc smolvm.Machine) bool {
	return mc.Labels[LabelRole] == RoleProfile && mc.Labels[LabelProfile] != ""
}

func (m *Manager) findProfile(ctx context.Context, name string) (*smolvm.Machine, error) {
	ms, err := m.machines(ctx)
	if err != nil {
		return nil, err
	}
	for i := range ms {
		if isProfile(ms[i]) && ms[i].Labels[LabelProfile] == name {
			return &ms[i], nil
		}
	}
	return nil, nil
}

func (m *Manager) mustFindProfile(ctx context.Context, name string) (*smolvm.Machine, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	mc, err := m.findProfile(ctx, name)
	if err != nil {
		return nil, err
	}
	if mc == nil {
		return nil, fmt.Errorf("%w %q", ErrProfileNotFound, name)
	}
	return mc, nil
}

// Profiles lists the saved profiles by name.
func (m *Manager) Profiles(ctx context.Context) ([]Profile, error) {
	ms, err := m.machines(ctx)
	if err != nil {
		return nil, err
	}
	children := map[string]int{}
	for _, mc := range ms {
		if mc.ParentMachine != "" {
			children[mc.ParentMachine]++
		}
	}
	var out []Profile
	for _, mc := range ms {
		if !isProfile(mc) {
			continue
		}
		p := Profile{Name: mc.Labels[LabelProfile], Machine: mc.Name, From: mc.Labels[LabelName], Desktops: children[mc.Name]}
		if s, err := strconv.ParseInt(mc.Labels[LabelSaved], 10, 64); err == nil {
			p.Saved = time.Unix(s, 0)
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// DeleteProfile removes a profile. Desktops created from it keep working: while any exist,
// its machine stays as a hidden base, deleted with the last of them.
func (m *Manager) DeleteProfile(ctx context.Context, name string) error {
	m.forkMu.Lock()
	defer m.forkMu.Unlock()
	mc, err := m.mustFindProfile(ctx, name)
	if err != nil {
		return err
	}
	if err := m.RT.Label(ctx, mc.Name, map[string]string{LabelRole: RoleBase}, []string{LabelProfile}); err != nil {
		return fmt.Errorf("delete profile %q: %w", name, err)
	}
	m.changed(mc.Name)
	m.collectBases(ctx, mc.Name)
	return nil
}

// collectBases deletes machine if it is a fork base that nothing branches from any more,
// then does the same for its own parent, and so on up the chain.
func (m *Manager) collectBases(ctx context.Context, machine string) {
	for machine != "" {
		m.invalidate()
		ms, err := m.machines(ctx)
		if err != nil {
			return
		}
		var mc *smolvm.Machine
		used := false
		for i := range ms {
			if ms[i].Name == machine {
				mc = &ms[i]
			}
			if ms[i].ParentMachine == machine {
				used = true
			}
		}
		if mc == nil || mc.Labels[LabelRole] != RoleBase || used {
			return
		}
		if err := m.RT.Delete(ctx, machine, false); err != nil {
			m.logf(ctx, "could not delete unused fork base %s: %v", machine, err)
			return
		}
		m.changed(machine)
		machine = mc.ParentMachine
	}
}

// MarkAllowList records that a desktop's machine has a runtime egress allow list, so it is
// no longer started as a branch source, and forks of it are refused with a reason.
func (m *Manager) MarkAllowList(ctx context.Context, name string) error {
	mc, err := m.mustFind(ctx, name)
	if err != nil {
		return err
	}
	err = m.RT.Label(ctx, mc.Name, map[string]string{LabelAllowList: "1"}, nil)
	m.changed(mc.Name)
	return err
}
