// Command geocheck-exporter runs geocheck on every node, keeps the results in
// ClickHouse and announces what changed.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"geocheck-exporter/internal/agent"
	"geocheck-exporter/internal/config"
	"geocheck-exporter/internal/hub"
	"geocheck-exporter/internal/notify"
	"geocheck-exporter/internal/store"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

const usage = `usage: geocheck-exporter <command>

  agent         run geocheck on an interval and send reports to the hub
  hub           receive reports, store them, announce changes
  notify-test   send a sample message to every configured destination
  version       print the version
`

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	command := ""
	if len(os.Args) == 2 {
		command = os.Args[1]
	}
	var err error
	switch command {
	case "agent":
		err = runAgent(ctx, log)
	case "hub":
		err = runHub(ctx, log)
	case "notify-test":
		err = notifyTest(ctx, log)
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil && ctx.Err() == nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func runAgent(ctx context.Context, log *slog.Logger) error {
	opt, err := config.LoadAgent()
	if err != nil {
		return err
	}
	opt.Version = version
	log.Info("agent running", "version", version, "node", opt.Node, "hub", opt.HubURL, "interval", opt.Interval.String())
	agent.New(opt, log).Run(ctx)
	return nil
}

func runHub(ctx context.Context, log *slog.Logger) error {
	cfg, err := config.LoadHub()
	if err != nil {
		return err
	}
	notifier, err := notify.New(cfg.Notify, log)
	if err != nil {
		return err
	}
	st, err := openStore(ctx, cfg.ClickHouse, log)
	if err != nil {
		return err
	}
	defer st.Close()
	h, err := hub.New(ctx, cfg.Hub, st, notifier, log)
	if err != nil {
		return err
	}

	delivered := make(chan struct{})
	go func() {
		defer close(delivered)
		notifier.Run(ctx)
	}()

	srv := &http.Server{Addr: cfg.Addr, Handler: h.Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("hub running", "version", version, "addr", cfg.Addr, "notify", notifier.Names())

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdown)
	<-delivered
	return err
}

// openStore waits for ClickHouse, which may still be starting.
func openStore(ctx context.Context, opt store.Options, log *slog.Logger) (*store.Store, error) {
	for delay := time.Second; ; delay = min(delay*2, 15*time.Second) {
		st, err := store.Open(ctx, opt)
		if err == nil {
			return st, nil
		}
		log.Warn("clickhouse not ready", "err", err, "retry_in", delay.String())
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func notifyTest(ctx context.Context, log *slog.Logger) error {
	opt, err := config.LoadNotify()
	if err != nil {
		return err
	}
	notifier, err := notify.New(opt, log)
	if err != nil {
		return err
	}
	results := notifier.Test(ctx)
	if len(results) == 0 {
		return errors.New("no destinations configured")
	}
	var failed error
	for name, err := range results {
		if err != nil {
			fmt.Printf("FAIL  %s: %v\n", name, err)
			failed = errors.New("some destinations failed")
			continue
		}
		fmt.Printf("OK    %s\n", name)
	}
	return failed
}
