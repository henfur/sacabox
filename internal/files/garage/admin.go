// Package garage talks to the sacabox-owned Garage: its admin API v2 (hand-written, JSON over
// net/http) and its S3 API (aws-sdk-go-v2 service/s3), both over Unix sockets.
package garage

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
	"time"
)

// unixClient returns an HTTP client whose every connection goes to the socket at path.
func unixClient(path string) *http.Client {
	var d net.Dialer
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "unix", path)
		},
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}}
}

// Admin is a client for Garage's admin API v2.
type Admin struct {
	c     *http.Client
	token string
}

func NewAdmin(socket, token string) *Admin { return &Admin{c: unixClient(socket), token: token} }

// APIError is an error answered by the admin API.
type APIError struct {
	Status int
	Code   string
	Msg    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("garage admin: %d %s: %s", e.Status, e.Code, e.Msg)
}

// IsNotFound reports whether err is a 404 from the admin API.
func IsNotFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func (a *Admin) call(ctx context.Context, method, endpoint string, query url.Values, in, out any) error {
	u := "http://localhost/v2/" + endpoint
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.c.Do(req)
	if err != nil {
		return &Unavailable{Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return &Unavailable{Err: err}
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		if resp.StatusCode == http.StatusServiceUnavailable {
			return &Unavailable{Err: &APIError{Status: resp.StatusCode, Code: e.Code, Msg: e.Message}}
		}
		return &APIError{Status: resp.StatusCode, Code: e.Code, Msg: e.Message}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("garage admin %s: %w", endpoint, err)
	}
	return nil
}

// Unavailable wraps errors that mean Garage could not be reached or is not serving.
type Unavailable struct{ Err error }

func (e *Unavailable) Error() string { return "garage unavailable: " + e.Err.Error() }
func (e *Unavailable) Unwrap() error { return e.Err }

type Node struct {
	ID            string     `json:"id"`
	IsUp          bool       `json:"isUp"`
	DataPartition *Partition `json:"dataPartition"`
}

// Partition is the free and total space of the filesystem holding data_dir.
type Partition struct {
	Available int64 `json:"available"`
	Total     int64 `json:"total"`
}

type ClusterStatus struct {
	LayoutVersion int64  `json:"layoutVersion"`
	Nodes         []Node `json:"nodes"`
}

func (a *Admin) ClusterStatus(ctx context.Context) (*ClusterStatus, error) {
	var s ClusterStatus
	return &s, a.call(ctx, http.MethodGet, "GetClusterStatus", nil, nil, &s)
}

type Role struct {
	ID       string   `json:"id"`
	Zone     string   `json:"zone"`
	Capacity *int64   `json:"capacity"`
	Tags     []string `json:"tags"`
}

type Layout struct {
	Version           int64  `json:"version"`
	Roles             []Role `json:"roles"`
	StagedRoleChanges []Role `json:"stagedRoleChanges"`
}

func (a *Admin) Layout(ctx context.Context) (*Layout, error) {
	var l Layout
	return &l, a.call(ctx, http.MethodGet, "GetClusterLayout", nil, nil, &l)
}

// SetRole stages a role for one node and applies it as the next layout version.
func (a *Admin) SetRole(ctx context.Context, current int64, r Role) error {
	if err := a.call(ctx, http.MethodPost, "UpdateClusterLayout", nil, map[string]any{"roles": []Role{r}}, nil); err != nil {
		return err
	}
	return a.call(ctx, http.MethodPost, "ApplyClusterLayout", nil, map[string]any{"version": current + 1}, nil)
}

type Key struct {
	ID     string `json:"accessKeyId"`
	Name   string `json:"name"`
	Secret string `json:"secretAccessKey"`
}

type KeyListItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (a *Admin) ListKeys(ctx context.Context) ([]KeyListItem, error) {
	var ks []KeyListItem
	return ks, a.call(ctx, http.MethodGet, "ListKeys", nil, nil, &ks)
}

// KeyInfo looks a key up without its secret.
func (a *Admin) KeyInfo(ctx context.Context, id string) (*Key, error) {
	var k Key
	return &k, a.call(ctx, http.MethodGet, "GetKeyInfo", url.Values{"id": {id}}, nil, &k)
}

func (a *Admin) CreateKey(ctx context.Context, name string) (*Key, error) {
	var k Key
	return &k, a.call(ctx, http.MethodPost, "CreateKey", nil, map[string]any{"name": name}, &k)
}

func (a *Admin) DeleteKey(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPost, "DeleteKey", url.Values{"id": {id}}, nil, nil)
}

type BucketListItem struct {
	ID            string   `json:"id"`
	GlobalAliases []string `json:"globalAliases"`
}

func (a *Admin) ListBuckets(ctx context.Context) ([]BucketListItem, error) {
	var bs []BucketListItem
	return bs, a.call(ctx, http.MethodGet, "ListBuckets", nil, nil, &bs)
}

type Quotas struct {
	MaxSize    *int64 `json:"maxSize"`
	MaxObjects *int64 `json:"maxObjects"`
}

type BucketKey struct {
	ID          string `json:"accessKeyId"`
	Permissions struct {
		Read  bool `json:"read"`
		Write bool `json:"write"`
		Owner bool `json:"owner"`
	} `json:"permissions"`
}

type Bucket struct {
	ID            string      `json:"id"`
	GlobalAliases []string    `json:"globalAliases"`
	Quotas        Quotas      `json:"quotas"`
	Keys          []BucketKey `json:"keys"`
	Objects       int64       `json:"objects"`
	Bytes         int64       `json:"bytes"`
}

func (a *Admin) BucketByAlias(ctx context.Context, alias string) (*Bucket, error) {
	var b Bucket
	return &b, a.call(ctx, http.MethodGet, "GetBucketInfo", url.Values{"globalAlias": {alias}}, nil, &b)
}

func (a *Admin) CreateBucket(ctx context.Context, alias string) (*Bucket, error) {
	var b Bucket
	return &b, a.call(ctx, http.MethodPost, "CreateBucket", nil, map[string]any{"globalAlias": alias}, &b)
}

func (a *Admin) SetQuotas(ctx context.Context, id string, maxSize, maxObjects int64) error {
	q := Quotas{MaxSize: &maxSize, MaxObjects: &maxObjects}
	return a.call(ctx, http.MethodPost, "UpdateBucket", url.Values{"id": {id}}, map[string]any{"quotas": q}, nil)
}

func (a *Admin) DeleteBucket(ctx context.Context, id string) error {
	return a.call(ctx, http.MethodPost, "DeleteBucket", url.Values{"id": {id}}, nil, nil)
}

// AllowReadWrite grants a key read and write (never owner) on one bucket.
func (a *Admin) AllowReadWrite(ctx context.Context, bucketID, keyID string) error {
	return a.call(ctx, http.MethodPost, "AllowBucketKey", nil, map[string]any{
		"bucketId": bucketID, "accessKeyId": keyID,
		"permissions": map[string]bool{"read": true, "write": true, "owner": false},
	}, nil)
}
