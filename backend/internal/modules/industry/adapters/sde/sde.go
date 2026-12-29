// Package sde reads the manufacturing recipes of CCP's static data export (L01, ADR 0038): the
// `blueprints` table of the current release, one JSON document per line. The index is one small
// request, so the caller compares the table version with what it stored before downloading the
// table. A table on another host than the configured one is refused, and a row that cannot be
// read stops the load and names its line: a half-read recipe table would invent recipes.
package sde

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
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
)

const (
	// latestPath is the index of the current release, relative to the base URL.
	latestPath = "tranquility/latest/"
	// indexMaxBytes bounds the index document.
	indexMaxBytes = 8 << 20
	// maxRedirects is how many redirects one request follows.
	maxRedirects = 3
	blueprints   = "blueprints"
)

// Config is how to reach the export.
type Config struct {
	// BaseURL is the SDE host, for example "https://sde.evetech.net". Tables must live on it.
	BaseURL   string
	Timeout   time.Duration
	MaxBytes  int64
	UserAgent string
}

// Client reads the blueprints table. It implements application.RecipeFeed.
type Client struct {
	base      *url.URL
	maxBytes  int64
	userAgent string
	http      *http.Client
}

var _ application.RecipeFeed = (*Client)(nil)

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

func (c *Client) readIndex(ctx context.Context) (rawIndex, error) {
	u := c.base.JoinPath(latestPath)
	// JoinPath drops a trailing slash; the index lives at a directory path.
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	body, err := c.get(ctx, u, indexMaxBytes)
	if err != nil {
		return rawIndex{}, err
	}
	var idx rawIndex
	if err := json.Unmarshal(body, &idx); err != nil || idx.Release == "" || idx.Tables == nil {
		return rawIndex{}, missing("a valid index")
	}
	return idx, nil
}

func missing(what string) error {
	return fault.New(fault.UpstreamProtocol, "SDE is missing "+what)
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

// table is the release id, table version and same-origin URL of the blueprints table; ok is false
// when the release has none, which is not an error.
func (c *Client) table(ctx context.Context) (release, version string, u *url.URL, ok bool, err error) {
	idx, err := c.readIndex(ctx)
	if err != nil {
		return "", "", nil, false, err
	}
	t, found := idx.Tables[blueprints]
	if !found {
		return "", "", nil, false, nil
	}
	u, perr := url.Parse(t.JSONL.URL)
	if perr != nil || u.Host == "" {
		return "", "", nil, false, missing("url of blueprints")
	}
	if origin(u) != origin(c.base) {
		return "", "", nil, false, missing("same-origin url of blueprints")
	}
	return idx.Release, t.Version, u, true, nil
}

// Version is the release id and the blueprints table version; ok is false when the release has no
// such table.
func (c *Client) Version(ctx context.Context) (release, table string, ok bool, err error) {
	release, table, _, ok, err = c.table(ctx)
	return release, table, ok, err
}

type rawQuantity struct {
	Type     *uint32 `json:"typeID"`
	Quantity *uint64 `json:"quantity"`
}

type rawManufacturing struct {
	Time      uint64        `json:"time"`
	Materials []rawQuantity `json:"materials"`
	Products  []rawQuantity `json:"products"`
}

type rawBlueprint struct {
	BlueprintType *uint32 `json:"blueprintTypeID"`
	Activities    *struct {
		Manufacturing *rawManufacturing `json:"manufacturing"`
	} `json:"activities"`
}

// recipeOf keeps a manufacturing recipe with exactly one product and at least one material, all
// quantities at least one. Anything else is not guessed at. parseRow has checked that every
// quantity has its type and amount.
func recipeOf(bp uint32, m *rawManufacturing) (application.SDERecipe, bool) {
	if m == nil || len(m.Products) != 1 || len(m.Materials) == 0 {
		return application.SDERecipe{}, false
	}
	p := m.Products[0]
	if *p.Quantity == 0 {
		return application.SDERecipe{}, false
	}
	mats := make([]industry.Material, 0, len(m.Materials))
	for _, x := range m.Materials {
		if *x.Quantity == 0 {
			return application.SDERecipe{}, false
		}
		mats = append(mats, industry.Material{Type: id.Type(*x.Type), Base: *x.Quantity})
	}
	return application.SDERecipe{
		BlueprintType: id.Type(bp),
		ProductType:   id.Type(*p.Type),
		ProductPerRun: *p.Quantity,
		TimeSeconds:   m.Time,
		Materials:     mats,
	}, true
}

// parseRow decodes one line strictly: every id and quantity must be present and fit its type.
func parseRow(line []byte) (rawBlueprint, error) {
	var row rawBlueprint
	if err := json.Unmarshal(line, &row); err != nil {
		return row, err
	}
	if row.BlueprintType == nil || row.Activities == nil {
		return row, errors.New("row has no blueprint type or activities")
	}
	if m := row.Activities.Manufacturing; m != nil {
		for _, list := range [][]rawQuantity{m.Materials, m.Products} {
			for _, q := range list {
				if q.Type == nil || q.Quantity == nil {
					return row, errors.New("quantity without type or amount")
				}
			}
		}
	}
	return row, nil
}

// Fetch downloads the manufacturing recipes of the current release.
func (c *Client) Fetch(ctx context.Context) (application.SDEBlueprints, error) {
	release, version, u, ok, err := c.table(ctx)
	if err != nil {
		return application.SDEBlueprints{}, err
	}
	if !ok {
		return application.SDEBlueprints{}, missing("table blueprints")
	}
	body, err := c.get(ctx, u, c.maxBytes)
	if err != nil {
		return application.SDEBlueprints{}, err
	}
	out := application.SDEBlueprints{ReleaseID: release, TableVersion: version}
	for i, line := range bytes.Split(body, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		row, err := parseRow(line)
		if err != nil {
			return application.SDEBlueprints{}, fault.New(fault.UpstreamProtocol,
				fmt.Sprintf("SDE table blueprints has an invalid row at line %d", i+1))
		}
		if r, keep := recipeOf(*row.BlueprintType, row.Activities.Manufacturing); keep {
			out.Recipes = append(out.Recipes, r)
		} else {
			out.Skipped++
		}
	}
	return out, nil
}
