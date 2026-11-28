package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/egress"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

// Egress routes:
//
//	GET    /v1/desktops/{name}/egress          status
//	PUT    /v1/desktops/{name}/egress          replace the rules (egress.Rules), then status
//	DELETE /v1/desktops/{name}/egress          remove the rules
//	GET    /v1/desktops/{name}/egress/flows?n= recent connections, newest first
func (s *Server) egressRoutes(mux *http.ServeMux) {
	if s.opts.Egress == nil {
		return
	}
	e := s.opts.Egress
	mux.HandleFunc("GET /v1/desktops/{name}/egress", s.onDesktop(func(ctx context.Context, name string, _ *http.Request) (any, error) {
		return e.EgressStatus(ctx, name)
	}))
	mux.HandleFunc("PUT /v1/desktops/{name}/egress", s.progress(s.desktopBody(func(ctx context.Context, name string, _ *http.Request, body []byte) (any, error) {
		var r egress.Rules
		if err := unmarshal(body, &r); err != nil {
			return nil, err
		}
		return e.SetEgress(ctx, name, r)
	})))
	mux.HandleFunc("DELETE /v1/desktops/{name}/egress", s.progress(s.desktopBody(func(ctx context.Context, name string, _ *http.Request, _ []byte) (any, error) {
		return nil, e.ClearEgress(ctx, name)
	})))
	mux.HandleFunc("GET /v1/desktops/{name}/egress/flows", s.onDesktop(func(ctx context.Context, name string, r *http.Request) (any, error) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		flows, err := e.EgressFlows(ctx, name, n)
		return map[string]any{"flows": flows}, err
	}))
}

var _ service.Egress = (*Client)(nil)

// EgressStatus implements service.Egress.
func (c *Client) EgressStatus(ctx context.Context, desktop string) (service.EgressStatus, error) {
	var st service.EgressStatus
	err := c.do(ctx, http.MethodGet, desktopPath(desktop, "/egress"), nil, nil, &st)
	return st, err
}

// SetEgress implements service.Egress.
func (c *Client) SetEgress(ctx context.Context, desktop string, r egress.Rules) (service.EgressStatus, error) {
	var st service.EgressStatus
	err := c.doProgress(ctx, http.MethodPut, desktopPath(desktop, "/egress"), r, &st)
	return st, err
}

// ClearEgress implements service.Egress.
func (c *Client) ClearEgress(ctx context.Context, desktop string) error {
	return c.doProgress(ctx, http.MethodDelete, desktopPath(desktop, "/egress"), nil, nil)
}

// EgressFlows implements service.Egress.
func (c *Client) EgressFlows(ctx context.Context, desktop string, n int) ([]egress.Flow, error) {
	var out struct {
		Flows []egress.Flow `json:"flows"`
	}
	q := url.Values{}
	if n > 0 {
		q.Set("n", strconv.Itoa(n))
	}
	err := c.do(ctx, http.MethodGet, desktopPath(desktop, "/egress/flows"), q, nil, &out)
	return out.Flows, err
}
