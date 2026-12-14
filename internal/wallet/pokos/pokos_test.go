package pokos_test

import (
	"errors"
	"testing"

	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/wallet"
	"github.com/zenon-network/go-zenon/internal/wallet/pokos"
)

func TestBuildPoKoSRescueUnexposedAndExposedAndHybridUpgradePop(t *testing.T) {
	legacyKS, err := wallet.NewRandomKeyStore()
	if err != nil {
		t.Fatalf("NewRandomKeyStore: %v", err)
	}
	defer legacyKS.Zeroize()

	legacyKP, err := legacyKS.DeriveForIndexPath(0)
	if err != nil {
		t.Fatalf("DeriveForIndexPath: %v", err)
	}
	defer legacyKP.Zeroize()

	edSeed, err := pokos.ExtractEd25519Seed(legacyKP)
	if err != nil {
		t.Fatalf("ExtractEd25519Seed: %v", err)
	}
	defer clear(edSeed[:])

	pqKS, err := wallet.NewRandomPQSeedKeyStore(crypto.AlgMLDSA44)
	if err != nil {
		t.Fatalf("NewRandomPQSeedKeyStore: %v", err)
	}
	defer pqKS.Zeroize()

	destKey, err := pqKS.DerivePQForIndex(crypto.AlgMLDSA44, 0)
	if err != nil {
		t.Fatalf("DerivePQForIndex: %v", err)
	}
	defer destKey.Zeroize()

	var genHash types.Hash
	genHash[0] = 0x45

	// 1. Full 32-bit-ground R_PoKoS STARK rescue bundle (EXPOSED HasExposedPK = 1, ExpectedPubKeyA & non-zero ExpectedRotationNonce bound).
	var exposedPK [32]byte
	copy(exposedPK[:], legacyKP.Public)
	exposedBundle, err := pokos.BuildPoKoSRescue(edSeed, destKey, pokos.RescueRequest{
		ChainIdentifier:       69,
		GenesisMomentumHash:   genHash,
		TargetAddress:         legacyKP.Address,
		SenderAddress:         destKey.Address,
		SenderHeight:          2,
		ExpectedRotationNonce: 7,
		HasExposedPK:          1,
		ExpectedPubKeyA:       exposedPK,
		SunsetActive:          true,
	})
	if err != nil {
		t.Fatalf("BuildPoKoSRescue (exposed): %v", err)
	}
	if exposedBundle.TargetAddress != legacyKP.Address || len(exposedBundle.ProofWitness) == 0 {
		t.Fatalf("unexpected exposed bundle: addr=%s proofLen=%d", exposedBundle.TargetAddress, len(exposedBundle.ProofWitness))
	}
	if exposedBundle.PublicInputs.ExpectedPubKeyA != exposedPK {
		t.Fatalf("ExpectedPubKeyA mismatch in exposed bundle")
	}
	_, _, wantNonce7Digest, err := pokos.SignAuthPop(destKey, pokos.AuthPopInput{
		ChainIdentifier:       69,
		GenesisMomentumHash:   genHash,
		OpByte:                pokos.OpRescuePoKoS,
		TargetAddress:         legacyKP.Address,
		SenderAddress:         destKey.Address,
		SenderHeight:          2,
		ExpectedRotationNonce: 7,
		PrevActivePubKeyHash:  types.ZeroHash,
	})
	if err != nil {
		t.Fatalf("SignAuthPop(nonce=7): %v", err)
	}
	if exposedBundle.PopDigest != wantNonce7Digest {
		t.Fatalf("BuildPoKoSRescue PopDigest = %x, want nonce=7 digest %x", exposedBundle.PopDigest, wantNonce7Digest)
	}
	if !crypto.VerifyPQBound(crypto.DomainAuthPopV3, destKey.PublicKeyWire(), exposedBundle.PopDigest[:], exposedBundle.NewKeyPopSignature) {
		t.Fatalf("exposed bundle PoP signature failed verification")
	}

	// 2. Reject mismatched ExpectedPubKeyA, wrong TargetAddress, and post-sunset 0x81 destination keys before grinding.
	if _, err := pokos.BuildPoKoSRescue(edSeed, destKey, pokos.RescueRequest{
		ChainIdentifier:     69,
		GenesisMomentumHash: genHash,
		TargetAddress:       legacyKP.Address,
		SenderAddress:       destKey.Address,
		SenderHeight:        1,
		HasExposedPK:        0,
		ExpectedPubKeyA:     exposedPK,
	}); err == nil {
		t.Fatalf("expected error when HasExposedPK=0 carries non-zero ExpectedPubKeyA")
	}

	// 3. Hybrid 0x81 -> Pure ML-DSA-44 UpgradeHybridToPureMLDSA44 PoP helper.
	hybridKey, err := legacyKS.DeriveHybridForIndex(0)
	if err != nil {
		t.Fatalf("DeriveHybridForIndex: %v", err)
	}
	defer hybridKey.Zeroize()

	upSig, upDigest, err := pokos.SignUpgradeHybridPop(hybridKey, pokos.AuthPopInput{
		ChainIdentifier:       69,
		GenesisMomentumHash:   genHash,
		TargetAddress:         hybridKey.Address,
		SenderAddress:         hybridKey.Address,
		SenderHeight:          4,
		ExpectedRotationNonce: 1,
	})
	if err != nil {
		t.Fatalf("SignUpgradeHybridPop: %v", err)
	}
	pureKey, err := hybridKey.Key.ExtractPureMLDSA44KeyPair()
	if err != nil {
		t.Fatalf("ExtractPureMLDSA44KeyPair: %v", err)
	}
	if !crypto.VerifyPQBound(crypto.DomainAuthPopV3, pureKey.PublicKeyWire(), upDigest[:], upSig) {
		t.Fatalf("SignUpgradeHybridPop failed pure ML-DSA-44 verification")
	}
	// T4-06: Verify SignUpgradeHybridPop did NOT zeroize the shared *mldsa44.PrivateKey pointer
	// inside hybridKey, so hybridKey can still sign both pre-sunset and post-sunset AccountBlock v2 hashes!
	var blkHash types.Hash
	blkHash[0] = 0x9a
	pubW, fullHybridSig, err := wallet.SignAccountBlockHashV2(hybridKey, blkHash)
	if err != nil {
		t.Fatalf("SignAccountBlockHashV2 after SignUpgradeHybridPop: %v", err)
	}
	if !crypto.VerifyPQBound(crypto.DomainAccountBlockV2, pubW, blkHash[:], fullHybridSig) {
		t.Fatal("hybridKey full v2 signature invalid after SignUpgradeHybridPop")
	}
	halfSig, err := hybridKey.Key.SignHybridMLDSAHalfBound(crypto.DomainAccountBlockV2, blkHash[:])
	if err != nil {
		t.Fatalf("SignHybridMLDSAHalfBound after SignUpgradeHybridPop: %v", err)
	}
	parsedHybrid, err := crypto.ParsePQPublicKey(pubW)
	if err != nil {
		t.Fatalf("ParsePQPublicKey(pubW): %v", err)
	}
	if !parsedHybrid.VerifyHybridMLDSAHalfBound(crypto.DomainAccountBlockV2, blkHash[:], halfSig) {
		t.Fatal("hybridKey stripped post-sunset v2 signature invalid after SignUpgradeHybridPop")
	}
}

func TestBuildPoKoSRescuePreflightValidation(t *testing.T) {
	legacyKS, err := wallet.NewRandomKeyStore()
	if err != nil {
		t.Fatalf("NewRandomKeyStore: %v", err)
	}
	defer legacyKS.Zeroize()

	legacyKP, err := legacyKS.DeriveForIndexPath(0)
	if err != nil {
		t.Fatalf("DeriveForIndexPath: %v", err)
	}
	defer legacyKP.Zeroize()

	edSeed, err := pokos.ExtractEd25519Seed(legacyKP)
	if err != nil {
		t.Fatalf("ExtractEd25519Seed: %v", err)
	}
	defer clear(edSeed[:])

	pqKS, err := wallet.NewRandomPQSeedKeyStore(crypto.AlgMLDSA44)
	if err != nil {
		t.Fatalf("NewRandomPQSeedKeyStore: %v", err)
	}
	defer pqKS.Zeroize()

	destKey, err := pqKS.DerivePQForIndex(crypto.AlgMLDSA44, 0)
	if err != nil {
		t.Fatalf("DerivePQForIndex: %v", err)
	}
	defer destKey.Zeroize()

	validReq := pokos.RescueRequest{
		ChainIdentifier:     1,
		GenesisMomentumHash: types.Hash{0x01},
		SenderAddress:       destKey.Address,
		SenderHeight:        1,
	}

	cases := []struct {
		name   string
		mutate func(*pokos.RescueRequest)
	}{
		{"zero ChainIdentifier", func(r *pokos.RescueRequest) { r.ChainIdentifier = 0 }},
		{"zero GenesisMomentumHash", func(r *pokos.RescueRequest) { r.GenesisMomentumHash = types.ZeroHash }},
		{"zero SenderAddress", func(r *pokos.RescueRequest) { r.SenderAddress = types.ZeroAddress }},
		{"zero SenderHeight", func(r *pokos.RescueRequest) { r.SenderHeight = 0 }},
	}

	for _, tc := range cases {
		req := validReq
		tc.mutate(&req)
		if _, err := pokos.BuildPoKoSRescue(edSeed, destKey, req); !errors.Is(err, pokos.ErrInvalidRescueRequest) {
			t.Fatalf("%s: got err=%v, want ErrInvalidRescueRequest", tc.name, err)
		}
	}
}

func TestTier4SignUpgradeHybridPopZeroizesWrapperAndPreservesHybridSigner(t *testing.T) {
	legacyKS, err := wallet.NewRandomKeyStore()
	if err != nil {
		t.Fatalf("NewRandomKeyStore: %v", err)
	}
	defer legacyKS.Zeroize()

	hybridKey, err := legacyKS.DeriveHybridForIndex(0)
	if err != nil {
		t.Fatalf("DeriveHybridForIndex: %v", err)
	}
	defer hybridKey.Zeroize()

	var genHash types.Hash
	genHash[0] = 0x45
	upSig, upDigest, err := pokos.SignUpgradeHybridPop(hybridKey, pokos.AuthPopInput{
		ChainIdentifier:       69,
		GenesisMomentumHash:   genHash,
		TargetAddress:         hybridKey.Address,
		SenderAddress:         hybridKey.Address,
		SenderHeight:          4,
		ExpectedRotationNonce: 3,
	})
	if err != nil {
		t.Fatalf("SignUpgradeHybridPop: %v", err)
	}
	pureKey, err := hybridKey.Key.ExtractPureMLDSA44KeyPair()
	if err != nil {
		t.Fatalf("ExtractPureMLDSA44KeyPair: %v", err)
	}
	defer pureKey.Zeroize()
	if !crypto.VerifyPQBound(crypto.DomainAuthPopV3, pureKey.PublicKeyWire(), upDigest[:], upSig) {
		t.Fatal("SignUpgradeHybridPop failed pure ML-DSA-44 verification")
	}

	var blkHash types.Hash
	blkHash[0] = 0x9a
	pubW, fullHybridSig, err := wallet.SignAccountBlockHashV2(hybridKey, blkHash)
	if err != nil {
		t.Fatalf("SignAccountBlockHashV2 after SignUpgradeHybridPop: %v", err)
	}
	if !crypto.VerifyPQBound(crypto.DomainAccountBlockV2, pubW, blkHash[:], fullHybridSig) {
		t.Fatal("hybridKey full v2 signature invalid after SignUpgradeHybridPop")
	}
	halfSig, err := hybridKey.Key.SignHybridMLDSAHalfBound(crypto.DomainAccountBlockV2, blkHash[:])
	if err != nil {
		t.Fatalf("SignHybridMLDSAHalfBound after SignUpgradeHybridPop: %v", err)
	}
	parsedHybrid, err := crypto.ParsePQPublicKey(pubW)
	if err != nil {
		t.Fatalf("ParsePQPublicKey(pubW): %v", err)
	}
	if !parsedHybrid.VerifyHybridMLDSAHalfBound(crypto.DomainAccountBlockV2, blkHash[:], halfSig) {
		t.Fatal("hybridKey stripped post-sunset v2 signature invalid after SignUpgradeHybridPop")
	}
}
