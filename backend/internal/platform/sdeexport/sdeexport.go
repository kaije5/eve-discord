// Package sdeexport reads CCP's static data export (ADR 0038): the release index and the JSON
// lines tables it names. It is the transport both SDE readers share (the market catalog and the
// industry recipes), so the rules live once: a table on another origin than the configured one is
// refused, a body over the size limit is refused, and a failure carries the category the job
// system retries by (a cut-off body, 429 and 5xx are transient; the rest of 4xx and an oversized
// body will not change by asking again; an index or row that is not what the export promises is an
// upstream protocol fault). Messages carry no URL.
package sdeexport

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
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
)

const (
	// latestPath is the index of the current release, relative to the base URL.
	latestPath = "tranquility/latest/"
	// indexMaxBytes bounds the index document.
	indexMaxBytes = 8 << 20
	// maxRedirects is how many redirects one request follows.
	maxRedirects = 3
)

// Config is how to reach the export.
type Config struct {
	// BaseURL is the export host, for example "https://sde.evetech.net". Tables must live on it.
	BaseURL string
	Timeout time.Duration
	// MaxBytes bounds one decoded table.
	MaxBytes  int64
	UserAgent string
}

// Client reads the index and the tables. It is safe for concurrent use.
type Client struct {
	base      *url.URL
	maxBytes  int64
	userAgent string
	http      *http.Client
}

// New builds a client; the base URL must be an absolute http(s) URL.
func New(cfg Config) (*Client, error) {
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, fault.New(fault.Configuration, "the SDE base URL is not a usable http(s) URL")
	}
	if cfg.MaxBytes <= 0 {
		return nil, fault.New(fault.Configuration, "the SDE size limit must be positive")
	}
	return &Client{
		base:      base,
		maxBytes:  cfg.MaxBytes,
		userAgent: cfg.UserAgent,
		http: &http.Client{
			Timeout: cfg.Timeout,
			CheckRedirect: func(_ *http.Request, via []*http.Request) error {
				if len(via) > maxRedirects {
					return errors.New("too many redirects")
				}
				return nil
			},
		},
	}, nil
}

// get reads one document of at most limit bytes (after gzip decoding, which net/http does).
func (c *Client) get(ctx context.Context, u *url.URL, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fault.New(fault.TransientInfra, "SDE request could not be built")
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fault.New(fault.TransientInfra, "SDE host could not be reached ("+transportKind(err)+")")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, statusFault(resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, fault.New(fault.PermanentInfra, "SDE document is larger than the configured limit")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fault.New(fault.TransientInfra, "SDE body was cut off or is not valid gzip")
	}
	if int64(len(body)) > limit {
		return nil, fault.New(fault.PermanentInfra, "SDE document is larger than the configured limit")
	}
	return body, nil
}

func transportKind(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "transport"
}

// statusFault: 429 and 5xx pass, anything else will not change by asking again.
func statusFault(status int) error {
	msg := fmt.Sprintf("SDE host answered status %d", status)
	if status == http.StatusTooManyRequests || status >= 500 {
		return fault.New(fault.TransientInfra, msg)
	}
	return fault.New(fault.PermanentInfra, msg)
}

// Missing is the fault for something the export should have and does not.
func Missing(what string) error {
	return fault.New(fault.UpstreamProtocol, "SDE is missing "+what)
}

type rawIndex struct {
	Release string              `json:"release"`
	Tables  map[string]rawTable `json:"tables"`
}

type rawTable struct {
	Version string `json:"version"`
	JSONL   struct {
		URL string `json:"url"`
	} `json:"jsonl"`
}

// Index is the index of one release.
type Index struct {
	// Release is the release id.
	Release string
	base    *url.URL
	tables  map[string]rawTable
}

// Table is one table of a release: its version hash and where it lives.
type Table struct {
	Version string
	URL     *url.URL
}

// Index reads the index of the current release: one small request.
func (c *Client) Index(ctx context.Context) (Index, error) {
	u := c.base.JoinPath(latestPath)
	// JoinPath drops a trailing slash; the index lives at a directory path.
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	body, err := c.get(ctx, u, indexMaxBytes)
	if err != nil {
		return Index{}, err
	}
	var raw rawIndex
	if err := json.Unmarshal(body, &raw); err != nil || raw.Release == "" || raw.Tables == nil {
		return Index{}, Missing("a valid index")
	}
	return Index{Release: raw.Release, base: c.base, tables: raw.Tables}, nil
}

// origin names scheme, host and port with the default port filled in, so "https://h" and
// "https://h:443" are one origin.
func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return strings.ToLower(u.Scheme) + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// Table finds a table of the release. ok is false when the release has none, which is not an
// error; a table whose URL is unusable or on another origin than the configured host is.
func (i Index) Table(name string) (t Table, ok bool, err error) {
	raw, found := i.tables[name]
	if !found {
		return Table{}, false, nil
	}
	u, perr := url.Parse(raw.JSONL.URL)
	if perr != nil || u.Host == "" {
		return Table{}, false, Missing("url of " + name)
	}
	if origin(u) != origin(i.base) {
		return Table{}, false, Missing("same-origin url of " + name)
	}
	return Table{Version: raw.Version, URL: u}, true, nil
}

// Download reads one table, at most the configured size after decoding.
func (c *Client) Download(ctx context.Context, t Table) ([]byte, error) {
	return c.get(ctx, t.URL, c.maxBytes)
}

// Lines calls fn for each non-blank line of a JSON lines body. Lines are numbered from one and
// blank lines count, so a reported number matches an editor. The first line fn refuses stops the
// read with an upstream protocol fault that names the table and the line: a half-read table would
// invent or lose rows.
func Lines(table string, body []byte, fn func(line []byte) error) error {
	for i, line := range bytes.Split(body, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if err := fn(line); err != nil {
			return fault.New(fault.UpstreamProtocol, fmt.Sprintf("SDE table %s has an invalid row at line %d", table, i+1))
		}
	}
	return nil
}
