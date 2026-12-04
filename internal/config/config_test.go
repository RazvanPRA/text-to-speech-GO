package config

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadDefaultsWhenFileMissing(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":7878" || cfg.Limits.MaxSentenceChars != 400 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestFileThenEnvOverride(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte("listen: \":9000\"\nengine: sherpa\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ABV_ENGINE", "fake")
	t.Setenv("ABV_MAX_CONNECTIONS", "2")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":9000" || cfg.Engine != "fake" || cfg.Limits.MaxConnections != 2 {
		t.Fatalf("got %+v", cfg)
	}
}

func TestBadEnvInt(t *testing.T) {
	cfg := Default()
	err := applyEnv(&cfg, func(k string) (string, bool) {
		if k == "ABV_MAX_CONNECTIONS" {
			return "x", true
		}
		return "", false
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestValidateRejectsZeroLimits(t *testing.T) {
	cfg := Default()
	cfg.Limits.MaxConnections = 0
	if cfg.Validate() == nil {
		t.Fatal("expected error")
	}
}

func TestEnvShutdownAndChapters(t *testing.T) {
	t.Setenv("ABV_SHUTDOWN_TIMEOUT", "3s")
	t.Setenv("ABV_CHAPTERS_IN_FLIGHT", "1")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Shutdown.Seconds() != 3 || cfg.Limits.ChaptersInFlight != 1 {
		t.Fatalf("got %+v", cfg)
	}
}

func TestValidateRejectsZeroShutdown(t *testing.T) {
	cfg := Default()
	cfg.Shutdown = 0
	if cfg.Validate() == nil {
		t.Fatal("expected error")
	}
}

func TestMaintenanceDefaultsAndEnv(t *testing.T) {
	cfg := Default()
	if cfg.Maintenance.AudioCapBytes() != 20<<30 {
		t.Fatalf("cap %d", cfg.Maintenance.AudioCapBytes())
	}
	t.Setenv("ABV_AUDIO_CAP_GB", "0.5")
	t.Setenv("ABV_JOB_RETENTION", "48h")
	t.Setenv("ABV_PURGE_INTERVAL", "1h")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Maintenance.AudioCapBytes() != 1<<29 || cfg.Maintenance.JobRetention.Hours() != 48 || cfg.Maintenance.Interval.Hours() != 1 {
		t.Fatalf("got %+v", cfg.Maintenance)
	}
	t.Setenv("ABV_AUDIO_CAP_GB", "-1")
	if _, err := Load(""); err == nil {
		t.Fatal("negative cap accepted")
	}
}

func TestSherpaEnv(t *testing.T) {
	t.Setenv("ABV_SHERPA_MODELS", " kokoro-v1_0-int8 , ,piper-lessac-medium")
	t.Setenv("ABV_SHERPA_INSTANCES", "3")
	t.Setenv("ABV_SHERPA_THREADS", "2")
	t.Setenv("ABV_SHERPA_PROVIDER", "cuda")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Sherpa
	if len(s.Models) != 2 || s.Models[0] != "kokoro-v1_0-int8" || s.Models[1] != "piper-lessac-medium" ||
		s.Instances != 3 || s.NumThreads != 2 || s.Provider != "cuda" {
		t.Fatalf("got %+v", s)
	}
	t.Setenv("ABV_SHERPA_INSTANCES", "-1")
	if _, err := Load(""); err == nil {
		t.Fatal("negative instances accepted")
	}
}

func TestAudioDefaultsAndValidation(t *testing.T) {
	a := Default().Audio
	if a.Format != "aac" || a.AACBitrate != 48000 || a.PeakDB != -1 || a.MaxGainDB != 0 {
		t.Fatalf("%+v", a)
	}
	t.Setenv("ABV_AUDIO_FORMAT", "pcm16")
	if cfg, err := Load(""); err != nil || cfg.Audio.Format != "pcm16" {
		t.Fatalf("%+v %v", cfg.Audio, err)
	}
	t.Setenv("ABV_AUDIO_FORMAT", "mp3")
	if _, err := Load(""); err == nil {
		t.Fatal("mp3 accepted")
	}
}

func TestAudioRejectsNonFiniteLevels(t *testing.T) {
	for _, bad := range []float64{math.NaN(), math.Inf(-1), -40, 1} {
		c := Default()
		c.Audio.PeakDB = bad
		if c.Validate() == nil {
			t.Errorf("peakDb %v accepted", bad)
		}
	}
	c := Default()
	c.Audio.MaxGainDB = math.NaN()
	if c.Validate() == nil {
		t.Error("maxGainDb NaN accepted")
	}
}

func TestQueueDefaultsEnvAndValidation(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if q := cfg.Queue; q.MaxAttempts != 3 || q.RetryBase != 5*time.Second || q.PollInterval != 5*time.Second || q.SynthTimeout != 2*time.Minute {
		t.Fatalf("defaults %+v", q)
	}
	t.Setenv("ABV_QUEUE_MAX_ATTEMPTS", "5")
	t.Setenv("ABV_QUEUE_RETRY_BASE", "1s")
	t.Setenv("ABV_QUEUE_POLL_INTERVAL", "2s")
	t.Setenv("ABV_QUEUE_SYNTH_TIMEOUT", "30s")
	cfg, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if q := cfg.Queue; q.MaxAttempts != 5 || q.RetryBase != time.Second || q.PollInterval != 2*time.Second || q.SynthTimeout != 30*time.Second {
		t.Fatalf("env %+v", q)
	}
	t.Setenv("ABV_QUEUE_MAX_ATTEMPTS", "0")
	if _, err := Load(""); err == nil {
		t.Fatal("maxAttempts 0 accepted")
	}
}

func TestServerAndJobLimitsDefaultsAndEnv(t *testing.T) {
	t.Setenv("ABV_MAX_ACTIVE_JOBS", "2")
	t.Setenv("ABV_HELLO_TIMEOUT", "2s")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Limits.MaxActiveJobs != 2 || cfg.Server.HelloTimeout != 2*time.Second ||
		cfg.Limits.MaxMessageBytes != 16<<20 || cfg.Server.PingInterval != 30*time.Second ||
		cfg.Server.ProgressEvery != 500*time.Millisecond || cfg.Server.SweepEvery != 5*time.Second {
		t.Fatalf("got %+v %+v", cfg.Limits, cfg.Server)
	}
	bad := Default()
	bad.Server.SweepEvery = 0
	if bad.Validate() == nil {
		t.Fatal("zero sweepEvery accepted")
	}
	bad = Default()
	bad.Limits.MaxActiveJobs = 0
	if bad.Validate() == nil {
		t.Fatal("zero maxActiveJobs accepted")
	}
}

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "configs", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	if cfg.Server != want.Server || cfg.Limits != want.Limits {
		t.Fatalf("example drifted from defaults: %+v %+v", cfg.Server, cfg.Limits)
	}
}

func TestSecurityDefaultsAndEnv(t *testing.T) {
	cfg := Default()
	if cfg.Limits.IPRate != 1 || cfg.Limits.IPBurst != 20 || cfg.Server.AllowPublicClients {
		t.Fatalf("defaults %+v %+v", cfg.Limits, cfg.Server)
	}
	t.Setenv("ABV_IP_RATE", "0.5")
	t.Setenv("ABV_IP_BURST", "3")
	t.Setenv("ABV_ALLOW_PUBLIC_CLIENTS", "true")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Limits.IPRate != 0.5 || cfg.Limits.IPBurst != 3 || !cfg.Server.AllowPublicClients {
		t.Fatalf("env %+v %+v", cfg.Limits, cfg.Server)
	}
	for _, bad := range []func(*Config){
		func(c *Config) { c.Limits.IPRate = 0 },
		func(c *Config) { c.Limits.IPRate = math.NaN() },
		func(c *Config) { c.Limits.IPBurst = 0 },
		func(c *Config) { c.Limits.PairPerMinute = 0 },
		func(c *Config) { c.Limits.MaxJobsPerHour = 0 },
	} {
		c := Default()
		bad(&c)
		if c.Validate() == nil {
			t.Fatalf("accepted %+v", c.Limits)
		}
	}
	t.Setenv("ABV_ALLOW_PUBLIC_CLIENTS", "maybe")
	if _, err := Load(""); err == nil {
		t.Fatal("bad bool accepted")
	}
}
