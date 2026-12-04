package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveTokenPrecedence(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "token")
	if err := os.WriteFile(f, []byte("  from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var warn bytes.Buffer
	cases := []struct {
		file, env, flag, want string
		warns                 bool
	}{
		{f, "from-env", "from-flag", "from-file", false},
		{"", "from-env", "from-flag", "from-env", false},
		{"", "", "from-flag", "from-flag", true},
		{"", "", "", "", false},
	}
	for _, c := range cases {
		warn.Reset()
		got, err := resolveToken(c.file, c.env, c.flag, &warn)
		if err != nil || got != c.want || (warn.Len() > 0) != c.warns {
			t.Errorf("%+v: got %q %v, warned %q", c, got, err, warn.String())
		}
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{empty, filepath.Join(dir, "missing")} {
		if _, err := resolveToken(bad, "env", "", &warn); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}
