// Package redistest gives integration tests a Redis namespace of their own on a disposable
// server named by TEST_REDIS_URL. Same skip/fail rule as pgtest.
package redistest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

const EnvURL = "TEST_REDIS_URL"

// Namespace is a unique key prefix and a client on the shared server.
type Namespace struct {
	URL    string
	Prefix string
	Client *redis.Client
}

// New returns a fresh namespace and deletes its keys when the test ends.
func New(tb testing.TB) Namespace {
	tb.Helper()
	url := os.Getenv(EnvURL)
	if url == "" {
		if os.Getenv("CI") != "" {
			tb.Fatalf("%s is not set: integration tests need a disposable Redis in CI", EnvURL)
		}
		tb.Skipf("%s is not set", EnvURL)
	}
	opt, err := redis.ParseURL(url)
	if err != nil {
		tb.Fatalf("%s is not a Redis URL", EnvURL)
	}
	client := redis.NewClient(opt)
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		tb.Fatal(err)
	}
	ns := Namespace{URL: url, Prefix: "t" + hex.EncodeToString(b[:]), Client: client}
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ns.Wipe(ctx)
		_ = client.Close()
	})
	return ns
}

// Wipe deletes every key of the namespace: the state a lost or flushed Redis would leave.
func (n Namespace) Wipe(ctx context.Context) {
	var cursor uint64
	for {
		keys, next, err := n.Client.Scan(ctx, cursor, n.Prefix+":*", 500).Result()
		if err != nil {
			return
		}
		if len(keys) > 0 {
			_ = n.Client.Del(ctx, keys...).Err()
		}
		if cursor = next; cursor == 0 {
			return
		}
	}
}
