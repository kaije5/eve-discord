// Package redisx opens the Redis connection the job system uses. Redis holds queues, leases and
// caches that PostgreSQL can rebuild; errors never carry the URL, which may hold a password.
package redisx

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/txguard"
)

// Config selects the server and the client-side retry limits.
type Config struct {
	URL secret.Secret
	// MaxRetries is the client's retry count. Zero keeps the library default; a negative number
	// turns retries off.
	MaxRetries  int
	DialTimeout time.Duration
}

// Client is a connected Redis client.
type Client struct{ c *redis.Client }

// Open parses the URL, connects and pings.
func Open(ctx context.Context, cfg Config) (*Client, error) {
	opt, err := redis.ParseURL(cfg.URL.Reveal())
	if err != nil {
		return nil, errors.New("redis URL is invalid")
	}
	if cfg.MaxRetries != 0 {
		opt.MaxRetries = cfg.MaxRetries
	}
	// A command is bounded by the deadline of its context, not only by the client's own read
	// timeout, so a caller with a short budget (the work report) is never held past it.
	opt.ContextTimeoutEnabled = true
	if cfg.DialTimeout > 0 {
		opt.DialTimeout = cfg.DialTimeout
	}
	c := &Client{c: redis.NewClient(opt)}
	c.c.AddHook(txHook{})
	if err := c.Ping(ctx); err != nil {
		_ = c.c.Close()
		return nil, err
	}
	return c, nil
}

// txHook refuses every command and pipeline issued with a context that belongs to a database
// transaction (see txguard): the call would hold the transaction open for as long as Redis takes
// and would run again when the transaction is retried.
type txHook struct{}

func (txHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (txHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if err := txguard.Refuse(ctx, "redis "+cmd.Name()); err != nil {
			return err
		}
		return next(ctx, cmd)
	}
}

func (txHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if err := txguard.Refuse(ctx, "redis pipeline"); err != nil {
			return err
		}
		return next(ctx, cmds)
	}
}

// Ping checks that the server answers.
func (c *Client) Ping(ctx context.Context) error {
	if err := c.c.Ping(ctx).Err(); err != nil {
		if errors.Is(err, txguard.ErrInTransaction) {
			return err
		}
		return errors.New("redis connection failed or timed out")
	}
	return nil
}

// Redis returns the underlying client for adapters that need commands.
func (c *Client) Redis() *redis.Client { return c.c }

// Close closes the connection pool.
func (c *Client) Close() error { return c.c.Close() }
