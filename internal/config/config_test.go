package config

import (
	"os"
	"path/filepath"
	"testing"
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
