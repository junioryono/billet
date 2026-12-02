package alloc

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/junioryono/billet/internal/state/ledgertest"
)

// TestMain drops the PostgreSQL template ledger this binary migrated, when a run
// against PostgreSQL built one, so a run leaves no database behind it (#1241).
func TestMain(m *testing.M) {
	code := m.Run()

	if err := ledgertest.DropPostgresTemplate(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "drop the PostgreSQL template ledger: %v\n", err)

		if code == 0 {
			code = 1
		}
	}

	os.Exit(code)
}
