// Package config loads the server configuration from a YAML file and
// ABV_* environment variables (environment wins).
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the whole server configuration.
type Config struct {
	Listen       string        `yaml:"listen"`
	HostLANIP    string        `yaml:"hostLanIp"`
	DatabaseURL  string        `yaml:"databaseUrl"`
	ModelsDir    string        `yaml:"modelsDir"`
	ManifestsDir string        `yaml:"manifestsDir"`
	AudioDir     string        `yaml:"audioDir"`
	LogLevel     string        `yaml:"logLevel"`
	Engine       string        `yaml:"engine"`
	FakeDelay    time.Duration `yaml:"fakeDelay"` // engine fake only: simulated synthesis time per sentence (e2e)
	Sherpa       Sherpa        `yaml:"sherpa"`
	Audio        Audio         `yaml:"audio"`
	Limits       Limits        `yaml:"limits"`
	Maintenance  Maintenance   `yaml:"maintenance"`
	Queue        Queue         `yaml:"queue"`
	Server       Server        `yaml:"server"`
	Shutdown     time.Duration `yaml:"shutdownTimeout"`
}

// Audio configures what is stored and sent for each sentence.
type Audio struct {
	Format     string  `yaml:"format"`     // aac | pcm16 (preferred; the phone may only accept pcm16)
	AACBitrate int     `yaml:"aacBitrate"` // bit/s, like the phone's AacCodec (48000)
	PeakDB     float64 `yaml:"peakDb"`     // peak ceiling in dBFS
	MaxGainDB  float64 `yaml:"maxGainDb"`  // boost limit; 0 only attenuates clipping audio
}

// Sherpa configures the sherpa engine. Zero values keep each manifest's defaults.
type Sherpa struct {
	Models     []string `yaml:"models"`     // manifest ids to load; empty loads every installed model
	Instances  int      `yaml:"instances"`  // instances per model
	NumThreads int      `yaml:"numThreads"` // threads per instance
	Provider   string   `yaml:"provider"`   // cpu | cuda
}

// Server configures the WebSocket hub.
type Server struct {
	HelloTimeout  time.Duration `yaml:"helloTimeout"`  // the first message must be hello within this
	PingInterval  time.Duration `yaml:"pingInterval"`  // keep-alive; a client that misses a pong is dropped
	WriteTimeout  time.Duration `yaml:"writeTimeout"`  // one frame
	ProgressEvery time.Duration `yaml:"progressEvery"` // job.progress throttle per job
	SweepEvery    time.Duration `yaml:"sweepEvery"`    // re-check undelivered chapters without an event
	// AllowPublicClients accepts clients whose address is not private
	// (loopback, RFC 1918, link-local, IPv6 ULA). Off by default: the server
	// is for the LAN only.
	AllowPublicClients bool `yaml:"allowPublicClients"`
}

// Queue configures the synthesis workers (internal/scheduler).
type Queue struct {
	MaxAttempts  int           `yaml:"maxAttempts"`  // tries per sentence, crashes included
	RetryBase    time.Duration `yaml:"retryBase"`    // first retry delay, doubled per attempt
	PollInterval time.Duration `yaml:"pollInterval"` // fallback when no NOTIFY arrives
	SynthTimeout time.Duration `yaml:"synthTimeout"` // one sentence
}

// Maintenance configures the periodic clean-up (internal/purge).
type Maintenance struct {
	Interval     time.Duration `yaml:"interval"`     // how often the purge runs
	JobRetention time.Duration `yaml:"jobRetention"` // idle finished/abandoned jobs are deleted after this
	AudioCapGB   float64       `yaml:"audioCapGb"`   // audio cache cap; 0 disables eviction
}

// AudioCapBytes converts the cap to bytes.
func (m Maintenance) AudioCapBytes() int64 { return int64(m.AudioCapGB * (1 << 30)) }

// Limits protects the server from oversized or abusive clients.
type Limits struct {
	MaxSentenceChars int `yaml:"maxSentenceChars"`
	MaxJobSentences  int `yaml:"maxJobSentences"`
	MaxConnections   int `yaml:"maxConnections"`
	ChaptersInFlight int `yaml:"chaptersInFlight"`
	MaxActiveJobs    int `yaml:"maxActiveJobs"`   // open + queued jobs per device
	MaxMessageBytes  int `yaml:"maxMessageBytes"` // one WebSocket message (a whole chapter)
	// Per client IP, for /v1/ws upgrades and every /v1 HTTP route: a token
	// bucket refilled at IPRate per second, holding at most IPBurst.
	IPRate  float64 `yaml:"ipRate"`
	IPBurst int     `yaml:"ipBurst"`
	// MaxJobsPerHour caps the jobs one device creates per hour, cancelled
	// ones included (open-then-cancel loops would otherwise grow the table).
	MaxJobsPerHour int `yaml:"maxJobsPerHour"`
	// PairPerMinute caps POST /v1/pair per client IP (burst and refill).
	PairPerMinute int `yaml:"pairPerMinute"`
}

// Default returns the configuration used when nothing is set.
func Default() Config {
	return Config{
		Listen:       ":7878",
		ModelsDir:    "/data/models",
		ManifestsDir: "/app/models",
		AudioDir:     "/data/audio",
		LogLevel:     "info",
		Engine:       "fake",
		Limits: Limits{
			MaxSentenceChars: 400,
			MaxJobSentences:  30000,
			MaxConnections:   4,
			ChaptersInFlight: 2,
			MaxActiveJobs:    4,
			MaxMessageBytes:  16 << 20,
			IPRate:           1,
			IPBurst:          20,
			PairPerMinute:    5,
			MaxJobsPerHour:   30,
		},
		Server: Server{
			HelloTimeout: 5 * time.Second, PingInterval: 30 * time.Second, WriteTimeout: 30 * time.Second,
			ProgressEvery: 500 * time.Millisecond, SweepEvery: 5 * time.Second,
		},
		Maintenance: Maintenance{
			Interval:     24 * time.Hour,
			JobRetention: 30 * 24 * time.Hour,
			AudioCapGB:   20,
		},
		Queue:    Queue{MaxAttempts: 3, RetryBase: 5 * time.Second, PollInterval: 5 * time.Second, SynthTimeout: 2 * time.Minute},
		Audio:    Audio{Format: "aac", AACBitrate: 48000, PeakDB: -1, MaxGainDB: 0},
		Shutdown: 10 * time.Second,
	}
}

// Load reads path (optional, "" skips the file) and applies env overrides.
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		b, err := os.ReadFile(filepath.Clean(path)) //nolint:gosec // operator-supplied config path
		switch {
		case errors.Is(err, os.ErrNotExist):
			// a missing file is fine: defaults + env
		case err != nil:
			return cfg, fmt.Errorf("read config: %w", err)
		default:
			if err := yaml.Unmarshal(b, &cfg); err != nil {
				return cfg, fmt.Errorf("parse config: %w", err)
			}
		}
	}
	if err := applyEnv(&cfg, os.LookupEnv); err != nil {
		return cfg, err
	}
	return cfg, cfg.Validate()
}

type lookupFunc func(string) (string, bool)

func applyEnv(cfg *Config, lookup lookupFunc) error {
	str := map[string]*string{
		"ABV_LISTEN":          &cfg.Listen,
		"ABV_HOST_LAN_IP":     &cfg.HostLANIP,
		"ABV_DATABASE_URL":    &cfg.DatabaseURL,
		"ABV_MODELS_DIR":      &cfg.ModelsDir,
		"ABV_MANIFESTS_DIR":   &cfg.ManifestsDir,
		"ABV_AUDIO_DIR":       &cfg.AudioDir,
		"ABV_LOG_LEVEL":       &cfg.LogLevel,
		"ABV_ENGINE":          &cfg.Engine,
		"ABV_AUDIO_FORMAT":    &cfg.Audio.Format,
		"ABV_SHERPA_PROVIDER": &cfg.Sherpa.Provider,
	}
	for k, p := range str {
		if v, ok := lookup(k); ok && v != "" {
			*p = v
		}
	}
	ints := map[string]*int{
		"ABV_MAX_SENTENCE_CHARS": &cfg.Limits.MaxSentenceChars,
		"ABV_MAX_JOB_SENTENCES":  &cfg.Limits.MaxJobSentences,
		"ABV_MAX_CONNECTIONS":    &cfg.Limits.MaxConnections,
		"ABV_CHAPTERS_IN_FLIGHT": &cfg.Limits.ChaptersInFlight,
		"ABV_MAX_ACTIVE_JOBS":    &cfg.Limits.MaxActiveJobs,
		"ABV_MAX_MESSAGE_BYTES":  &cfg.Limits.MaxMessageBytes,
		"ABV_IP_BURST":           &cfg.Limits.IPBurst,
		"ABV_PAIR_PER_MINUTE":    &cfg.Limits.PairPerMinute,
		"ABV_MAX_JOBS_PER_HOUR":  &cfg.Limits.MaxJobsPerHour,
		"ABV_SHERPA_INSTANCES":   &cfg.Sherpa.Instances,
		"ABV_SHERPA_THREADS":     &cfg.Sherpa.NumThreads,
		"ABV_QUEUE_MAX_ATTEMPTS": &cfg.Queue.MaxAttempts,
	}
	for k, p := range ints {
		if v, ok := lookup(k); ok && v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			*p = n
		}
	}
	durs := map[string]*time.Duration{
		"ABV_SHUTDOWN_TIMEOUT":    &cfg.Shutdown,
		"ABV_FAKE_DELAY":          &cfg.FakeDelay,
		"ABV_PURGE_INTERVAL":      &cfg.Maintenance.Interval,
		"ABV_JOB_RETENTION":       &cfg.Maintenance.JobRetention,
		"ABV_QUEUE_RETRY_BASE":    &cfg.Queue.RetryBase,
		"ABV_QUEUE_POLL_INTERVAL": &cfg.Queue.PollInterval,
		"ABV_QUEUE_SYNTH_TIMEOUT": &cfg.Queue.SynthTimeout,
		"ABV_HELLO_TIMEOUT":       &cfg.Server.HelloTimeout,
		"ABV_PING_INTERVAL":       &cfg.Server.PingInterval,
	}
	for k, p := range durs {
		if v, ok := lookup(k); ok && v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			*p = d
		}
	}
	if v, ok := lookup("ABV_SHERPA_MODELS"); ok && v != "" {
		cfg.Sherpa.Models = nil
		for _, id := range strings.Split(v, ",") {
			if id = strings.TrimSpace(id); id != "" {
				cfg.Sherpa.Models = append(cfg.Sherpa.Models, id)
			}
		}
	}
	if v, ok := lookup("ABV_IP_RATE"); ok && v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return fmt.Errorf("ABV_IP_RATE: %w", err)
		}
		cfg.Limits.IPRate = f
	}
	if v, ok := lookup("ABV_ALLOW_PUBLIC_CLIENTS"); ok && v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("ABV_ALLOW_PUBLIC_CLIENTS: %w", err)
		}
		cfg.Server.AllowPublicClients = b
	}
	if v, ok := lookup("ABV_AUDIO_CAP_GB"); ok && v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return fmt.Errorf("ABV_AUDIO_CAP_GB: %w", err)
		}
		cfg.Maintenance.AudioCapGB = f
	}
	return nil
}

// Validate rejects configurations the server cannot run with.
func (c Config) Validate() error {
	if c.Listen == "" {
		return errors.New("listen must be set")
	}
	if c.Limits.MaxSentenceChars <= 0 || c.Limits.MaxJobSentences <= 0 ||
		c.Limits.MaxConnections <= 0 || c.Limits.ChaptersInFlight <= 0 || c.Limits.MaxActiveJobs <= 0 || c.Limits.MaxMessageBytes <= 0 {
		return errors.New("limits must be positive")
	}
	if !(c.Limits.IPRate > 0) || c.Limits.IPBurst < 1 || c.Limits.PairPerMinute < 1 || c.Limits.MaxJobsPerHour < 1 {
		return errors.New("limits: ipRate must be > 0, ipBurst, pairPerMinute and maxJobsPerHour >= 1") // !(x > 0) also rejects NaN
	}
	if c.Sherpa.Instances < 0 || c.Sherpa.NumThreads < 0 {
		return errors.New("sherpa: instances and numThreads must be >= 0")
	}
	if c.Audio.Format != "aac" && c.Audio.Format != "pcm16" {
		return fmt.Errorf("audio.format %q: aac or pcm16", c.Audio.Format)
	}
	if c.Audio.AACBitrate < 16000 || c.Audio.AACBitrate > 320000 || !(c.Audio.PeakDB >= -30 && c.Audio.PeakDB <= 0) || !(c.Audio.MaxGainDB >= 0 && c.Audio.MaxGainDB <= 30) {
		return errors.New("audio: aacBitrate 16000..320000, peakDb -30..0, maxGainDb 0..30") // the !(...) form also rejects NaN
	}
	if c.FakeDelay < 0 {
		return errors.New("fakeDelay must be >= 0")
	}
	if c.Shutdown <= 0 {
		return errors.New("shutdownTimeout must be positive")
	}
	if c.Maintenance.Interval <= 0 || c.Maintenance.JobRetention <= 0 || c.Maintenance.AudioCapGB < 0 {
		return errors.New("maintenance: interval and jobRetention must be positive, audioCapGb >= 0")
	}
	if c.Queue.MaxAttempts < 1 || c.Queue.MaxAttempts > 20 || c.Queue.RetryBase <= 0 || c.Queue.PollInterval <= 0 || c.Queue.SynthTimeout <= 0 {
		return errors.New("queue: maxAttempts 1..20, retryBase, pollInterval and synthTimeout positive")
	}
	if s := c.Server; s.HelloTimeout <= 0 || s.PingInterval <= 0 || s.WriteTimeout <= 0 || s.ProgressEvery <= 0 || s.SweepEvery <= 0 {
		return errors.New("server: helloTimeout, pingInterval, writeTimeout, progressEvery and sweepEvery must be positive")
	}
	return nil
}
