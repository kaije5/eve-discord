// Package redisx opens the Redis connection the job system uses. Redis holds queues, leases and
// caches that PostgreSQL can rebuild; errors never carry the URL, which may hold a password.
package redisx

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// Config selects the server and the client-side retry limits.
type Config struct {
	URL         secret.Secret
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
	if cfg.MaxRetries > 0 {
		opt.MaxRetries = cfg.MaxRetries
	}
	if cfg.DialTimeout > 0 {
		opt.DialTimeout = cfg.DialTimeout
	}
	c := &Client{c: redis.NewClient(opt)}
	if err := c.Ping(ctx); err != nil {
		_ = c.c.Close()
		return nil, err
	}
	return c, nil
}

// Ping checks that the server answers.
func (c *Client) Ping(ctx context.Context) error {
	if err := c.c.Ping(ctx).Err(); err != nil {
		return errors.New("redis connection failed or timed out")
	}
	return nil
}

// Redis returns the underlying client for adapters that need commands.
func (c *Client) Redis() *redis.Client { return c.c }

// Close closes the connection pool.
func (c *Client) Close() error { return c.c.Close() }
