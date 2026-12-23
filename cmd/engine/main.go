// Command engine runs the matching engine behind the HTTP API.
//
//	engine -addr :8080 -data ./data -markets BTC-USD,ETH-USD -sync fsync
//
// On start each market is recovered from its snapshot and WAL under
// -data/<market>/. On SIGINT or SIGTERM the server stops accepting requests,
// waits for in-flight ones, snapshots every market, and closes the WALs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/enzo2088/matching_engine/internal/api"
	"github.com/enzo2088/matching_engine/internal/sequencer"
)

func main() {
	if err := run(); err != nil {
		slog.Error("engine stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	data := flag.String("data", "./data", "data directory; each market uses data/<market>/")
	marketList := flag.String("markets", "BTC-USD", "comma-separated market names")
	syncMode := flag.String("sync", "fsync", `WAL durability: "fsync" (fsync every batch) or "none" (OS page cache; loses data on power loss)`)
	flag.Parse()

	var policy sequencer.SyncPolicy
	switch *syncMode {
	case "fsync":
		policy = sequencer.SyncEveryBatch
	case "none":
		policy = sequencer.SyncNever
	default:
		return fmt.Errorf(`-sync must be "fsync" or "none", got %q`, *syncMode)
	}
	var names []string
	for _, n := range strings.Split(*marketList, ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return errors.New("-markets is empty")
	}

	markets, err := sequencer.OpenMarkets(*data, names, sequencer.Config{Sync: policy})
	if err != nil {
		return err
	}
	for _, name := range markets.Names() {
		s, _ := markets.Get(name)
		rec := s.Recovery()
		slog.Info("market recovered", "market", name, "snapshot_seq", rec.SnapshotSeq,
			"replayed", rec.Replayed, "skipped", rec.Skipped, "truncated_bytes", rec.TruncatedBytes)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           api.NewHandler(markets),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", *addr, "markets", markets.Names(), "sync", *syncMode)
		serveErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		markets.Close()
		return err
	case <-ctx.Done():
	}

	slog.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Stop accepting and wait for in-flight requests, so no request is
	// answered after its market closes.
	shutdownErr := srv.Shutdown(shutCtx)
	snapErr := markets.SnapshotAll()
	closeErr := markets.Close()
	if err := errors.Join(shutdownErr, snapErr, closeErr); err != nil {
		return err
	}
	slog.Info("stopped cleanly")
	return nil
}
