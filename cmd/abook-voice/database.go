package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db"
)

// openDatabase connects (waiting up to 30 s for Postgres) and migrates.
// It returns nil, nil when no database is configured (dev without compose).
func openDatabase(ctx context.Context, cfg config.Config, log *slog.Logger) (*pgxpool.Pool, error) {
	if cfg.DatabaseURL == "" {
		log.Warn("no database configured: jobs are not persisted (set ABV_DATABASE_URL)")
		return nil, nil
	}
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := db.Open(octx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	if err := db.Migrate(octx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	log.Info("database ready")
	return pool, nil
}

// runMigrate: abook-voice migrate [up|down|status]. "down" rolls back to an
// empty schema and needs --yes.
func runMigrate(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "confirm `down` (drops every table)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(os.Getenv("ABV_CONFIG"))
	if err != nil {
		return err
	}
	if cfg.DatabaseURL == "" {
		return errors.New("ABV_DATABASE_URL is not set")
	}
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	switch action := fs.Arg(0); action {
	case "", "up":
		if err := db.Migrate(ctx, pool); err != nil {
			return err
		}
	case "down":
		if !*yes {
			return errors.New("migrate down drops every table: add --yes")
		}
		if err := db.MigrateDownTo(ctx, pool, 0); err != nil {
			return err
		}
	case "status":
	default:
		return fmt.Errorf("unknown migrate action %q (up|down|status)", action)
	}
	st, err := db.MigrationStatus(ctx, pool)
	if err != nil {
		return err
	}
	for _, line := range st {
		fmt.Fprintln(out, line)
	}
	return nil
}
