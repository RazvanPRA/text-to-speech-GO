package pgstore_test

import (
	"testing"

	"github.com/RazvanPRA/text-to-speech-GO/internal/db/dbtest"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/pgstore"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store/storetest"
)

// Runs against a fresh migrated database per subtest in the compose
// test Postgres (skipped without ABV_TEST_DATABASE_URL).
func TestContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store { return pgstore.New(dbtest.New(t, false)) })
}
