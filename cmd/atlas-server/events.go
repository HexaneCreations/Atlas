package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hexane/atlas/internal/app"
	"github.com/hexane/atlas/internal/platform/postgres"
	"github.com/hexane/atlas/internal/plugin/docker"
	storageeventstore "github.com/hexane/atlas/internal/storage/eventstore"
)

// eventsCommand dispatches `atlas-server events <subcommand>`.
func eventsCommand(configPath string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: atlas-server events <purge-docker-daemon> [flags]")
	}
	switch args[0] {
	case "purge-docker-daemon":
		opts, err := parsePurgeDockerDaemon(args[1:])
		if err != nil {
			return err
		}
		return withEventRepository(configPath, func(ctx context.Context, repo *storageeventstore.Repository) error {
			return purgeDockerDaemon(ctx, os.Stdout, repo, opts)
		})
	default:
		return fmt.Errorf("unknown events subcommand %q", args[0])
	}
}

func parsePurgeDockerDaemon(args []string) (storageeventstore.PurgeOptions, error) {
	flags := flag.NewFlagSet("atlas-server events purge-docker-daemon", flag.ContinueOnError)
	dryRun := flags.Bool("dry-run", false, "report the rows per chunk and delete nothing")
	yes := flags.Bool("yes", false, "confirm the deletion (required unless --dry-run)")
	batch := flags.Int("batch-size", 5000, "rows per delete batch for uncompressed chunks")
	pause := flags.Duration("sleep", 200*time.Millisecond, "pause between batches")
	if err := flags.Parse(args); err != nil {
		return storageeventstore.PurgeOptions{}, err
	}
	if flags.NArg() > 0 {
		return storageeventstore.PurgeOptions{}, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if !*dryRun && !*yes {
		return storageeventstore.PurgeOptions{}, errors.New("this permanently deletes every docker.daemon.event row; pass --dry-run to inspect or --yes to proceed")
	}
	if *batch <= 0 || *batch > 50000 {
		return storageeventstore.PurgeOptions{}, errors.New("--batch-size must be between 1 and 50000")
	}
	if *pause < 0 {
		return storageeventstore.PurgeOptions{}, errors.New("--sleep must not be negative")
	}
	return storageeventstore.PurgeOptions{
		Topic: string(docker.TopicDaemonEvent), BatchSize: *batch, Pause: *pause, DryRun: *dryRun,
	}, nil
}

// purgeDockerDaemon deletes every docker.daemon.event row. These events
// have no consumer, and those from older agents carry exec command lines.
func purgeDockerDaemon(ctx context.Context, w io.Writer, repo *storageeventstore.Repository, opts storageeventstore.PurgeOptions) error {
	opts.Progress = func(p storageeventstore.PurgeProgress) {
		if p.Chunk == "" {
			fmt.Fprintf(w, "compressed batches: %d rows deleted\n", p.Deleted)
			return
		}
		fmt.Fprintf(w, "%s: %d rows deleted (%d this chunk)\n", p.Chunk, p.Deleted, p.Total)
	}

	start := time.Now()
	res, err := repo.PurgeTopic(ctx, opts)
	for _, c := range res.Chunks {
		state := "uncompressed"
		if c.Compressed {
			state = "compressed"
		}
		fmt.Fprintf(w, "chunk %s %s..%s %s: %d rows before\n", c.Name,
			c.RangeStart.UTC().Format(time.DateOnly), c.RangeEnd.UTC().Format(time.DateOnly), state, c.Rows)
	}
	if err != nil {
		return err
	}
	if opts.DryRun {
		fmt.Fprintf(w, "dry run: %d rows in %d chunks would be deleted\n", res.Remaining, len(res.Chunks))
		return nil
	}
	fmt.Fprintf(w, "deleted %d uncompressed and %d compressed rows in %s; %d remain\n",
		res.DeletedUncompressed, res.DeletedCompressed, time.Since(start).Round(time.Second), res.Remaining)
	return nil
}

// withEventRepository opens the server's database for the events commands,
// the same pattern [withRepository] uses.
func withEventRepository(configPath string, fn func(context.Context, *storageeventstore.Repository) error) error {
	cfg, logger, err := app.LoadConfigAndLogger(configPath)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool := postgres.NewPool(cfg.Database, logger)
	if err := pool.Start(ctx); err != nil {
		return err
	}
	defer func() { _ = pool.Stop(context.WithoutCancel(ctx)) }()

	return fn(ctx, storageeventstore.NewRepository(pool.DB()))
}
