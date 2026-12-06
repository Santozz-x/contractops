package operation_test

import (
	"context"
	"testing"

	"contractops/internal/execution/operation"
	"contractops/internal/testutil/pgtest"
)

// The Go table and the SQL function must agree on all 9 x 9 pairs (plus junk).
func TestGoAndSQLTransitionTablesAgree(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	states := append([]operation.State{}, operation.All...)
	states = append(states, "BOGUS")
	for _, from := range states {
		for _, to := range states {
			var sqlOK bool
			if err := db.Pool().QueryRow(ctx, `SELECT operation_transition_allowed($1, $2)`, string(from), string(to)).Scan(&sqlOK); err != nil {
				t.Fatal(err)
			}
			if goOK := operation.CanTransition(from, to); goOK != sqlOK {
				t.Errorf("%s -> %s: Go=%v SQL=%v", from, to, goOK, sqlOK)
			}
		}
	}
	for _, s := range states {
		var sqlTerm bool
		if err := db.Pool().QueryRow(ctx, `SELECT operation_state_is_terminal($1)`, string(s)).Scan(&sqlTerm); err != nil {
			t.Fatal(err)
		}
		if s.Terminal() != sqlTerm {
			t.Errorf("%s: terminal Go=%v SQL=%v", s, s.Terminal(), sqlTerm)
		}
	}
}
