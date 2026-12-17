package ingress

import "testing"

// budgetSpent flips from false to true once the connection's shared
// signature-check budget is drained. The gate reads it to decide whether a 421
// (wrong SNI) should also ask the client to reconnect.
func TestConnVerify_BudgetSpent(t *testing.T) {
	cv := newConnVerify()
	if cv.budgetSpent() {
		t.Fatal("a fresh budget must not read as spent")
	}
	for i := 0; i < maxConnSigChecks; i++ {
		cv.budget.spend()
	}
	if !cv.budgetSpent() {
		t.Fatalf("budget must read spent after %d checks", maxConnSigChecks)
	}
}
