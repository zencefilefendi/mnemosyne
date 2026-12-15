package merkle

import (
	"crypto/sha256"
	"encoding/hex"
	"math/rand"
	"testing"
)

// refRoot is RFC 6962's MTH written as literally as possible, independent of
// the implementation's helpers: k is found by doubling, not bit tricks.
func refRoot(data [][]byte) Hash {
	n := len(data)
	switch n {
	case 0:
		return sha256.Sum256(nil)
	case 1:
		return sha256.Sum256(append([]byte{0}, data[0]...))
	}
	k := 1
	for k*2 < n {
		k *= 2
	}
	l, r := refRoot(data[:k]), refRoot(data[k:])
	return sha256.Sum256(append(append([]byte{1}, l[:]...), r[:]...))
}

func leaves(data [][]byte) []Hash {
	out := make([]Hash, len(data))
	for i, d := range data {
		out[i] = LeafHash(d)
	}
	return out
}

func randomData(rng *rand.Rand, n int) [][]byte {
	data := make([][]byte, n)
	for i := range data {
		// Distinct leaves: equal leaves make swapped positions
		// indistinguishable, which is correct but not what tests probe.
		data[i] = make([]byte, 2+rng.Intn(5))
		rng.Read(data[i])
		data[i][0], data[i][1] = byte(i), byte(i>>8)
	}
	return data
}

// Certificate Transparency's reference vectors (certificate-transparency-go).
func TestKnownVectors(t *testing.T) {
	data := [][]byte{{}, {0x00}, {0x10}, {0x20, 0x21}, {0x30, 0x31}, {0x40, 0x41, 0x42, 0x43},
		{0x50, 0x51, 0x52, 0x53, 0x54, 0x55, 0x56, 0x57},
		{0x60, 0x61, 0x62, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x6f}}
	for _, v := range []struct {
		size int
		root string
	}{
		{0, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{1, "6e340b9cffb37a989ca544e6bb780a2c78901d3fb33738768511a30617afa01d"},
		{8, "5dc9da79a70659a9ad559cb701ded9a2ab9d823aad2f4960cfe370eff4604328"},
	} {
		got := Root(leaves(data[:v.size]))
		if hex.EncodeToString(got[:]) != v.root {
			t.Errorf("size %d: root %x, want %s", v.size, got, v.root)
		}
	}
}

func TestRootAndFrontierMatchReference(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	data := randomData(rng, 300)
	var f Frontier
	for n := 0; n <= len(data); n++ {
		want := refRoot(data[:n])
		if got := Root(leaves(data[:n])); got != want {
			t.Fatalf("Root(%d) mismatch", n)
		}
		if got := f.Root(); got != want || f.Size != uint64(n) {
			t.Fatalf("frontier(%d) mismatch", n)
		}
		if n < len(data) {
			f.Append(LeafHash(data[n]))
		}
	}
	if len(f.Nodes) != 4 { // 300 = 0b100101100 has four set bits
		t.Fatalf("frontier is not compact: %d nodes", len(f.Nodes))
	}
}

func TestEveryInclusionProofVerifiesAndTamperingFails(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	data := randomData(rng, 70)
	for n := 1; n <= len(data); n++ {
		ls := leaves(data[:n])
		root := Root(ls)
		for i := 0; i < n; i++ {
			proof, err := InclusionProof(ls, uint64(i))
			if err != nil || !VerifyInclusion(uint64(i), uint64(n), ls[i], proof, root) {
				t.Fatalf("n=%d i=%d: valid proof rejected", n, i)
			}
			if n > 1 && VerifyInclusion(uint64((i+1)%n), uint64(n), ls[i], proof, root) {
				t.Fatalf("n=%d i=%d: proof accepted for wrong index", n, i)
			}
			if len(proof) > 0 {
				bad := append([]Hash(nil), proof...)
				bad[rng.Intn(len(bad))][rng.Intn(32)] ^= 1
				if VerifyInclusion(uint64(i), uint64(n), ls[i], bad, root) {
					t.Fatalf("n=%d i=%d: tampered proof accepted", n, i)
				}
				if VerifyInclusion(uint64(i), uint64(n), ls[i], proof[:len(proof)-1], root) {
					t.Fatalf("n=%d i=%d: truncated proof accepted", n, i)
				}
			}
			// Size and root are signed together in a tree head; the proof
			// binds the leaf to that root and must fail against another.
			other := root
			other[0] ^= 1
			if VerifyInclusion(uint64(i), uint64(n), ls[i], proof, other) {
				t.Fatalf("n=%d i=%d: proof accepted against a different root", n, i)
			}
		}
	}
	if _, err := InclusionProof(leaves(data[:3]), 3); err == nil {
		t.Fatal("out-of-range index accepted")
	}
}

func TestEveryConsistencyProofVerifiesAndForksFail(t *testing.T) {
	rng := rand.New(rand.NewSource(13))
	data := randomData(rng, 70)
	all := leaves(data)
	for n := 1; n <= len(all); n++ {
		second := Root(all[:n])
		for m := 0; m <= n; m++ {
			first := Root(all[:m])
			proof, err := ConsistencyProof(all[:n], uint64(m))
			if err != nil || !VerifyConsistency(uint64(m), uint64(n), first, second, proof) {
				t.Fatalf("m=%d n=%d: valid proof rejected", m, n)
			}
			if m > 0 && m < n {
				// A forked history: the old tree's last leaf was rewritten.
				forked := append([]Hash(nil), all[:m]...)
				forked[m-1][0] ^= 1
				if VerifyConsistency(uint64(m), uint64(n), Root(forked), second, proof) {
					t.Fatalf("m=%d n=%d: forked first tree accepted", m, n)
				}
				if len(proof) > 0 {
					bad := append([]Hash(nil), proof...)
					bad[rng.Intn(len(bad))][rng.Intn(32)] ^= 1
					if VerifyConsistency(uint64(m), uint64(n), first, second, bad) {
						t.Fatalf("m=%d n=%d: tampered proof accepted", m, n)
					}
				}
			}
		}
	}
	if VerifyConsistency(5, 4, Hash{}, Hash{}, nil) {
		t.Fatal("shrinking tree accepted")
	}
}

func FuzzProofs(f *testing.F) {
	f.Add(uint16(17), uint16(5), uint16(11), int64(1))
	f.Fuzz(func(t *testing.T, size, a, b uint16, seed int64) {
		n := int(size%200) + 1
		rng := rand.New(rand.NewSource(seed))
		ls := leaves(randomData(rng, n))
		i := uint64(a) % uint64(n)
		proof, _ := InclusionProof(ls, i)
		if !VerifyInclusion(i, uint64(n), ls[i], proof, Root(ls)) {
			t.Fatal("inclusion")
		}
		m := uint64(b) % uint64(n+1)
		cproof, _ := ConsistencyProof(ls, m)
		if !VerifyConsistency(m, uint64(n), Root(ls[:m]), Root(ls), cproof) {
			t.Fatal("consistency")
		}
	})
}
