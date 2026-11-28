// Package demo is an in-memory fleet for working on the web console without VMs: desktops
// with drawn screens that show the clicks and typing they get, simulated agents, and the
// lifecycle, capacity and activity the console shows. `adf console --demo` serves it.
package demo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/host"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/smolvm"
)

// Options tune a demo fleet. The zero value is a fleet with no desktops.
type Options struct {
	// Delay is how long lifecycle calls take: creating, starting and so on. Zero is instant.
	Delay time.Duration
	// HostMemBytes is the pretend computer's memory. Zero means 16 GiB.
	HostMemBytes int64
	// Now replaces the clock, for tests.
	Now func() time.Time
}

// Fleet is a service.Fleet with pretend desktops.
type Fleet struct {
	opts Options

	mu       sync.Mutex
	desktops map[string]*desktop
	profiles map[string]fleet.Profile
	template string // "missing" until the first desktop, then "running"
	nextHue  float64
}

type desktop struct {
	state   string
	created time.Time
	profile string
	screen  screenState
}

var _ service.Fleet = (*Fleet)(nil)

// New returns an empty demo fleet.
func New(o Options) *Fleet {
	if o.HostMemBytes == 0 {
		o.HostMemBytes = 16 << 30
	}
	return &Fleet{opts: o, desktops: map[string]*desktop{}, profiles: map[string]fleet.Profile{}, template: "missing", nextHue: 205}
}

// Seed adds desktops in the given states ("running", "paused" or "stopped") at once, with
// no delay, such as Seed(map[string]string{"research": "running"}).
func (f *Fleet) Seed(states map[string]string) {
	names := make([]string, 0, len(states))
	for n := range states {
		names = append(names, n)
	}
	sort.Strings(names)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.template = "running"
	for _, n := range names {
		d := f.newDesktopLocked(n)
		d.state = states[n]
	}
}

// Sample is a mixed fleet for trying the console.
var Sample = map[string]string{
	"research": "running", "checkout-flow-regression-test": "running", "scraper-1": "running", "scraper-2": "running",
	"inbox": "paused", "billing-report": "stopped",
}

func (f *Fleet) now() time.Time {
	if f.opts.Now != nil {
		return f.opts.Now()
	}
	return time.Now()
}

func (f *Fleet) wait(ctx context.Context, factor float64) error {
	if f.opts.Delay <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(time.Duration(float64(f.opts.Delay) * factor))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (f *Fleet) newDesktopLocked(name string) *desktop {
	d := &desktop{state: "running", created: f.now(),
		screen: screenState{name: name, hue: f.nextHue, cursorX: Width / 2, cursorY: Height / 2}}
	f.nextHue += 47
	f.desktops[name] = d
	return d
}

func notFound(name string) error { return fmt.Errorf("%w: %s", fleet.ErrNotFound, name) }

func notRunning(name string) error {
	return &smolvm.Error{Code: "SMOLVM_ERROR", Message: "machine '" + fleet.DesktopPrefix + name + "' is not running"}
}

func (f *Fleet) get(name string) (*desktop, error) {
	if err := fleet.ValidateName(name); err != nil {
		return nil, err
	}
	d := f.desktops[name]
	if d == nil {
		return nil, notFound(name)
	}
	return d, nil
}

func (f *Fleet) info(name string, d *desktop) fleet.Desktop {
	return fleet.Desktop{Name: name, Machine: fleet.DesktopPrefix + name, State: d.state, Profile: d.profile, Forkable: true}
}

// EnsureTemplate implements service.Fleet. The first one "builds" the template.
func (f *Fleet) EnsureTemplate(ctx context.Context) error {
	f.mu.Lock()
	missing := f.template == "missing"
	f.mu.Unlock()
	if missing {
		if err := f.wait(ctx, 3); err != nil {
			return err
		}
		f.mu.Lock()
		f.template = "running"
		f.mu.Unlock()
	}
	return nil
}

// WarmTemplate implements service.Fleet.
func (f *Fleet) WarmTemplate(ctx context.Context) error { return f.EnsureTemplate(ctx) }

// TemplateState implements service.Fleet.
func (f *Fleet) TemplateState(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.template, nil
}

// List implements service.Fleet.
func (f *Fleet) List(context.Context) ([]fleet.Desktop, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fleet.Desktop, 0, len(f.desktops))
	for n, d := range f.desktops {
		out = append(out, f.info(n, d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// CreateDesktop implements service.Fleet.
func (f *Fleet) CreateDesktop(ctx context.Context, name string) (fleet.Desktop, error) {
	return f.Create(ctx, name, fleet.CreateOptions{})
}

// Create implements service.Fleet.
func (f *Fleet) Create(ctx context.Context, name string, o fleet.CreateOptions) (fleet.Desktop, error) {
	if err := fleet.ValidateName(name); err != nil {
		return fleet.Desktop{}, err
	}
	f.mu.Lock()
	_, exists := f.desktops[name]
	_, hasProfile := f.profiles[o.Profile]
	f.mu.Unlock()
	if exists {
		return fleet.Desktop{}, fmt.Errorf("%w: %s", fleet.ErrExists, name)
	}
	if o.Profile != "" && !hasProfile {
		return fleet.Desktop{}, fmt.Errorf("%w: %s", fleet.ErrProfileNotFound, o.Profile)
	}
	if c, _ := f.Capacity(ctx); c.MoreThatFit == 0 {
		return fleet.Desktop{}, fmt.Errorf("%w: pause or delete a desktop first", fleet.ErrNoCapacity)
	}
	if err := f.EnsureTemplate(ctx); err != nil {
		return fleet.Desktop{}, err
	}
	if err := f.wait(ctx, 1); err != nil {
		return fleet.Desktop{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.desktops[name]; ok {
		return fleet.Desktop{}, fmt.Errorf("%w: %s", fleet.ErrExists, name)
	}
	d := f.newDesktopLocked(name)
	if o.Profile != "" {
		d.profile = o.Profile
		p := f.profiles[o.Profile]
		p.Desktops++
		f.profiles[o.Profile] = p
		d.screen.typed = []rune("(FROM PROFILE " + o.Profile + ") ")
	}
	return f.info(name, d), nil
}

// Delete implements service.Fleet.
func (f *Fleet) Delete(ctx context.Context, name string) error {
	f.mu.Lock()
	_, err := f.get(name)
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if err := f.wait(ctx, 0.5); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if d := f.desktops[name]; d != nil && d.profile != "" {
		if p, ok := f.profiles[d.profile]; ok {
			p.Desktops--
			f.profiles[d.profile] = p
		}
	}
	delete(f.desktops, name)
	return nil
}

func (f *Fleet) setState(ctx context.Context, name string, factor float64, from []string, to string) error {
	f.mu.Lock()
	d, err := f.get(name)
	if err == nil && len(from) > 0 && !contains(from, d.state) {
		err = fmt.Errorf("%s is %s", name, d.state)
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if err := f.wait(ctx, factor); err != nil {
		return err
	}
	f.mu.Lock()
	d.state = to
	f.mu.Unlock()
	return nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Start implements service.Fleet: it starts or resumes a desktop.
func (f *Fleet) Start(ctx context.Context, name string) error {
	f.mu.Lock()
	d, err := f.get(name)
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if d.state == "running" {
		return nil
	}
	if c, _ := f.Capacity(ctx); c.MoreThatFit == 0 {
		return fmt.Errorf("%w: pause or delete a desktop first", fleet.ErrNoCapacity)
	}
	return f.setState(ctx, name, 1, nil, "running")
}

// Stop implements service.Fleet.
func (f *Fleet) Stop(ctx context.Context, name string) error {
	return f.setState(ctx, name, 0.5, nil, "stopped")
}

// Sleep implements service.Fleet: demo desktops can always be paused.
func (f *Fleet) Sleep(ctx context.Context, name string) (string, error) {
	if err := f.setState(ctx, name, 0.7, []string{"running", "paused"}, "paused"); err != nil {
		return "", err
	}
	return "paused", nil
}

// Capacity implements service.Fleet, for a pretend computer.
func (f *Fleet) Capacity(context.Context) (fleet.Capacity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	lim := fleet.DefaultLimits()
	c := fleet.Capacity{Limits: lim, HostKnown: true}
	for _, d := range f.desktops {
		switch d.state {
		case "running":
			c.Running++
		case "paused":
			c.Paused++
		default:
			c.Stopped++
		}
	}
	used := int64(3<<30) + int64(c.Running)*(450<<20) // the computer's own use, and the desktops'
	avail := f.opts.HostMemBytes - used
	if avail < 0 {
		avail = 0
	}
	c.Host = host.Stats{TotalMemBytes: f.opts.HostMemBytes, AvailableMemBytes: avail, CPUs: 8, Load1: 0.4 + 0.3*float64(c.Running)}
	c.MoreThatFit = int((avail - lim.ReserveBytes) / lim.DesktopBytes)
	if c.MoreThatFit < 0 {
		c.MoreThatFit = 0
	}
	return c, nil
}

// PauseUnsupported implements service.Fleet.
func (f *Fleet) PauseUnsupported() string { return "" }

// ExecStdin implements service.Fleet: commands "run" and print what they were. A paused or
// stopped desktop wakes for them.
func (f *Fleet) ExecStdin(_ context.Context, name string, _ io.Reader, argv ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.get(name)
	if err != nil {
		return nil, err
	}
	d.state = "running" // like real desktops, it wakes for the command
	return []byte("demo: " + strings.Join(argv, " ") + "\n"), nil
}

// Usage implements service.Fleet with numbers that move a little.
func (f *Fleet) Usage(_ context.Context, name string) (fleet.Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.get(name)
	if err != nil {
		return fleet.Usage{}, err
	}
	if d.state != "running" {
		return fleet.Usage{}, notRunning(name)
	}
	busy := float64(d.screen.actions%7) * 4
	return fleet.Usage{CPUPercent: 3 + busy + rand.Float64()*6, MemUsedBytes: (380 << 20) + int64(rand.IntN(120))<<20,
		MemTotalBytes: 2 << 30}, nil
}

// Fork implements service.Fleet.
func (f *Fleet) Fork(ctx context.Context, from string, names ...string) ([]fleet.Desktop, error) {
	f.mu.Lock()
	src, err := f.get(from)
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if src.state != "running" {
		return nil, fmt.Errorf("%w: %s is %s", fleet.ErrNotForkable, from, src.state)
	}
	var out []fleet.Desktop
	for _, n := range names {
		d, err := f.Create(ctx, n, fleet.CreateOptions{})
		if err != nil {
			return out, err
		}
		f.mu.Lock()
		nd := f.desktops[n]
		nd.screen.typed = append([]rune(nil), src.screen.typed...)
		nd.screen.lastKey, nd.screen.actions = src.screen.lastKey, src.screen.actions
		f.mu.Unlock()
		out = append(out, d)
	}
	return out, nil
}

// SaveProfile implements service.Fleet.
func (f *Fleet) SaveProfile(ctx context.Context, desktop, profile string) (fleet.Profile, error) {
	if err := fleet.ValidateName(profile); err != nil {
		return fleet.Profile{}, err
	}
	f.mu.Lock()
	_, err := f.get(desktop)
	_, exists := f.profiles[profile]
	f.mu.Unlock()
	if err != nil {
		return fleet.Profile{}, err
	}
	if exists {
		return fleet.Profile{}, fmt.Errorf("%w: %s", fleet.ErrProfileExists, profile)
	}
	if err := f.wait(ctx, 1); err != nil {
		return fleet.Profile{}, err
	}
	p := fleet.Profile{Name: profile, Machine: "adf-profile-" + profile, From: desktop, Saved: f.now()}
	f.mu.Lock()
	f.profiles[profile] = p
	f.mu.Unlock()
	return p, nil
}

// Profiles implements service.Fleet.
func (f *Fleet) Profiles(context.Context) ([]fleet.Profile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fleet.Profile, 0, len(f.profiles))
	for _, p := range f.profiles {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// DeleteProfile implements service.Fleet.
func (f *Fleet) DeleteProfile(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.profiles[name]; !ok {
		return fmt.Errorf("%w: %s", fleet.ErrProfileNotFound, name)
	}
	delete(f.profiles, name)
	return nil
}

// Computer implements service.Fleet: actions change what the desktop's screen shows.
func (f *Fleet) Computer(name string) computer.Actions { return &actions{f: f, name: name} }

// RunAgents pretends agents are at work until ctx ends: every so often one acts on a running
// desktop, and its action goes to rec as the activity feed would show it. A nil rec only
// changes the screens.
func (f *Fleet) RunAgents(ctx context.Context, rec activity.Recorder, every time.Duration) {
	if every <= 0 {
		every = 900 * time.Millisecond
	}
	words := []string{"search flights to lisbon", "add to cart", "open invoice 4411", "compare prices",
		"fill shipping form", "export report", "check inbox", "read docs"}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		ds, _ := f.List(ctx)
		var running []string
		for _, d := range ds {
			if d.State == "running" {
				running = append(running, d.Name)
			}
		}
		if len(running) == 0 {
			continue
		}
		name := running[rand.IntN(len(running))]
		act := f.Computer(name)
		start := f.now()
		var action, detail string
		var err error
		switch rand.IntN(5) {
		case 0, 1:
			x, y := 140+rand.IntN(1000), 110+rand.IntN(520)
			action, detail = "click", fmt.Sprintf("(%d, %d)", x, y)
			err = act.Click(AsAgent(ctx), x, y, computer.Left)
		case 2:
			w := words[rand.IntN(len(words))] + " "
			action, detail = "type_text", fmt.Sprintf("%d characters", len(w))
			err = act.Type(AsAgent(ctx), w)
		case 3:
			action, detail = "scroll", "down 3"
			err = act.Scroll(AsAgent(ctx), 640, 400, computer.ScrollDown, 3)
		default:
			action = "screenshot"
			_, err = act.ScreenshotJPEG(AsAgent(ctx), 60)
		}
		if rand.IntN(25) == 0 { // now and then, a failure for the feed to show
			err = errors.New("element not found: #checkout")
		}
		if rec != nil {
			e := activity.Event{Time: start, Desktop: name, Source: activity.SourceAgent, Action: action, Detail: detail,
				OK: err == nil, DurationMS: 20 + int64(rand.IntN(400))}
			if err != nil {
				e.Error = err.Error()
			}
			rec.Record(e)
		}
	}
}

type agentKey struct{}

// AsAgent marks actions taken with ctx as an agent's: the screen says AGENT and draws its clicks
// in the desktop's colour, rather than YOU and white.
func AsAgent(ctx context.Context) context.Context { return context.WithValue(ctx, agentKey{}, true) }

func byAgent(ctx context.Context) bool { return ctx.Value(agentKey{}) != nil }
