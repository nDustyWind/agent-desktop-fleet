package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/fleet"
)

// Fork and profile routes:
//
//	POST   /v1/desktops/{name}/fork {"names": [...]}   running copies of a desktop
//	GET    /v1/profiles                                saved profiles
//	POST   /v1/profiles {"name", "desktop"}            save a desktop as a profile
//	DELETE /v1/profiles/{name}                         remove a profile
func (s *Server) forkRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/desktops/{name}/fork", s.progress(func(ctx context.Context, r *http.Request) (any, error) {
		var body struct {
			Names []string `json:"names"`
		}
		if err := decodeBody(r, &body); err != nil || len(body.Names) == 0 {
			return nil, fmt.Errorf("%w: send JSON like {\"names\": [\"b\", \"c\"]}", computer.ErrInvalid)
		}
		ds, err := s.opts.Fleet.Fork(ctx, r.PathValue("name"), body.Names...)
		return map[string]any{"desktops": ds}, err
	}))
	mux.HandleFunc("GET /v1/profiles", func(w http.ResponseWriter, r *http.Request) {
		ps, err := s.opts.Fleet.Profiles(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"profiles": ps})
	})
	mux.HandleFunc("POST /v1/profiles", s.progress(func(ctx context.Context, r *http.Request) (any, error) {
		var body struct {
			Name    string `json:"name"`
			Desktop string `json:"desktop"`
		}
		if err := decodeBody(r, &body); err != nil || body.Name == "" || body.Desktop == "" {
			return nil, fmt.Errorf("%w: send JSON like {\"name\": \"shop-login\", \"desktop\": \"a\"}", computer.ErrInvalid)
		}
		return s.opts.Fleet.SaveProfile(ctx, body.Desktop, body.Name)
	}))
	mux.HandleFunc("DELETE /v1/profiles/{name}", s.simple(func(ctx context.Context, name string) error {
		return s.opts.Fleet.DeleteProfile(ctx, name)
	}))
}

func decodeBody(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(v)
}

// Create implements service.Fleet.
func (c *Client) Create(ctx context.Context, name string, opts fleet.CreateOptions) (fleet.Desktop, error) {
	var d fleet.Desktop
	err := c.doProgress(ctx, http.MethodPost, "/v1/desktops", map[string]string{"name": name, "profile": opts.Profile}, &d)
	return d, err
}

// Fork implements service.Fleet.
func (c *Client) Fork(ctx context.Context, from string, names ...string) ([]fleet.Desktop, error) {
	var out struct {
		Desktops []fleet.Desktop `json:"desktops"`
	}
	err := c.doProgress(ctx, http.MethodPost, desktopPath(from, "/fork"), map[string]any{"names": names}, &out)
	return out.Desktops, err
}

// SaveProfile implements service.Fleet.
func (c *Client) SaveProfile(ctx context.Context, desktop, profile string) (fleet.Profile, error) {
	var p fleet.Profile
	err := c.doProgress(ctx, http.MethodPost, "/v1/profiles", map[string]string{"name": profile, "desktop": desktop}, &p)
	return p, err
}

// Profiles implements service.Fleet.
func (c *Client) Profiles(ctx context.Context) ([]fleet.Profile, error) {
	var out struct {
		Profiles []fleet.Profile `json:"profiles"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/profiles", nil, nil, &out)
	return out.Profiles, err
}

// DeleteProfile implements service.Fleet.
func (c *Client) DeleteProfile(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/v1/profiles/"+url.PathEscape(name), nil, nil, nil)
}
