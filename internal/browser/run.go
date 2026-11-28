package browser

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// MaxRunURLs caps one run, so a mistake cannot queue an unbounded job.
const MaxRunURLs = 10000

// Run loads every URL in its own tab, spread over the desktops with up to Concurrency tabs
// at once in each, and extracts from each page. Each URL gets a fresh context (its own
// cookies and proxy) unless Shared is set. A URL that fails is retried, with the next
// proxy when there are several. Progress goes to the context's progress function.
func (m *Manager) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	start := time.Now()
	if len(req.Desktops) == 0 {
		return RunResult{}, fmt.Errorf("%w: run needs at least one desktop", ErrBadInput)
	}
	if len(req.URLs) == 0 {
		return RunResult{}, fmt.Errorf("%w: run needs at least one URL", ErrBadInput)
	}
	if len(req.URLs) > MaxRunURLs {
		return RunResult{}, fmt.Errorf("%w: %d URLs is more than %d; split the run", ErrBadInput, len(req.URLs), MaxRunURLs)
	}
	for _, u := range req.URLs {
		if _, err := normalizeURL(u); err != nil {
			return RunResult{}, err
		}
	}
	proxies := req.Proxies
	if req.Proxy != "" {
		proxies = append([]string{req.Proxy}, proxies...)
	}
	if req.Shared && len(proxies) > 0 {
		return RunResult{}, fmt.Errorf("%w: shared runs use the default profile, which has no proxy; drop shared or the proxy", ErrBadInput)
	}
	for _, p := range proxies {
		if _, _, _, _, err := proxySettings(p); err != nil {
			return RunResult{}, err
		}
	}
	if req.Extract != nil && req.Extract.Format == "" {
		req.Extract.Format = FormatText
	}
	conc := req.Concurrency
	if conc <= 0 {
		conc = 4
	}
	conc = min(conc, 32)
	retries := 1
	if req.Retries != nil {
		retries = max(0, min(*req.Retries, 5))
	}
	timeout := timeoutOr(req.TimeoutMS, 45*time.Second)

	// Connect to every desktop first, so a desktop that is down fails the run at once
	// instead of failing a share of the URLs.
	for _, d := range req.Desktops {
		if _, err := m.session(ctx, d); err != nil {
			return RunResult{}, err
		}
	}

	items := make([]RunItem, len(req.URLs))
	jobs := make(chan int)
	var done atomic.Int32
	var proxyTurn atomic.Uint64
	var wg sync.WaitGroup
	for _, d := range req.Desktops {
		for range conc {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					item := RunItem{URL: req.URLs[i], Desktop: d}
					t0 := time.Now()
					for attempt := 0; attempt <= retries; attempt++ {
						item.Attempts = attempt + 1
						proxy := ""
						if len(proxies) > 0 {
							proxy = proxies[proxyTurn.Add(1)%uint64(len(proxies))]
						}
						err := m.runOne(ctx, d, proxy, req, timeout, &item)
						if err == nil {
							item.OK, item.Error = true, ""
							break
						}
						item.Error = err.Error()
						if ctx.Err() != nil || errors.Is(err, ErrBadInput) {
							break
						}
					}
					item.MS = time.Since(t0).Milliseconds()
					items[i] = item
					n := done.Add(1)
					status := "ok"
					if !item.OK {
						status = "failed: " + item.Error
					}
					progress(ctx, "%d/%d %s %s", n, len(req.URLs), item.URL, status)
				}
			}()
		}
	}
feed:
	for i := range req.URLs {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()

	res := RunResult{Items: items, MS: time.Since(start).Milliseconds()}
	for i := range res.Items {
		if res.Items[i].URL == "" { // never started: the run was cancelled
			res.Items[i] = RunItem{URL: req.URLs[i], Error: "cancelled"}
		}
		if res.Items[i].OK {
			res.OK++
		} else {
			res.Failed++
		}
	}
	return res, ctx.Err()
}

func (m *Manager) runOne(ctx context.Context, desktop, proxy string, req RunRequest, timeout time.Duration, item *RunItem) error {
	s, err := m.session(ctx, desktop)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cid := ""
	if !req.Shared {
		bc, err := s.newContext(ctx, ContextRequest{Proxy: proxy}, true)
		if err != nil {
			return err
		}
		cid = bc.id
	}
	p, err := s.createPage(ctx, cid)
	if err != nil {
		if cid != "" {
			_ = s.disposeContext(context.WithoutCancel(ctx), cid)
		}
		return err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.closePage(cctx, p)
	}()
	p.act.Lock()
	defer p.act.Unlock()
	if err := s.navigate(ctx, p, item.URL, req.Wait, timeout); err != nil {
		return err
	}
	var nav struct {
		Status int    `json:"status"`
		URL    string `json:"url"`
		Title  string `json:"title"`
	}
	_ = s.eval(ctx, p, `(() => { const n = performance.getEntriesByType('navigation')[0];
		return {status: n && n.responseStatus || 0, url: location.href, title: document.title}; })()`, &nav)
	item.Status, item.FinalURL, item.Title = nav.Status, nav.URL, nav.Title
	if req.WaitFor != "" {
		if err := s.waitFor(ctx, p, ActRequest{Selector: req.WaitFor}, time.Until(deadline(ctx))); err != nil {
			return err
		}
	}
	if nav.Status >= 400 {
		return fmt.Errorf("HTTP %d", nav.Status)
	}
	if req.Extract != nil {
		ex, err := s.extract(ctx, p, *req.Extract)
		if err != nil {
			return err
		}
		item.Data = ex.Data
	}
	if req.Snapshot {
		snap, err := s.snapshot(ctx, p, SnapshotRequest{})
		if err != nil {
			return err
		}
		item.Snapshot = snap.Text
	}
	return nil
}

func deadline(ctx context.Context) time.Time {
	if d, ok := ctx.Deadline(); ok {
		return d
	}
	return time.Now().Add(30 * time.Second)
}
