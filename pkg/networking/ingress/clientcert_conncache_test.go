package ingress

import (
	"crypto/x509"
	"testing"
	"time"
)

// The per-connection cache verifies once per CA pool pointer, caches refusals,
// re-verifies against a different pool (a CA change yields a new pointer), and
// does not serve a success past the chain's earliest expiry.
func TestConnVerify_Cache(t *testing.T) {
	poolA := x509.NewCertPool()
	poolB := x509.NewCertPool()
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Second)

	t.Run("success cached", func(t *testing.T) {
		cv := newConnVerify()
		calls := 0
		do := func() (bool, time.Time) { calls++; return true, future }
		first := cv.verify(poolA, do)
		second := cv.verify(poolA, do)
		if !first || !second {
			t.Fatal("want ok both times")
		}
		if calls != 1 {
			t.Fatalf("verified %d times, want 1 (cached)", calls)
		}
	})

	t.Run("refusal cached", func(t *testing.T) {
		cv := newConnVerify()
		calls := 0
		do := func() (bool, time.Time) { calls++; return false, time.Time{} }
		first := cv.verify(poolA, do)
		second := cv.verify(poolA, do)
		if first || second {
			t.Fatal("want refusal both times")
		}
		if calls != 1 {
			t.Fatalf("verified %d times, want 1 (refusal cached)", calls)
		}
	})

	t.Run("different pool re-verifies", func(t *testing.T) {
		cv := newConnVerify()
		calls := 0
		do := func() (bool, time.Time) { calls++; return true, future }
		cv.verify(poolA, do)
		cv.verify(poolB, do) // pool swapped (CA change) -> new pointer -> miss
		if calls != 2 {
			t.Fatalf("verified %d times, want 2 (pool changed)", calls)
		}
	})

	t.Run("expired chain re-verifies", func(t *testing.T) {
		cv := newConnVerify()
		calls := 0
		do := func() (bool, time.Time) { calls++; return true, past }
		cv.verify(poolA, do) // cached ok, but already expired
		cv.verify(poolA, do) // must re-check, not serve the stale ok
		if calls != 2 {
			t.Fatalf("verified %d times, want 2 (expiry re-checked)", calls)
		}
	})
}
