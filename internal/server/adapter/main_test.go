//go:build e2e

package adapter_test

import (
	"fmt"
	"os"
	"testing"

	"NYCU-SDC/caravanserai/test/integration/controllerhelper"
	"NYCU-SDC/caravanserai/test/integration/testhelper"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

var shared struct {
	pool        *pgxpool.Pool
	databaseURL string
}

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	pool, databaseURL, cleanup, err := testhelper.StartPostgres()
	if err != nil {
		fmt.Fprintf(os.Stderr, "adapter integration: start postgres: %v\n", err)
		return 1
	}
	defer cleanup()
	shared.pool, shared.databaseURL = pool, databaseURL
	return m.Run()
}

// newSuite returns a migrated store over an empty database. Its controllers are
// not started.
func newSuite(t *testing.T) *controllerhelper.Suite {
	t.Helper()
	s := controllerhelper.NewSuite(t, shared.pool, shared.databaseURL, zap.NewNop())
	s.TruncateAll(t)
	return s
}
