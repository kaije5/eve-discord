// Command companion is the EVE Companion Go backend. With no argument it serves. `healthcheck`
// probes a running server, `migrate` applies the shared migration history once and exits and
// `work-report` prints the job system's counts as JSON. The
// removed `db` commands and any other argument are refused, as in the Rust binary.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

// command picks what to do. A refused argument never starts the live services.
func command(args []string) (string, error) {
	switch {
	case len(args) == 0:
		return "serve", nil
	case len(args) == 1 && args[0] == "healthcheck":
		return "healthcheck", nil
	case len(args) == 1 && args[0] == "migrate":
		return "migrate", nil
	case len(args) == 1 && args[0] == "work-report":
		return "work-report", nil
	case args[0] == "db":
		return "", errors.New("the `companion db` commands were removed; back up and restore PostgreSQL with scripts/backup.sh and scripts/restore.sh")
	}
	return "", fmt.Errorf("unexpected argument `%s`: companion takes no arguments", args[0])
}

func run(ctx context.Context, args, environ []string, stdout io.Writer, stderr io.Writer) int {
	cmd, err := command(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if cmd == "healthcheck" {
		if err := healthcheck(ctx, environ); err != nil {
			fmt.Fprintln(stderr, "unhealthy:", err)
			return 1
		}
		return 0
	}
	cfg, err := config.Load(".env", environ)
	if err != nil {
		fmt.Fprintln(stderr, "fatal:", err)
		return 1
	}
	log, err := observe.NewLogger(stderr, cfg.App.LogLevel, cfg.App.LogFormat)
	if err != nil {
		fmt.Fprintln(stderr, "fatal:", err)
		return 1
	}
	if cmd == "migrate" {
		rep, err := app.Migrate(ctx, cfg, log)
		if err != nil {
			fmt.Fprintln(stderr, "fatal:", err)
			return 1
		}
		fmt.Fprintf(stdout, "migrate: applied %d of %d\n", len(rep.Applied), rep.Total)
		return 0
	}
	if cmd == "work-report" {
		ev, err := app.WorkReport(ctx, cfg, log)
		if err != nil {
			fmt.Fprintln(stderr, "fatal:", err)
			return 1
		}
		if err := json.NewEncoder(stdout).Encode(ev); err != nil {
			fmt.Fprintln(stderr, "fatal: could not write the report")
			return 1
		}
		return 0
	}
	running, err := app.Start(ctx, cfg, log)
	if err != nil {
		// Error messages never contain secrets; stderr always works.
		log.Error("fatal start-up error", "error", err.Error())
		fmt.Fprintln(stderr, "fatal:", err)
		return 1
	}
	if err := running.Wait(); err != nil {
		log.Error("service stopped with an error", "error", err.Error())
		return 1
	}
	return 0
}

// healthcheck asks the running service for /healthz on the configured bind port. The container
// image has no shell or curl, so the HEALTHCHECK instruction runs this command.
func healthcheck(ctx context.Context, environ []string) error {
	bind := "127.0.0.1:8080"
	for _, kv := range environ {
		if v, ok := strings.CutPrefix(kv, "EVE_COMPANION__APP__BIND_ADDR="); ok && strings.TrimSpace(v) != "" {
			bind = strings.TrimSpace(v)
		}
	}
	ap, err := netip.ParseAddrPort(bind)
	if err != nil {
		return errors.New("bind address is invalid")
	}
	host := ap.Addr()
	if host.IsUnspecified() {
		host = netip.MustParseAddr("127.0.0.1")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+netip.AddrPortFrom(host, ap.Port()).String()+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return errors.New("no answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}
