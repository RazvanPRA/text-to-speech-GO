package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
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
