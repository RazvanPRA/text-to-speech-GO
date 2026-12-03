package logging

import (
	"bytes"
	"strings"
	"testing"
)

func TestTextAttrsNeverContainsText(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "info")
	secret := "It was a bright cold day in April"
	log.Info("synth", TextAttrs(secret))
	out := buf.String()
	if strings.Contains(out, "bright") {
		t.Fatalf("text leaked: %s", out)
	}
	if !strings.Contains(out, `"len":33`) || !strings.Contains(out, `"sha1":"`) {
		t.Fatalf("missing attrs: %s", out)
	}
}

func TestLevelFiltering(t *testing.T) {
	var buf bytes.Buffer
	New(&buf, "warn").Info("hidden")
	if buf.Len() != 0 {
		t.Fatalf("info logged at warn level: %s", buf.String())
	}
}
