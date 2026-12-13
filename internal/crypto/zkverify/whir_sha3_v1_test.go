package zkverify

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha3"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// registerVKForTesting registers a non-consensus VKDescriptor (allowing GrindingBits < 32)
// solely inside unit/mutation tests (moved out of production whir_sha3_v1.go per L-8).
func registerVKForTesting(vk *VKDescriptor) ([32]byte, error) {
	if err := validateVKDescriptor(vk, false); err != nil {
		return [32]byte{}, err
	}
	commit, err := ComputeVKeyCommitment(vk)
	if err != nil {
		return [32]byte{}, err
	}
	vkRegistryMu.Lock()
	defer vkRegistryMu.Unlock()
	vkRegistry[commit] = cloneVKDescriptor(vk)
	return commit, nil
}

func deriveLegacyZenonAddr(edPub []byte) ([20]byte, [32]byte) {
	var pk [32]byte
	copy(pk[:], edPub)
	sum := sha3.Sum256(pk[:])
	var addr [20]byte
	addr[0] = 0x00
	copy(addr[1:20], sum[0:19])
	return addr, pk
}

type detReader struct {
	state [32]byte
	ctr   uint64
}

func newDetReader(tag string) *detReader {
	return &detReader{state: sha3.Sum256([]byte(tag))}
}

func (d *detReader) Read(p []byte) (int, error) {
	written := 0
	var buf [40]byte
	copy(buf[0:32], d.state[:])
	for written < len(p) {
		binary.LittleEndian.PutUint64(buf[32:40], d.ctr)
		d.ctr++
		blk := sha3.Sum256(buf[:])
		n := copy(p[written:], blk[:])
		written += n
	}
	return written, nil
}

func TestKoalaBearAndExtensionArithmetic(t *testing.T) {
	if _, ok := NewElem(KoalaBearPrime); ok {
		t.Fatal("expected NewElem(KoalaBearPrime) to fail closed")
	}
	// Verify two-adic generator order 2^24.
	if KoalaBearTwoAdicRoot.Pow(1<<23) == 1 {
		t.Fatal("KoalaBearTwoAdicRoot^(2^23) must equal -1, not 1")
	}
	if KoalaBearTwoAdicRoot.Pow(1<<24) != 1 {
		t.Fatal("KoalaBearTwoAdicRoot^(2^24) must equal 1")
	}

	// Extension field F_p[u]/(u^8 - 3) tower inversion and multiplication axioms.
	a := ExtElem{17, 2130706400, 3, 999991, 42, 0, 123456789, 2130706432}
	b := ExtElem{2130706432, 5, 88888, 7, 2130706430, 19, 314159, 271828}
	c := ExtElem{9, 11, 13, 15, 17, 19, 21, 23}

	lhs := a.Add(b).Mul(c)
	rhs := a.Mul(c).Add(b.Mul(c))
	if lhs != rhs {
		t.Fatalf("distributivity failed: %v != %v", lhs, rhs)
	}
	aInv, ok := a.Inv()
	if !ok || a.Mul(aInv) != ExtOne() {
		t.Fatalf("extension tower inversion failed: a * aInv = %v", a.Mul(aInv))
	}

	// 31-bit canonical packing & strict non-zero padding bit rejection.
	elems := []Elem{0, 1, Elem(KoalaBearPrime - 1), 1234567, 7654321}
	packed := make([]byte, PackedBaseBytesLen(len(elems)))
	PackBaseElemsCanonical(packed, elems)
	unpacked := make([]Elem, len(elems))
	if !UnpackBaseElemsCanonical(unpacked, packed) {
		t.Fatal("UnpackBaseElemsCanonical failed on valid packed buffer")
	}
	for i := range elems {
		if unpacked[i] != elems[i] {
			t.Fatalf("elem %d mismatch: got %d want %d", i, unpacked[i], elems[i])
		}
	}
	// Flip unused high padding bit in final byte -> must reject!
	remBits := (len(elems) * 31) & 7
	if remBits != 0 {
		tampered := append([]byte(nil), packed...)
		tampered[len(tampered)-1] ^= byte(1 << uint(remBits))
		if UnpackBaseElemsCanonical(unpacked, tampered) {
			t.Fatal("expected UnpackBaseElemsCanonical to reject non-zero trailing padding bit")
		}
	}

	// KummerBarycentric exact polynomial interpolation test.
	const logN = 6
	const n = 1 << logN
	evals := make([]Elem, n)
	for i := 0; i < n; i++ {
		evals[i] = Elem(uint32(i*i*7 + 13))
	}
	coeffs := append([]Elem(nil), evals...)
	INTTBase(coeffs)
	extCoeffs := make([]ExtElem, n)
	for i := range coeffs {
		extCoeffs[i] = ExtFromBase(coeffs[i])
	}
	z := ExtElem{12345, 67890, 111, 222, 333, 444, 555, 666}
	wantAtZ := EvalPolyExt(extCoeffs, z)

	var kb KummerBarycentric
	if !InitKummerBarycentric(&kb, z, logN) {
		t.Fatal("InitKummerBarycentric failed")
	}
	var gotAtZ ExtElem
	for r := 0; r < n; r++ {
		lr, valid := kb.EvalLagrangeAt(r)
		if !valid {
			t.Fatalf("EvalLagrangeAt(%d) failed", r)
		}
		gotAtZ = gotAtZ.Add(lr.ScaleBase(evals[r]))
	}
	if gotAtZ != wantAtZ {
		t.Fatalf("KummerBarycentric mismatch: got %v want %v", gotAtZ, wantAtZ)
	}
}

func TestMerkleSHA3MultiProofAndCaps(t *testing.T) {
	const numLeaves = 64
	leaves := make([][]byte, numLeaves)
	for i := 0; i < numLeaves; i++ {
		leaves[i] = []byte{byte(i), byte(i ^ 0x5a), 0x99}
	}
	tree, err := BuildMerkleTree(leaves)
	if err != nil {
		t.Fatalf("BuildMerkleTree: %v", err)
	}
	indices := []uint32{0, 1, 7, 18, 19, 63}
	mp, err := tree.ProveMulti(indices)
	if err != nil {
		t.Fatalf("ProveMulti: %v", err)
	}
	leafHashes := make([][32]byte, len(indices))
	permCount := 0
	for i, idx := range indices {
		lh, ok := HashMerkleLeaf(leaves[idx], &permCount, MaxSHA3KeccakPermutations)
		if !ok {
			t.Fatal("HashMerkleLeaf failed")
		}
		leafHashes[i] = lh
	}
	scratchPos := make([]uint32, len(indices))
	scratchH := make([][32]byte, len(indices))
	if !VerifyMerkleMultiProof(tree.Root(), numLeaves, indices, leafHashes, mp, scratchPos, scratchH, &permCount, MaxSHA3KeccakPermutations) {
		t.Fatal("VerifyMerkleMultiProof rejected valid multiproof")
	}
	// Reject trailing byte.
	if VerifyMerkleMultiProof(tree.Root(), numLeaves, indices, leafHashes, append(mp, 0x00), scratchPos, scratchH, nil, 0) {
		t.Fatal("VerifyMerkleMultiProof accepted trailing byte")
	}
	// Reject duplicate indices.
	if _, err := tree.ProveMulti([]uint32{3, 3}); err == nil {
		t.Fatal("expected ProveMulti to reject duplicate indices")
	}
}

func TestRPoKoSGoldenConsensusVerifyAndPinnedVK(t *testing.T) {
	cCount, gateDigest := computePoKoSGateSemanticsDigest(getPoKoSProgram())
	if cCount != ExpectedPoKoSConstraintCount || hex.EncodeToString(gateDigest[:]) != ExpectedPoKoSGateSemanticsDigestHex {
		t.Fatalf("pinned gate semantics mismatch: count=%d digest=%x", cCount, gateDigest)
	}
	vkC := VKeyCommitmentRPoKoSV1()
	if got := hex.EncodeToString(vkC[:]); got != ExpectedVKeyCommitmentRPoKoSV1Hex {
		t.Fatalf("pinned VKeyCommitmentRPoKoSV1 mismatch: got %s want %s", got, ExpectedVKeyCommitmentRPoKoSV1Hex)
	}
	var seed [32]byte
	for i := 0; i < 32; i++ {
		seed[i] = byte(i + 1)
	}
	edPriv := ed25519.NewKeyFromSeed(seed[:])
	edPub := edPriv.Public().(ed25519.PublicKey)
	targetAddr, pubKeyA := deriveLegacyZenonAddr(edPub)
	piExposed := PoKoSPublicInputs{
		GenesisHash:     sha3.Sum256([]byte("zenon-genesis-test")),
		ChainIdentifier: 1,
		TargetAddress:   targetAddr,
		HasExposedPK:    1,
		ExpectedPubKeyA: pubKeyA,
		PopDigest:       sha3.Sum256([]byte("zenon-auth-pop:v3-test")),
	}
	piExposedDigest, err := ComputePoKoSPublicInputsDigest(piExposed)
	if err != nil {
		t.Fatal(err)
	}
	proofConsensus, err := os.ReadFile(filepath.Join("testdata", "r_pokos_v1_golden_32bit.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var arena [VerifierArenaBytes]byte
	if !VerifyWHIRStarkV1(&arena, vkC, piExposedDigest, proofConsensus) {
		t.Fatal("VerifyWHIRStarkV1 failed on golden 32-bit consensus proof")
	}
}

func TestRPoKoSFullProveVerifyTamperAndZeroAlloc(t *testing.T) {
	vkC := VKeyCommitmentRPoKoSV1()
	t.Logf("VKeyCommitmentRPoKoSV1 = %s (ProgramDigest = %s)", hex.EncodeToString(vkC[:]), hex.EncodeToString(getPoKoSProgram().ProgramDigest[:]))

	// Reject consensus registration below 32 grinding bits, below soundness floor, missing ConstraintSystemHash, or insufficient ZK overlap (L-8, M-1, M-2).
	lowVK := newPoKoSVKDescriptor(8)
	if _, err := RegisterVKDescriptor(lowVK); !errors.Is(err, ErrGrindingBelowMinimum) {
		t.Fatalf("expected ErrGrindingBelowMinimum, got %v", err)
	}
	weakQueriesVK := newPoKoSVKDescriptor(32)
	weakQueriesVK.NumQueries = 20
	if _, err := RegisterVKDescriptor(weakQueriesVK); !errors.Is(err, ErrSoundnessBelowMinimum) {
		t.Fatalf("expected ErrSoundnessBelowMinimum, got %v", err)
	}
	missingHashVK := newPoKoSVKDescriptor(32)
	missingHashVK.ConstraintSystemHash = [32]byte{}
	if _, err := RegisterVKDescriptor(missingHashVK); !errors.Is(err, ErrMissingConstraintHash) {
		t.Fatalf("expected ErrMissingConstraintHash, got %v", err)
	}
	lowOverlapVK := newPoKoSVKDescriptor(32)
	lowOverlapVK.QuotientChunkOverlap = 16
	if _, err := RegisterVKDescriptor(lowOverlapVK); !errors.Is(err, ErrQuotientOverlapTooSmall) {
		t.Fatalf("expected ErrQuotientOverlapTooSmall, got %v", err)
	}

	// Register fast 8-bit grinding VK for multi-case functional & tamper matrix, PLUS test full 32-bit consensus VKeyRPoKoSV1!
	fastCommit, err := registerVKForTesting(lowVK)
	if err != nil {
		t.Fatalf("registerVKForTesting: %v", err)
	}

	var seed [32]byte
	for i := 0; i < 32; i++ {
		seed[i] = byte(i + 1)
	}
	edPriv := ed25519.NewKeyFromSeed(seed[:])
	edPub := edPriv.Public().(ed25519.PublicKey)
	targetAddr, pubKeyA := deriveLegacyZenonAddr(edPub)

	// Case 1: UNEXPOSED legacy address (HasExposedPK = 0, ExpectedPubKeyA = [32]byte{0}).
	piUnexposed := PoKoSPublicInputs{
		GenesisHash:     sha3.Sum256([]byte("zenon-genesis-test")),
		ChainIdentifier: 1,
		TargetAddress:   targetAddr,
		HasExposedPK:    0,
		ExpectedPubKeyA: [32]byte{},
		PopDigest:       sha3.Sum256([]byte("zenon-auth-pop:v3-test")),
	}
	piUnexposedDigest, err := ComputePoKoSPublicInputsDigest(piUnexposed)
	if err != nil {
		t.Fatalf("ComputePoKoSPublicInputsDigest: %v", err)
	}
	t.Logf("want pubKeyA=%x targetAddr=%x", pubKeyA, targetAddr)

	proofUnexposed, err := provePoKoSWithVK(seed, piUnexposed, lowVK, fastCommit, newDetReader("unexposed-zk"))
	if err != nil {
		t.Fatalf("provePoKoSWithVK (unexposed): %v", err)
	}
	t.Logf("R_PoKoS proof size (unexposed): %d bytes (%.2f KiB, cap=%d)", len(proofUnexposed), float64(len(proofUnexposed))/1024.0, MaxSingleProofWitnessBytes)

	var arena [VerifierArenaBytes]byte
	perms, ok := verifyWHIRStarkV1WithStats(&arena, fastCommit, piUnexposedDigest, proofUnexposed)
	if !ok {
		t.Fatalf("VerifyWHIRStarkV1 rejected valid UNEXPOSED R_PoKoS proof")
	}
	t.Logf("VerifyWHIRStarkV1 Keccak-f[1600] permutations: %d (cap=%d)", perms, MaxSHA3KeccakPermutations)
	if perms > MaxSHA3KeccakPermutations {
		t.Fatalf("permutations %d exceeded cap %d", perms, MaxSHA3KeccakPermutations)
	}

	// Zero-heap-allocation enforcement on VerifyWHIRStarkV1!
	allocs := testing.AllocsPerRun(20, func() {
		if !VerifyWHIRStarkV1(&arena, fastCommit, piUnexposedDigest, proofUnexposed) {
			t.Fatal("VerifyWHIRStarkV1 failed during alloc check")
		}
	})
	if allocs != 0 {
		t.Fatalf("VerifyWHIRStarkV1 allocated %.2f heap objects/op; must be 0", allocs)
	}

	// Case 2: EXPOSED legacy address (HasExposedPK = 1, ExpectedPubKeyA = exact 32B Ed25519 PK)
	// WITH FULL CONSENSUS 32-BIT FIAT-SHAMIR POW GRINDING (VKeyRPoKoSV1)!
	piExposed := piUnexposed
	piExposed.HasExposedPK = 1
	piExposed.ExpectedPubKeyA = pubKeyA
	piExposedDigest, err := ComputePoKoSPublicInputsDigest(piExposed)
	if err != nil {
		t.Fatalf("ComputePoKoSPublicInputsDigest (exposed): %v", err)
	}

	startProve := time.Now()
	goldenPath := filepath.Join("testdata", "r_pokos_v1_golden_32bit.bin")
	var proofConsensus []byte
	if os.Getenv("ZNN_GEN_GOLDEN") == "1" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatalf("MkdirAll testdata: %v", err)
		}
		proofConsensus, err = provePoKoSWithVK(seed, piExposed, VKeyRPoKoSV1(), VKeyCommitmentRPoKoSV1(), newDetReader("golden-32bit-v1"))
		if err != nil {
			t.Fatalf("generate golden 32-bit R_PoKoS proof: %v", err)
		}
		if err := os.WriteFile(goldenPath, proofConsensus, 0o644); err != nil {
			t.Fatalf("WriteFile golden proof: %v", err)
		}
	} else {
		proofConsensus, err = os.ReadFile(goldenPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", goldenPath, err)
		}
		// Also verify dynamic EXPOSED proving end-to-end on fastCommit so every CI/race run exercises live EXPOSED proving.
		proofExposedFast, fastErr := provePoKoSWithVK(seed, piExposed, lowVK, fastCommit, newDetReader("exposed-fast"))
		if fastErr != nil {
			t.Fatalf("provePoKoSWithVK (exposed): %v", fastErr)
		}
		if !VerifyWHIRStarkV1(&arena, fastCommit, piExposedDigest, proofExposedFast) {
			t.Fatal("VerifyWHIRStarkV1 rejected valid EXPOSED dynamic R_PoKoS proof")
		}
	}
	proveElapsed := time.Since(startProve)

	startVerify := time.Now()
	consensusPerms, ok := verifyWHIRStarkV1WithStats(&arena, VKeyCommitmentRPoKoSV1(), piExposedDigest, proofConsensus)
	verifyElapsed := time.Since(startVerify)
	if !ok {
		t.Fatalf("VerifyWHIRStarkV1 rejected valid 32-bit-ground consensus R_PoKoS proof")
	}
	t.Logf(
		"Consensus 32-bit-ground R_PoKoS: size=%d B (%.2f KiB), prove=%s, verify=%s, keccakPerms=%d",
		len(proofConsensus), float64(len(proofConsensus))/1024.0, proveElapsed, verifyElapsed, consensusPerms,
	)

	// Case 3: Soundness — wrong seed must fail!
	badSeed := seed
	badSeed[0] ^= 0x01
	if _, err := provePoKoSWithVK(badSeed, piExposed, lowVK, fastCommit, newDetReader("bad-seed")); err == nil {
		t.Fatal("expected prover to reject wrong seed32 for TargetAddress")
	}

	// Case 4: Soundness — wrong ExpectedPubKeyA (with matching valid trace for seed, corrupted AIR check) must fail!
	piWrongPK := piExposed
	piWrongPK.ExpectedPubKeyA[0] ^= 0xff
	rawWrongPK, _ := EncodePoKoSPublicInputs(piWrongPK)
	goodCols, err := buildPoKoSTrace(seed, piExposed, newDetReader("wrong-pk"))
	if err != nil {
		t.Fatalf("buildPoKoSTrace: %v", err)
	}
	if _, err := ProveWHIRStarkV1(lowVK, fastCommit, rawWrongPK[:], goodCols); !errors.Is(err, ErrAIRQuotientNotExact) {
		t.Fatalf("expected ErrAIRQuotientNotExact on mismatched ExpectedPubKeyA, got %v", err)
	}

	// Case 5: Soundness — a malicious prover that bypasses prover self-checks to emit a full ground
	// proof wire from a corrupted witness trace must be rejected by VerifyWHIRStarkV1 (L-7)!
	corruptCols, err := buildPoKoSTrace(seed, piUnexposed, newDetReader("corrupt-col"))
	if err != nil {
		t.Fatalf("buildPoKoSTrace: %v", err)
	}
	corruptCols[pokosColBBase][0] = corruptCols[pokosColBBase][0].Add(1)
	// Re-shave so degree bound holds while AIR constraint on row 0 is violated.
	shaveTmp := make([]Elem, pokosTraceLen)
	getPoKoSProgram().Shaver.ShaveColumn(corruptCols[pokosColBBase], shaveTmp)
	rawUnexp, _ := EncodePoKoSPublicInputs(piUnexposed)
	forgedProof, err := proveWHIRStarkV1Core(lowVK, fastCommit, rawUnexp[:], corruptCols, newDetReader("forged-proof"), false)
	if err != nil {
		t.Fatalf("malicious prover wire generation failed unexpectedly: %v", err)
	}
	if VerifyWHIRStarkV1(&arena, fastCommit, piUnexposedDigest, forgedProof) {
		t.Fatal("SECURITY FAILURE: VerifyWHIRStarkV1 accepted forged proof built from invalid witness!")
	}

	// Case 6: Comprehensive wire tamper checks on 32-bit consensus proof!
	commit := VKeyCommitmentRPoKoSV1()
	// 6a. Early PoW DoS defense check (L-5): mutating the 8-byte PoW nonce must abort BEFORE EvalAIR / Merkle openings (< 200 Keccak perms)!
	oodLen := (2*pokosNumCols + pokosNumQuotientChunks + 1) * 32
	finalLen := (1 << (pokosLogTraceLen - 7)) * 32
	nonceOff := 2 + RawPoKoSPublicInputsLen + 32 + 32 + oodLen + 2*32 + finalLen
	badPoWProof := append([]byte(nil), proofConsensus...)
	badPoWProof[nonceOff] ^= 0x01
	powPerms, powOK := verifyWHIRStarkV1WithStats(&arena, commit, piExposedDigest, badPoWProof)
	if powOK {
		t.Fatal("accepted proof with corrupted PoW nonce")
	}
	if powPerms >= 200 {
		t.Fatalf("expected early PoW rejection before EvalAIR/Merkle (<200 perms), got %d perms", powPerms)
	}
	// 6b. Wrong publicInputsDigest
	if VerifyWHIRStarkV1(&arena, commit, piUnexposedDigest, proofConsensus) {
		t.Fatal("accepted proof under wrong publicInputsDigest")
	}
	// 6c. Wrong vkeyCommitment
	if VerifyWHIRStarkV1(&arena, fastCommit, piExposedDigest, proofConsensus) {
		t.Fatal("accepted 32-bit proof under wrong vkeyCommitment")
	}
	// 6d. Trailing byte
	if VerifyWHIRStarkV1(&arena, commit, piExposedDigest, append(append([]byte(nil), proofConsensus...), 0x00)) {
		t.Fatal("accepted proof with trailing byte")
	}
	// 6e. Truncated proof
	if VerifyWHIRStarkV1(&arena, commit, piExposedDigest, proofConsensus[:len(proofConsensus)-1]) {
		t.Fatal("accepted truncated proof")
	}
	// 6f. Prime-stride byte-flip sweep across every section of proofConsensus + targeted salt/boundary flips.
	mut := make([]byte, len(proofConsensus))
	for pos := 0; pos < len(proofConsensus); pos += 499 {
		copy(mut, proofConsensus)
		mut[pos] ^= 0x01
		if VerifyWHIRStarkV1(&arena, commit, piExposedDigest, mut) {
			t.Fatalf("accepted tampered proof with bit flip at byte offset %d/%d", pos, len(proofConsensus))
		}
	}
	// Explicitly flip last byte and a TraceRoot leaf salt byte.
	copy(mut, proofConsensus)
	mut[len(mut)-1] ^= 0x80
	if VerifyWHIRStarkV1(&arena, commit, piExposedDigest, mut) {
		t.Fatal("accepted tampered final multiproof byte")
	}
	traceFirstSaltOff := nonceOff + 8 + PackedBaseBytesLen(2*pokosNumCols)
	copy(mut, proofConsensus)
	mut[traceFirstSaltOff] ^= 0x01
	if VerifyWHIRStarkV1(&arena, commit, piExposedDigest, mut) {
		t.Fatal("accepted tampered TraceRoot leaf salt byte")
	}

	// Case 7: Statistical zero-knowledge randomization check — two proofs for the exact same (seed, pi)
	// with distinct CSPRNG streams must produce distinct TraceRoot, QuotientRoot, and finalCoeffs (M-1)!
	proofZK2, err := provePoKoSWithVK(seed, piUnexposed, lowVK, fastCommit, newDetReader("unexposed-zk-2"))
	if err != nil {
		t.Fatalf("provePoKoSWithVK 2: %v", err)
	}
	traceRootOff := 2 + RawPoKoSPublicInputsLen
	quotRootOff := traceRootOff + 32
	finalPolyOff := nonceOff - finalLen
	if bytes.Equal(proofUnexposed[traceRootOff:traceRootOff+32], proofZK2[traceRootOff:traceRootOff+32]) {
		t.Fatal("expected independent CSPRNG blinding + leaf salts to produce distinct TraceRoot commitments")
	}
	if bytes.Equal(proofUnexposed[quotRootOff:quotRootOff+32], proofZK2[quotRootOff:quotRootOff+32]) {
		t.Fatal("expected independent quotient overlap + DEEP mask + leaf salts to produce distinct QuotientRoot commitments")
	}
	if bytes.Equal(proofUnexposed[finalPolyOff:finalPolyOff+finalLen], proofZK2[finalPolyOff:finalPolyOff+finalLen]) {
		t.Fatal("expected DEEP masking polynomial M(X) to randomize finalCoeffs")
	}
}

func FuzzVerifyWHIRStarkV1(f *testing.F) {
	commit := VKeyCommitmentRPoKoSV1()
	f.Add([]byte{0x10, 0x01})
	f.Add(bytes.Repeat([]byte{0xff}, 256))
	if golden, err := os.ReadFile(filepath.Join("testdata", "r_pokos_v1_golden_32bit.bin")); err == nil && len(golden) > 512 {
		tampered := append([]byte(nil), golden...)
		tampered[len(tampered)/2] ^= 0x01
		f.Add(tampered)
		f.Add(golden[:512])
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var digest [32]byte
		if len(data) >= 2+RawPoKoSPublicInputsLen {
			h := sha3.New256()
			_, _ = h.Write([]byte(DomainPoKoSPublicInputsV3))
			_, _ = h.Write(data[2 : 2+RawPoKoSPublicInputsLen])
			_ = h.Sum(digest[:0])
		} else {
			digest = sha3.Sum256(data)
		}
		var arena [VerifierArenaBytes]byte
		_ = VerifyWHIRStarkV1(&arena, commit, digest, data)
	})
}

func assertPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("expected panic for %s", label)
		}
	}()
	fn()
}

func TestAuditHardeningInvariants(t *testing.T) {
	// 1. sha3CounterSponge must not count a refused permutation against permCount.
	permCount := 0
	sp := newSHA3CounterSponge(&permCount, 1)
	var twoBlocks [SHA3256RateBytes + 16]byte
	if !sp.write(twoBlocks[:]) {
		t.Fatal("expected first rate block to succeed under maxPerms=1")
	}
	if permCount != 1 {
		t.Fatalf("permCount after 1 block = %d, want 1", permCount)
	}
	if _, ok := sp.finalize(); ok {
		t.Fatal("expected finalize() second permutation to fail under maxPerms=1")
	}
	if permCount != 1 {
		t.Fatalf("permCount after refused finalize = %d, want 1 (refused permutation must not increment)", permCount)
	}

	// 2. CosetLDEBase / CosetLDEExt two-adicity bound, math.MaxInt overflow, and partial slice-overlap rejection.
	baseBuf := []Elem{1, 2, 3, 4}
	if CosetLDEBase(baseBuf, KoalaBearCosetShift, KoalaBearTwoAdicity, make([]Elem, 4)) {
		t.Fatal("expected CosetLDEBase to reject logM > KoalaBearTwoAdicity")
	}
	if CosetLDEBase(baseBuf, KoalaBearCosetShift, math.MaxInt, make([]Elem, 4)) {
		t.Fatal("expected CosetLDEBase to reject logBlowup == math.MaxInt without overflowing")
	}
	if CosetLDEBase(baseBuf, KoalaBearCosetShift, 0, baseBuf) {
		t.Fatal("expected CosetLDEBase to reject aliasing out == coeffs")
	}
	baseOverlap := make([]Elem, 12)
	if CosetLDEBase(baseOverlap[2:6], KoalaBearCosetShift, 1, baseOverlap[0:8]) {
		t.Fatal("expected CosetLDEBase to reject partial slice overlap")
	}
	extBuf := []ExtElem{{1}, {2}, {3}, {4}}
	if CosetLDEExt(extBuf, KoalaBearCosetShift, KoalaBearTwoAdicity, make([]ExtElem, 4)) {
		t.Fatal("expected CosetLDEExt to reject logM > KoalaBearTwoAdicity")
	}
	if CosetLDEExt(extBuf, KoalaBearCosetShift, math.MaxInt, make([]ExtElem, 4)) {
		t.Fatal("expected CosetLDEExt to reject logBlowup == math.MaxInt without overflowing")
	}
	if CosetLDEExt(extBuf, KoalaBearCosetShift, 0, extBuf) {
		t.Fatal("expected CosetLDEExt to reject aliasing out == coeffs")
	}
	extOverlap := make([]ExtElem, 12)
	if CosetLDEExt(extOverlap[2:6], KoalaBearCosetShift, 1, extOverlap[0:8]) {
		t.Fatal("expected CosetLDEExt to reject partial slice overlap")
	}

	// 3. NewDegreeShaver / ShaveColumn domain, negative-k, and partial overlap checks.
	assertPanics(t, "NewDegreeShaver invalid logN with k=0", func() {
		_ = NewDegreeShaver(KoalaBearTwoAdicity+1, 0)
	})
	assertPanics(t, "NewDegreeShaver negative k", func() {
		_ = NewDegreeShaver(4, -1)
	})
	ds := NewDegreeShaver(4, 2)
	shaveAlias := make([]Elem, 18)
	assertPanics(t, "ShaveColumn exact aliasing", func() {
		ds.ShaveColumn(shaveAlias[:16], shaveAlias[:16])
	})
	assertPanics(t, "ShaveColumn partial overlap", func() {
		ds.ShaveColumn(shaveAlias[0:16], shaveAlias[1:17])
	})

	// 4. ArenaAlloc integer-overflow safety on huge element counts.
	var smallBuf [64]byte
	ar := NewArenaAlloc(smallBuf[:])
	if _, ok := ar.AllocUint32(math.MaxInt); ok {
		t.Fatal("expected AllocUint32(math.MaxInt) to fail closed")
	}
	if _, ok := ar.AllocElems(math.MaxInt); ok {
		t.Fatal("expected AllocElems(math.MaxInt) to fail closed")
	}
	if _, ok := ar.AllocExtElems(math.MaxInt); ok {
		t.Fatal("expected AllocExtElems(math.MaxInt) to fail closed")
	}
	if _, ok := ar.AllocHashes32(math.MaxInt); ok {
		t.Fatal("expected AllocHashes32(math.MaxInt) to fail closed")
	}

	// 5. ValidatePoKoSPublicInputs exposed zero-PK rejection & unexposed constraint count parity.
	badExposedPI := PoKoSPublicInputs{
		ChainIdentifier: 1,
		HasExposedPK:    0x01,
		ExpectedPubKeyA: [32]byte{},
	}
	if ValidatePoKoSPublicInputs(badExposedPI) {
		t.Fatal("expected ValidatePoKoSPublicInputs to reject HasExposedPK=1 with all-zero ExpectedPubKeyA")
	}
	prog := getPoKoSProgram()
	currZero := make([]ExtElem, pokosNumCols)
	nextZero := make([]ExtElem, pokosNumCols)
	selsZero := make([]ExtElem, len(prog.Templates))
	var preZero pokosEvalPrecomp
	var piUnexp PoKoSPublicInputs
	_, unexpVec := evalPoKoSConstraintsCore(
		prog,
		currZero,
		nextZero,
		selsZero,
		&preZero,
		ExtOne(),
		piUnexp,
		make([]Elem, 0, ExpectedPoKoSUnexposedConstraintCount),
	)
	if len(unexpVec) != ExpectedPoKoSUnexposedConstraintCount {
		t.Fatalf("unexposed constraint count = %d, want %d", len(unexpVec), ExpectedPoKoSUnexposedConstraintCount)
	}

	// 6. validateVKDescriptor quotient-domain, multi-round query cap, and fixed-wire cap checks + PoW filter bound.
	quotOverflowVK := newPoKoSVKDescriptor(8)
	quotOverflowVK.LogTraceLen = 22
	quotOverflowVK.LogBlowup = 2
	quotOverflowVK.NumQuotientChunks = 8 // 22 + bits.Len(8) = 26 > 24
	quotOverflowVK.FoldingFactors = []uint8{1}
	if err := validateVKDescriptor(quotOverflowVK, false); !errors.Is(err, ErrInvalidVKDescriptor) {
		t.Fatalf("expected ErrInvalidVKDescriptor on quotient domain > 2^24, got %v", err)
	}

	queryCapVK := newPoKoSVKDescriptor(8)
	queryCapVK.NumQueries = 120
	queryCapVK.FoldingFactors = []uint8{1, 1, 1} // 120*2 + 60 + 30 = 330 > MaxTotalMerkleQueries (256)
	if err := validateVKDescriptor(queryCapVK, false); !errors.Is(err, ErrInvalidVKDescriptor) {
		t.Fatalf("expected ErrInvalidVKDescriptor on cumulative queries > MaxTotalMerkleQueries, got %v", err)
	}

	wireCapVK := newPoKoSVKDescriptor(8)
	wireCapVK.NumCols = 2048 // OOD alone > 131072 B
	if err := validateVKDescriptor(wireCapVK, false); !errors.Is(err, ErrInvalidVKDescriptor) {
		t.Fatalf("expected ErrInvalidVKDescriptor on fixed wire > MaxSingleProofWitnessBytes, got %v", err)
	}

	var powChal [32]byte
	if _, ok := minePoWNonceParallel(powChal, 0, func([8]byte) bool { return false }); ok {
		t.Fatal("expected minePoWNonceParallel(grindingBits=0) to fail when acceptNonce rejects")
	}
	var rejectCalls atomic.Uint32
	if _, ok := minePoWNonceParallel(powChal, 1, func([8]byte) bool {
		rejectCalls.Add(1)
		return false
	}); ok {
		t.Fatal("expected minePoWNonceParallel(grindingBits=1) to terminate with ok=false when acceptNonce always rejects")
	}
	if got := rejectCalls.Load(); got != maxPoWFilterRejects {
		t.Fatalf("minePoWNonceParallel acceptNonce call count = %d, want exact %d", got, maxPoWFilterRejects)
	}
}
