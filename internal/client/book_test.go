package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeBook(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "book.txt")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadBook(t *testing.T) {
	chs, err := ReadBook(writeBook(t, "\n  One.\nTwo.\n\n\n Three. \n"), 400, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(chs) != 2 || len(chs[0]) != 2 || len(chs[1]) != 1 || chs[0][1] != "Two." || chs[1][0] != "Three." {
		t.Fatalf("chapters %q", chs)
	}
	if _, err := ReadBook(writeBook(t, "\n \n"), 400, 100); err == nil {
		t.Fatal("empty file accepted")
	}
}

func TestReadBookLimitsNeverQuoteText(t *testing.T) {
	for name, text := range map[string]string{
		"long":   "Short.\nThis secret line is too long.\n",
		"utf-16": "😀😀😀😀😀😀\n", // 6 runes, 12 UTF-16 units
		"many":   "a secret.\nb secret.\nc secret.\n",
		"nul":    "nul secret\x00.\n",
		"utf-8":  "bad secret \xff.\n",
	} {
		_, err := ReadBook(writeBook(t, text), 10, 2)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestSafeMatchesAudioCache(t *testing.T) {
	cases := map[string]string{
		"1b4e28ba-2fa1-11d2-883f-0016d3cca427": "1b4e28ba-2fa1-11d2-883f-0016d3cca427",
		"a/b..c":                               "a_b__c",
		"ăb":                                   "_b",  // one UTF-16 unit
		"😀x":                                   "__x", // a surrogate pair
	}
	for in, want := range cases {
		if got := safe(in); got != want {
			t.Errorf("safe(%q) = %q, want %q", in, got, want)
		}
	}
}
