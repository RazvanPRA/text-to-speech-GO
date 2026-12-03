package main

import (
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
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
	if code := run(context.Background(), []string{"client"}, &out, &errb); code != 1 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(errb.String(), "S6") {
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

func TestSayTextSources(t *testing.T) {
	if got, err := sayText([]string{"Hello", "world."}, ""); err != nil || got != "Hello world." {
		t.Fatalf("args: %q %v", got, err)
	}
	p := filepath.Join(t.TempDir(), "t.txt")
	if err := os.WriteFile(p, []byte("  From a file.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := sayText(nil, p); err != nil || got != "From a file." {
		t.Fatalf("file: %q %v", got, err)
	}
	if _, err := sayText([]string{"  "}, ""); err == nil {
		t.Fatal("empty text accepted")
	}
}

func TestSayFlagErrorsDoNotEchoText(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"say", "- Ce faci? intreba el."}, &out, &errb); code != 1 {
		t.Fatalf("code %d", code)
	}
	if strings.Contains(errb.String()+out.String(), "Ce faci") {
		t.Fatalf("text echoed: %s", errb.String())
	}
}

func TestCheckEncoder(t *testing.T) {
	ctx := context.Background()
	if err := checkEncoder(ctx, audio.Encoder{}, audio.FormatPCM16); err != nil {
		t.Fatal(err)
	}
	if err := checkEncoder(ctx, audio.Encoder{FFmpeg: "/bin/false", TempDir: t.TempDir()}, audio.FormatAAC); err == nil {
		t.Fatal("broken ffmpeg passed")
	}
}
