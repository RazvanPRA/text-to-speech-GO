package main

import (
	"bytes"
	"context"
	"flag"
	"strings"
	"testing"

	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
)

func TestRunVersion(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"version"}, &out, &errb); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	if !strings.HasPrefix(out.String(), "abook-voice ") {
		t.Fatalf("got %q", out.String())
	}
}

func TestRunUnknownShowsUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"nope"}, &out, &errb); code != 2 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(errb.String(), "serve") {
		t.Fatalf("usage missing: %s", errb.String())
	}
}

func TestStubReportsMilestone(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"say"}, &out, &errb); code != 1 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(errb.String(), "S3") {
		t.Fatalf("got %s", errb.String())
	}
}

func TestDefaultHealthURL(t *testing.T) {
	cases := map[string]string{
		":7878":        "http://127.0.0.1:7878/healthz",
		"0.0.0.0:9000": "http://127.0.0.1:9000/healthz",
		"garbage":      "http://127.0.0.1:7878/healthz",
	}
	for in, want := range cases {
		if got := defaultHealthURL(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestBuildDepsEngines(t *testing.T) {
	cfg := config.Default()
	d, err := buildDeps(cfg)
	if err != nil || d.engines == nil || len(d.checks) != 1 {
		t.Fatalf("fake: %+v %v", d, err)
	}
	if err := d.checks[0].Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg.Engine, cfg.ManifestsDir, cfg.ModelsDir = "sherpa", "../../models", t.TempDir()
	if _, err := buildDeps(cfg); err == nil || !strings.Contains(err.Error(), "models fetch") {
		t.Fatalf("sherpa without models: %v", err)
	}
	cfg.Sherpa.Models = []string{"kokoro"}
	if _, err := buildDeps(cfg); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("explicit model not installed: %v", err)
	}
	cfg.Engine = "nope"
	if _, err := buildDeps(cfg); err == nil {
		t.Fatal("unknown engine accepted")
	}
}

func TestSplitActionAcceptsBothOrders(t *testing.T) {
	for _, args := range [][]string{{"down", "--yes"}, {"--yes", "down"}} {
		action, rest := splitAction(args)
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		yes := fs.Bool("yes", false, "")
		if err := fs.Parse(rest); err != nil {
			t.Fatal(err)
		}
		if action == "" {
			action = fs.Arg(0)
		}
		if action != "down" || !*yes {
			t.Fatalf("%v: action %q yes %v", args, action, *yes)
		}
	}
}
