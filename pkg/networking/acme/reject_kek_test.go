package acme

import (
	"bytes"
	"context"
	"testing"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/stretchr/testify/require"
)

// Reject reads the current record's data to add its marker. On a record the
// running key can't decrypt, the strict UpdateIf aborts rather than handing
// Reject empty data — otherwise the write-back would drop the cert and key and
// leave only the rejection marker. The stored cert must survive untouched.
func TestReject_UnreadableRecord_AbortsAndKeepsCert(t *testing.T) {
	ctx := context.Background()
	ts := store.NewMemoryStore()
	require.NoError(t, ts.Open(""))
	t.Cleanup(func() { _ = ts.Close() })

	const host = "example.com"
	cert, key := []byte("CERT-PEM"), []byte("KEY-PEM")

	// A cert written under a different master key.
	otherKEK := bytes.Repeat([]byte{0xAB}, 32)
	under := NewBadgerCertStore(ts, repos.WithKEKBytes(otherKEK))
	require.NoError(t, under.Set(ctx, host, cert, key))

	// The running store uses a different key, so the record is undecryptable.
	cs := NewBadgerCertStore(ts, repos.WithKEKBytes(testKEK))
	require.Error(t, cs.Reject(ctx, host, "bad challenge"), "Reject must abort, not corrupt an unreadable cert")

	// The original record is intact: still readable under its own key.
	gotCert, gotKey, err := under.Get(ctx, host)
	require.NoError(t, err)
	require.Equal(t, cert, gotCert)
	require.Equal(t, key, gotKey)
}

// A freshly issued cert must replace a record the current key can't read — the
// old value is gone anyway, and refusing would leave the host without a usable
// cert and make ACME re-issue forever. After the replace the new cert reads
// back under the running key, so issuance settles instead of looping.
func TestSet_ReplacesUnreadableRecord_WhenKeyUsable(t *testing.T) {
	ctx := context.Background()
	ts := store.NewMemoryStore()
	require.NoError(t, ts.Open(""))
	t.Cleanup(func() { _ = ts.Close() })

	const host = "example.com"

	// An old cert written under a different master key.
	otherKEK := bytes.Repeat([]byte{0xAB}, 32)
	under := NewBadgerCertStore(ts, repos.WithKEKBytes(otherKEK))
	require.NoError(t, under.Set(ctx, host, []byte("OLD-CERT"), []byte("OLD-KEY")))

	// The running store (different, usable key) issues a fresh cert for the host.
	cs := NewBadgerCertStore(ts, repos.WithKEKBytes(testKEK))
	newCert, newKey := []byte("NEW-CERT"), []byte("NEW-KEY")
	require.NoError(t, cs.Set(ctx, host, newCert, newKey), "a fresh cert must replace an unreadable record")

	// It reads back under the running key: the host has a usable cert, so ACME
	// won't keep re-issuing.
	gotCert, gotKey, err := cs.Get(ctx, host)
	require.NoError(t, err)
	require.Equal(t, newCert, gotCert)
	require.Equal(t, newKey, gotKey)
}
