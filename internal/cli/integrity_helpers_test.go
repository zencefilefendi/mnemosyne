package cli

import (
	"context"
	"crypto/sha256"
	"math/bits"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/store"
)

func trailingZeros(n uint64) int { return bits.TrailingZeros64(n) }

func nodeHash(l, r []byte) []byte {
	h := sha256.Sum256(append(append([]byte{1}, l...), r...))
	return h[:]
}

// rebuildLedgerForTest recomputes digests, leaves and frontier through the
// store's migration path, as someone with write access could.
func rebuildLedgerForTest(t *testing.T, root string) {
	t.Helper()
	if err := store.RebuildLedgerForTesting(context.Background(), root); err != nil {
		t.Fatal(err)
	}
}
