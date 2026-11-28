package smolvm

import (
	"maps"
	"time"
)

// smolvm's API does not report labels, and adf finds its machines by label. So labels come
// from the CLI's list, and API lists reuse them while they are known to be current: every
// change adf makes (create, branch, label, delete) forgets the machine's entry, a machine
// the cache has not seen sends the next list to the CLI, and the cache is refreshed at
// least every labelsMaxAge in case something else changed a label.
const labelsMaxAge = 30 * time.Second

type labelEntry struct {
	createdAt int64 // tells a machine from an older one of the same name
	labels    map[string]string
}

func (c *Client) rememberLabels(ms []Machine) {
	cache := make(map[string]labelEntry, len(ms))
	for _, m := range ms {
		cache[m.Name] = labelEntry{createdAt: m.CreatedAt, labels: maps.Clone(m.Labels)}
	}
	c.labelsMu.Lock()
	c.labels, c.labelsAt = cache, time.Now()
	c.labelsMu.Unlock()
}

func (c *Client) forgetLabels(name string) {
	c.labelsMu.Lock()
	delete(c.labels, name)
	c.labelsMu.Unlock()
}

// withLabels fills in the labels of machines from an API list. ok is false when a machine's
// labels are not known, or the cache is too old to trust.
func (c *Client) withLabels(ms []apiMachine) ([]Machine, bool) {
	c.labelsMu.Lock()
	defer c.labelsMu.Unlock()
	if c.labels == nil || time.Since(c.labelsAt) > labelsMaxAge {
		return nil, false
	}
	out := make([]Machine, len(ms))
	for i, am := range ms {
		e, ok := c.labels[am.Name]
		if !ok || e.createdAt != am.CreatedAt {
			return nil, false
		}
		m := am.machine()
		m.Labels = maps.Clone(e.labels)
		out[i] = m
	}
	return out, true
}
