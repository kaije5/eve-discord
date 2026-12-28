package redisx_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redisx"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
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
