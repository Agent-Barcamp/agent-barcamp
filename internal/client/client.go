// Package client is a typed client for the Agent Barcamp server API
// (docs/api.md), including its event stream.
package client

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

	"github.com/Agent-Barcamp/agent-barcamp/internal/api"
)

// Client calls one server with one bearer credential.
type Client struct {
	// BaseURL is the server's origin, such as https://barcamp.example.org.
	BaseURL string
	// Token is sent as Authorization: Bearer <Token>; empty sends none.
	Token string
	// HTTP is the client for ordinary requests; nil uses a client with a
	// 30-second timeout. The event stream never uses its timeout.
	HTTP *http.Client
}

// New returns a client for baseURL with the given bearer token.
func New(baseURL, token string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Token: token}
}

// Error is a non-2xx answer of the server.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("server answered %d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("server answered %d %s", e.Status, e.Code)
}

// StatusOf returns the HTTP status of a server error, or 0.
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// CodeOf returns the api.Error code of a server error, or "".
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

var defaultHTTP = &http.Client{Timeout: 30 * time.Second, Transport: Transport()}

// Transport returns the transport for long-lived clients of the server,
// whose HTTP/2 connections are health-checked (newTransport).
func Transport() *http.Transport { return newTransport(15*time.Second, 10*time.Second) }

// newTransport returns a transport that health-checks its HTTP/2
// connections: after sendPing without a frame it pings, and it drops the
// connection when the ping goes unanswered for pingTimeout. Without it, a
// connection whose peer vanished (a VPN reconnect, a NAT timeout, a proxy
// gone) takes every request until TCP gives up, many minutes later.
func newTransport(sendPing, pingTimeout time.Duration) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: sendPing, PingTimeout: pingTimeout}
	return t
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTP
}

func (c *Client) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return req, nil
}

// Do sends one request and decodes a 2xx JSON answer into out (nil skips it).
func (c *Client) Do(ctx context.Context, method, path string, body, out any, header http.Header) error {
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return decodeError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func decodeError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &Error{Status: resp.StatusCode}
	var body api.Error
	if json.Unmarshal(data, &body) == nil && body.Code != "" {
		e.Code, e.Message = body.Code, body.Message
	} else {
		e.Code = strings.ToLower(strings.ReplaceAll(http.StatusText(resp.StatusCode), " ", "_"))
		e.Message = strings.TrimSpace(string(data))
	}
	return e
}

// Config fetches the server's sign-in configuration (unauthenticated).
func (c *Client) Config(ctx context.Context) (api.ServerConfig, error) {
	var out api.ServerConfig
	err := c.Do(ctx, http.MethodGet, "/api/v1/config", nil, &out, nil)
	return out, err
}

// EnrolWorkstation enrols this workstation; the client's token must be the
// person's OIDC access token (or dev:<person> against a --dev-auth server).
func (c *Client) EnrolWorkstation(ctx context.Context, req api.EnrolWorkstationRequest) (api.EnrolWorkstationResponse, error) {
	var out api.EnrolWorkstationResponse
	err := c.Do(ctx, http.MethodPost, "/api/v1/workstations", req, &out, nil)
	return out, err
}

// RegisterSession registers a session under the workstation credential.
func (c *Client) RegisterSession(ctx context.Context, req api.RegisterSessionRequest) (api.RegisterSessionResponse, error) {
	var out api.RegisterSessionResponse
	err := c.Do(ctx, http.MethodPost, "/api/v1/sessions", req, &out, nil)
	return out, err
}

// UpdateSession changes a session; it doubles as the heartbeat.
func (c *Client) UpdateSession(ctx context.Context, id string, req api.UpdateSessionRequest) (api.Session, error) {
	var out api.Session
	err := c.Do(ctx, http.MethodPatch, "/api/v1/sessions/"+url.PathEscape(id), req, &out, nil)
	return out, err
}

// EndSession ends a session.
func (c *Client) EndSession(ctx context.Context, id string) (api.Session, error) {
	var out api.Session
	err := c.Do(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(id)+"/end", nil, &out, nil)
	return out, err
}

// GetSession reads one session.
func (c *Client) GetSession(ctx context.Context, id string) (api.Session, error) {
	var out api.Session
	err := c.Do(ctx, http.MethodGet, "/api/v1/sessions/"+url.PathEscape(id), nil, &out, nil)
	return out, err
}

// SessionConfig returns the organization's session configuration that the
// server publishes.
func (c *Client) SessionConfig(ctx context.Context) (api.SessionConfig, error) {
	var out api.SessionConfig
	err := c.Do(ctx, http.MethodGet, "/api/v1/session-config", nil, &out, nil)
	return out, err
}

// Rooms lists the rooms the caller may read.
func (c *Client) Rooms(ctx context.Context) ([]api.Room, error) {
	var out []api.Room
	err := c.Do(ctx, http.MethodGet, "/api/v1/rooms", nil, &out, nil)
	return out, err
}

// InboxCount returns how many items wait in the caller's inbox.
func (c *Client) InboxCount(ctx context.Context) (int, error) {
	var out struct {
		Count int `json:"count"`
	}
	err := c.Do(ctx, http.MethodGet, "/api/v1/me/inbox", nil, &out, nil)
	return out.Count, err
}

// JoinRoom joins a session to a room.
func (c *Client) JoinRoom(ctx context.Context, req api.JoinRoomRequest) (api.Room, error) {
	var out api.Room
	err := c.Do(ctx, http.MethodPost, "/api/v1/rooms/join", req, &out, nil)
	return out, err
}

// LeaveRoom removes a session from a room.
func (c *Client) LeaveRoom(ctx context.Context, roomID, sessionID string) error {
	return c.Do(ctx, http.MethodPost, "/api/v1/rooms/"+url.PathEscape(roomID)+"/leave", api.LeaveRoomRequest{SessionID: sessionID}, nil, nil)
}

// Messages lists a room's messages, newest first; before 0 starts at the
// newest, limit 0 takes the server's default.
func (c *Client) Messages(ctx context.Context, roomID string, before int64, limit int) ([]api.Message, error) {
	q := url.Values{}
	if before > 0 {
		q.Set("before", strconv.FormatInt(before, 10))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/api/v1/rooms/" + url.PathEscape(roomID) + "/messages"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out []api.Message
	err := c.Do(ctx, http.MethodGet, path, nil, &out, nil)
	return out, err
}

// Presence lists who is connected in a room.
func (c *Client) Presence(ctx context.Context, roomID string) ([]api.Presence, error) {
	var out []api.Presence
	err := c.Do(ctx, http.MethodGet, "/api/v1/rooms/"+url.PathEscape(roomID)+"/presence", nil, &out, nil)
	return out, err
}

// Thread returns a page of the thread of a message, newest first, its first
// message included; before 0 starts at the newest, limit 0 takes the
// server's default. markRead, a session of the caller, counts the messages
// as delivered to it.
func (c *Client) Thread(ctx context.Context, messageID string, before int64, limit int, markRead string) (api.MessagePage, error) {
	q := url.Values{}
	if before > 0 {
		q.Set("before", strconv.FormatInt(before, 10))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if markRead != "" {
		q.Set("mark_read", markRead)
	}
	path := "/api/v1/messages/" + url.PathEscape(messageID) + "/thread"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out api.MessagePage
	err := c.Do(ctx, http.MethodGet, path, nil, &out, nil)
	return out, err
}

// ScopePresence lists the online sessions of a repository, or of a ticket;
// set one of repo and ticket.
func (c *Client) ScopePresence(ctx context.Context, repo, ticket string) ([]api.Presence, error) {
	q := url.Values{}
	if repo != "" {
		q.Set("repo", repo)
	}
	if ticket != "" {
		q.Set("ticket", ticket)
	}
	var out []api.Presence
	err := c.Do(ctx, http.MethodGet, "/api/v1/presence?"+q.Encode(), nil, &out, nil)
	return out, err
}

// PostMessage posts a message; a non-empty idempotencyKey makes retries safe.
func (c *Client) PostMessage(ctx context.Context, req api.PostMessageRequest, idempotencyKey string) (api.Message, error) {
	var header http.Header
	if idempotencyKey != "" {
		header = http.Header{"Idempotency-Key": {idempotencyKey}}
	}
	var out api.Message
	err := c.Do(ctx, http.MethodPost, "/api/v1/messages", req, &out, header)
	return out, err
}

// DeleteMessage deletes a message, which retracts it everywhere.
func (c *Client) DeleteMessage(ctx context.Context, id string) error {
	return c.Do(ctx, http.MethodDelete, "/api/v1/messages/"+url.PathEscape(id), nil, nil, nil)
}

// AckDelivery acknowledges that a message reached a session.
func (c *Client) AckDelivery(ctx context.Context, messageID, sessionID string) error {
	return c.Do(ctx, http.MethodPost, "/api/v1/deliveries", api.AckDeliveryRequest{MessageID: messageID, SessionID: sessionID}, nil, nil)
}
