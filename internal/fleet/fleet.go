// Package fleet manages the desktop template and the desktops branched from it.
package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/agentproto"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/host"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/image"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// Names and labels used on the runtime.
const (
	TemplateName  = "adf-template"
	DesktopPrefix = "adf-"
	LabelRole     = "adf.role"
	RoleTemplate  = "template"
	RoleDesktop   = "desktop"
	// LabelAgentPort holds the host port that reaches a machine's listening guest agent.
	LabelAgentPort = "adf.agent-port"
	// LabelName holds a desktop's user-facing name. A desktop that was forked on Windows
	// continues in a new machine (its old one stays frozen as the fork base), so names are
	// not always the machine name without DesktopPrefix.
	LabelName = "adf.name"
	// LabelProfile holds a profile's name, on the frozen machine desktops branch from.
	LabelProfile = "adf.profile"
	// LabelForkable marks a desktop that runs as a branch source, so it can be forked.
	LabelForkable = "adf.forkable"
	// LabelAllowList marks a machine that has a runtime egress allow list (strict mode).
	// smolvm cannot start such a machine as a branch source, nor branch it on Windows.
	LabelAllowList = "adf.allow-list"
	// RoleBase is a frozen machine that forks branched from, kept while they exist.
	RoleBase = "base"
	// RoleProfile is a saved desktop state that new desktops branch from.
	RoleProfile  = "profile"
	DefaultImage = "debian:trixie-slim"
)

// Runtime is what the fleet needs from a VM runtime. *smolvm.Client implements it.
type Runtime interface {
	List(ctx context.Context) ([]smolvm.Machine, error)
	Create(ctx context.Context, opts smolvm.CreateOpts) error
	Start(ctx context.Context, name string, branchable bool) error
	Branch(ctx context.Context, opts smolvm.BranchOpts) error
	Stop(ctx context.Context, name string) error
	Delete(ctx context.Context, name string, cascade bool) error
	Exec(ctx context.Context, name string, stdin io.Reader, argv ...string) ([]byte, error)
	Stats(ctx context.Context, name string) (smolvm.Stats, error)
	Pause(ctx context.Context, name string) error
	Resume(ctx context.Context, name string) error
	// Label sets and removes a machine's labels, also while it runs or is frozen.
	Label(ctx context.Context, name string, set map[string]string, remove []string) error
}

// Usage is a running desktop's CPU and memory use, as seen inside the guest.
type Usage struct {
	CPUPercent    float64 `json:"cpu_percent"`
	MemUsedBytes  int64   `json:"mem_used_bytes"`
	MemTotalBytes int64   `json:"mem_total_bytes"`
}

// Agent is a live connection to the guest agent in one desktop. Errors that wrap
// agentproto.ErrTransport mean the connection failed, not the work; a non-zero exit of a
// command comes back as *runner.ExitError, as it does from the runtime.
type Agent interface {
	Exec(ctx context.Context, stdin io.Reader, argv ...string) ([]byte, error)
	Capture(ctx context.Context, format string, quality int) ([]byte, error)
	Stats(ctx context.Context) (Usage, error)
}

// AgentPool hands out guest agent connections by runtime machine name.
type AgentPool interface {
	// Get returns a connected agent, or nil when none can be used now; callers then use the
	// runtime directly. It may take a moment the first time it reaches a desktop.
	Get(ctx context.Context, machine string) Agent
	// Forget closes the connection to machine, if any, and clears any backoff, because the
	// machine was started, stopped, paused or deleted.
	Forget(machine string)
}

// GuestExec runs a command inside one machine, the way Runtime.Exec does.
type GuestExec func(ctx context.Context, stdin io.Reader, argv ...string) ([]byte, error)

// Errors callers can test with errors.Is.
var (
	ErrInvalidName = errors.New("invalid desktop name")
	ErrNotFound    = errors.New("no desktop named")
	ErrExists      = errors.New("desktop already exists")
	ErrNoCapacity  = errors.New("not enough room on this computer")
)

// Limits keep the host responsive. A desktop is refused when the host would drop below
// ReserveBytes of available memory after giving the desktop DesktopBytes, or when
// MaxRunning desktops already run.
type Limits struct {
	ReserveBytes int64 `json:"reserve_bytes"`
	DesktopBytes int64 `json:"desktop_bytes"`
	MaxRunning   int   `json:"max_running"` // 0 means no fixed cap
}

// DefaultLimits keeps 2 GiB for the host and budgets 512 MiB per desktop: measured idle
// desktops use 200 to 450 MB of host memory, and heavy pages can briefly use more.
func DefaultLimits() Limits {
	return Limits{ReserveBytes: 2 << 30, DesktopBytes: 512 << 20}
}

// Manager creates, lists, drives and removes desktops.
type Manager struct {
	RT           Runtime
	Image        string                     // OCI image for the template
	Log          io.Writer                  // progress messages; nil for silence
	ReadyTimeout time.Duration              // how long to wait for the template desktop
	Poll         time.Duration              // readiness poll interval
	Settle       time.Duration              // extra wait after the desktop first appears, so windows finish drawing
	Limits       Limits                     // admission limits for new and waking desktops
	Host         func() (host.Stats, error) // host probe; nil disables memory checks
	// PrebuiltImage, when set, returns a local file of the prebuilt desktop image for a new
	// template, reporting download progress. On error the template is built from Image instead.
	PrebuiltImage func(ctx context.Context, progress func(string)) (string, error)
	// PauseUnsupported, when set, explains why desktops cannot be paused on this host. Sleep
	// then stops desktops instead, and PauseIdle does nothing.
	PauseUnsupported string
	// pauseBad holds the machines smolvm could not checkpoint, so that a later Sleep stops
	// them instead of failing again. The limit belongs to the machine (its image layers),
	// not to the host, so other desktops still pause. See PauseBlocked.
	pauseMu  sync.Mutex
	pauseBad map[string]bool
	// ListTTL lets machine lists be reused for this long. Every change the Manager makes
	// invalidates the cached list, so a long TTL is only safe when this Manager is the only
	// thing changing machines (the adf daemon). 0 lists afresh each time; concurrent callers
	// still share one list call.
	ListTTL time.Duration
	// Agents, when set, routes commands, screenshots and stats through the guest agent in
	// each desktop instead of starting a runtime exec for every action.
	Agents AgentPool
	// PrepareGuest, when set, runs on the template after it is provisioned, for example to
	// install or update the guest agent. A failure is logged and does not fail the template.
	PrepareGuest func(ctx context.Context, exec GuestExec) error
	// FreezeSource branches desktops from a paused (frozen) template, the only kind of
	// branch smolvm supports on Windows. A paused template then counts as a ready branch
	// source: it was warm when it was frozen, and resuming it under live children is unsafe.
	FreezeSource bool
	// Deleted, when set, is called with a desktop's name after it is deleted, so state kept
	// elsewhere for it (such as egress rules) goes with it.
	Deleted func(name string)
	// Forkable makes every new desktop a branch source, so it can be forked and saved as a
	// profile.
	Forkable bool
	// Forked, when set, is called after a desktop is forked, with the source's name and the
	// new desktop's, so state kept elsewhere (such as egress rules) can be copied.
	Forked func(from, to string)
	// AgentPort, when not zero, is the guest port a listening agent serves on (see
	// agentproto.GuestPort). The template then publishes it, which also gives it a real
	// network device, and every desktop publishes it on a host port of its own, recorded in
	// LabelAgentPort. Windows needs this: smolvm there cannot forward stdin to an exec.
	AgentPort int

	mu     sync.Mutex // serializes template operations; tool calls may arrive concurrently
	forkMu sync.Mutex // one fork or profile change at a time

	// tplMu keeps a restart of the template from overlapping a branch of it: branches hold
	// it shared, a restart holds it exclusively. tplGen counts completed restarts (written
	// under the exclusive lock), so a caller whose branch failed before someone else's
	// restart finished does not restart the template again.
	tplMu  sync.RWMutex
	tplGen uint64

	// admitMu makes the capacity check and the reservation it grants one step, so desktops
	// created or woken at the same time cannot all pass the check and overload the host.
	admitMu  sync.Mutex
	reserved int // desktops admitted but not yet running

	listMu   sync.Mutex
	listGen  uint64 // bumped by invalidate; a list started before a bump is not cached
	listAt   time.Time
	listData []smolvm.Machine
	listCall *listCall
}

type listCall struct {
	done chan struct{}
	gen  uint64
	ms   []smolvm.Machine
	err  error
}

// NewManager returns a Manager with default settings.
func NewManager(rt Runtime, log io.Writer) *Manager {
	return &Manager{
		RT: rt, Image: DefaultImage, Log: log,
		ReadyTimeout: 60 * time.Second, Poll: 200 * time.Millisecond, Settle: 2 * time.Second,
		Limits: DefaultLimits(),
	}
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// ValidateName checks a user-facing desktop name.
func ValidateName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("%w %q: use 1 to 40 lowercase letters, digits or dashes, not starting or ending with a dash", ErrInvalidName, name)
	}
	if name == "template" {
		return fmt.Errorf("%w %q: the name is reserved", ErrInvalidName, name)
	}
	return nil
}

type progressKey struct{}

// WithProgress returns a context whose long-running fleet operations (building the template,
// starting a desktop) report each step to fn as well as to the Manager's log.
func WithProgress(ctx context.Context, fn func(msg string)) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

// ProgressFrom returns the progress function set with WithProgress, or nil.
func ProgressFrom(ctx context.Context) func(msg string) {
	fn, _ := ctx.Value(progressKey{}).(func(string))
	return fn
}

func (m *Manager) logf(ctx context.Context, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if m.Log != nil {
		fmt.Fprintln(m.Log, msg)
	}
	if fn := ProgressFrom(ctx); fn != nil {
		fn(msg)
	}
}

// machines lists the runtime's machines. Concurrent callers share one list call, and with
// ListTTL set a recent list is reused until something changes a machine.
func (m *Manager) machines(ctx context.Context) ([]smolvm.Machine, error) {
	m.listMu.Lock()
	if m.ListTTL > 0 && m.listData != nil && time.Since(m.listAt) < m.ListTTL {
		out := append([]smolvm.Machine(nil), m.listData...)
		m.listMu.Unlock()
		return out, nil
	}
	call := m.listCall
	if call == nil {
		call = &listCall{done: make(chan struct{}), gen: m.listGen}
		m.listCall = call
		go m.runList(ctx, call)
	}
	m.listMu.Unlock()
	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return append([]smolvm.Machine(nil), call.ms...), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// runList performs one shared list call. It keeps going when the first caller gives up,
// because other callers may be waiting for it.
func (m *Manager) runList(ctx context.Context, call *listCall) {
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	call.ms, call.err = m.RT.List(lctx)
	m.listMu.Lock()
	if m.listCall == call {
		m.listCall = nil
	}
	if call.err == nil && call.gen == m.listGen {
		m.listData, m.listAt = call.ms, time.Now()
	}
	m.listMu.Unlock()
	close(call.done)
}

// invalidate drops the cached machine list after a change, and makes callers that arrive
// from now on start a new list rather than join one that began before the change.
func (m *Manager) invalidate() {
	m.listMu.Lock()
	m.listGen++
	m.listData = nil
	m.listCall = nil
	m.listMu.Unlock()
}

// changed is called after the Manager started, stopped, paused, resumed, branched or deleted
// machine: the machine list is stale, and so is any agent connection to it.
func (m *Manager) changed(machine string) {
	m.invalidate()
	if m.Agents != nil && machine != "" {
		m.Agents.Forget(machine)
	}
}

func (m *Manager) find(ctx context.Context, machine string) (*smolvm.Machine, error) {
	ms, err := m.machines(ctx)
	if err != nil {
		return nil, err
	}
	for i := range ms {
		if ms[i].Name == machine {
			return &ms[i], nil
		}
	}
	return nil, nil
}

// ensureBranchSource leaves the template running with --branchable.
func (m *Manager) ensureBranchSource(ctx context.Context, t *smolvm.Machine) error {
	if (t.State == "running" && t.Branchable) || m.frozen(t) {
		return nil
	}
	if t.State == "running" {
		err := m.RT.Stop(ctx, TemplateName)
		m.changed(TemplateName)
		if err != nil {
			return fmt.Errorf("stop template: %w", err)
		}
	}
	m.logf(ctx, "starting template (the first start downloads the base image)")
	err := m.RT.Start(ctx, TemplateName, true)
	m.changed(TemplateName)
	if err != nil {
		return fmt.Errorf("start template: %w", err)
	}
	return nil
}

// isCheckpointStateError reports whether err is smolvm refusing to checkpoint a machine
// because of its running state (active virtio-fs DAX mappings on Windows), which a restart of
// that machine clears.
func isCheckpointStateError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "DAX mappings")
}

// restartTemplate stops the template, boots it again as a branch source and brings its
// desktop up, discarding any state that cannot be checkpointed.
func (m *Manager) restartTemplate(ctx context.Context) error {
	m.mu.Lock()
	t, err := m.find(ctx, TemplateName)
	if err == nil && t == nil {
		err = errors.New("no desktop template yet: run 'adf init' first")
	}
	if err == nil && (t.State != "stopped" && t.State != "created") {
		err = m.RT.Stop(ctx, TemplateName)
		m.changed(TemplateName)
		if err != nil {
			err = fmt.Errorf("stop template: %w", err)
		}
	}
	if err == nil {
		err = m.RT.Start(ctx, TemplateName, true)
		m.changed(TemplateName)
		if err != nil {
			err = fmt.Errorf("start template: %w", err)
		}
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	return m.WarmTemplate(ctx)
}

// branchShared branches bo while holding the template shared, so no restart runs meanwhile,
// and returns the restart generation the branch ran under.
func (m *Manager) branchShared(ctx context.Context, bo smolvm.BranchOpts) (uint64, error) {
	m.tplMu.RLock()
	defer m.tplMu.RUnlock()
	return m.tplGen, m.RT.Branch(ctx, bo)
}

// restartTemplateAfter restarts the template unless another caller already did since gen,
// the generation the caller's failed branch ran under.
func (m *Manager) restartTemplateAfter(ctx context.Context, gen uint64) error {
	m.tplMu.Lock()
	defer m.tplMu.Unlock()
	if m.tplGen != gen {
		return nil
	}
	if err := m.restartTemplate(ctx); err != nil {
		return err
	}
	m.tplGen++
	return nil
}

// EnsureTemplate creates and provisions the template if needed and leaves it running as a branch source.
func (m *Manager) EnsureTemplate(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.find(ctx, TemplateName)
	if err != nil {
		return err
	}
	if t != nil && !m.templatePublishesAgent(t) {
		if t, err = m.replaceOldTemplate(ctx, t); err != nil {
			return err
		}
	}
	if t == nil {
		img := m.Image
		if m.PrebuiltImage != nil {
			path, err := m.PrebuiltImage(ctx, func(msg string) { m.logf(ctx, "%s", msg) })
			if err == nil {
				img = path
			} else {
				m.logf(ctx, "prebuilt desktop image unavailable (%v); building it from %s instead", err, m.Image)
			}
		}
		m.logf(ctx, "creating template %s from %s", TemplateName, img)
		ports, portLabels, err := m.agentPortOpts(ctx)
		if err != nil {
			return err
		}
		err = m.RT.Create(ctx, smolvm.CreateOpts{
			Name: TemplateName, Image: img, CPUs: 2, MemoryMiB: 2048, OverlayGiB: 8, Net: true,
			Labels: merge(map[string]string{LabelRole: RoleTemplate}, portLabels), Ports: ports,
		})
		m.changed(TemplateName)
		if err != nil {
			return fmt.Errorf("create template: %w", err)
		}
		t = &smolvm.Machine{Name: TemplateName, State: "stopped"}
	}
	if err := m.ensureBranchSource(ctx, t); err != nil {
		return err
	}
	if m.frozen(t) {
		return nil // provisioned and warm when it was frozen; see FreezeSource
	}
	out, err := m.RT.Exec(ctx, TemplateName, nil, "cat", "/etc/adf-image-version")
	if err != nil || strings.TrimSpace(string(out)) != image.Version {
		if err := m.provisionTemplate(ctx); err != nil {
			return err
		}
	}
	m.prepareGuest(ctx)
	return nil
}

func (m *Manager) provisionTemplate(ctx context.Context) error {
	m.logf(ctx, "installing desktop packages (one time, about 1 to 2 minutes)")
	steps := []struct {
		stdin string
		argv  []string
	}{
		{image.SetupScript, []string{"sh", "-c", "cat > /tmp/adf-setup.sh"}},
		{"", []string{"sh", "/tmp/adf-setup.sh"}},
		{image.StartScript, []string{"sh", "-c", "cat > /usr/local/bin/desktop-start && chmod 755 /usr/local/bin/desktop-start"}},
		{"", []string{"sh", "-c", image.ResetBrowserScript}},
		{"", []string{"sh", "-c", "echo " + image.Version + " > /etc/adf-image-version"}},
	}
	for _, s := range steps {
		var in io.Reader
		if s.stdin != "" {
			in = strings.NewReader(s.stdin)
		}
		if _, err := m.RT.Exec(ctx, TemplateName, in, s.argv...); err != nil {
			return fmt.Errorf("provision template (%s): %w", strings.Join(s.argv, " "), err)
		}
	}
	return nil
}

// prepareGuest runs PrepareGuest on the template. Desktops branched afterwards inherit
// whatever it installed.
func (m *Manager) prepareGuest(ctx context.Context) {
	if m.PrepareGuest == nil {
		return
	}
	exec := func(ctx context.Context, stdin io.Reader, argv ...string) ([]byte, error) {
		return m.RT.Exec(ctx, TemplateName, stdin, argv...)
	}
	if err := m.PrepareGuest(ctx, exec); err != nil {
		m.logf(ctx, "could not prepare the template's guest tools (%v); desktops will use the slower exec path", err)
	}
}

// frozen reports whether t is a template paused by a freeze-source branch.
func (m *Manager) frozen(t *smolvm.Machine) bool {
	return m.FreezeSource && isFrozen(t)
}

// Desktop is one agent desktop.
type Desktop struct {
	Name    string `json:"name"`    // user-facing name, such as "a"
	Machine string `json:"machine"` // runtime machine name, such as "adf-a"
	State   string `json:"state"`   // runtime state, such as "running" or "stopped"
	// Profile is the profile the desktop was created from, if any.
	Profile string `json:"profile,omitempty"`
	// Forkable reports whether the desktop runs as a branch source, so it can be forked.
	Forkable bool `json:"forkable,omitempty"`
	// NoPause reports that smolvm could not checkpoint this desktop, so it is stopped
	// instead of paused. Other desktops still pause.
	NoPause bool `json:"no_pause,omitempty"`
}

// WarmTemplate makes sure the template runs as a branch source with its desktop up,
// so every branch starts with a ready desktop.
func (m *Manager) WarmTemplate(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.find(ctx, TemplateName)
	if err != nil {
		return err
	}
	if t == nil {
		return errors.New("no desktop template yet: run 'adf init' first")
	}
	if err := m.ensureBranchSource(ctx, t); err != nil {
		return err
	}
	if m.frozen(t) {
		return nil
	}
	if _, err := m.RT.Exec(ctx, TemplateName, nil, "desktop-start"); err != nil {
		return fmt.Errorf("start template desktop: %w", err)
	}
	return m.waitDesktopReady(ctx, TemplateName)
}

// waitDesktopReady polls until Firefox has a visible window. If the first poll already
// succeeds the desktop was warm and no settle time is added.
func (m *Manager) waitDesktopReady(ctx context.Context, machine string) error {
	deadline := time.Now().Add(m.ReadyTimeout)
	for attempt := 1; ; attempt++ {
		_, err := m.RT.Exec(ctx, machine, nil,
			"env", "DISPLAY="+image.Display, "xdotool", "search", "--onlyvisible", "--class", "firefox")
		if err == nil {
			if attempt == 1 {
				return nil
			}
			return sleepCtx(ctx, m.Settle)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("desktop in %s not ready after %s: %w", machine, m.ReadyTimeout, err)
		}
		if err := sleepCtx(ctx, m.Poll); err != nil {
			return err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// CreateOptions choose how a desktop starts.
type CreateOptions struct {
	// Profile, when set, starts the desktop from that saved profile (its files, logins and
	// open windows) instead of the template.
	Profile string `json:"profile,omitempty"`
}

// CreateDesktop branches a new running desktop from the warm template.
func (m *Manager) CreateDesktop(ctx context.Context, name string) (Desktop, error) {
	return m.Create(ctx, name, CreateOptions{})
}

// Create branches a new running desktop from the warm template, or from a profile.
func (m *Manager) Create(ctx context.Context, name string, opts CreateOptions) (Desktop, error) {
	if err := ValidateName(name); err != nil {
		return Desktop{}, err
	}
	existing, err := m.findDesktop(ctx, name)
	if err != nil {
		return Desktop{}, err
	}
	if existing != nil {
		return Desktop{}, fmt.Errorf("%w: %q", ErrExists, name)
	}
	var profile *smolvm.Machine
	if opts.Profile != "" {
		if profile, err = m.mustFindProfile(ctx, opts.Profile); err != nil {
			return Desktop{}, err
		}
	}
	release, err := m.reserve(ctx)
	if err != nil {
		return Desktop{}, err
	}
	defer release()
	from, freeze := TemplateName, m.FreezeSource
	if profile != nil {
		from, freeze = profile.Name, true // a profile is a frozen branch base on every host
	} else if err := m.WarmTemplate(ctx); err != nil {
		return Desktop{}, err
	}
	ports, portLabels, err := m.agentPortOpts(ctx)
	if err != nil {
		return Desktop{}, err
	}
	if t, _ := m.find(ctx, TemplateName); profile == nil && t != nil && !m.templatePublishesAgent(t) {
		ports, portLabels = nil, nil // an older template cannot branch with ports; see replaceOldTemplate
	}
	machine, err := m.freeMachineName(ctx, name)
	if err != nil {
		return Desktop{}, err
	}
	bo := smolvm.BranchOpts{
		From: from, Name: machine, Labels: merge(m.desktopLabels(name), portLabels),
		FreezeSource: freeze, Ports: ports, Branchable: m.Forkable,
	}
	gen, err := m.branchShared(ctx, bo)
	if err != nil && profile == nil && isCheckpointStateError(err) {
		// A template that has run for a while (the first boot, provisioning, a warm desktop)
		// can hold mappings smolvm on Windows cannot checkpoint. A clean restart clears
		// them, so restart the template once, warm it again and retry.
		m.logf(ctx, "the template cannot be checkpointed (%v); restarting it and trying again", err)
		if rerr := m.restartTemplateAfter(ctx, gen); rerr != nil {
			return Desktop{}, fmt.Errorf("branch desktop %q: %w (restarting the template: %v)", name, err, rerr)
		}
		_, err = m.branchShared(ctx, bo)
	}
	m.changed(machine) // also covers the template, which a freeze-source branch pauses
	if err != nil {
		return Desktop{}, fmt.Errorf("branch desktop %q: %w", name, err)
	}
	m.warmAgent(machine)
	return Desktop{Name: name, Machine: machine, State: "running", Profile: opts.Profile, Forkable: m.Forkable}, nil
}

// warmAgent connects to a new or woken desktop's guest agent in the background, so its
// first action does not wait for the connection.
func (m *Manager) warmAgent(machine string) {
	if m.Agents == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		m.Agents.Get(ctx, machine)
	}()
}

// List returns all desktops sorted by name.
func (m *Manager) List(ctx context.Context) ([]Desktop, error) {
	ms, err := m.machines(ctx)
	if err != nil {
		return nil, err
	}
	var out []Desktop
	for _, mc := range ms {
		if !isDesktop(mc) {
			continue
		}
		out = append(out, Desktop{Name: desktopName(mc), Machine: mc.Name, State: mc.State, Profile: mc.Labels[LabelProfile],
			Forkable: mc.Labels[LabelForkable] == "1", NoPause: m.pauseBadFor(mc.Name)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	// A pause limit remembered for a desktop that no longer exists (deleted while a pause was
	// in flight, or outside adf) must not stick to a new desktop that reuses the name.
	m.prunePauseLimits(ms)
	return out, nil
}

func (m *Manager) prunePauseLimits(live []smolvm.Machine) {
	m.pauseMu.Lock()
	defer m.pauseMu.Unlock()
	if len(m.pauseBad) == 0 {
		return
	}
	have := make(map[string]bool, len(live))
	for _, mc := range live {
		have[mc.Name] = true
	}
	for name := range m.pauseBad {
		if !have[name] {
			delete(m.pauseBad, name)
		}
	}
}

func (m *Manager) mustFind(ctx context.Context, name string) (*smolvm.Machine, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	mc, err := m.findDesktop(ctx, name)
	if err != nil {
		return nil, err
	}
	if mc == nil {
		return nil, fmt.Errorf("%w %q", ErrNotFound, name)
	}
	return mc, nil
}

// Stop stops a desktop.
func (m *Manager) Stop(ctx context.Context, name string) error {
	mc, err := m.mustFind(ctx, name)
	if err != nil {
		return err
	}
	err = m.RT.Stop(ctx, mc.Name)
	m.changed(mc.Name)
	return err
}

// Start makes a desktop usable again. A paused desktop resumes exactly where it was. A
// stopped desktop keeps its disk (files, browser profile) but not its memory, so it boots
// and its screen session restarts.
func (m *Manager) Start(ctx context.Context, name string) error {
	mc, err := m.mustFind(ctx, name)
	if err != nil {
		return err
	}
	switch mc.State {
	case "running":
	case "frozen":
		// A fork base that kept its name, because a fork stopped half way: continue it.
		_, err := m.continueDesktop(ctx, mc, name, nil)
		return err
	case "paused":
		release, err := m.reserve(ctx)
		if err != nil {
			return err
		}
		m.logf(ctx, "resuming desktop %q", name)
		err = m.RT.Resume(ctx, mc.Name)
		m.changed(mc.Name)
		release()
		if err != nil {
			return fmt.Errorf("resume %q: %w", name, err)
		}
		if err := m.waitDesktopReady(ctx, mc.Name); err != nil {
			return err
		}
		m.warmAgent(mc.Name)
		return nil
	default:
		release, err := m.reserve(ctx)
		if err != nil {
			return err
		}
		m.logf(ctx, "starting desktop %q", name)
		err = m.RT.Start(ctx, mc.Name, startBranchable(mc))
		m.changed(mc.Name)
		release()
		if err != nil {
			return fmt.Errorf("start %q: %w", name, err)
		}
	}
	m.logf(ctx, "starting the screen session in %q", name)
	if _, err := m.RT.Exec(ctx, mc.Name, nil, "desktop-start"); err != nil {
		return fmt.Errorf("start desktop session in %q: %w", name, err)
	}
	if err := m.waitDesktopReady(ctx, mc.Name); err != nil {
		return err
	}
	m.warmAgent(mc.Name)
	return nil
}

// Sleep frees a running desktop's memory: it pauses the desktop where pausing works, and
// stops it otherwise (files kept, open windows closed). It reports "paused" or "stopped".
func (m *Manager) Sleep(ctx context.Context, name string) (string, error) {
	if m.PauseUnsupported != "" {
		return "stopped", m.Stop(ctx, name)
	}
	mc, err := m.mustFind(ctx, name)
	if err != nil {
		return "paused", err
	}
	if m.pauseBadFor(mc.Name) {
		return "stopped", m.Stop(ctx, name)
	}
	err = m.Pause(ctx, name)
	if err != nil && m.learnPauseLimit(mc.Name, err) {
		return "stopped", m.Stop(ctx, name)
	}
	return "paused", err
}

// PauseBlocked explains why no desktop can be paused on this host, or returns "". It is
// PauseUnsupported and nothing else: a desktop smolvm refused to checkpoint is reported
// against that desktop alone (Desktop.NoPause), because the others still pause.
func (m *Manager) PauseBlocked() string {
	return m.PauseUnsupported
}

// NoPauseReason is what to tell a user whose desktop was stopped instead of paused.
func NoPauseReason(platform string) string {
	if platform != "" {
		return platform
	}
	return "smolvm cannot checkpoint this desktop"
}

func (m *Manager) pauseBadFor(machine string) bool {
	m.pauseMu.Lock()
	defer m.pauseMu.Unlock()
	return m.pauseBad[machine]
}

// forgetPauseLimit drops what was learned about machine, after a pause worked or it was deleted.
func (m *Manager) forgetPauseLimit(machine string) {
	m.pauseMu.Lock()
	defer m.pauseMu.Unlock()
	delete(m.pauseBad, machine)
}

// learnPauseLimit records that machine cannot be paused when err is smolvm refusing to
// checkpoint it (smolvm 1.35 on Windows cannot checkpoint a machine whose root is a
// host-backed image layer, which differs per desktop), and reports whether it was.
func (m *Manager) learnPauseLimit(machine string, err error) bool {
	if err == nil || !strings.Contains(err.Error(), "does not support host-backed image layers") {
		return false
	}
	m.pauseMu.Lock()
	defer m.pauseMu.Unlock()
	if m.pauseBad == nil {
		m.pauseBad = map[string]bool{}
	}
	m.pauseBad[machine] = true
	return true
}

// Pause saves a running desktop's memory to disk and frees it. Any action resumes it.
func (m *Manager) Pause(ctx context.Context, name string) error {
	mc, err := m.mustFind(ctx, name)
	if err != nil {
		return err
	}
	if mc.State != "running" {
		return nil
	}
	// Close the agent first: a connection held across a pause would hang until it timed out.
	m.changed(mc.Name)
	err = m.RT.Pause(ctx, mc.Name)
	m.changed(mc.Name)
	if err == nil {
		m.forgetPauseLimit(mc.Name)
	}
	return err
}

// Delete stops a desktop if it runs and removes it.
func (m *Manager) Delete(ctx context.Context, name string) error {
	mc, err := m.mustFind(ctx, name)
	if err != nil {
		return err
	}
	m.changed(mc.Name)
	if mc.State == "running" {
		err := m.RT.Stop(ctx, mc.Name)
		m.changed(mc.Name)
		if err != nil {
			return fmt.Errorf("stop %q: %w", name, err)
		}
	}
	err = m.RT.Delete(ctx, mc.Name, false)
	m.changed(mc.Name)
	if err != nil {
		return err
	}
	m.forgetPauseLimit(mc.Name)
	if m.Deleted != nil {
		m.Deleted(name)
	}
	m.collectBases(ctx, mc.ParentMachine)
	return nil
}

// Exec runs argv inside a desktop and returns its stdout.
func (m *Manager) Exec(ctx context.Context, name string, argv ...string) ([]byte, error) {
	return m.ExecStdin(ctx, name, nil, argv...)
}

// ExecStdin runs argv inside a desktop with stdin as its input and returns its stdout. It
// goes through the desktop's guest agent when one is connected.
func (m *Manager) ExecStdin(ctx context.Context, name string, stdin io.Reader, argv ...string) ([]byte, error) {
	return m.guestExec(ctx, m.machineOf(ctx, name), stdin, argv...)
}

// machineOf returns the runtime machine that currently is the desktop called name. After a
// fork or a profile save the desktop continues as "adf-NAME-2" (or -3 and so on) and the
// machine called "adf-NAME" is the frozen base, so the name alone does not identify it.
func (m *Manager) machineOf(ctx context.Context, name string) string {
	if mc, err := m.findDesktop(ctx, name); err == nil && mc != nil {
		return mc.Name
	}
	return DesktopPrefix + name
}

// agent returns the connected guest agent for machine, or nil.
func (m *Manager) agent(ctx context.Context, machine string) Agent {
	if m.Agents == nil {
		return nil
	}
	return m.Agents.Get(ctx, machine)
}

// guestExec runs argv in machine through its guest agent when there is one, and through
// the runtime otherwise or when the request never reached the agent.
func (m *Manager) guestExec(ctx context.Context, machine string, stdin io.Reader, argv ...string) ([]byte, error) {
	a := m.agent(ctx, machine)
	if a == nil {
		return m.RT.Exec(ctx, machine, stdin, argv...)
	}
	var input []byte
	if stdin != nil {
		// Read it once, so a fallback can send it again.
		b, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		input = b
	}
	reader := func() io.Reader {
		if stdin == nil {
			return nil
		}
		return bytes.NewReader(input)
	}
	out, err := a.Exec(ctx, reader(), argv...)
	if !errors.Is(err, agentproto.ErrTransport) {
		return out, err
	}
	m.Agents.Forget(machine)
	if !errors.Is(err, agentproto.ErrNotSent) {
		// The command may have run; running it again could repeat a click or a purchase.
		return out, err
	}
	return m.RT.Exec(ctx, machine, reader(), argv...)
}

// Computer returns the computer-use actions for a desktop. An action on a stopped desktop
// (for example after the host rebooted) starts it and retries once, so agents are not stuck.
func (m *Manager) Computer(name string) *computer.Computer {
	exec := func(ctx context.Context, stdin io.Reader, argv ...string) ([]byte, error) {
		machine := m.machineOf(ctx, name)
		out, err := m.guestExec(ctx, machine, stdin, argv...)
		if err == nil || stdin != nil || !m.isAsleep(ctx, machine, err) {
			return out, err
		}
		m.logf(ctx, "desktop %q is not running; waking it", name)
		if serr := m.Start(ctx, name); serr != nil {
			return out, fmt.Errorf("%w (starting the stopped desktop also failed: %v)", err, serr)
		}
		return m.guestExec(ctx, m.machineOf(ctx, name), stdin, argv...)
	}
	c := computer.New(exec, computer.Screen{Display: image.Display, Width: image.Width, Height: image.Height})
	if m.Agents != nil {
		c.Capture = func(ctx context.Context, format string, quality int) ([]byte, error) {
			a := m.agent(ctx, m.machineOf(ctx, name))
			if a == nil {
				return nil, computer.ErrNoCapture
			}
			return a.Capture(ctx, format, quality)
		}
	}
	return c
}

// Stats returns a running desktop's CPU and memory use, as seen inside the guest.
func (m *Manager) Stats(ctx context.Context, name string) (smolvm.Stats, error) {
	if err := ValidateName(name); err != nil {
		return smolvm.Stats{}, err
	}
	return m.RT.Stats(ctx, m.machineOf(ctx, name))
}

// Usage returns a running desktop's CPU and memory use in one call to its guest agent, or
// from the runtime's stats and the guest's /proc/meminfo when no agent is connected.
func (m *Manager) Usage(ctx context.Context, name string) (Usage, error) {
	if err := ValidateName(name); err != nil {
		return Usage{}, err
	}
	machine := m.machineOf(ctx, name)
	if a := m.agent(ctx, machine); a != nil {
		if u, err := a.Stats(ctx); err == nil {
			return u, nil
		}
	}
	st, err := m.RT.Stats(ctx, machine)
	if err != nil {
		return Usage{}, err
	}
	u := Usage{CPUPercent: st.CPUPercent, MemUsedBytes: st.Memory.UsedBytes, MemTotalBytes: st.Memory.TotalBytes}
	// smolvm counts ballooned memory as used; the guest's own figures leave it out.
	if mem, err := m.Memory(ctx, name); err == nil {
		u.MemUsedBytes, u.MemTotalBytes = mem.UsedBytes, mem.TotalBytes
	}
	return u, nil
}

// TemplateState returns the template's runtime state, or "missing" before the first build.
func (m *Manager) TemplateState(ctx context.Context) (string, error) {
	t, err := m.find(ctx, TemplateName)
	if err != nil {
		return "", err
	}
	if t == nil {
		return "missing", nil
	}
	return t.State, nil
}

// GuestMemory is memory inside a desktop. UsedBytes leaves out pages the host has taken back
// through the balloon: smolvm memory is elastic, and the guest counts ballooned pages as used.
type GuestMemory struct {
	TotalBytes int64
	UsedBytes  int64
}

// Memory reads a running desktop's memory use from /proc/meminfo.
func (m *Manager) Memory(ctx context.Context, name string) (GuestMemory, error) {
	if err := ValidateName(name); err != nil {
		return GuestMemory{}, err
	}
	out, err := m.RT.Exec(ctx, m.machineOf(ctx, name), nil, "cat", "/proc/meminfo")
	if err != nil {
		return GuestMemory{}, err
	}
	return parseMeminfo(out)
}

func parseMeminfo(data []byte) (GuestMemory, error) {
	kib := map[string]int64{}
	for _, line := range strings.Split(string(data), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		if n, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
			kib[key] = n
		}
	}
	total, okTotal := kib["MemTotal"]
	avail, okAvail := kib["MemAvailable"]
	if !okTotal || !okAvail {
		return GuestMemory{}, errors.New("meminfo: missing MemTotal or MemAvailable")
	}
	used := total - avail - kib["Balloon"]
	if used < 0 {
		used = 0
	}
	return GuestMemory{TotalBytes: total * 1024, UsedBytes: used * 1024}, nil
}

// isAsleep reports whether err came from smolvm and the machine exists but is paused or stopped.
func (m *Manager) isAsleep(ctx context.Context, machine string, err error) bool {
	var se *smolvm.Error
	if !errors.As(err, &se) || smolvm.IsNotFound(err) {
		return false
	}
	m.invalidate() // the machine's state is in question, so look afresh
	mc, ferr := m.find(ctx, machine)
	return ferr == nil && mc != nil && mc.State != "running"
}

func isDesktop(mc smolvm.Machine) bool {
	return mc.Labels[LabelRole] == RoleDesktop && strings.HasPrefix(mc.Name, DesktopPrefix)
}

// reserve admits one more running desktop, or refuses with ErrNoCapacity. The caller must
// call release once the desktop runs (or failed to start): from then on the machine list
// and the host's memory figures account for it.
func (m *Manager) reserve(ctx context.Context) (release func(), err error) {
	m.admitMu.Lock()
	defer m.admitMu.Unlock()
	if err := m.checkCapacity(ctx, m.reserved); err != nil {
		return nil, err
	}
	m.reserved++
	var once sync.Once
	return func() {
		once.Do(func() {
			m.admitMu.Lock()
			m.reserved--
			m.admitMu.Unlock()
		})
	}, nil
}

// checkCapacity refuses a new or waking desktop that would overload the host, counting
// pending desktops that were admitted but do not run yet.
func (m *Manager) checkCapacity(ctx context.Context, pending int) error {
	if m.Limits.MaxRunning > 0 {
		ms, err := m.machines(ctx)
		if err != nil {
			return err
		}
		running := pending
		for _, mc := range ms {
			if isDesktop(mc) && mc.State == "running" {
				running++
			}
		}
		if running >= m.Limits.MaxRunning {
			return fmt.Errorf("%w: %d desktops are running or starting and the limit is %d; stop, pause or delete one you no longer need, or raise ADF_MAX_DESKTOPS",
				ErrNoCapacity, running, m.Limits.MaxRunning)
		}
	}
	if m.Host == nil {
		return nil
	}
	hs, err := m.Host()
	if err != nil {
		return nil // a failed probe must not block work
	}
	avail := hs.AvailableMemBytes - int64(pending)*m.Limits.DesktopBytes
	if avail < m.Limits.ReserveBytes+m.Limits.DesktopBytes {
		return fmt.Errorf("%w: %s of memory is available and %s stays reserved for the computer itself, so another desktop (about %s) would overload it; stop or delete desktops you no longer need (list_desktops shows them)",
			ErrNoCapacity, HumanBytes(max(avail, 0)), HumanBytes(m.Limits.ReserveBytes), HumanBytes(m.Limits.DesktopBytes))
	}
	return nil
}

// HumanBytes formats a size such as "1.5 GB" or "512 MB".
func HumanBytes(b int64) string {
	if b >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	}
	return fmt.Sprintf("%d MB", b>>20)
}

// Capacity is how full the host is and how many more desktops fit.
type Capacity struct {
	Host        host.Stats `json:"host"`
	HostKnown   bool       `json:"host_known"`
	Limits      Limits     `json:"limits"`
	Running     int        `json:"running"`
	Paused      int        `json:"paused"`
	Stopped     int        `json:"stopped"`
	MoreThatFit int        `json:"more_that_fit"` // -1 when unknown
}

// Capacity reports host memory and CPU, desktops by state, and how many more fit now.
func (m *Manager) Capacity(ctx context.Context) (Capacity, error) {
	ms, err := m.machines(ctx)
	if err != nil {
		return Capacity{}, err
	}
	c := Capacity{Limits: m.Limits, MoreThatFit: -1}
	for _, mc := range ms {
		if !isDesktop(mc) {
			continue
		}
		switch mc.State {
		case "running":
			c.Running++
		case "paused":
			c.Paused++
		default:
			c.Stopped++
		}
	}
	m.admitMu.Lock()
	pending := m.reserved
	m.admitMu.Unlock()
	if m.Host != nil {
		if hs, err := m.Host(); err == nil {
			c.Host, c.HostKnown = hs, true
			fit := int64(0)
			if m.Limits.DesktopBytes > 0 {
				fit = (hs.AvailableMemBytes-m.Limits.ReserveBytes)/m.Limits.DesktopBytes - int64(pending)
			}
			c.MoreThatFit = int(max(fit, 0))
		}
	}
	if m.Limits.MaxRunning > 0 {
		room := max(m.Limits.MaxRunning-c.Running-pending, 0)
		if c.MoreThatFit < 0 || room < c.MoreThatFit {
			c.MoreThatFit = room
		}
	}
	return c, nil
}

// PauseIdle pauses running desktops whose latest action is older than idle. lastActive maps
// desktop names to their latest action; desktops without one count from their creation.
func (m *Manager) PauseIdle(ctx context.Context, lastActive map[string]time.Time, idle time.Duration, now time.Time) ([]string, error) {
	if m.PauseUnsupported != "" {
		return nil, nil
	}
	ms, err := m.machines(ctx)
	if err != nil {
		return nil, err
	}
	var paused []string
	for _, mc := range ms {
		if !isDesktop(mc) || mc.State != "running" || m.pauseBadFor(mc.Name) {
			continue
		}
		name := desktopName(mc)
		var last time.Time
		if mc.CreatedAt > 0 {
			last = time.Unix(mc.CreatedAt, 0)
		}
		if t, ok := lastActive[name]; ok && t.After(last) {
			last = t
		}
		if last.IsZero() || now.Sub(last) < idle {
			continue
		}
		m.logf(ctx, "pausing idle desktop %q (no activity for %s)", name, now.Sub(last).Round(time.Minute))
		m.changed(mc.Name)
		err := m.RT.Pause(ctx, mc.Name)
		m.changed(mc.Name)
		if err != nil {
			if m.learnPauseLimit(mc.Name, err) {
				m.logf(ctx, "%q cannot be paused (%v); it keeps running and other idle desktops are still paused", name, err)
				continue
			}
			m.logf(ctx, "could not pause %q: %v", name, err)
			continue
		}
		m.forgetPauseLimit(mc.Name)
		paused = append(paused, name)
	}
	return paused, nil
}

// currentTemplateGen returns the number of template restarts completed so far.
func (m *Manager) currentTemplateGen() uint64 {
	m.tplMu.RLock()
	defer m.tplMu.RUnlock()
	return m.tplGen
}
