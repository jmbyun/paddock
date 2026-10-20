package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"gitlab.com/jmbyun/paddock/internal/engine"
)

type Client struct {
	http *http.Client
	base string
}

func NewClient(endpoint string) *Client {
	transport := &http.Transport{}
	base := "http://paddock/v1"
	if strings.HasPrefix(endpoint, "unix://") {
		path := strings.TrimPrefix(endpoint, "unix://")
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}
	} else if strings.HasPrefix(endpoint, "tcp://") {
		base = "http://" + strings.TrimPrefix(endpoint, "tcp://") + "/v1"
	} else if strings.HasPrefix(endpoint, "npipe://") {
		transport.DialContext = namedPipeDialer(endpoint)
	}
	return &Client{http: &http.Client{Transport: transport}, base: base}
}

func (c *Client) Create(ctx context.Context, mode string, request engine.CreateRequest) (*engine.Instance, error) {
	path := "/instances"
	if mode != "run" {
		path += "/" + mode
	}
	response, err := c.request(ctx, http.MethodPost, path, request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return nil, err
	}
	var instance engine.Instance
	return &instance, json.NewDecoder(response.Body).Decode(&instance)
}

func (c *Client) CreateStream(ctx context.Context, mode string, request engine.CreateRequest, output io.Writer) error {
	response, err := c.request(ctx, http.MethodPost, "/instances/"+mode, request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return err
	}
	_, err = io.Copy(output, response.Body)
	return err
}

func (c *Client) List(ctx context.Context) ([]*engine.Instance, error) {
	response, err := c.request(ctx, http.MethodGet, "/instances", nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return nil, err
	}
	var instances []*engine.Instance
	return instances, json.NewDecoder(response.Body).Decode(&instances)
}

func (c *Client) Sessions(ctx context.Context, query engine.SessionQuery) ([]engine.Session, error) {
	values := url.Values{}
	for _, image := range query.Images {
		values.Add("image", image)
	}
	if query.CWD != "" {
		values.Set("cwd", query.CWD)
	}
	if query.Limit > 0 {
		values.Set("limit", strconv.Itoa(query.Limit))
	}
	path := "/sessions"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	response, err := c.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return nil, err
	}
	var sessions []engine.Session
	return sessions, json.NewDecoder(response.Body).Decode(&sessions)
}

func (c *Client) Exec(ctx context.Context, name string, frame any, output io.Writer) error {
	response, err := c.request(ctx, http.MethodPost, "/instances/"+url.PathEscape(name)+"/exec", frame)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return err
	}
	_, err = io.Copy(output, response.Body)
	return err
}

func (c *Client) Logs(ctx context.Context, name string, tail int, follow bool, output io.Writer) error {
	query := url.Values{}
	if tail >= 0 {
		query.Set("tail", strconv.Itoa(tail))
	}
	query.Set("follow", strconv.FormatBool(follow))
	response, err := c.request(ctx, http.MethodGet, "/instances/"+url.PathEscape(name)+"/logs?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return err
	}
	_, err = io.Copy(output, response.Body)
	return err
}

func (c *Client) Stop(ctx context.Context, name string) error {
	response, err := c.request(ctx, http.MethodPost, "/instances/"+url.PathEscape(name)+"/stop", nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	return checkResponse(response)
}

// Enqueue puts a prompt in an instance's turn queue. The daemon owns the turn
// from here: it runs whether or not this client is still connected.
func (c *Client) Enqueue(ctx context.Context, name string, params any) (*engine.InstanceSnapshot, error) {
	return c.snapshot(ctx, http.MethodPost, "/instances/"+url.PathEscape(name)+"/turns", map[string]any{"params": params})
}

func (c *Client) CancelTurn(ctx context.Context, name string, clearQueue bool) error {
	response, err := c.request(ctx, http.MethodPost, "/instances/"+url.PathEscape(name)+"/turns/cancel", map[string]any{"clearQueue": clearQueue})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	return checkResponse(response)
}

func (c *Client) State(ctx context.Context, name string) (*engine.InstanceSnapshot, error) {
	return c.snapshot(ctx, http.MethodGet, "/instances/"+url.PathEscape(name)+"/state", nil)
}

func (c *Client) SetConfigOption(ctx context.Context, name, configID string, value any) (*engine.InstanceSnapshot, error) {
	return c.snapshot(ctx, http.MethodPost, "/instances/"+url.PathEscape(name)+"/config", map[string]any{"configId": configID, "value": value})
}

func (c *Client) SetAutoApprove(ctx context.Context, name string, enabled bool) (*engine.InstanceSnapshot, error) {
	return c.snapshot(ctx, http.MethodPost, "/instances/"+url.PathEscape(name)+"/auto-approve", map[string]any{"enabled": enabled})
}

// Respond answers a request the agent made, such as a permission prompt.
func (c *Client) Respond(ctx context.Context, name string, frame any) error {
	return c.Exec(ctx, name, frame, io.Discard)
}

// EventStream is a journal read from `since`, live after the replay when
// following. Close it to stop.
type EventStream struct {
	body    io.ReadCloser
	decoder *json.Decoder
}

func (s *EventStream) Next() (engine.JournalEvent, error) {
	var event engine.JournalEvent
	err := s.decoder.Decode(&event)
	return event, err
}

func (s *EventStream) Close() error { return s.body.Close() }

func (c *Client) Events(ctx context.Context, name string, since uint64, follow bool) (*EventStream, error) {
	query := url.Values{}
	query.Set("since", strconv.FormatUint(since, 10))
	query.Set("follow", strconv.FormatBool(follow))
	response, err := c.request(ctx, http.MethodGet, "/instances/"+url.PathEscape(name)+"/events?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if err := checkResponse(response); err != nil {
		response.Body.Close()
		return nil, err
	}
	return &EventStream{body: response.Body, decoder: json.NewDecoder(response.Body)}, nil
}

func (c *Client) snapshot(ctx context.Context, method, path string, body any) (*engine.InstanceSnapshot, error) {
	response, err := c.request(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if err := checkResponse(response); err != nil {
		return nil, err
	}
	var snapshot engine.InstanceSnapshot
	return &snapshot, json.NewDecoder(response.Body).Decode(&snapshot)
}

func (c *Client) request(ctx context.Context, method, path string, value any) (*http.Response, error) {
	var body io.Reader
	if value != nil {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if value != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.http.Do(req)
}

func checkResponse(response *http.Response) error {
	if response.StatusCode < 400 {
		return nil
	}
	var apiErr engine.APIError
	if json.NewDecoder(response.Body).Decode(&apiErr) == nil && apiErr.Message != "" {
		return fmt.Errorf("engine returned %s: %s", response.Status, apiErr.Message)
	}
	return fmt.Errorf("engine returned %s", response.Status)
}
