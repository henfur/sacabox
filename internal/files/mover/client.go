package mover

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"

	"sacabox/internal/files/peercred"
)

// maxReply bounds a JSON answer of the mover: lists of at most maxEntries paths.
const maxReply = 32 << 20

// Client is sacabox-files' side of the mover RPC. It talks only to a peer running as the
// mover's uid, checked with SO_PEERCRED on every connection.
type Client struct {
	c *http.Client
}

func NewClient(socket string, moverUID uint32) *Client {
	var d net.Dialer
	return &Client{c: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := d.DialContext(ctx, "unix", socket)
			if err != nil {
				return nil, err
			}
			if uid, err := peercred.UID(conn); err != nil || uid != moverUID {
				conn.Close()
				return nil, fmt.Errorf("%s is not served by the mover's user (uid %d)", socket, moverUID)
			}
			return conn, nil
		},
	}}}
}

var errUnavailable = &Error{Code: "unavailable", Msg: "sacabox-files-mover is not running (systemctl status sacabox-files-mover)"}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://sacabox-files-mover"+path, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EACCES) {
			return nil, errUnavailable
		}
		return nil, &Error{Code: "unavailable", Msg: "sacabox-files-mover: " + err.Error()}
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		e := &Error{}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(data, e) != nil || e.Code == "" {
			return nil, &Error{Code: "internal", Msg: "sacabox-files-mover answered " + resp.Status}
		}
		return nil, e
	}
	return resp, nil
}

func (c *Client) json(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		// no HTML escaping, like the control API's clients (D-70)
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(in); err != nil {
			return err
		}
		body = bytes.NewReader(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	}
	resp, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, maxReply)).Decode(out)
}

func rpcPath(op, name string) string { return "/v1/" + op + "/" + url.PathEscape(name) }

// Status reports whether the machine's instance is running.
func (c *Client) Status(ctx context.Context, name string) (bool, error) {
	var out StatusResult
	err := c.json(ctx, http.MethodGet, rpcPath("status", name), nil, &out)
	return out.Running, err
}

// Push streams a push tar into the machine's inbox.
func (c *Client) Push(ctx context.Context, name string, tar io.Reader) (*PushResult, error) {
	resp, err := c.do(ctx, http.MethodPost, rpcPath("push", name), tar)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out PushResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxReply)).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Collection is a running collect: the guest's tar stream, then its report.
type Collection struct {
	Body io.ReadCloser
	resp *http.Response
}

// maxTail bounds what may follow the end of the tar archive: the record padding of `tar -c`
// (10 KiB for GNU tar) and not much more.
const maxTail = 1 << 20

// Report returns the trailer once the archive was read: it drains the rest of the body (at
// most maxTail bytes) to reach it.
func (c *Collection) Report() (*Report, error) {
	n, err := io.Copy(io.Discard, io.LimitReader(c.Body, maxTail+1))
	if err != nil {
		return nil, err
	}
	if n > maxTail {
		return nil, errors.New("collect stream: data after the end of the archive")
	}
	raw := c.resp.Trailer.Get(ReportTrailer)
	if raw == "" {
		return nil, errors.New("collect stream ended without a report")
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	var r Report
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Collect starts reading the machine's outbox. Closing Body (or cancelling ctx) stops the
// guest's tar.
func (c *Client) Collect(ctx context.Context, name string) (*Collection, error) {
	resp, err := c.do(ctx, http.MethodPost, rpcPath("collect", name), nil)
	if err != nil {
		return nil, err
	}
	return &Collection{Body: resp.Body, resp: resp}, nil
}

// Clear removes collected files from the outbox, unless they changed since they were read.
func (c *Client) Clear(ctx context.Context, name string, files []ClearFile) (*ClearResult, error) {
	var out ClearResult
	if err := c.json(ctx, http.MethodPost, rpcPath("clear", name), map[string]any{"files": files}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
