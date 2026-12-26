package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const API = "https://api.cloudflare.com/client/v4"

type Error struct {
	Msg    string
	Status int
}

func (e *Error) Error() string { return e.Msg }

type Client struct {
	Token string
	Base  string
	HTTP  *http.Client
}

var defaultHTTP = &http.Client{Timeout: 10 * time.Second}

func (c Client) Get(ctx context.Context, path string, query url.Values, into any) error {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return c.do(ctx, "GET", path, nil, into)
}

func (c Client) Post(ctx context.Context, path string, body, into any) error {
	return c.do(ctx, "POST", path, body, into)
}

func (c Client) Put(ctx context.Context, path string, body, into any) error {
	return c.do(ctx, "PUT", path, body, into)
}

func (c Client) Patch(ctx context.Context, path string, body, into any) error {
	return c.do(ctx, "PATCH", path, body, into)
}

func (c Client) Delete(ctx context.Context, path string) error {
	return c.do(ctx, "DELETE", path, nil, nil)
}

func (c Client) do(ctx context.Context, method, path string, body, into any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	base := c.Base
	if base == "" {
		base = API
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	client := c.HTTP
	if client == nil {
		client = defaultHTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		return &Error{Msg: fmt.Sprintf("couldn't reach Cloudflare (%s)", reachError(err)), Status: 0}
	}
	defer resp.Body.Close()
	var answer struct {
		Success bool                       `json:"success"`
		Errors  []struct{ Message string } `json:"errors"`
		Result  json.RawMessage            `json:"result"`
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	json.Unmarshal(data, &answer)
	if resp.StatusCode/100 != 2 || !answer.Success {
		var messages []string
		for _, e := range answer.Errors {
			if e.Message != "" {
				messages = append(messages, e.Message)
			}
		}
		msg := strings.Join(messages, "; ")
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return &Error{Msg: msg, Status: resp.StatusCode}
	}
	if into == nil || len(answer.Result) == 0 {
		return nil
	}
	return json.Unmarshal(answer.Result, into)
}

func reachError(err error) string {
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return "timed out"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err.Error()
	}
	return err.Error()
}

const Managed = "managed-by:houston"

type Record struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment"`
}

func (r Record) IsManaged() bool { return strings.HasPrefix(r.Comment, Managed) }

func Target(tunnelID string) string { return tunnelID + ".cfargotunnel.com" }

type Records struct {
	Client Client
	Zone   string
}

var beside = map[string]bool{"MX": true, "TXT": true, "CAA": true, "NS": true, "SRV": true}

func (r Records) Find(ctx context.Context, name string) (*Record, error) {
	var found []Record
	if err := r.Client.Get(ctx, "/zones/"+r.Zone+"/dns_records", url.Values{"name": {name}}, &found); err != nil {
		return nil, err
	}
	for i := range found {
		if !beside[found[i].Type] {
			return &found[i], nil
		}
	}
	return nil, nil
}

func (r Records) Point(ctx context.Context, name, tunnelID string, existing *Record, comment string) error {
	record := Record{Type: "CNAME", Name: name, Content: Target(tunnelID), Proxied: true, Comment: comment}
	if existing != nil {
		return r.Client.Patch(ctx, "/zones/"+r.Zone+"/dns_records/"+existing.ID, record, nil)
	}
	return r.Client.Post(ctx, "/zones/"+r.Zone+"/dns_records", record, nil)
}

func (r Records) Delete(ctx context.Context, record Record) error {
	return r.Client.Delete(ctx, "/zones/"+r.Zone+"/dns_records/"+record.ID)
}

type Zone struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

func (c Client) FindZone(ctx context.Context, name string) (*Zone, error) {
	var found []Zone
	if err := c.Get(ctx, "/zones", url.Values{"name": {name}}, &found); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, nil
	}
	return &found[0], nil
}

func (c Client) ZoneOf(ctx context.Context, domain string) (*Zone, error) {
	labels := strings.Split(domain, ".")
	for i := 0; i < len(labels)-1; i++ {
		zone, err := c.FindZone(ctx, strings.Join(labels[i:], "."))
		if err != nil || zone != nil {
			return zone, err
		}
	}
	return nil, nil
}
