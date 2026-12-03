package db_test

import (
	"context"
	"strings"
	"testing"

	"github.com/RazvanPRA/text-to-speech-GO/internal/db"
	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbtest"
)

func TestMigrateUpDownUp(t *testing.T) {
	pool := dbtest.New(t, true)
	ctx := context.Background()
	count := func() int {
		var n int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name IN
			('devices','models_loaded','jobs','chapters','sentences','audio_cache')`).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 6 {
		t.Fatalf("after up: %d tables", n)
	}
	if err := db.Migrate(ctx, pool); err != nil { // idempotent
		t.Fatal(err)
	}
	if err := db.MigrateDownTo(ctx, pool, 0); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Fatalf("after down: %d tables", n)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st, err := db.MigrationStatus(ctx, pool)
	if err != nil || len(st) == 0 {
		t.Fatalf("status %v %v", st, err)
	}
	for _, line := range st {
		if !strings.Contains(line, "applied") {
			t.Fatalf("not applied: %s", line)
		}
	}
	if err := (db.Health{Pool: pool}).Check(ctx); err != nil {
		t.Fatal(err)
	}
}
