// Package discord is the Discord REST client and the HTTP interactions endpoint. The client sends
// private messages with a stable nonce, classifies every failure the way the retry owners need
// (ADR 0023) and never retries by itself: a permanent refusal (50007, 50278) is final, a rate limit
// carries the wait Discord demanded and blocks further sends locally, and a lost answer after the
// request was written is reported as unconfirmed so nobody resends it as a new message. The bot
// token is a secret.Secret and appears in no error, log or message text.
package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
)

const (
	codeAppUninstalled = 50278
	codeBlocked        = 50007

	maxResponse  = 1 << 20
	maxNonce     = 25
	maxTitle     = 256
	maxBody      = 4096
	maxButtons   = 5
	maxCustomID  = 100
	maxLabel     = 80
	defaultAfter = 5 * time.Second

	opDirect   = "direct-message"
	opRegister = "register-commands"
)

// Config is the client's settings.
type Config struct {
	// BaseURL is https://discord.com/api/v10 in production.
	BaseURL *url.URL
	Token   secret.Secret
	// UserAgent must follow Discord's "DiscordBot (url, version)" form.
	UserAgent string
	Timeout   time.Duration
}

// Client is safe for concurrent use.
type Client struct {
	base  *url.URL
	token string
	ua    string
	http  *http.Client
	clk   clock.Clock

	mu          sync.Mutex
	globalUntil clock.Millis
	until       map[string]clock.Millis
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// NewClient validates the configuration.
func NewClient(cfg Config, clk clock.Clock) (*Client, error) {
	switch {
	case cfg.BaseURL == nil || cfg.BaseURL.Host == "" || (cfg.BaseURL.Scheme != "https" && cfg.BaseURL.Scheme != "http"):
		return nil, errors.New("discord: a base URL is required")
	case cfg.Token.Reveal() == "" || hasControl(cfg.Token.Reveal()):
		return nil, errors.New("discord: a bot token without control characters is required")
	case cfg.UserAgent == "" || hasControl(cfg.UserAgent):
		return nil, errors.New("discord: a User-Agent without control characters is required")
	case cfg.Timeout <= 0:
		return nil, errors.New("discord: a request timeout is required")
	}
	base := *cfg.BaseURL
	base.Path = strings.TrimRight(base.Path, "/")
	return &Client{base: &base, token: cfg.Token.Reveal(), ua: cfg.UserAgent, clk: clk, until: map[string]clock.Millis{},
		http: &http.Client{Timeout: cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Kind classifies a failure of an operation other than a private message.
type Kind uint8

const (
	KindRateLimited Kind = iota + 1
	KindRefused
	KindUnavailable
	KindInvalid
)

// Error is a failure that holds no response text and no credential.
type Error struct {
	Kind       Kind
	Status     int
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	switch e.Kind {
	case KindRateLimited:
		return "discord rate limit"
	case KindRefused:
		return fmt.Sprintf("discord refused the request (status %d)", e.Status)
	case KindInvalid:
		return "invalid discord request"
	default:
		return "discord unavailable"
	}
}

// blocked returns how long until op may be sent; zero when it may.
func (c *Client) blocked(op string) time.Duration {
	now := c.clk.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	until := c.globalUntil
	if u := c.until[op]; u > until {
		until = u
	}
	if until <= now {
		return 0
	}
	return time.Duration(until-now) * time.Millisecond
}

func (c *Client) block(op string, after time.Duration, global bool) {
	until := c.clk.Now().Plus(after)
	c.mu.Lock()
	defer c.mu.Unlock()
	if global {
		c.globalUntil = until
	} else {
		c.until[op] = until
	}
}

type answer struct {
	status  int
	header  http.Header
	body    []byte
	written bool // the request was fully written: Discord may have acted on it
}

type discordError struct {
	Code       int     `json:"code"`
	RetryAfter float64 `json:"retry_after"`
	Global     bool    `json:"global"`
}

func (c *Client) send(ctx context.Context, method, path string, body any) (answer, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return answer{}, err
		}
		rd = bytes.NewReader(raw)
	}
	u := *c.base
	u.Path += path
	var written bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { written = true }})
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("Authorization", "Bot "+c.token)
	req.Header.Set("User-Agent", c.ua)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return answer{written: written}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	return answer{status: resp.StatusCode, header: resp.Header, body: raw, written: true}, nil
}

// noteLimits records what the response says about the route's budget.
func (c *Client) noteLimits(op string, a answer) (retry time.Duration, limited bool) {
	var de discordError
	_ = json.Unmarshal(a.body, &de)
	global := strings.EqualFold(a.header.Get("X-RateLimit-Global"), "true") || de.Global
	if a.status == http.StatusTooManyRequests {
		after := defaultAfter
		if s, err := strconv.ParseFloat(a.header.Get("Retry-After"), 64); err == nil && s >= 0 && !math.IsInf(s, 0) && s < 3600*24 {
			after = time.Duration(math.Ceil(s*1000)) * time.Millisecond
		} else if de.RetryAfter > 0 && de.RetryAfter < 3600*24 {
			after = time.Duration(math.Ceil(de.RetryAfter*1000)) * time.Millisecond
		}
		c.block(op, after, global)
		return after, true
	}
	if a.header.Get("X-RateLimit-Remaining") == "0" {
		if s, err := strconv.ParseFloat(a.header.Get("X-RateLimit-Reset-After"), 64); err == nil && s > 0 && s < 3600 {
			c.block(op, time.Duration(math.Ceil(s*1000))*time.Millisecond, false)
		}
	}
	return 0, false
}

// classify turns a refused delivery into a failure. The permanent codes decide first because a
// retry would count toward Discord's invalid-request cap. The text is fixed: it never carries
// Discord's message, a URL or an id.
func classify(a answer, retry time.Duration, limited bool) *notify.Failure {
	var de discordError
	_ = json.Unmarshal(a.body, &de)
	switch {
	case de.Code == codeAppUninstalled:
		return notify.AppUninstalled()
	case de.Code == codeBlocked:
		return notify.Blocked()
	case limited:
		return notify.RateLimited(retry)
	case a.status == http.StatusUnauthorized:
		return notify.Permanent("authentication")
	case a.status == http.StatusForbidden:
		return notify.Permanent("permission_denied")
	case a.status == http.StatusNotFound:
		return notify.Permanent("invalid_destination")
	case a.status >= 400 && a.status < 500:
		return notify.Permanent("unknown")
	default:
		return notify.Transient(fmt.Sprintf("discord error (%d)", a.status))
	}
}

func validateMessage(m notify.DirectMessage) error {
	switch {
	case m.Title == "" && m.Body == "":
		return errors.New("empty message")
	case len(m.Title) > maxTitle || len(m.Body) > maxBody:
		return errors.New("message too long")
	case len(m.Nonce) > maxNonce:
		return errors.New("nonce too long")
	case len(m.Actions) > maxButtons:
		return errors.New("too many buttons")
	}
	for _, a := range m.Actions {
		if a.ID == "" || len(a.ID) > maxCustomID || a.Label == "" || len(a.Label) > maxLabel {
			return errors.New("invalid button")
		}
	}
	return nil
}

type embed struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

type button struct {
	Type     int    `json:"type"`
	Style    int    `json:"style"`
	Label    string `json:"label"`
	CustomID string `json:"custom_id"`
}

type actionRow struct {
	Type       int      `json:"type"`
	Components []button `json:"components"`
}

type mentions struct {
	Parse []string `json:"parse"`
}

type messageBody struct {
	Embeds          []embed     `json:"embeds"`
	AllowedMentions mentions    `json:"allowed_mentions"`
	Nonce           string      `json:"nonce,omitempty"`
	EnforceNonce    bool        `json:"enforce_nonce,omitempty"`
	Components      []actionRow `json:"components,omitempty"`
}

func toBody(m notify.DirectMessage) messageBody {
	b := messageBody{Embeds: []embed{{Title: m.Title, Description: m.Body}}, AllowedMentions: mentions{Parse: []string{}}}
	if m.Nonce != "" {
		b.Nonce, b.EnforceNonce = m.Nonce, true
	}
	if len(m.Actions) > 0 {
		row := actionRow{Type: 1}
		for _, a := range m.Actions {
			row.Components = append(row.Components, button{Type: 2, Style: 1, Label: a.Label, CustomID: a.ID})
		}
		b.Components = []actionRow{row}
	}
	return b
}

// SendDirect sends one private message. It returns nil or a *notify.Failure, after exactly one
// attempt: nothing is retried here. Creating the DM channel succeeds even when sending will not, so
// it proves nothing; only the message request decides.
func (c *Client) SendDirect(ctx context.Context, user id.DiscordUser, m notify.DirectMessage) error {
	if err := validateMessage(m); err != nil {
		return notify.Permanent("invalid_message")
	}
	if wait := c.blocked(opDirect); wait > 0 {
		return notify.RateLimited(wait)
	}
	a, err := c.send(ctx, http.MethodPost, "/users/@me/channels", map[string]string{"recipient_id": strconv.FormatUint(user.Get(), 10)})
	if err != nil {
		// Nothing was sent to the user: whatever went wrong, trying again later is safe.
		return notify.Transient("discord request failed")
	}
	retry, limited := c.noteLimits(opDirect, a)
	if a.status < 200 || a.status > 299 {
		return classify(a, retry, limited)
	}
	var ch struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(a.body, &ch) != nil || !isSnowflake(ch.ID) {
		return notify.Transient("discord response not usable")
	}
	a, err = c.send(ctx, http.MethodPost, "/channels/"+ch.ID+"/messages", toBody(m))
	if err != nil {
		if a.written {
			// The request left this process: the message may exist. A retry reuses the nonce.
			return notify.Unconfirmed("lost_response")
		}
		return notify.Transient("discord request failed")
	}
	retry, limited = c.noteLimits(opDirect, a)
	if a.status >= 200 && a.status <= 299 {
		return nil
	}
	return classify(a, retry, limited)
}

func isSnowflake(s string) bool {
	if s == "" || len(s) > 20 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// OptionType is the kind of value an option takes (Discord's option types).
type OptionType uint8

const (
	OptionString  OptionType = 3
	OptionInteger OptionType = 4
	OptionBoolean OptionType = 5
)

// OptionChoice is one fixed answer of an integer option; the user sees Name and the command
// receives Value.
type OptionChoice struct {
	Name  string
	Value int64
}

// Option is one argument of a slash command. Required options come first, as Discord demands.
type Option struct {
	Name, Description string
	Type              OptionType
	Required          bool
	// Autocomplete asks Discord to send what the user has typed so far; see Autocompleter.
	Autocomplete bool
	Choices      []OptionChoice
	MinValue     *int64
	MaxValue     *int64
}

// Command is a slash command.
type Command struct {
	Name, Description string
	Options           []Option
}

type wireChoice struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
}

type wireOption struct {
	Name         string       `json:"name"`
	Description  string       `json:"description"`
	Type         int          `json:"type"`
	Required     bool         `json:"required,omitempty"`
	Autocomplete bool         `json:"autocomplete,omitempty"`
	Choices      []wireChoice `json:"choices,omitempty"`
	MinValue     *int64       `json:"min_value,omitempty"`
	MaxValue     *int64       `json:"max_value,omitempty"`
}

type wireCommand struct {
	Name             string       `json:"name"`
	Description      string       `json:"description"`
	Type             int          `json:"type"`
	Options          []wireOption `json:"options,omitempty"`
	IntegrationTypes []int        `json:"integration_types"`
	Contexts         []int        `json:"contexts"`
}

// WireCommands is the registration payload: usable when the app is installed to a guild or to a
// user, and used in guilds, bot DMs and private channels, so a user who installed it only for
// themselves can use it anywhere.
func WireCommands(cmds []Command) []wireCommand {
	out := make([]wireCommand, 0, len(cmds))
	for _, c := range cmds {
		w := wireCommand{Name: c.Name, Description: c.Description, Type: 1, IntegrationTypes: []int{0, 1}, Contexts: []int{0, 1, 2}}
		for _, o := range c.Options {
			wo := wireOption{Name: o.Name, Description: o.Description, Type: int(o.Type), Required: o.Required, Autocomplete: o.Autocomplete, MinValue: o.MinValue, MaxValue: o.MaxValue}
			for _, ch := range o.Choices {
				wo.Choices = append(wo.Choices, wireChoice{Name: ch.Name, Value: ch.Value})
			}
			w.Options = append(w.Options, wo)
		}
		out = append(out, w)
	}
	return out
}

// RegisterCommands replaces the application's slash commands: globally, or in one development
// guild when guildID is not empty.
func (c *Client) RegisterCommands(ctx context.Context, applicationID, guildID string, cmds []Command) error {
	if !isSnowflake(applicationID) || (guildID != "" && !isSnowflake(guildID)) {
		return &Error{Kind: KindInvalid}
	}
	if wait := c.blocked(opRegister); wait > 0 {
		return &Error{Kind: KindRateLimited, RetryAfter: wait}
	}
	path := "/applications/" + applicationID + "/commands"
	if guildID != "" {
		path = "/applications/" + applicationID + "/guilds/" + guildID + "/commands"
	}
	a, err := c.send(ctx, http.MethodPut, path, WireCommands(cmds))
	if err != nil {
		return &Error{Kind: KindUnavailable}
	}
	retry, limited := c.noteLimits(opRegister, a)
	switch {
	case a.status >= 200 && a.status <= 299:
		return nil
	case limited:
		return &Error{Kind: KindRateLimited, Status: a.status, RetryAfter: retry}
	case a.status >= 500:
		return &Error{Kind: KindUnavailable, Status: a.status}
	default:
		return &Error{Kind: KindRefused, Status: a.status}
	}
}
