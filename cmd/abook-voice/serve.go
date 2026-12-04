package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/audiostore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine/fake"
	"github.com/RazvanPRA/text-to-speech-GO/internal/keylock"
	"github.com/RazvanPRA/text-to-speech-GO/internal/logging"
	"github.com/RazvanPRA/text-to-speech-GO/internal/purge"
	"github.com/RazvanPRA/text-to-speech-GO/internal/ratelimit"
	"github.com/RazvanPRA/text-to-speech-GO/internal/server"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/pgstore"
)

func runServe(ctx context.Context, args []string, _ io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("config", os.Getenv("ABV_CONFIG"), "path to config.yaml")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	log := logging.New(os.Stderr, cfg.LogLevel)
	deps, err := buildDeps(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = deps.engines.Close() }()
	// Encode a short test tone, so a missing or broken ffmpeg fails now, not
	// on every sentence. Temp files go to the audio volume (purge sweeps them).
	encoder := audio.Encoder{AACBitrate: cfg.Audio.AACBitrate, TempDir: cfg.AudioDir}
	if err := checkEncoder(ctx, encoder, audio.Format(cfg.Audio.Format)); err != nil {
		return fmt.Errorf("audio.format %s: %w", cfg.Audio.Format, err)
	}
	// One lock set for every writer of audio files: the purger and the
	// audiostore.Store of the queue workers.
	cacheLocks := keylock.New()
	for _, id := range deps.skipped {
		log.Warn("model not installed, skipped", "model", id)
	}
	wctx, cancelWarm := context.WithTimeout(ctx, 2*time.Minute)
	err = deps.engines.Warm(wctx)
	cancelWarm()
	if err != nil {
		return fmt.Errorf("load models: %w", err)
	}
	pool, err := openDatabase(ctx, cfg, log)
	if err != nil {
		return err
	}
	var (
		hub *server.Hub
		api *server.APIOptions
	)
	if pool != nil {
		defer pool.Close()
		deps.checks = append(deps.checks, db.Health{Pool: pool})
		pgst := pgstore.New(pool)
		purger := &purge.Purger{
			Store:         pgst,
			AudioDir:      cfg.AudioDir,
			MaxCacheBytes: cfg.Maintenance.AudioCapBytes(),
			JobRetention:  cfg.Maintenance.JobRetention,
			Interval:      cfg.Maintenance.Interval,
			Log:           log,
			Locks:         cacheLocks,
		}
		// Stop and wait for the purger before the deferred pool.Close runs.
		pctx, stopPurge := context.WithCancel(ctx)
		purgeDone := make(chan struct{})
		go func() { defer close(purgeDone); purger.Run(pctx) }()
		defer func() { stopPurge(); <-purgeDone }()
		// The queue workers share the purger's key locks; their deferred stop
		// runs before the purger's and before pool.Close. The hub reads the
		// same audio store and hears the workers' events.
		as := &audiostore.Store{
			Dir: cfg.AudioDir, Index: pgst, Encoder: encoder,
			PeakDB: cfg.Audio.PeakDB, MaxGainDB: cfg.Audio.MaxGainDB, Locks: cacheLocks,
		}
		hub = server.NewHub(server.HubOptions{
			Store: pgst, Audio: as, Models: deps.engines, Format: audio.Format(cfg.Audio.Format),
			Limits: cfg.Limits, Server: cfg.Server, Version: version, Log: log,
		})
		// Every serve process listens for device removals (`device remove`
		// runs in another process) and drops revoked connections at once.
		// Without the listener the hub's sweep still catches them.
		stopDevices := watchDevices(ctx, pool, hub, log)
		defer stopDevices()
		api = &server.APIOptions{
			Store: pgst, Engines: deps.engines, Limits: cfg.Limits, PeakDB: cfg.Audio.PeakDB, MaxGainDB: cfg.Audio.MaxGainDB,
			SynthTimeout: cfg.Queue.SynthTimeout, Log: log, Version: version,
			PairLimiter: ratelimit.New(float64(cfg.Limits.PairPerMinute)/60, cfg.Limits.PairPerMinute, nil),
		}
		stopQueue, err := startQueue(ctx, cfg, log, pool, pgst, deps.engines, as, hub)
		if err != nil {
			return err
		}
		defer stopQueue()
	}
	// Request contexts are NOT tied to the signal context, so in-flight
	// requests can drain during Shutdown; they are cancelled after it.
	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()
	srv := &http.Server{
		Addr: cfg.Listen,
		Handler: server.NewHandler(server.Options{
			Version: version, Logger: log, Checks: deps.checks, Hub: hub, API: api,
			AllowPublicClients: cfg.Server.AllowPublicClients,
			IPLimiter:          ratelimit.New(cfg.Limits.IPRate, cfg.Limits.IPBurst, nil),
		}),
		ReadHeaderTimeout: 5 * time.Second,
		// No ReadTimeout: its deadline would outlive the WebSocket hijack.
		IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return reqCtx },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "addr", cfg.Listen, "engine", cfg.Engine, "version", version)

	select {
	case err := <-errc:
		return fmt.Errorf("listen: %w", err)
	case <-ctx.Done():
	}
	log.Info("shutting down")
	if hub != nil {
		hub.Close() // WebSocket connections are hijacked: Shutdown does not wait for them
	}
	sctx, cancel := context.WithTimeout(context.Background(), cfg.Shutdown)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type deps struct {
	engines *engine.Registry
	checks  []server.Health
	skipped []string // models not installed
}

func buildDeps(cfg config.Config) (deps, error) {
	switch cfg.Engine {
	case string(engine.KindFake):
		reg := engine.NewRegistry()
		err := reg.Register(engine.Spec{
			ID: "fake", Kind: engine.KindFake, Rev: "fake-1", Voices: fake.New(fake.Options{}).Voices(), Instances: 1,
			New: func() (engine.Model, error) { return fake.New(fake.Options{Delay: cfg.FakeDelay}), nil },
		})
		return deps{engines: reg, checks: []server.Health{reg}}, err
	case string(engine.KindSherpa):
		reg, skipped, err := sherpaRegistry(cfg)
		if err != nil {
			return deps{}, err
		}
		return deps{engines: reg, checks: []server.Health{reg}, skipped: skipped}, nil
	default:
		return deps{}, fmt.Errorf("unknown engine %q (fake | sherpa)", cfg.Engine)
	}
}

// defaultHealthURL probes the port the server is configured to listen on.
func defaultHealthURL(listen string) string {
	_, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		port = "7878"
	}
	return "http://127.0.0.1:" + port + "/healthz"
}

func runHealthcheck(ctx context.Context, args []string, out io.Writer) error {
	cfg, err := config.Load(os.Getenv("ABV_CONFIG"))
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	url := fs.String("url", defaultHealthURL(cfg.Listen), "health URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, *url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("health: %s", res.Status)
	}
	_, err = fmt.Fprintln(out, "ok")
	return err
}

// checkEncoder encodes 100 ms of a quiet tone in f.
func checkEncoder(ctx context.Context, e audio.Encoder, f audio.Format) error {
	tone := make([]float32, 2400)
	for i := range tone {
		tone[i] = float32(0.1 * math.Sin(2*math.Pi*440*float64(i)/24000))
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, err := e.Encode(ctx, tone, 24000, f)
	return err
}

// watchDevices runs a lock-free listener on db.DevicesChannel that makes the
// hub re-check its connected devices. The returned stop waits for the
// listener before closing its connection (a pgx conn is not shared).
func watchDevices(ctx context.Context, pool *pgxpool.Pool, hub *server.Hub, log *slog.Logger) (stop func()) {
	l := &db.Listener{Pool: pool, Channel: db.DevicesChannel, Log: log}
	lctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Until the first connect succeeds, revocations wait for the sweep.
		for backoff := 500 * time.Millisecond; ; backoff = min(backoff*2, 30*time.Second) {
			err := l.Connect(lctx)
			if err == nil {
				break
			}
			log.Warn("device listener unavailable, retrying; revocations wait for the sweep", "in", backoff, "err", err)
			select {
			case <-lctx.Done():
				return
			case <-time.After(backoff):
			}
		}
		hub.RecheckDevices(lctx) // removals while it was not listening
		if err := l.Run(lctx, func() { hub.RecheckDevices(lctx) }); err != nil {
			log.Warn("device listener stopped", "err", err)
		}
	}()
	return func() {
		cancel()
		<-done
		l.Close()
	}
}
