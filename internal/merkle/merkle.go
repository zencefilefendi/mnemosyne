// Package merkle implements the RFC 6962 / RFC 9162 Merkle tree used by
// Certificate Transparency: tree heads, inclusion proofs (an entry is in the
// log) and consistency proofs (a later log extends an earlier one, so the
// log is append-only), plus an incremental frontier that maintains the root
// in O(log n) per appended leaf.
//
// Hashes: leaf = SHA-256(0x00 || data), node = SHA-256(0x01 || left || right),
// and the empty tree hashes to SHA-256 of the empty string.
package merkle

import (
	"crypto/sha256"
	"errors"
	"math/bits"
)

// Hash is a SHA-256 digest.
type Hash [32]byte

// LeafHash domain-separates a leaf from an interior node.
func LeafHash(data []byte) Hash {
	h := sha256.New()
	h.Write([]byte{0})
	h.Write(data)
	var out Hash
	h.Sum(out[:0])
	return out
}

// NodeHash combines two subtree hashes.
func NodeHash(left, right Hash) Hash {
	var buf [65]byte
	buf[0] = 1
	copy(buf[1:], left[:])
	copy(buf[33:], right[:])
	return sha256.Sum256(buf[:])
}

// EmptyRoot is the hash of the empty tree.
func EmptyRoot() Hash { return sha256.Sum256(nil) }

// split returns the largest power of two strictly smaller than n (n >= 2).
func split(n uint64) uint64 { return 1 << (bits.Len64(n-1) - 1) }

// Root is the Merkle tree hash over leaf hashes.
func Root(leaves []Hash) Hash {
	if len(leaves) == 0 {
		return EmptyRoot()
	}
	return root(leaves)
}

func root(leaves []Hash) Hash {
	if len(leaves) == 1 {
		return leaves[0]
	}
	k := split(uint64(len(leaves)))
	return NodeHash(root(leaves[:k]), root(leaves[k:]))
}

// InclusionProof is the audit path for leaf index in the tree over leaves
// (RFC 6962 §2.1.1).
func InclusionProof(leaves []Hash, index uint64) ([]Hash, error) {
	if index >= uint64(len(leaves)) {
		return nil, errors.New("leaf index out of range")
	}
	return path(index, leaves), nil
}

func path(m uint64, leaves []Hash) []Hash {
	n := uint64(len(leaves))
	if n <= 1 {
		return nil
	}
	k := split(n)
	if m < k {
		return append(path(m, leaves[:k]), root(leaves[k:]))
	}
	return append(path(m-k, leaves[k:]), root(leaves[:k]))
}

// VerifyInclusion checks an audit path (RFC 9162 §2.1.3.2).
func VerifyInclusion(index, size uint64, leaf Hash, proof []Hash, want Hash) bool {
	if index >= size {
		return false
	}
	fn, sn, r := index, size-1, leaf
	for _, p := range proof {
		if sn == 0 {
			return false
		}
		if fn&1 == 1 || fn == sn {
			r = NodeHash(p, r)
			for fn&1 == 0 && fn != 0 {
				fn >>= 1
				sn >>= 1
			}
		} else {
			r = NodeHash(r, p)
		}
		fn >>= 1
		sn >>= 1
	}
	return sn == 0 && r == want
}

// ConsistencyProof proves the tree over leaves[:first] is a prefix of the
// tree over leaves (RFC 6962 §2.1.2).
func ConsistencyProof(leaves []Hash, first uint64) ([]Hash, error) {
	if first > uint64(len(leaves)) {
		return nil, errors.New("first tree larger than second")
	}
	if first == 0 || first == uint64(len(leaves)) {
		return nil, nil
	}
	return subproof(first, leaves, true), nil
}

func subproof(m uint64, leaves []Hash, complete bool) []Hash {
	n := uint64(len(leaves))
	if m == n {
		if complete {
			return nil
		}
		return []Hash{root(leaves)}
	}
	k := split(n)
	if m <= k {
		return append(subproof(m, leaves[:k], complete), root(leaves[k:]))
	}
	return append(subproof(m-k, leaves[k:], false), root(leaves[:k]))
}

// VerifyConsistency checks that firstRoot (size first) is a prefix of
// secondRoot (size second) given the proof (RFC 9162 §2.1.4.2).
func VerifyConsistency(first, second uint64, firstRoot, secondRoot Hash, proof []Hash) bool {
	switch {
	case first > second:
		return false
	case first == second:
		return len(proof) == 0 && firstRoot == secondRoot
	case first == 0:
		return len(proof) == 0 // the empty tree is a prefix of every tree
	}
	if first&(first-1) == 0 { // a complete subtree: its root starts the path
		proof = append([]Hash{firstRoot}, proof...)
	}
	if len(proof) == 0 {
		return false
	}
	fn, sn := first-1, second-1
	for fn&1 == 1 {
		fn >>= 1
		sn >>= 1
	}
	fr, sr := proof[0], proof[0]
	for _, c := range proof[1:] {
		if sn == 0 {
			return false
		}
		if fn&1 == 1 || fn == sn {
			fr = NodeHash(c, fr)
			sr = NodeHash(c, sr)
			for fn&1 == 0 && fn != 0 {
				fn >>= 1
				sn >>= 1
			}
		} else {
			sr = NodeHash(sr, c)
		}
		fn >>= 1
		sn >>= 1
	}
	return sn == 0 && fr == firstRoot && sr == secondRoot
}

// Frontier is a compact range: the roots of the perfect subtrees that
// partition the leaves, largest first, one per set bit of the size. Appending
// is O(log n) amortised, and Root folds the frontier right to left, which is
// exactly the RFC 6962 split at the largest power of two.
type Frontier struct {
	Size  uint64
	Nodes []Hash // Nodes[i] covers 2^level(i) leaves; levels strictly decrease
}

// Append adds one leaf hash.
func (f *Frontier) Append(leaf Hash) {
	f.Nodes = append(f.Nodes, leaf)
	f.Size++
	// Merge equal-sized neighbours: as many merges as trailing ones of
	// the old size, i.e. trailing zeros of the new size.
	for merges := bits.TrailingZeros64(f.Size); merges > 0; merges-- {
		n := len(f.Nodes)
		f.Nodes = append(f.Nodes[:n-2], NodeHash(f.Nodes[n-2], f.Nodes[n-1]))
	}
}

// Root returns the tree hash of all appended leaves.
func (f *Frontier) Root() Hash {
	if len(f.Nodes) == 0 {
		return EmptyRoot()
	}
	r := f.Nodes[len(f.Nodes)-1]
	for i := len(f.Nodes) - 2; i >= 0; i-- {
		r = NodeHash(f.Nodes[i], r)
	}
	return r
}
