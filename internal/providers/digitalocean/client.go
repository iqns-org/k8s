// Package digitalocean provides the DigitalOcean-backed pieces of the
// frontdoor control plane: droplet resolution and idempotent DNS management
// in DO-managed zones. Ownership of generated records is tracked with sidecar
// TXT records so stale records can be garbage-collected safely.
package digitalocean

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultBaseURL = "https://api.digitalocean.com"

// Client is a minimal typed client for the DigitalOcean API v2 endpoints used
// by the frontdoor controller.
type Client struct {
	http  *http.Client
	base  *url.URL
	token string
}

// NewClient builds a DO API client. An empty baseURL selects the public API
// endpoint; tests pass an httptest server URL instead.
func NewClient(token, baseURL string) (*Client, error) {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	if !strings.HasSuffix(baseURL, "/") {
		baseURL += "/"
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("digitalocean: parsing base url: %w", err)
	}
	return &Client{http: &http.Client{Timeout: 30 * time.Second}, base: u, token: token}, nil
}

// APIError represents a non-2xx response from the DO API.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("digitalocean: api error %d: %s", e.StatusCode, e.Message)
}

// IsNotFound reports whether err is a 404 from the API.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// parseAPIError extracts a message from the various DO error body shapes:
// {"message": "..."}, {"id": "...", "message": "..."}, {"errors": [...]}.
func parseAPIError(status int, body []byte) error {
	msg := ""
	var single struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &single) == nil && single.Message != "" {
		msg = single.Message
	} else {
		var multi struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if json.Unmarshal(body, &multi) == nil && len(multi.Errors) > 0 {
			msgs := make([]string, 0, len(multi.Errors))
			for _, e := range multi.Errors {
				msgs = append(msgs, e.Message)
			}
			msg = strings.Join(msgs, "; ")
		}
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
		if msg == "" {
			msg = http.StatusText(status)
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
	}
	return &APIError{StatusCode: status, Message: msg}
}

// do executes one API call. in/out may be nil; path may carry a query string
// (used for pagination links). out receives the decoded response body.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	ref, err := url.Parse(strings.TrimPrefix(path, "/"))
	if err != nil {
		return fmt.Errorf("digitalocean: invalid path %q: %w", path, err)
	}
	u := c.base.ResolveReference(ref)
	if len(query) > 0 {
		q := u.Query()
		for k, vals := range query {
			for _, v := range vals {
				q.Add(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}

	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("digitalocean: encoding request: %w", err)
		}
		body = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return fmt.Errorf("digitalocean: building request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("digitalocean: %s %s: %w", method, u.Redacted(), err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("digitalocean: reading response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return parseAPIError(resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("digitalocean: decoding response: %w", err)
		}
	}
	return nil
}

// Record mirrors a DO domain record (the fields relevant to us).
type Record struct {
	ID   int    `json:"id"`
	Type string `json:"type"`
	Name string `json:"name"`
	Data string `json:"data"`
	TTL  int    `json:"ttl"`
}

// RecordSpec is the create/update payload for a domain record.
type RecordSpec struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Data string `json:"data"`
	TTL  int    `json:"ttl"`
}

type recordListResponse struct {
	Records []Record `json:"domain_records"`
	Links   struct {
		Pages struct {
			Next string `json:"next"` // e.g. "/v2/domains/example.com/records?page=2"
		} `json:"pages"`
	} `json:"links"`
}

// ListRecords returns every record in a zone, following pagination.
func (c *Client) ListRecords(ctx context.Context, zone string) ([]Record, error) {
	var records []Record
	path := fmt.Sprintf("v2/domains/%s/records", url.PathEscape(zone))
	query := url.Values{"per_page": {"200"}}
	for {
		var page recordListResponse
		if err := c.do(ctx, http.MethodGet, path, query, nil, &page); err != nil {
			return nil, err
		}
		records = append(records, page.Records...)
		next := strings.TrimSpace(page.Links.Pages.Next)
		if next == "" {
			return records, nil
		}
		path, query = splitPathAndQuery(next)
	}
}

func splitPathAndQuery(raw string) (string, url.Values) {
	raw = strings.TrimPrefix(raw, "/")
	query := url.Values{}
	if i := strings.Index(raw, "?"); i >= 0 {
		parsed, err := url.ParseQuery(raw[i+1:])
		if err == nil {
			query = parsed
		}
		raw = raw[:i]
	}
	return raw, query
}

// CreateRecord adds a record to the zone and returns the stored record.
func (c *Client) CreateRecord(ctx context.Context, zone string, spec RecordSpec) (*Record, error) {
	var out struct {
		Record Record `json:"domain_record"`
	}
	path := fmt.Sprintf("v2/domains/%s/records", url.PathEscape(zone))
	if err := c.do(ctx, http.MethodPost, path, nil, spec, &out); err != nil {
		return nil, err
	}
	return &out.Record, nil
}

// UpdateRecord replaces an existing record in the zone.
func (c *Client) UpdateRecord(ctx context.Context, zone string, id int, spec RecordSpec) (*Record, error) {
	var out struct {
		Record Record `json:"domain_record"`
	}
	path := fmt.Sprintf("v2/domains/%s/records/%d", url.PathEscape(zone), id)
	if err := c.do(ctx, http.MethodPut, path, nil, spec, &out); err != nil {
		return nil, err
	}
	return &out.Record, nil
}

// DeleteRecord removes a record. Deleting an already-absent record is not an
// error (idempotent deletes).
func (c *Client) DeleteRecord(ctx context.Context, zone string, id int) error {
	path := fmt.Sprintf("v2/domains/%s/records/%d", url.PathEscape(zone), id)
	err := c.do(ctx, http.MethodDelete, path, nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

type droplet struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	Networks struct {
		V4 []struct {
			Type      string `json:"type"`
			IPAddress string `json:"ip_address"`
		} `json:"v4"`
	} `json:"networks"`
}

type dropletResponse struct {
	Droplet droplet `json:"droplet"`
}

type dropletListResponse struct {
	Droplets []droplet `json:"droplets"`
}

// DropletInfo is the resolved view of a gateway droplet.
type DropletInfo struct {
	ID       int
	Name     string
	Status   string // DO droplet status: "active", "off", "new", …
	PublicIP string // may be empty if the droplet has no public IPv4
}

// ResolveGateway finds a droplet by numeric ID or by name.
func (c *Client) ResolveGateway(ctx context.Context, instance string) (DropletInfo, error) {
	instance = strings.TrimSpace(instance)
	if instance == "" {
		return DropletInfo{}, fmt.Errorf("digitalocean: empty droplet instance reference")
	}

	var d droplet
	if id, err := strconv.Atoi(instance); err == nil {
		var resp dropletResponse
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("v2/droplets/%d", id), nil, nil, &resp); err != nil {
			return DropletInfo{}, err
		}
		d = resp.Droplet
	} else {
		var resp dropletListResponse
		query := url.Values{"name": {instance}}
		if err := c.do(ctx, http.MethodGet, "v2/droplets", query, nil, &resp); err != nil {
			return DropletInfo{}, err
		}
		// Prefer an exact name match; the API filter may return partial hits.
		found := false
		for _, cand := range resp.Droplets {
			if cand.Name == instance {
				d, found = cand, true
				break
			}
		}
		if !found {
			if len(resp.Droplets) > 0 {
				d = resp.Droplets[0]
			} else {
				return DropletInfo{}, &APIError{StatusCode: http.StatusNotFound, Message: fmt.Sprintf("no droplet matching %q", instance)}
			}
		}
	}

	info := DropletInfo{ID: d.ID, Name: d.Name, Status: d.Status}
	for _, network := range d.Networks.V4 {
		if network.Type == "public" && network.IPAddress != "" {
			info.PublicIP = network.IPAddress
			break
		}
	}
	return info, nil
}

// ResolveDropletIP resolves a droplet's public IPv4, failing if it has none.
func (c *Client) ResolveDropletIP(ctx context.Context, instance string) (string, error) {
	info, err := c.ResolveGateway(ctx, instance)
	if err != nil {
		return "", err
	}
	if info.PublicIP == "" {
		return "", fmt.Errorf("digitalocean: droplet %d (%s) has no public IPv4", info.ID, info.Name)
	}
	return info.PublicIP, nil
}

// Droplet power actions used for lifecycle management.
const (
	DropletActionPowerOff = "poweroff"
	DropletActionPowerOn  = "poweron"
)

// RunDropletAction triggers a power/lifecycle action on a droplet.
func (c *Client) RunDropletAction(ctx context.Context, id int, action string) error {
	path := fmt.Sprintf("v2/droplets/%d/actions", id)
	body := struct {
		Type string `json:"type"`
	}{Type: action}
	return c.do(ctx, http.MethodPost, path, nil, body, nil)
}

// DeleteDroplet destroys a droplet. Deleting an already-absent droplet is not
// an error (idempotent disposal).
func (c *Client) DeleteDroplet(ctx context.Context, id int) error {
	err := c.do(ctx, http.MethodDelete, fmt.Sprintf("v2/droplets/%d", id), nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}
