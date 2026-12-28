package redisx_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisx"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/txguard"
)

func TestOpenPingsAndCloses(t *testing.T) {
	ns := redistest.New(t)
	c, err := redisx.Open(context.Background(), redisx.Config{URL: secret.New(ns.URL), MaxRetries: 2, DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenFailureNeverEchoesTheURL(t *testing.T) {
	for name, u := range map[string]string{
		"unreachable": "redis://:hunter2-canary@127.0.0.1:1",
		"bad scheme":  "http://:hunter2-canary@127.0.0.1:6379",
	} {
		_, err := redisx.Open(context.Background(), redisx.Config{URL: secret.New(u), DialTimeout: 200 * time.Millisecond})
		if err == nil {
			t.Fatalf("%s: opened", name)
		}
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: leaks: %v", name, err)
		}
	}
}

// A Redis call inside a database transaction would hold locks while it waits and would run again
// when the transaction is retried; the client refuses it for any context the runner marked.
func TestEveryCommandIsRefusedInsideADatabaseTransaction(t *testing.T) {
	ns := redistest.New(t)
	c, err := redisx.Open(context.Background(), redisx.Config{URL: secret.New(ns.URL), DialTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	inTx := txguard.Mark(context.Background())
	key := ns.Prefix + ":guard"
	if err := c.Redis().Set(inTx, key, "x", 0).Err(); !errors.Is(err, txguard.ErrInTransaction) {
		t.Fatalf("SET in a transaction: %v", err)
	}
	if _, err := c.Redis().Pipelined(inTx, func(p redis.Pipeliner) error { p.Set(inTx, key, "x", 0); return nil }); !errors.Is(err, txguard.ErrInTransaction) {
		t.Fatalf("pipeline in a transaction: %v", err)
	}
	if err := c.Ping(inTx); err == nil {
		t.Fatal("PING in a transaction was allowed")
	}
	if n, _ := ns.Client.Exists(context.Background(), key).Result(); n != 0 {
		t.Fatal("a refused command still reached the server")
	}
	// Outside the transaction, and after Unmark, the same calls work.
	if err := c.Redis().Set(context.Background(), key, "x", 0).Err(); err != nil {
		t.Fatalf("SET outside a transaction: %v", err)
	}
	if err := c.Redis().Set(txguard.Unmark(inTx), key, "y", 0).Err(); err != nil {
		t.Fatalf("SET after the commit: %v", err)
	}
}

// A server that accepts the connection and never answers must not hold a caller past the
// deadline of its context: the report command gives Redis three seconds, not the client's own
// read timeout, and a negative retry count means no retry at all.
func TestAContextDeadlineBoundsASilentServerAndNoRetriesCanBeAsked(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close() // never answers
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = redisx.Open(ctx, redisx.Config{URL: secret.New("redis://" + ln.Addr().String()), MaxRetries: -1})
	if err == nil {
		t.Fatal("a server that never answers was opened")
	}
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Fatalf("Open took %v with a 300ms context", took)
	}
}
