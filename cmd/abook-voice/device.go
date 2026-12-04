package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/auth"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/pgstore"
)

// runDevice: abook-voice device add <name> | list | remove <id>. Phones
// pair with `abook-voice pair`; `add` stays for development and the CLI
// client. The token is printed once; only its SHA-256 is stored. `remove`
// also drops the device's open connection on every server (NOTIFY).
func runDevice(ctx context.Context, args []string, out io.Writer) error {
	action, rest := splitAction(args)
	_, st, closeStore, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer closeStore()
	return deviceAction(ctx, st, action, rest, out)
}

// openStore loads the config and opens the migrated database, for the
// commands that run next to the server (device, pair).
func openStore(ctx context.Context) (config.Config, *pgstore.Store, func(), error) {
	cfg, err := config.Load(os.Getenv("ABV_CONFIG"))
	if err != nil {
		return cfg, nil, nil, err
	}
	if cfg.DatabaseURL == "" {
		return cfg, nil, nil, errors.New("ABV_DATABASE_URL is not set")
	}
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pool, err := db.Open(octx, cfg.DatabaseURL)
	if err != nil {
		return cfg, nil, nil, err
	}
	if err := db.Migrate(octx, pool); err != nil {
		pool.Close()
		return cfg, nil, nil, err
	}
	return cfg, pgstore.New(pool), pool.Close, nil
}

func deviceAction(ctx context.Context, st store.DeviceStore, action string, rest []string, out io.Writer) error {
	switch action {
	case "add":
		name, err := auth.CleanName(strings.Join(rest, " "))
		if err != nil {
			return errors.New("usage: device add <name> (1..100 characters)")
		}
		tok, hash, err := auth.NewToken()
		if err != nil {
			return err
		}
		d, err := st.CreateDevice(ctx, name, hash)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "device %s (%s)\ntoken %s\nThe token is shown only once.\n", d.ID, d.Name, tok)
		return err
	case "list", "":
		ds, err := st.ListDevices(ctx)
		if err != nil {
			return err
		}
		for _, d := range ds {
			seen := "never"
			if d.LastSeenAt != nil {
				seen = d.LastSeenAt.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(out, "%s  %-20s created %s  seen %s\n", d.ID, d.Name, d.CreatedAt.UTC().Format(time.RFC3339), seen)
		}
		return nil
	case "remove":
		if len(rest) != 1 {
			return errors.New("usage: device remove <id>")
		}
		if err := st.DeleteDevice(ctx, rest[0]); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "removed", rest[0], "and its jobs")
		return err
	}
	return fmt.Errorf("unknown device action %q (add | list | remove)", action)
}
