package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"

	"sacabox/internal/files/service"
)

// Client is the CLI side of the control API.
type Client struct {
	Socket string
	// User is named in the permission-denied hint.
	User string
	c    *http.Client
}

func NewClient(socket, user string) *Client {
	var d net.Dialer
	return &Client{Socket: socket, User: user, c: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "unix", socket)
		},
	}}}
}

// APIError is an error answered by sacabox-files.
type APIError struct {
	Status int
	Code   string `json:"error"`
	Msg    string `json:"message"`
}

func (e *APIError) Error() string { return e.Msg }

// ObjectPath builds the escaped API path of a key: each component percent-encoded on its own.
func ObjectPath(name, key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "/v1/compartments/" + url.PathEscape(name) + "/objects/" + strings.Join(parts, "/")
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body io.Reader, size int64) (*http.Response, error) {
	u := "http://sacabox-files" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if size >= 0 && body != nil {
		req.ContentLength = size
	}
	resp, err := c.c.Do(req)
	if err != nil {
		return nil, c.socketErr(err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		e := &APIError{Status: resp.StatusCode}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(data, e) != nil || e.Code == "" {
			e.Code, e.Msg = "internal", fmt.Sprintf("sacabox-files answered %s", resp.Status)
		}
		return nil, e
	}
	return resp, nil
}

// socketErr explains the usual reasons the control socket can't be used.
func (c *Client) socketErr(err error) error {
	switch {
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return &APIError{Status: 503, Code: "unavailable",
			Msg: "sacabox-files is not running (systemctl status sacabox-files)"}
	case errors.Is(err, syscall.EACCES):
		return &APIError{Status: 403, Code: "forbidden",
			Msg: fmt.Sprintf("permission denied on %s: is %s in group sacabox-files-users? (log in again after the first switch that enables files)", c.Socket, c.User)}
	}
	return err
}

func (c *Client) json(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	size := int64(-1)
	if in != nil {
		b, err := encodeJSON(in)
		if err != nil {
			return err
		}
		body, size = bytes.NewReader(b), int64(len(b))
	}
	resp, err := c.do(ctx, method, path, query, body, size)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// encodeJSON encodes without HTML escaping: '<', '>' and '&' in keys would otherwise take six
// bytes each, and maxEntries keys of 400 bytes must stay within the 16 MiB body limit (D-70).
func encodeJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

func (c *Client) Compartments(ctx context.Context) ([]service.Info, error) {
	var out []service.Info
	return out, c.json(ctx, http.MethodGet, "/v1/compartments", nil, nil, &out)
}

func (c *Client) List(ctx context.Context, name, prefix, after string, recursive bool) (*service.Listing, error) {
	q := url.Values{"prefix": {prefix}, "limit": {"1000"}}
	if after != "" {
		q.Set("after", after)
	}
	if recursive {
		q.Set("recursive", "true")
	}
	var out service.Listing
	return &out, c.json(ctx, http.MethodGet, "/v1/compartments/"+url.PathEscape(name)+"/objects", q, nil, &out)
}

// Get streams an object; the caller closes the body.
func (c *Client) Get(ctx context.Context, name, key string) (io.ReadCloser, int64, error) {
	resp, err := c.do(ctx, http.MethodGet, ObjectPath(name, key), nil, nil, -1)
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

// Put uploads size bytes of r (size -1: unknown length).
func (c *Client) Put(ctx context.Context, name, key string, r io.Reader, size int64, force bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "true")
	}
	resp, err := c.do(ctx, http.MethodPut, ObjectPath(name, key), q, r, size)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (c *Client) Delete(ctx context.Context, name, key string, recursive bool) (*service.DeleteResult, error) {
	q := url.Values{}
	if recursive {
		q.Set("recursive", "true")
	}
	var out service.DeleteResult
	return &out, c.json(ctx, http.MethodDelete, ObjectPath(name, key), q, nil, &out)
}

func (c *Client) Copy(ctx context.Context, req service.CopyRequest) (*service.CopyResult, error) {
	var out service.CopyResult
	return &out, c.json(ctx, http.MethodPost, "/v1/copy", nil, req, &out)
}

func (c *Client) Purge(ctx context.Context, name, confirm string) (*service.PurgeResult, error) {
	var out service.PurgeResult
	return &out, c.json(ctx, http.MethodPost, "/v1/compartments/"+url.PathEscape(name)+"/purge", nil,
		map[string]string{"confirm": confirm}, &out)
}

func (c *Client) Push(ctx context.Context, name string, req service.PushRequest) (*service.PushResult, error) {
	var out service.PushResult
	return &out, c.json(ctx, http.MethodPost, "/v1/compartments/"+url.PathEscape(name)+"/push", nil, req, &out)
}

func (c *Client) Collect(ctx context.Context, name string, keep bool) (*service.CollectResult, error) {
	var out service.CollectResult
	return &out, c.json(ctx, http.MethodPost, "/v1/compartments/"+url.PathEscape(name)+"/collect", nil,
		map[string]bool{"keep": keep}, &out)
}

// Login asks for a single-use UI login code for path; the url carries the code, the id does not.
func (c *Client) Login(ctx context.Context, path string) (*LoginGrant, error) {
	var out LoginGrant
	return &out, c.json(ctx, http.MethodPost, "/v1/login", nil, map[string]string{"path": path}, &out)
}

// LoginState reports whether the code of a login id is pending, used or expired.
func (c *Client) LoginState(ctx context.Context, id string) (string, error) {
	var out struct {
		State string `json:"state"`
	}
	err := c.json(ctx, http.MethodGet, "/v1/login/"+url.PathEscape(id), nil, nil, &out)
	return out.State, err
}

// Code returns the API error code of err, or "".
func Code(err error) string {
	var e *APIError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
