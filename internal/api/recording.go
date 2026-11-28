package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/CodeGeek04/agent-desktop-fleet/internal/computer"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/recording"
	"github.com/CodeGeek04/agent-desktop-fleet/internal/service"
)

// withSource names who acts through each request, for recordings: the X-Adf-Source header
// an SDK sends, or "api".
func withSource(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		src := strings.TrimSpace(r.Header.Get("X-Adf-Source"))
		if src == "" {
			src = "api"
		}
		if len(src) > 40 {
			src = src[:40]
		}
		next.ServeHTTP(w, r.WithContext(recording.WithSource(r.Context(), src)))
	})
}

// Recording routes:
//
//	POST   /v1/desktops/{name}/recording {"note", "redact_text"}   start recording a desktop
//	DELETE /v1/desktops/{name}/recording                           stop, and return the recording
//	GET    /v1/recordings                                          every recording, newest first
//	GET    /v1/recordings/{id}                                     {"recording", "steps"}
//	GET    /v1/recordings/{id}/frames/{frame}                      a frame (JPEG)
//	GET    /v1/recordings/{id}/export                              a zip of the recording
//	DELETE /v1/recordings/{id}                                     remove it
func (s *Server) recordingRoutes(mux *http.ServeMux) {
	if s.opts.Recordings == nil {
		return
	}
	rs := s.opts.Recordings
	mux.HandleFunc("POST /v1/desktops/{name}/recording", s.onDesktop(func(ctx context.Context, name string, r *http.Request) (any, error) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		if err != nil {
			return nil, err
		}
		var o recording.StartOptions
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := unmarshal(body, &o); err != nil {
				return nil, fmt.Errorf("%w: send JSON like {\"note\": \"checkout flow\"}", computer.ErrInvalid)
			}
		}
		return rs.StartRecording(ctx, name, o)
	}))
	mux.HandleFunc("DELETE /v1/desktops/{name}/recording", s.onDesktop(func(ctx context.Context, name string, _ *http.Request) (any, error) {
		return rs.StopRecording(ctx, name)
	}))
	mux.HandleFunc("GET /v1/recordings", func(w http.ResponseWriter, r *http.Request) {
		list, err := rs.Recordings(r.Context())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"recordings": list})
	})
	mux.HandleFunc("GET /v1/recordings/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, steps, err := rs.Recording(r.Context(), r.PathValue("id"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, recordingBody{Recording: rec, Steps: steps})
	})
	mux.HandleFunc("GET /v1/recordings/{id}/frames/{frame}", func(w http.ResponseWriter, r *http.Request) {
		b, err := rs.RecordingFrame(r.Context(), r.PathValue("id"), "frames/"+r.PathValue("frame"))
		if err != nil {
			writeErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "private, max-age=86400")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /v1/recordings/{id}/export", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if _, _, err := rs.Recording(r.Context(), id); err != nil {
			writeErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+id+`.zip"`)
		_ = rs.ExportRecording(r.Context(), id, w) // a failure now can only cut the download short
	})
	mux.HandleFunc("DELETE /v1/recordings/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := rs.DeleteRecording(r.Context(), r.PathValue("id")); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

type recordingBody struct {
	Recording recording.Recording `json:"recording"`
	Steps     []recording.Step    `json:"steps"`
}

var _ service.Recordings = (*Client)(nil)

// StartRecording implements service.Recordings.
func (c *Client) StartRecording(ctx context.Context, desktop string, o recording.StartOptions) (recording.Recording, error) {
	var rec recording.Recording
	err := c.do(ctx, http.MethodPost, desktopPath(desktop, "/recording"), nil, o, &rec)
	return rec, err
}

// StopRecording implements service.Recordings.
func (c *Client) StopRecording(ctx context.Context, desktop string) (recording.Recording, error) {
	var rec recording.Recording
	err := c.do(ctx, http.MethodDelete, desktopPath(desktop, "/recording"), nil, nil, &rec)
	return rec, err
}

// Recordings implements service.Recordings.
func (c *Client) Recordings(ctx context.Context) ([]recording.Recording, error) {
	var out struct {
		Recordings []recording.Recording `json:"recordings"`
	}
	err := c.do(ctx, http.MethodGet, "/v1/recordings", nil, nil, &out)
	return out.Recordings, err
}

// Recording implements service.Recordings.
func (c *Client) Recording(ctx context.Context, id string) (recording.Recording, []recording.Step, error) {
	var out recordingBody
	err := c.do(ctx, http.MethodGet, "/v1/recordings/"+url.PathEscape(id), nil, nil, &out)
	return out.Recording, out.Steps, err
}

// RecordingFrame implements service.Recordings.
func (c *Client) RecordingFrame(ctx context.Context, id, frame string) ([]byte, error) {
	var b []byte
	err := c.download(ctx, "/v1/recordings/"+url.PathEscape(id)+"/frames/"+url.PathEscape(strings.TrimPrefix(frame, "frames/")),
		func(r io.Reader) error {
			var err error
			b, err = io.ReadAll(io.LimitReader(r, 64<<20))
			return err
		})
	return b, err
}

// DeleteRecording implements service.Recordings.
func (c *Client) DeleteRecording(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/v1/recordings/"+url.PathEscape(id), nil, nil, nil)
}

// ExportRecording implements service.Recordings.
func (c *Client) ExportRecording(ctx context.Context, id string, w io.Writer) error {
	return c.download(ctx, "/v1/recordings/"+url.PathEscape(id)+"/export", func(r io.Reader) error {
		_, err := io.Copy(w, r)
		return err
	})
}

// download GETs path and hands the body of a successful response to read.
func (c *Client) download(ctx context.Context, path string, read func(io.Reader) error) error {
	req, err := c.newRequest(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("reach the adf daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return readError(resp)
	}
	return read(resp.Body)
}
