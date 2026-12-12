package verifier

import (
	"bytes"
	"crypto/sha3"
	"encoding/binary"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/pow"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/types"
)

// PreverifyFlags is a bitmask recording which stateless cryptographic checks
// were pre-computed in Stage 2 parallel pre-verification (spec/02 §4.2).
type PreverifyFlags uint8

const (
	// PreverifyHash indicates ComputeHash() == Hash was evaluated.
	PreverifyHash PreverifyFlags = 1 << iota
	// PreverifySig indicates classical v1 Ed25519 signature verification over Hash was evaluated.
	PreverifySig
	// PreverifyPoW indicates PoW (v1 SHA3-256 or v2 Equi-X) was evaluated.
	PreverifyPoW
	// PreverifyAuthSig indicates v2 BoundSigningDigest PQ/cached-key signature verification was evaluated.
	PreverifyAuthSig
)

// PreverifiedBlock caches Stage-2 stateless cryptographic verdicts bound to an
// exact *nom.AccountBlock pointer and immutable snapshots of every input each
// verdict depends on (the full ComputeHash preimage fields, PublicKey and
// Signature, and the PoW fields), so Stage-4 sequential verification skips
// redundant SHA3-256, Ed25519, and PoW math while preserving exact
// spec/05 §3.1–§3.2 error precedence and preventing cache poisoning via
// copies or in-place mutations.
//
// The snapshots catch changes made between calls, not during one. While
// PreverifyAccountBlock runs, and while any verification call that consults
// this PreverifiedBlock runs, callers must keep the block, the slices it
// references (Data, PublicKey, Signature, DescendantBlocks), and each
// descendant block (its Hash in particular) unchanged. A concurrent write
// during either call is a data race, and the cached verdict may then
// describe bytes other than the ones being verified.
type PreverifiedBlock struct {
	Block     *nom.AccountBlock
	BlockHash types.Hash
	ValidMask PreverifyFlags
	HashOK    bool
	SigOK     bool
	PoWOK     bool

	// hashSnap is set only by PreverifyAccountBlock alongside PreverifyHash;
	// a PreverifiedBlock built any other way never reuses HashOK.
	hashSnap      *accountBlockHashSnapshot
	pubKeySnap    []byte
	sigSnap       []byte
	authTupleSnap [32]byte
	versionSnap   uint64
	chainIDSnap   uint64
	addrSnap      types.Address
	prevHashSnap  types.Hash
	diffSnap      uint64
	nonceSnap     nom.Nonce
	equiXSnap     []byte
}

// accountBlockHashInputs holds the fixed-width AccountBlock fields that enter
// the ComputeHash preimage (spec/03 §2.3). It is comparable, so matchesHash
// checks all of them with a single ==.
type accountBlockHashInputs struct {
	version              uint64
	chainIdentifier      uint64
	blockType            uint64
	previousHash         types.Hash
	height               uint64
	momentumAcknowledged types.HashHeight
	address              types.Address
	toAddress            types.Address
	amount               common.Uint256
	tokenStandard        types.ZenonTokenStandard
	fromBlockHash        types.Hash
	fusedPlasma          uint64
	difficulty           uint64
	nonce                nom.Nonce
}

func accountBlockHashInputsOf(block *nom.AccountBlock) accountBlockHashInputs {
	return accountBlockHashInputs{
		version:              block.Version,
		chainIdentifier:      block.ChainIdentifier,
		blockType:            block.BlockType,
		previousHash:         block.PreviousHash,
		height:               block.Height,
		momentumAcknowledged: block.MomentumAcknowledged,
		address:              block.Address,
		toAddress:            block.ToAddress,
		amount:               block.Amount,
		tokenStandard:        block.TokenStandard,
		fromBlockHash:        block.FromBlockHash,
		fusedPlasma:          block.FusedPlasma,
		difficulty:           block.Difficulty,
		nonce:                block.Nonce,
	}
}

// accountBlockHashSnapshot is a deep copy of every AccountBlock field that
// enters ComputeHash, taken when HashOK was computed. If a hashed field is
// later changed in place without a matching Hash update, matchesHash misses
// and verification recomputes the hash instead of trusting a stale verdict.
//
// Hash is bound separately through PreverifiedBlock.BlockHash. BasePlasma,
// TotalPlasma, ChangesHash, PublicKey, and Signature are not in the preimage
// and cannot change the ComputeHash result, so they are not captured here.
type accountBlockHashSnapshot struct {
	fixed accountBlockHashInputs
	// descendantHashes records DescendantBlocks exactly as ComputeHash reads
	// them: one Hash per element, in order, with a nil element recorded as
	// types.ZeroHash.
	descendantHashes []types.Hash
	// data is a private copy of Data. ComputeHash hashes nil and empty Data
	// identically, and bytes.Equal treats them as equal too.
	data []byte
}

func newAccountBlockHashSnapshot(block *nom.AccountBlock) *accountBlockHashSnapshot {
	s := &accountBlockHashSnapshot{
		fixed: accountBlockHashInputsOf(block),
		data:  bytes.Clone(block.Data),
	}
	if len(block.DescendantBlocks) > 0 {
		s.descendantHashes = make([]types.Hash, len(block.DescendantBlocks))
		for i, d := range block.DescendantBlocks {
			if d != nil {
				s.descendantHashes[i] = d.Hash
			}
		}
	}
	return s
}

func (s *accountBlockHashSnapshot) matches(block *nom.AccountBlock) bool {
	if s == nil || block == nil {
		return false
	}
	if s.fixed != accountBlockHashInputsOf(block) {
		return false
	}
	if len(s.descendantHashes) != len(block.DescendantBlocks) {
		return false
	}
	for i, d := range block.DescendantBlocks {
		var h types.Hash
		if d != nil {
			h = d.Hash
		}
		if h != s.descendantHashes[i] {
			return false
		}
	}
	return bytes.Equal(s.data, block.Data)
}

func (pv *PreverifiedBlock) matchesHash(block *nom.AccountBlock) bool {
	return pv != nil && block != nil &&
		pv.Block == block &&
		pv.BlockHash == block.Hash &&
		pv.ValidMask&PreverifyHash != 0 &&
		pv.hashSnap.matches(block)
}

func (pv *PreverifiedBlock) matchesSig(block *nom.AccountBlock) bool {
	return pv != nil && block != nil &&
		pv.Block == block &&
		pv.BlockHash == block.Hash &&
		pv.ValidMask&PreverifySig != 0 &&
		block.Version < 2 &&
		bytes.Equal(pv.pubKeySnap, block.PublicKey) &&
		bytes.Equal(pv.sigSnap, block.Signature)
}

func (pv *PreverifiedBlock) matchesAuthSig(block *nom.AccountBlock, effectivePubWire []byte, isPostSunset bool) bool {
	return pv != nil && block != nil &&
		pv.Block == block &&
		pv.BlockHash == block.Hash &&
		pv.ValidMask&PreverifyAuthSig != 0 &&
		block.Version >= 2 &&
		bytes.Equal(pv.pubKeySnap, block.PublicKey) &&
		bytes.Equal(pv.sigSnap, block.Signature) &&
		pv.authTupleSnap == ComputePreverifyAuthTuple(block, effectivePubWire, isPostSunset)
}

func (pv *PreverifiedBlock) matchesPoW(block *nom.AccountBlock) bool {
	if pv == nil || block == nil ||
		pv.Block != block ||
		pv.BlockHash != block.Hash ||
		pv.ValidMask&PreverifyPoW == 0 ||
		pv.addrSnap != block.Address ||
		pv.prevHashSnap != block.PreviousHash ||
		pv.diffSnap != block.Difficulty ||
		pv.nonceSnap != block.Nonce {
		return false
	}
	if block.Version >= 2 {
		return pv.versionSnap == block.Version &&
			pv.chainIDSnap == block.ChainIdentifier &&
			bytes.Equal(pv.equiXSnap, block.EquiXSolution)
	}
	return pv.versionSnap < 2
}

func isPostSunsetHybridUpgradeEscape(block *nom.AccountBlock) bool {
	if block == nil || block.BlockType != nom.BlockTypeUserSend || block.ToAddress != types.AuthRegistryContract || len(block.Data) < 4 {
		return false
	}
	var sel [4]byte
	copy(sel[:], block.Data[:4])
	return sel == selAuthUpgradeHybridToPureMLDSA44
}

// ComputePreverifyAuthTuple computes a collision-free length-framed SHA3-256
// commitment over every input governing AccountBlock v2 BoundSigningDigest
// verification (DomainAccountBlockV2, Version, BlockType, Address, ToAddress,
// 4-byte method selector, isPostSunset, resolved effectivePubWire, Block.Hash,
// inline Block.PublicKey, and Block.Signature; F-08).
func ComputePreverifyAuthTuple(block *nom.AccountBlock, effectivePubWire []byte, isPostSunset bool) [32]byte {
	var out [32]byte
	if block == nil {
		return out
	}
	h := sha3.New256()
	var buf [16]byte
	writeLP := func(b []byte) {
		binary.BigEndian.PutUint32(buf[:4], uint32(len(b)))
		_, _ = h.Write(buf[:4])
		_, _ = h.Write(b)
	}
	writeLP([]byte(crypto.DomainAccountBlockV2))
	binary.BigEndian.PutUint64(buf[:8], block.Version)
	binary.BigEndian.PutUint64(buf[8:16], block.BlockType)
	_, _ = h.Write(buf[:16])
	_, _ = h.Write(block.Address[:])
	_, _ = h.Write(block.ToAddress[:])
	if len(block.Data) >= 4 {
		_, _ = h.Write([]byte{1})
		_, _ = h.Write(block.Data[:4])
	} else {
		_, _ = h.Write([]byte{0, 0, 0, 0, 0})
	}
	if isPostSunset {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	writeLP(effectivePubWire)
	_, _ = h.Write(block.Hash[:])
	writeLP(block.PublicKey)
	writeLP(block.Signature)
	h.Sum(out[:0])
	return out
}

// PreverifyAccountBlock computes stateless hash, signature, and PoW verdicts
// for block completely outside DB locks (spec/02 §4.2). Safe to run concurrently
// across GOMAXPROCS workers.
func PreverifyAccountBlock(block *nom.AccountBlock) *PreverifiedBlock {
	return PreverifyAccountBlockWithView(block, nil, 0, false, nil)
}

// PreverifyAccountBlockWithView computes Stage-2 parallel hash, PoW (v1 SHA3-256
// and v2 Equi-X), and signature (v1 Ed25519 and v2 BoundSigningDigest PQ, resolving
// cached [0x09] and AuthRegistry[0x01] keys lock-free from view and caching
// parsed PQ verifier keys in keyCache) completely outside DB locks (F-08).
func PreverifyAccountBlockWithView(
	block *nom.AccountBlock,
	view *storage.FrontierView,
	incHeight uint64,
	isPostSunset bool,
	keyCache *chain.ActiveKeyCache,
) *PreverifiedBlock {
	if block == nil {
		return nil
	}
	pv := &PreverifiedBlock{
		Block:        block,
		BlockHash:    block.Hash,
		pubKeySnap:   append([]byte(nil), block.PublicKey...),
		sigSnap:      append([]byte(nil), block.Signature...),
		versionSnap:  block.Version,
		chainIDSnap:  block.ChainIdentifier,
		addrSnap:     block.Address,
		prevHashSnap: block.PreviousHash,
		diffSnap:     block.Difficulty,
		nonceSnap:    block.Nonce,
		equiXSnap:    append([]byte(nil), block.EquiXSolution...),
	}
	if block.Hash != types.ZeroHash {
		pv.hashSnap = newAccountBlockHashSnapshot(block)
		pv.HashOK = block.ComputeHash() == block.Hash
		pv.ValidMask |= PreverifyHash
	}
	if !types.IsEmbeddedAddress(block.Address) {
		if block.Version < 2 {
			if len(block.PublicKey) > 0 && len(block.Signature) > 0 {
				pv.SigOK = len(block.PublicKey) == 32 && crypto.VerifyEd25519(block.PublicKey, block.Hash[:], block.Signature)
				pv.ValidMask |= PreverifySig
			}
			if block.Difficulty > 0 && block.Difficulty < (uint64(1)<<63) {
				pv.PoWOK = pow.CheckPoWNonce(block)
				pv.ValidMask |= PreverifyPoW
			}
		} else {
			if len(block.Signature) > 0 {
				var effectivePub []byte
				if len(block.PublicKey) > 0 {
					effectivePub = pv.pubKeySnap
				} else if view != nil {
					if rec, hasRec, err := chain.ReadEffectiveAuthRecordFromReader(view, block.Address, incHeight); err == nil && hasRec && rec.HasActiveKey() {
						effectivePub = rec.ActivePubKeyWire()
					} else if cached, hasCached, cErr := chain.ReadCachedPublicKeyFromReader(view, block.Address); cErr == nil && hasCached {
						effectivePub = cached
					}
				}
				if len(effectivePub) > 0 {
					var parsedKey *crypto.ParsedPQPublicKey
					var pErr error
					if keyCache != nil {
						parsedKey, pErr = keyCache.GetOrParse(block.Address, effectivePub)
					} else {
						parsedKey, pErr = crypto.ParsePQPublicKey(effectivePub)
					}
					if pErr == nil && parsedKey != nil {
						if isPostSunset && parsedKey.AlgID() == crypto.AlgHybridEdMLDSA44 && isPostSunsetHybridUpgradeEscape(block) {
							pv.SigOK = parsedKey.VerifyHybridMLDSAHalfBound(crypto.DomainAccountBlockV2, pv.BlockHash[:], pv.sigSnap)
						} else {
							pv.SigOK = parsedKey.VerifyBound(crypto.DomainAccountBlockV2, pv.BlockHash[:], pv.sigSnap)
						}
					} else {
						pv.SigOK = false
					}
					pv.authTupleSnap = ComputePreverifyAuthTuple(block, effectivePub, isPostSunset)
					pv.ValidMask |= PreverifyAuthSig
				}
			}
			if block.Difficulty > 0 && len(pv.equiXSnap) == crypto.EquiXSolutionSize {
				pv.PoWOK = pow.CheckEquiXPoW(block)
				pv.ValidMask |= PreverifyPoW
			}
		}
	}
	return pv
}
