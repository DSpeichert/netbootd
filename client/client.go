// Package client talks to netbootd's HTTP API, for the ctl commands and the
// dashboard.
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/DSpeichert/netbootd/api"
	"github.com/DSpeichert/netbootd/discovery"
	"github.com/DSpeichert/netbootd/events"
	"github.com/DSpeichert/netbootd/manifest"
)

// maxResponseBytes bounds what the client reads of one response.
const maxResponseBytes = 64 << 20

// Timeout bounds a request whose context has no deadline; a long poll
// gets its wait more.
const Timeout = 30 * time.Second

// Client is a netbootd API client.
type Client struct {
	// BaseURL is the API's URL, such as http://127.0.0.1:8081.
	BaseURL string
	// Authorization is sent as the Authorization header if not empty: the
	// server's api.authorization, such as "Bearer <token>".
	Authorization string
	HTTP          *http.Client
}

// New makes a client for baseURL. caFile, if not empty, is a PEM file of
// certificates to trust for an https API (such as its self-signed one).
func New(baseURL, authorization, caFile string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("API URL %q: want http(s)://host:port", baseURL)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // the API is reached directly, not through $HTTP_PROXY
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s: no PEM certificates", caFile)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &Client{
		BaseURL:       strings.TrimRight(baseURL, "/"),
		Authorization: authorization,
		HTTP:          &http.Client{Transport: transport},
	}, nil
}

// Error is an HTTP error the API answered with.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return http.StatusText(e.Status)
	}
	return fmt.Sprintf("%s: %s", http.StatusText(e.Status), e.Message)
}

// IsNotFound reports whether err is the API's 404.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// Do sends a request for path (with its query) and returns the body of a 2xx
// response, and its headers. accept is "json" or "yaml"; a body is sent with
// contentType.
func (c *Client) Do(ctx context.Context, method, path, accept string, body []byte, contentType string) ([]byte, http.Header, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, Timeout)
		defer cancel()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return nil, nil, err
	}
	if c.Authorization != "" {
		req.Header.Set("Authorization", c.Authorization)
	}
	if accept == "json" {
		req.Header.Set("Accept", "application/json")
	} else {
		req.Header.Set("Accept", "text/yaml")
	}
	if body != nil && contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, resp.Header, &Error{Status: resp.StatusCode, Message: strings.TrimSpace(string(b))}
	}
	return b, resp.Header, nil
}

func (c *Client) getJSON(ctx context.Context, path string, v interface{}) (http.Header, error) {
	b, h, err := c.Do(ctx, "GET", path, "json", nil, "")
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return h, fmt.Errorf("decoding %s: %w", path, err)
	}
	return h, nil
}

// Status returns the server's status.
func (c *Client) Status(ctx context.Context) (api.Status, error) {
	var st api.Status
	_, err := c.getJSON(ctx, "/api/status", &st)
	return st, err
}

// Manifests returns all manifests, as stored, by ID.
func (c *Client) Manifests(ctx context.Context) (map[string]manifest.Manifest, error) {
	var m map[string]manifest.Manifest
	_, err := c.getJSON(ctx, "/api/manifests", &m)
	return m, err
}

// Manifest returns a manifest, as stored or, with effective, merged with its
// profile.
func (c *Client) Manifest(ctx context.Context, id string, effective bool) (manifest.Manifest, error) {
	var m manifest.Manifest
	_, err := c.getJSON(ctx, manifestPath(id, effective), &m)
	return m, err
}

func manifestPath(id string, effective bool) string {
	p := "/api/manifests/" + url.PathEscape(id)
	if effective {
		p += "?effective=true"
	}
	return p
}

// SetSuspended suspends or unsuspends a manifest's boot.
func (c *Client) SetSuspended(ctx context.Context, id string, suspended bool) error {
	op := "unsuspend-boot"
	if suspended {
		op = "suspend-boot"
	}
	_, _, err := c.Do(ctx, "POST", "/api/manifests/"+url.PathEscape(id)+"/"+op, "json", nil, "")
	return err
}

// Profiles returns all profiles by ID.
func (c *Client) Profiles(ctx context.Context) (map[string]manifest.Profile, error) {
	var p map[string]manifest.Profile
	_, err := c.getJSON(ctx, "/api/profiles", &p)
	return p, err
}

// NextIP returns the next free address of a profile's pool, in CIDR form.
func (c *Client) NextIP(ctx context.Context, profile string) (string, error) {
	var r struct {
		IP string `json:"ip"`
	}
	_, err := c.getJSON(ctx, "/api/profiles/"+url.PathEscape(profile)+"/next-ip", &r)
	return r.IP, err
}

// Discovered returns the DHCP clients no manifest has, most recently seen
// first.
func (c *Client) Discovered(ctx context.Context) ([]discovery.Client, error) {
	var list []discovery.Client
	_, err := c.getJSON(ctx, "/api/discovered", &list)
	return list, err
}

// Forget drops a discovered client from the list.
func (c *Client) Forget(ctx context.Context, mac string) error {
	_, _, err := c.Do(ctx, "DELETE", "/api/discovered/"+url.PathEscape(mac), "json", nil, "")
	return err
}

// Attach makes a manifest for a MAC from a profile.
func (c *Client) Attach(ctx context.Context, mac string, req api.AttachRequest) (manifest.Manifest, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return manifest.Manifest{}, err
	}
	b, _, err := c.Do(ctx, "POST", "/api/discovered/"+url.PathEscape(mac)+"/attach", "json", body, "application/json")
	if err != nil {
		return manifest.Manifest{}, err
	}
	var m manifest.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return manifest.Manifest{}, fmt.Errorf("decoding attach reply: %w", err)
	}
	return m, nil
}

// EventQuery selects events; see GET /api/manifests/{id}/events.
type EventQuery struct {
	// After is the sequence number to list events after; "now" or "" (all).
	After string
	Types []string
	Limit int
	// Wait, if not 0, waits up to that long for a first matching event.
	Wait time.Duration
}

func (q EventQuery) values() url.Values {
	v := url.Values{}
	if q.After != "" {
		v.Set("after", q.After)
	}
	for _, t := range q.Types {
		v.Add("type", t)
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	if q.Wait > 0 {
		v.Set("wait", strconv.Itoa(int((q.Wait+time.Second-1)/time.Second)))
	}
	return v
}

// Events returns a manifest's events, and the sequence number to ask for
// events after next time.
func (c *Client) Events(ctx context.Context, id string, q EventQuery) ([]events.Event, string, error) {
	return c.events(ctx, "/api/manifests/"+url.PathEscape(id)+"/events", q)
}

// Logs returns a manifest's syslog messages, as Events does.
func (c *Client) Logs(ctx context.Context, id string, q EventQuery) ([]events.Event, string, error) {
	return c.events(ctx, "/api/manifests/"+url.PathEscape(id)+"/logs", q)
}

func (c *Client) events(ctx context.Context, path string, q EventQuery) ([]events.Event, string, error) {
	if _, ok := ctx.Deadline(); !ok && q.Wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, q.Wait+Timeout)
		defer cancel()
	}
	if v := q.values().Encode(); v != "" {
		path += "?" + v
	}
	var list []events.Event
	h, err := c.getJSON(ctx, path, &list)
	if err != nil {
		return nil, q.After, err
	}
	return list, h.Get(api.NextAfterHeader), nil
}
