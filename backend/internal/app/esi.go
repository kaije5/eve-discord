package app

import (
	"fmt"
	"net/url"
	"sync"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

// esiHolder builds the process's one ESI client the first time a module asks for it. Every module
// that reads ESI shares it, so they share one rate budget and one error-limit state.
type esiHolder struct {
	once   sync.Once
	client *esi.Client
	err    error
}

// esiClient is the shared ESI client. Called on a copy of the options made by StartWith, it hands
// every caller the same client; without a holder (a module wired by itself in a test) it builds
// its own.
func (o Options) esiClient(cfg *config.Config, clk clock.Clock) (*esi.Client, error) {
	if o.shared == nil {
		return buildESI(cfg, o, clk)
	}
	h := o.shared
	h.once.Do(func() { h.client, h.err = buildESI(cfg, o, clk) })
	return h.client, h.err
}

func buildESI(cfg *config.Config, opts Options, clk clock.Clock) (*esi.Client, error) {
	base := cfg.Eve.ESIBaseURL
	if opts.ESIBaseURL != "" {
		u, err := url.Parse(opts.ESIBaseURL)
		if err != nil {
			return nil, fmt.Errorf("esi: the base URL is not valid")
		}
		base = u
	}
	if base == nil {
		base, _ = url.Parse(defaultESIBase)
	}
	client, err := esi.New(esi.Config{BaseURL: base, UserAgent: cfg.Eve.UserAgent, CompatibilityDate: cfg.Eve.CompatibilityDate,
		Timeout: cfg.Eve.RequestTimeout, TokenReserve: cfg.Market.TokenReserve, MaxBodyBytes: esiMaxBody}, clk)
	if err != nil {
		return nil, fmt.Errorf("esi: %w", err)
	}
	return client, nil
}
