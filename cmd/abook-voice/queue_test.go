package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
)

func writeBook(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "book.txt")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadChapters(t *testing.T) {
	lim := config.Default().Limits
	chs, err := readChapters(writeBook(t, "\n  One.\nTwo.\n\n\n Three. \n"), lim)
	if err != nil {
		t.Fatal(err)
	}
	if len(chs) != 2 || len(chs[0]) != 2 || len(chs[1]) != 1 || chs[0][1].Idx != 1 || chs[1][0].Text != "Three." || chs[1][0].Idx != 0 {
		t.Fatalf("chapters %+v", chs)
	}
	if _, err := readChapters(writeBook(t, "\n \n"), lim); err == nil {
		t.Fatal("empty file accepted")
	}
}

func TestReadChaptersLimitsNeverQuoteText(t *testing.T) {
	lim := config.Default().Limits
	lim.MaxSentenceChars, lim.MaxJobSentences = 10, 2
	for name, text := range map[string]string{
		"long":  "Short.\nThis secret line is too long.\n",
		"many":  "a secret.\nb secret.\nc secret.\n",
		"nul":   "nul secret\x00.\n",
		"utf-8": "bad secret \xff.\n",
	} {
		_, err := readChapters(writeBook(t, text), lim)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestQueueCommandListed(t *testing.T) {
	for _, c := range commands() {
		if c.name == "queue" {
			return
		}
	}
	t.Fatal("queue command missing")
}
