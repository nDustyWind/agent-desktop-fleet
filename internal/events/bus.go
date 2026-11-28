// Package events is the daemon's event bus. Every action on a desktop, from any front end,
// is recorded once: appended to the activity log (which older consoles and tools read),
// remembered as the desktop's latest activity (which the idle pauser uses), and pushed to
// live subscribers such as the console's event stream.
package events

import (
	"sync"
	"time"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/activity"
)

// Bus fans events out. It implements activity.Recorder and is safe for concurrent use.
type Bus struct {
	// Log, when set, receives every event.
	Log *activity.Log

	mu     sync.Mutex
	last   map[string]time.Time
	subs   map[int]chan activity.Event
	nextID int
}

var _ activity.Recorder = (*Bus)(nil)

// Record implements activity.Recorder.
func (b *Bus) Record(e activity.Event) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	if b.Log != nil {
		_ = b.Log.Append(e)
	}
	b.mu.Lock()
	b.touchLocked(e.Desktop, e.Time)
	for _, ch := range b.subs {
		select {
		case ch <- e:
		default: // a slow subscriber misses events rather than holding up actions
		}
	}
	b.mu.Unlock()
}

// Touch marks a desktop as used now without recording an event, for API calls (such as a
// screenshot from an SDK) that should keep a desktop from being paused as idle.
func (b *Bus) Touch(desktop string) {
	b.mu.Lock()
	b.touchLocked(desktop, time.Now())
	b.mu.Unlock()
}

func (b *Bus) touchLocked(desktop string, t time.Time) {
	if desktop == "" {
		return
	}
	if b.last == nil {
		b.last = map[string]time.Time{}
	}
	if t.After(b.last[desktop]) {
		b.last[desktop] = t
	}
}

// LastActive returns each desktop's latest activity.
func (b *Bus) LastActive() map[string]time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]time.Time, len(b.last))
	for k, v := range b.last {
		out[k] = v
	}
	return out
}

// Seed loads latest activity from the log, so a restarted daemon does not treat every
// desktop as idle since it was created.
func (b *Bus) Seed() {
	if b.Log == nil {
		return
	}
	last, _ := activity.LastActive(b.Log.Path)
	b.mu.Lock()
	for d, t := range last {
		b.touchLocked(d, t)
	}
	b.mu.Unlock()
}

// Subscribe returns a channel of new events and a function that ends the subscription.
func (b *Bus) Subscribe(buffer int) (<-chan activity.Event, func()) {
	ch := make(chan activity.Event, buffer)
	b.mu.Lock()
	if b.subs == nil {
		b.subs = map[int]chan activity.Event{}
	}
	id := b.nextID
	b.nextID++
	b.subs[id] = ch
	b.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, id)
			b.mu.Unlock()
			close(ch)
		})
	}
}
