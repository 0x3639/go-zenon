package auth_registry_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha3"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/consensus/engine"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/crypto/zkverify"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/pow"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/abi_common"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/auth_registry"
	"github.com/zenon-network/go-zenon/internal/vm/vmerr"
)

type authTestCtx struct {
	authAS   *chain.AccountStore
	ms       *chain.MomentumStore
	frontier *nom.Momentum
	incH     uint64
	mask     uint64
	params   *common.ProtocolParams
}

func newAuthTestCtx(incH uint64, mask uint64) (*authTestCtx, *storage.FlatOverlay) {
	params := common.AlphanetParams()
	momOv := storage.NewFlatOverlay(nil, nil, nil)
	ms := chain.NewMomentumStoreOverlay(momOv, nil, nil)
	gen := &nom.Momentum{
		Version:         1,
		ChainIdentifier: params.ChainIdentifier(),
		Height:          1,
		TimestampUnix:   uint64(params.GenesisTimestampSec()),
		Hash:            types.Hash(params.Config().AlphanetGenesisHash),
	}
	_ = ms.SetFrontier(gen)

	frontier := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		Height:          incH - 1,
		TimestampUnix:   uint64(params.GenesisTimestampSec()) + (incH-1)*10,
		Hash:            types.Hash{0xaa, byte(incH - 1)},
	}
	return &authTestCtx{
		authAS:   ms.GetAccountStore(types.AuthRegistryContract),
		ms:       ms,
		frontier: frontier,
		incH:     incH,
		mask:     mask,
		params:   params,
	}, momOv
}

func (c *authTestCtx) GetAccountStore() *chain.AccountStore          { return c.authAS }
func (c *authTestCtx) GetMomentumStore() *chain.MomentumStore        { return c.ms }
func (c *authTestCtx) FrontierMomentum() *nom.Momentum               { return c.frontier }
func (c *authTestCtx) GetBlock() *nom.AccountBlock                   { return nil }
func (c *authTestCtx) Params() *common.ProtocolParams                { return c.params }
func (c *authTestCtx) EpochStatsProvider() engine.EpochStatsProvider { return nil }
func (c *authTestCtx) IsSporkActive(types.Hash) bool                 { return false }
func (c *authTestCtx) SporkMask() uint64                             { return c.mask }
func (c *authTestCtx) InclusionHeight() uint64                       { return c.incH }
func (c *authTestCtx) InclusionMomentumStore() *chain.MomentumStore  { return c.ms }

func (c *authTestCtx) GetStorage(key []byte) ([]byte, error) {
	v, ok, err := c.authAS.GetStorage(key)
	if err != nil || !ok {
		return nil, err
	}
	return v, nil
}
func (c *authTestCtx) SetStorage(key, val []byte) error { return c.authAS.SetStorage(key, val) }
func (c *authTestCtx) DeleteStorage(key []byte) error   { return c.authAS.DeleteStorage(key) }
func (c *authTestCtx) NewStorageIter(prefix []byte) (storage.KVIterator, error) {
	return c.authAS.NewStorageIter(prefix)
}
func (c *authTestCtx) Balance(zts types.ZenonTokenStandard) (common.Uint256, error) {
	return c.authAS.GetBalance(zts)
}
func (c *authTestCtx) AddBalance(zts types.ZenonTokenStandard, delta common.Uint256) error {
	return c.authAS.AddBalance(zts, delta)
}
func (c *authTestCtx) SubBalance(zts types.ZenonTokenStandard, delta common.Uint256) error {
	return c.authAS.SubBalance(zts, delta)
}
func (c *authTestCtx) EmitContractSend(to types.Address, zts types.ZenonTokenStandard, amount common.Uint256, data []byte) *nom.AccountBlock {
	return abi_common.NewContractSendBlock(types.AuthRegistryContract, to, zts, amount, data)
}

func makeSeed(tag byte) [32]byte {
	var s [32]byte
	for i := range s {
		s[i] = tag + byte(i*13+1)
	}
	return s
}

func TestAuthRegistrySelectorsAnd179BytePopLayout(t *testing.T) {
	t.Parallel()

	a := auth_registry.ABI()
	cases := []struct {
		name string
		sig  string
		want [4]byte
	}{
		{"RotateKey", "RotateKey(uint8,uint64,bytes,bytes)", auth_registry.SelectorRotateKey},
		{"RescueWithPoKoS", "RescueWithPoKoS(address,uint8,bytes,bytes)", auth_registry.SelectorRescueWithPoKoS},
		{"PrecommitKey", "PrecommitKey(address,uint8,bytes,bytes)", auth_registry.SelectorPrecommitKey},
		{"UpgradeHybridToPureMLDSA44", "UpgradeHybridToPureMLDSA44(uint64,bytes)", auth_registry.SelectorUpgradeHybridToPureMLDSA44},
		{"RecordExposedEd25519Key", "RecordExposedEd25519Key(bytes)", auth_registry.SelectorRecordExposedEd25519Key},
	}
	for _, tc := range cases {
		m, ok := a.Methods[tc.name]
		if !ok || m.Sig() != tc.sig {
			t.Fatalf("%s sig = %q, want %q", tc.name, m.Sig(), tc.sig)
		}
		sum := sha3.Sum256([]byte(tc.sig))
		var got [4]byte
		copy(got[:], sum[:4])
		if got != tc.want {
			t.Fatalf("%s selector = %x, want %x", tc.name, got, tc.want)
		}
	}

	seed := makeSeed(0x11)
	kp, err := crypto.NewMLDSA44PQKeyPair(seed[:])
	if err != nil {
		t.Fatal(err)
	}
	rawPub := kp.PublicKeyWire()[1:]
	genHash := types.Hash(common.AlphanetParams().Config().AlphanetGenesisHash)
	target := types.Address{0x00, 0x01, 0x02, 0x03}
	sender := types.Address{0x02, 0xaa, 0xbb, 0xcc}

	in := auth_registry.AuthPopInput{
		ChainIdentifier:       1,
		GenesisMomentumHash:   genHash,
		OpByte:                auth_registry.AuthPopOpRotateKey,
		TargetAddress:         target,
		SenderAddress:         sender,
		SenderHeight:          7,
		ExpectedRotationNonce: 3,
		PrevActivePubKeyHash:  types.Hash{0xfe, 0xed},
		AlgId:                 crypto.AlgMLDSA44,
		NewPublicKeyRaw:       rawPub,
	}
	pre := auth_registry.BuildAuthPopPreimage(in)
	if len(pre) != 179 {
		t.Fatalf("len(popPreimage) = %d, want 179", len(pre))
	}
	if string(pre[0:17]) != "zenon-auth-pop:v3" {
		t.Fatalf("domain prefix = %q", string(pre[0:17]))
	}
	if binary.BigEndian.Uint64(pre[17:25]) != 1 ||
		!bytes.Equal(pre[25:57], genHash[:]) ||
		pre[57] != auth_registry.AuthPopOpRotateKey ||
		!bytes.Equal(pre[58:78], target[:]) ||
		!bytes.Equal(pre[78:98], sender[:]) ||
		binary.BigEndian.Uint64(pre[98:106]) != 7 ||
		binary.BigEndian.Uint64(pre[106:114]) != 3 ||
		pre[146] != crypto.AlgMLDSA44 {
		t.Fatal("179-byte preimage layout mismatch")
	}
	wantKeyHash := sha3.Sum256(rawPub)
	if !bytes.Equal(pre[147:179], wantKeyHash[:]) {
		t.Fatal("newPublicKey hash slot mismatch")
	}

	digest := auth_registry.AuthPopDigest(in)
	sig, err := kp.SignBoundDeterministic(crypto.DomainAuthPopV3, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if err := auth_registry.VerifyAuthPopSignature(in, sig); err != nil {
		t.Fatalf("VerifyAuthPopSignature valid failed: %v", err)
	}

	// Mutating any bound field MUST invalidate the PoP signature.
	badChain := in
	badChain.ChainIdentifier = 2
	if !errors.Is(auth_registry.VerifyAuthPopSignature(badChain, sig), vmerr.ErrAuthInvalidPop) {
		t.Fatal("expected ChainIdentifier mutation to fail PoP")
	}
	badGen := in
	badGen.GenesisMomentumHash[0] ^= 0xff
	if !errors.Is(auth_registry.VerifyAuthPopSignature(badGen, sig), vmerr.ErrAuthInvalidPop) {
		t.Fatal("expected GenesisMomentumHash mutation to fail PoP")
	}
	badSponsor := in
	badSponsor.SenderAddress[5] ^= 0x01
	if !errors.Is(auth_registry.VerifyAuthPopSignature(badSponsor, sig), vmerr.ErrAuthInvalidPop) {
		t.Fatal("expected SenderAddress mutation to fail PoP")
	}
}

func TestRotateKeyPrecommitUpgradeAndOverflowGuards(t *testing.T) {
	t.Parallel()

	pqMask := uint64(pow.SporkBitStateRoot | pow.SporkBitPQAccounts | pow.SporkBitDynamicPlasma)
	ctx, _ := newAuthTestCtx(100, pqMask)
	contract := auth_registry.NewContract(ctx.params)
	genHash := auth_registry.ResolveGenesisHash(ctx.ms, ctx.params)

	// 1. Legacy 0x00 Alice rotates to ML-DSA-44 (0x01) at H_inc = 100 -> effective at 101.
	edSeed := makeSeed(0x21)
	edPriv := ed25519.NewKeyFromSeed(edSeed[:])
	aliceAddr := types.PubKeyToAddress(edPriv.Public().(ed25519.PublicKey))

	mlSeed := makeSeed(0x22)
	mlKP, err := crypto.NewMLDSA44PQKeyPair(mlSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	mlRaw := mlKP.PublicKeyWire()[1:]

	pop1 := auth_registry.AuthPopInput{
		ChainIdentifier:       1,
		GenesisMomentumHash:   genHash,
		OpByte:                auth_registry.AuthPopOpRotateKey,
		TargetAddress:         aliceAddr,
		SenderAddress:         aliceAddr,
		SenderHeight:          1,
		ExpectedRotationNonce: 0,
		PrevActivePubKeyHash:  types.ZeroHash,
		AlgId:                 crypto.AlgMLDSA44,
		NewPublicKeyRaw:       mlRaw,
	}
	d1 := auth_registry.AuthPopDigest(pop1)
	sig1, err := mlKP.SignBoundDeterministic(crypto.DomainAuthPopV3, d1[:])
	if err != nil {
		t.Fatal(err)
	}
	data1, err := auth_registry.ABI().PackMethod("RotateKey", crypto.AlgMLDSA44, uint64(0), mlRaw, sig1)
	if err != nil {
		t.Fatal(err)
	}
	send1 := &nom.AccountBlock{
		Version:         2,
		ChainIdentifier: 1,
		BlockType:       nom.BlockTypeUserSend,
		Address:         aliceAddr,
		ToAddress:       types.AuthRegistryContract,
		Height:          1,
		TokenStandard:   types.ZnnTokenStandard,
		Data:            data1,
	}

	rotM, _ := contract.GetMethod(auth_registry.SelectorRotateKey)
	if err := rotM.ValidateSendBlock(send1); err != nil {
		t.Fatalf("RotateKey ValidateSendBlock: %v", err)
	}
	if _, err := rotM.ReceiveBlock(ctx, send1); err != nil {
		t.Fatalf("RotateKey ReceiveBlock: %v", err)
	}

	// Competing stale generation (expectedRotationNonce = 0 != 1) while pending at 100 returns ErrAuthStaleGeneration.
	if _, err := rotM.ReceiveBlock(ctx, send1); !errors.Is(err, vmerr.ErrAuthStaleGeneration) {
		t.Fatalf("competing stale generation err = %v, want ErrAuthStaleGeneration", err)
	}
	// Competing rotation matching current nonce (1) while pending at 100 returns ErrAuthPendingRotationExists.
	dataPending, err := auth_registry.ABI().PackMethod("RotateKey", crypto.AlgMLDSA44, uint64(1), mlRaw, sig1)
	if err != nil {
		t.Fatal(err)
	}
	sendPending := send1.Copy()
	sendPending.Data = dataPending
	if _, err := rotM.ReceiveBlock(ctx, sendPending); !errors.Is(err, vmerr.ErrAuthPendingRotationExists) {
		t.Fatalf("competing pending rotation err = %v, want ErrAuthPendingRotationExists", err)
	}

	// Step-0 promotion at H=100 must NOT promote (due at 101); H=101 MUST promote.
	if err := auth_registry.PromoteDuePendingRotations(ctx.authAS, 100); err != nil {
		t.Fatal(err)
	}
	rec100, ok, err := ctx.ms.GetAuthRecord(aliceAddr)
	if err != nil || !ok || rec100.HasActiveKey() || rec100.PendingEffectiveHeight != 101 || rec100.RotationNonce != 1 {
		t.Fatalf("unexpected record at H=100: ok=%v rec=%+v err=%v", ok, rec100, err)
	}
	if err := auth_registry.PromoteDuePendingRotations(ctx.authAS, 101); err != nil {
		t.Fatal(err)
	}
	rec101, ok, err := ctx.ms.GetAuthRecord(aliceAddr)
	if err != nil || !ok || !rec101.HasActiveKey() || rec101.ActiveAlgId != crypto.AlgMLDSA44 || rec101.PendingEffectiveHeight != 0 {
		t.Fatalf("unexpected promoted record at H=101: ok=%v rec=%+v err=%v", ok, rec101, err)
	}

	// Stale generation (expectedRotationNonce = 0 != 1) at H=101 returns ErrAuthStaleGeneration.
	ctx.incH = 101
	if _, err := rotM.ReceiveBlock(ctx, send1); !errors.Is(err, vmerr.ErrAuthStaleGeneration) {
		t.Fatalf("stale generation err = %v, want ErrAuthStaleGeneration", err)
	}

	// Nonce overflow guard (math.MaxUint64 -> ErrAuthNonceOverflow).
	overflowRec := rec101
	overflowRec.RotationNonce = math.MaxUint64
	packedOverflow, err := chain.EncodeAuthRecord(overflowRec)
	if err != nil {
		t.Fatal(err)
	}
	recKey := chain.AuthRecordStorageKey(aliceAddr)
	if err := ctx.SetStorage(recKey[:], packedOverflow); err != nil {
		t.Fatal(err)
	}
	dataOv, _ := auth_registry.ABI().PackMethod("RotateKey", crypto.AlgMLDSA44, uint64(math.MaxUint64), mlRaw, sig1)
	sendOv := send1.Copy()
	sendOv.Data = dataOv
	if _, err := rotM.ReceiveBlock(ctx, sendOv); !errors.Is(err, vmerr.ErrAuthNonceOverflow) {
		t.Fatalf("overflow rotation err = %v, want ErrAuthNonceOverflow", err)
	}

	// 2. PrecommitKey anti-griefing (B05) & untouched 0x02 cold vault binding.
	fnSeed := crypto.DeriveFNDSA512KeygenSeed(makeSeed(0x33))
	fnKP, err := crypto.NewFNDSA512PQKeyPair(fnSeed)
	if err != nil {
		t.Fatal(err)
	}
	fnRaw := fnKP.PublicKeyWire()[1:]
	vaultAddr, err := types.DerivePQAddress(crypto.AlgFNDSA512, fnRaw)
	if err != nil {
		t.Fatal(err)
	}
	wrongVault := vaultAddr
	wrongVault[19] ^= 0x01

	preM, _ := contract.GetMethod(auth_registry.SelectorPrecommitKey)
	popPre := auth_registry.AuthPopInput{
		ChainIdentifier:       1,
		GenesisMomentumHash:   genHash,
		OpByte:                auth_registry.AuthPopOpPrecommitKey,
		TargetAddress:         vaultAddr,
		SenderAddress:         aliceAddr,
		SenderHeight:          2,
		ExpectedRotationNonce: 0,
		PrevActivePubKeyHash:  types.ZeroHash,
		AlgId:                 crypto.AlgFNDSA512,
		NewPublicKeyRaw:       fnRaw,
	}
	dPre := auth_registry.AuthPopDigest(popPre)
	sigPre, err := fnKP.SignBoundDeterministic(crypto.DomainAuthPopV3, dPre[:])
	if err != nil {
		t.Fatal(err)
	}

	// Wrong target 0x02 address -> ErrAuthAddressDerivationMismatch.
	badPreData, _ := auth_registry.ABI().PackMethod("PrecommitKey", wrongVault, crypto.AlgFNDSA512, fnRaw, sigPre)
	badPreSend := &nom.AccountBlock{
		Version: 2, ChainIdentifier: 1, BlockType: nom.BlockTypeUserSend,
		Address: aliceAddr, ToAddress: types.AuthRegistryContract, Height: 2, Data: badPreData,
	}
	if err := preM.ValidateSendBlock(badPreSend); !errors.Is(err, vmerr.ErrAuthAddressDerivationMismatch) {
		t.Fatalf("PrecommitKey wrong address err = %v, want ErrAuthAddressDerivationMismatch", err)
	}

	goodPreData, _ := auth_registry.ABI().PackMethod("PrecommitKey", vaultAddr, crypto.AlgFNDSA512, fnRaw, sigPre)
	goodPreSend := badPreSend.Copy()
	goodPreSend.Data = goodPreData
	if err := preM.ValidateSendBlock(goodPreSend); err != nil {
		t.Fatalf("PrecommitKey ValidateSendBlock: %v", err)
	}
	if _, err := preM.ReceiveBlock(ctx, goodPreSend); err != nil {
		t.Fatalf("PrecommitKey ReceiveBlock: %v", err)
	}
	if err := auth_registry.PromoteDuePendingRotations(ctx.authAS, 102); err != nil {
		t.Fatal(err)
	}
	vaultRec, ok, err := ctx.ms.GetAuthRecord(vaultAddr)
	if err != nil || !ok || !vaultRec.HasActiveKey() || vaultRec.ActiveAlgId != crypto.AlgFNDSA512 {
		t.Fatalf("PrecommitKey promoted record = %+v, ok=%v, err=%v", vaultRec, ok, err)
	}

	// 3. UpgradeHybridToPureMLDSA44 from AccountStore[0x09]-cached 0x81 hybrid account (post-sunset!).
	hybEdSeed := makeSeed(0x41)
	hybMLSeed := makeSeed(0x42)
	hybKP, err := crypto.NewHybridEdMLDSA44KeyPair(hybEdSeed[:], hybMLSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	pureMLKP, err := crypto.NewMLDSA44PQKeyPair(hybMLSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	hybAddr, err := types.DerivePQAddressFromWire(hybKP.PublicKeyWire())
	if err != nil {
		t.Fatal(err)
	}
	if err := ctx.ms.GetAccountStore(hybAddr).SetCachedPublicKey(hybKP.PublicKeyWire()); err != nil {
		t.Fatal(err)
	}

	ctx.incH = 200
	ctx.mask = pqMask | uint64(pow.SporkBitLegacyCryptoSunset)
	upgM, _ := contract.GetMethod(auth_registry.SelectorUpgradeHybridToPureMLDSA44)
	popUpg := auth_registry.AuthPopInput{
		ChainIdentifier:       1,
		GenesisMomentumHash:   genHash,
		OpByte:                auth_registry.AuthPopOpUpgradeHybrid,
		TargetAddress:         hybAddr,
		SenderAddress:         hybAddr,
		SenderHeight:          5,
		ExpectedRotationNonce: 0,
		PrevActivePubKeyHash:  types.ZeroHash,
		AlgId:                 crypto.AlgMLDSA44,
		NewPublicKeyRaw:       pureMLKP.PublicKeyWire()[1:],
	}
	dUpg := auth_registry.AuthPopDigest(popUpg)
	sigUpg, err := pureMLKP.SignBoundDeterministic(crypto.DomainAuthPopV3, dUpg[:])
	if err != nil {
		t.Fatal(err)
	}
	upgData, _ := auth_registry.ABI().PackMethod("UpgradeHybridToPureMLDSA44", uint64(0), sigUpg)
	upgSend := &nom.AccountBlock{
		Version: 2, ChainIdentifier: 1, BlockType: nom.BlockTypeUserSend,
		Address: hybAddr, ToAddress: types.AuthRegistryContract, Height: 5, Data: upgData,
	}
	if err := upgM.ValidateSendBlock(upgSend); err != nil {
		t.Fatalf("UpgradeHybrid ValidateSendBlock: %v", err)
	}
	if _, err := upgM.ReceiveBlock(ctx, upgSend); err != nil {
		t.Fatalf("UpgradeHybrid ReceiveBlock: %v", err)
	}
	if err := auth_registry.PromoteDuePendingRotations(ctx.authAS, 201); err != nil {
		t.Fatal(err)
	}
	hybRec, ok, err := ctx.ms.GetAuthRecord(hybAddr)
	if err != nil || !ok || hybRec.ActiveAlgId != crypto.AlgMLDSA44 || !bytes.Equal(hybRec.ActivePublicKey, pureMLKP.PublicKeyWire()[1:]) {
		t.Fatalf("UpgradeHybrid promoted record mismatch: ok=%v rec=%+v err=%v", ok, hybRec, err)
	}
}

func loadOrGenerateGoldenPoKoSProofs(
	t *testing.T,
	seedA [32]byte,
	piA zkverify.PoKoSPublicInputs,
	seedB [32]byte,
	piB zkverify.PoKoSPublicInputs,
) ([]byte, []byte) {
	t.Helper()
	pathA := filepath.Join("testdata", "rescue_unexposed_32bit.bin")
	pathB := filepath.Join("testdata", "rescue_exposed_pillar_32bit.bin")
	if os.Getenv("ZENON_REGEN_GOLDEN_POKOS") != "1" {
		rawA, errA := os.ReadFile(pathA)
		rawB, errB := os.ReadFile(pathB)
		if errA == nil && errB == nil && len(rawA) > 0 && len(rawB) > 0 {
			return rawA, rawB
		}
	}
	if err := os.MkdirAll("testdata", 0o755); err != nil {
		t.Fatal(err)
	}
	var (
		proofA, proofB []byte
		errA, errB     error
		wg             sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		proofA, errA = zkverify.ProvePoKoSV1(seedA, piA)
	}()
	go func() {
		defer wg.Done()
		proofB, errB = zkverify.ProvePoKoSV1(seedB, piB)
	}()
	wg.Wait()
	if errA != nil {
		t.Fatalf("ProvePoKoSV1(UNEXPOSED): %v", errA)
	}
	if errB != nil {
		t.Fatalf("ProvePoKoSV1(EXPOSED): %v", errB)
	}
	if err := os.WriteFile(pathA, proofA, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathB, proofB, 0o644); err != nil {
		t.Fatal(err)
	}
	return proofA, proofB
}

func TestRescueWithPoKoSRealStarkUnexposedAndExposedPillar(t *testing.T) {
	t.Parallel()

	pqMask := uint64(pow.SporkBitStateRoot | pow.SporkBitPQAccounts | pow.SporkBitDynamicPlasma)
	ctx, _ := newAuthTestCtx(50, pqMask)
	contract := auth_registry.NewContract(ctx.params)
	rescueM, _ := contract.GetMethod(auth_registry.SelectorRescueWithPoKoS)
	recExpM, _ := contract.GetMethod(auth_registry.SelectorRecordExposedEd25519Key)
	genHash := auth_registry.ResolveGenesisHash(ctx.ms, ctx.params)

	// Sponsor is a native 0x02 ML-DSA-44 account.
	sponsorSeed := makeSeed(0x61)
	sponsorKP, err := crypto.NewMLDSA44PQKeyPair(sponsorSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	sponsorAddr, err := types.DerivePQAddressFromWire(sponsorKP.PublicKeyWire())
	if err != nil {
		t.Fatal(err)
	}

	// Case A: UNEXPOSED legacy 0x00 account with unsigned GenesisReceive at Height == 1!
	unexpSeed := makeSeed(0x62)
	unexpEdPub := ed25519.NewKeyFromSeed(unexpSeed[:]).Public().(ed25519.PublicKey)
	unexpAddr := types.PubKeyToAddress(unexpEdPub)

	genBlk := &nom.AccountBlock{
		Version:         1,
		ChainIdentifier: 1,
		BlockType:       nom.BlockTypeGenesisReceive,
		Address:         unexpAddr,
		Height:          1,
	}
	genBlk.Hash = genBlk.ComputeHash()
	if err := ctx.ms.GetAccountStore(unexpAddr).SetFrontier(genBlk); err != nil {
		t.Fatal(err)
	}

	hasExp, expPK, err := auth_registry.ResolveLegacyEd25519Exposure(ctx.ms, ctx, unexpAddr)
	if err != nil || hasExp != 0 || expPK != ([32]byte{}) {
		t.Fatalf("GenesisReceive H=1 exposure = (%d, %x, %v), want UNEXPOSED(0)", hasExp, expPK, err)
	}

	newPQSeedA := makeSeed(0x63)
	newPQKPA, err := crypto.NewMLDSA44PQKeyPair(newPQSeedA[:])
	if err != nil {
		t.Fatal(err)
	}
	newRawA := newPQKPA.PublicKeyWire()[1:]
	popA := auth_registry.AuthPopInput{
		ChainIdentifier:       1,
		GenesisMomentumHash:   genHash,
		OpByte:                auth_registry.AuthPopOpRescuePoKoS,
		TargetAddress:         unexpAddr,
		SenderAddress:         sponsorAddr,
		SenderHeight:          1,
		ExpectedRotationNonce: 0,
		PrevActivePubKeyHash:  types.ZeroHash,
		AlgId:                 crypto.AlgMLDSA44,
		NewPublicKeyRaw:       newRawA,
	}
	popDigestA := auth_registry.AuthPopDigest(popA)
	popSigA, err := newPQKPA.SignBoundDeterministic(crypto.DomainAuthPopV3, popDigestA[:])
	if err != nil {
		t.Fatal(err)
	}

	piA := zkverify.PoKoSPublicInputs{
		GenesisHash:     genHash,
		ChainIdentifier: 1,
		TargetAddress:   unexpAddr,
		HasExposedPK:    0,
		ExpectedPubKeyA: [32]byte{},
		PopDigest:       popDigestA,
	}

	// Prepare Case B inputs ahead of loadOrGenerateGoldenPoKoSProofs so both
	// 32-bit-ground golden fixtures load in < 1 ms (or generate in parallel).
	pillarSeed := makeSeed(0x74)
	pillarEdPub := ed25519.NewKeyFromSeed(pillarSeed[:]).Public().(ed25519.PublicKey)
	pillarAddr := types.PubKeyToAddress(pillarEdPub)
	var pillarPK32 [32]byte
	copy(pillarPK32[:], pillarEdPub)

	newPQSeedB := makeSeed(0x75)
	newPQKPB, err := crypto.NewMLDSA44PQKeyPair(newPQSeedB[:])
	if err != nil {
		t.Fatal(err)
	}
	newRawB := newPQKPB.PublicKeyWire()[1:]
	popB := auth_registry.AuthPopInput{
		ChainIdentifier:       1,
		GenesisMomentumHash:   genHash,
		OpByte:                auth_registry.AuthPopOpRescuePoKoS,
		TargetAddress:         pillarAddr,
		SenderAddress:         sponsorAddr,
		SenderHeight:          3,
		ExpectedRotationNonce: 0,
		PrevActivePubKeyHash:  types.ZeroHash,
		AlgId:                 crypto.AlgMLDSA44,
		NewPublicKeyRaw:       newRawB,
	}
	popDigestB := auth_registry.AuthPopDigest(popB)
	popSigB, err := newPQKPB.SignBoundDeterministic(crypto.DomainAuthPopV3, popDigestB[:])
	if err != nil {
		t.Fatal(err)
	}
	piB := zkverify.PoKoSPublicInputs{
		GenesisHash:     genHash,
		ChainIdentifier: 1,
		TargetAddress:   pillarAddr,
		HasExposedPK:    1,
		ExpectedPubKeyA: pillarPK32,
		PopDigest:       popDigestB,
	}

	proofA, proofB := loadOrGenerateGoldenPoKoSProofs(t, unexpSeed, piA, pillarSeed, piB)

	dataA, err := auth_registry.ABI().PackMethod("RescueWithPoKoS", unexpAddr, crypto.AlgMLDSA44, newRawA, popSigA)
	if err != nil {
		t.Fatal(err)
	}
	sendA := &nom.AccountBlock{
		Version:         2,
		ChainIdentifier: 1,
		BlockType:       nom.BlockTypeUserSend,
		Address:         sponsorAddr,
		ToAddress:       types.AuthRegistryContract,
		Height:          1,
		Data:            dataA,
		ProofWitness:    proofA,
	}
	if err := rescueM.ValidateSendBlock(sendA); err != nil {
		t.Fatalf("RescueWithPoKoS(UNEXPOSED) ValidateSendBlock: %v", err)
	}
	// M-2: VerifyRescueSendProof accepts valid proofA and rejects 1-byte/corrupted ProofWitness at send time!
	if err := auth_registry.VerifyRescueSendProof(ctx.ms, ctx.params, ctx.incH, sendA); err != nil {
		t.Fatalf("VerifyRescueSendProof(valid): %v", err)
	}
	tamperedSendA := sendA.Copy()
	tamperedSendA.ProofWitness = []byte{crypto.AlgProofWHIRSha3V1}
	if err := auth_registry.VerifyRescueSendProof(ctx.ms, ctx.params, ctx.incH, tamperedSendA); !errors.Is(err, vmerr.ErrAuthInvalidPoKoS) {
		t.Fatalf("VerifyRescueSendProof(1-byte tamper) err = %v, want ErrAuthInvalidPoKoS", err)
	}

	// Submitting a valid UNEXPOSED proof (HasExposedPK=0) when unexpAddr IS exposed in [0x03] MUST fail!
	ctxWrongMode, _ := newAuthTestCtx(50, pqMask)
	recUnexpData, _ := auth_registry.ABI().PackMethod("RecordExposedEd25519Key", []byte(unexpEdPub))
	if _, err := recExpM.ReceiveBlock(ctxWrongMode, &nom.AccountBlock{
		Version: 2, ChainIdentifier: 1, BlockType: nom.BlockTypeUserSend,
		Address: sponsorAddr, ToAddress: types.AuthRegistryContract, Height: 1, Data: recUnexpData,
	}); err != nil {
		t.Fatalf("RecordExposedEd25519Key(unexpEdPub): %v", err)
	}
	if _, err := rescueM.ReceiveBlock(ctxWrongMode, sendA); !errors.Is(err, vmerr.ErrAuthInvalidPoKoS) {
		t.Fatalf("UNEXPOSED proof on EXPOSED account err = %v, want ErrAuthInvalidPoKoS", err)
	}

	if _, err := rescueM.ReceiveBlock(ctx, sendA); err != nil {
		t.Fatalf("RescueWithPoKoS(UNEXPOSED) ReceiveBlock: %v", err)
	}
	if err := auth_registry.PromoteDuePendingRotations(ctx.authAS, 51); err != nil {
		t.Fatal(err)
	}
	rescuedRecA, ok, err := ctx.ms.GetAuthRecord(unexpAddr)
	if err != nil || !ok || !rescuedRecA.HasActiveKey() || rescuedRecA.ActiveAlgId != crypto.AlgMLDSA44 {
		t.Fatalf("UNEXPOSED rescue promotion failed: ok=%v rec=%+v err=%v", ok, rescuedRecA, err)
	}

	// Re-rescuing an already-PQ account MUST fail with ErrAuthTargetAlreadyPQ.
	ctx.incH = 52
	if _, err := rescueM.ReceiveBlock(ctx, sendA); !errors.Is(err, vmerr.ErrAuthTargetAlreadyPQ) {
		t.Fatalf("re-rescue err = %v, want ErrAuthTargetAlreadyPQ", err)
	}

	// Case B: EXPOSED Height==0 Pillar producingAddress recorded in AuthRegistry[0x03]!
	recExpData, _ := auth_registry.ABI().PackMethod("RecordExposedEd25519Key", []byte(pillarEdPub))
	recExpSend := &nom.AccountBlock{
		Version: 2, ChainIdentifier: 1, BlockType: nom.BlockTypeUserSend,
		Address: sponsorAddr, ToAddress: types.AuthRegistryContract, Height: 2, Data: recExpData,
	}
	if _, err := recExpM.ReceiveBlock(ctx, recExpSend); err != nil {
		t.Fatalf("RecordExposedEd25519Key: %v", err)
	}

	hasExpPillar, expPKPillar, err := auth_registry.ResolveLegacyEd25519Exposure(ctx.ms, ctx, pillarAddr)
	if err != nil || hasExpPillar != 1 || expPKPillar != pillarPK32 {
		t.Fatalf("Pillar [0x03] exposure = (%d, %x, %v), want EXPOSED(1)", hasExpPillar, expPKPillar, err)
	}

	dataB, _ := auth_registry.ABI().PackMethod("RescueWithPoKoS", pillarAddr, crypto.AlgMLDSA44, newRawB, popSigB)
	sendB := &nom.AccountBlock{
		Version: 2, ChainIdentifier: 1, BlockType: nom.BlockTypeUserSend,
		Address: sponsorAddr, ToAddress: types.AuthRegistryContract, Height: 3,
		Data: dataB, ProofWitness: proofB,
	}
	if err := auth_registry.VerifyRescueSendProof(ctx.ms, ctx.params, ctx.incH, sendB); err != nil {
		t.Fatalf("VerifyRescueSendProof(EXPOSED Pillar): %v", err)
	}
	if _, err := rescueM.ReceiveBlock(ctx, sendB); err != nil {
		t.Fatalf("RescueWithPoKoS(EXPOSED Pillar) ReceiveBlock: %v", err)
	}
}

func TestAuthRegistry_AmortizedStep0SeedCursorAndFailClosedExposure(t *testing.T) {
	t.Parallel()

	pqMask := uint64(pow.SporkBitStateRoot | pow.SporkBitPQAccounts | pow.SporkBitDynamicPlasma)
	ctx, _ := newAuthTestCtx(100, pqMask)

	// Synthesize 600 pre-validated external Ed25519 reveals (> 2 * 256) sorted by Address.
	const totalReveals = 600
	entries := make([]chain.ExternalEd25519Reveal, totalReveals)
	for i := 0; i < totalReveals; i++ {
		var seed [32]byte
		binary.BigEndian.PutUint64(seed[0:8], uint64(i+1))
		seed[31] = 0x9c
		pub := ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey)
		var pk32 [32]byte
		copy(pk32[:], pub)
		entries[i] = chain.ExternalEd25519Reveal{
			Address:     types.PubKeyToAddress(pub),
			PubKey:      pk32,
			FirstHeight: 10,
		}
	}
	// Sort ascending by Address matching ExternalEd25519RevealIndex.EntriesAtOrBefore.
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j].Address.Cmp(entries[j-1].Address) < 0; j-- {
			entries[j], entries[j-1] = entries[j-1], entries[j]
		}
	}

	// Batch 1 (0..256): cursor [0x04] MUST be written at NextOffset=256!
	if err := auth_registry.SeedExternalEd25519RevealsBatch(ctx.authAS, entries, 99, 0, auth_registry.MaxStep0SeedRevealsPerMomentum); err != nil {
		t.Fatalf("SeedExternalEd25519RevealsBatch(0): %v", err)
	}
	cur1, hasCur1, err := ctx.ms.GetAuthExternalSeedCursor()
	if err != nil || !hasCur1 || cur1.AnchorHeight != 99 || cur1.NextOffset != 256 || cur1.LastSeededAddr != entries[255].Address {
		t.Fatalf("batch 1 cursor = (%+v, %v, %v), want NextOffset=256", cur1, hasCur1, err)
	}

	// Unseeded EXPOSED entry at index 500 (> LastSeededAddr) MUST fail closed with ErrAuthUnknownExposure (never UNEXPOSED=0!).
	if _, _, err := auth_registry.ResolveLegacyEd25519Exposure(ctx.ms, ctx, entries[500].Address); !errors.Is(err, vmerr.ErrAuthUnknownExposure) {
		t.Fatalf("unseeded tail target during active cursor err = %v, want ErrAuthUnknownExposure", err)
	}
	// Unexposed 0x00 address < LastSeededAddr resolves UNEXPOSED(0) immediately!
	lowUnexposed := types.Address{0: types.UserAddrByte, 19: 0x01}
	if lowUnexposed.Cmp(cur1.LastSeededAddr) <= 0 {
		if hasExp, _, err := auth_registry.ResolveLegacyEd25519Exposure(ctx.ms, ctx, lowUnexposed); err != nil || hasExp != 0 {
			t.Fatalf("low unexposed target <= LastSeededAddr = (%d, %v), want (0, nil)", hasExp, err)
		}
	}

	// Batch 2 (256..512) & Batch 3 (512..600): cursor [0x04] is deleted on completion!
	if err := auth_registry.SeedExternalEd25519RevealsBatch(ctx.authAS, entries, 99, 256, auth_registry.MaxStep0SeedRevealsPerMomentum); err != nil {
		t.Fatalf("SeedExternalEd25519RevealsBatch(256): %v", err)
	}
	if err := auth_registry.SeedExternalEd25519RevealsBatch(ctx.authAS, entries, 99, 512, auth_registry.MaxStep0SeedRevealsPerMomentum); err != nil {
		t.Fatalf("SeedExternalEd25519RevealsBatch(512): %v", err)
	}
	if _, hasCur3, err := ctx.ms.GetAuthExternalSeedCursor(); err != nil || hasCur3 {
		t.Fatalf("expected [0x04] cursor deleted after final batch, got has=%v err=%v", hasCur3, err)
	}
	// Now entries[500] resolves EXPOSED(1) with its exact 32-byte Ed25519 public key!
	if hasExp, pk, err := auth_registry.ResolveLegacyEd25519Exposure(ctx.ms, ctx, entries[500].Address); err != nil || hasExp != 1 || pk != entries[500].PubKey {
		t.Fatalf("post-amortization exposure(500) = (%d, %x, %v), want (1, %x, nil)", hasExp, pk, err, entries[500].PubKey)
	}
}

type failingKVReader struct {
	err error
}

func (f failingKVReader) Get([]byte) ([]byte, io.Closer, error) {
	return nil, nil, f.err
}

func (f failingKVReader) NewIter(_, _ []byte) (storage.KVIterator, error) {
	return nil, f.err
}

type failingWitnessReader struct {
	err error
}

func (f failingWitnessReader) GetWitnessSidecar(_, _ types.Hash) (nom.DecodedWitnessSidecar, bool, error) {
	return nom.DecodedWitnessSidecar{}, false, f.err
}

func TestAuditRegressions_WitnessSidecarSunsetAndWriteOnceReveals(t *testing.T) {
	t.Parallel()

	pqMask := uint64(pow.SporkBitStateRoot | pow.SporkBitPQAccounts | pow.SporkBitDynamicPlasma)
	ctx, _ := newAuthTestCtx(50, pqMask)
	contract := auth_registry.NewContract(ctx.params)
	rescueM, _ := contract.GetMethod(auth_registry.SelectorRescueWithPoKoS)
	recExpM, _ := contract.GetMethod(auth_registry.SelectorRecordExposedEd25519Key)

	sponsorSeed := makeSeed(0x81)
	sponsorKP, err := crypto.NewMLDSA44PQKeyPair(sponsorSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	sponsorAddr, err := types.DerivePQAddressFromWire(sponsorKP.PublicKeyWire())
	if err != nil {
		t.Fatal(err)
	}

	targetSeed := makeSeed(0x82)
	targetEdPub := ed25519.NewKeyFromSeed(targetSeed[:]).Public().(ed25519.PublicKey)
	targetAddr := types.PubKeyToAddress(targetEdPub)

	// 1. F-01: Witness-stripped v2 sendBlock (HasStoredWitnessCommitment=true, ProofWitness=nil)
	// MUST return vmerr.IsInternalError wrapping nom.ErrMissingWitnessSidecar in ReceiveBlock
	// rather than falling through into validateSend and turning into a deterministic rollback.
	dummySig := make([]byte, crypto.WireMLDSA44SigSize)
	dummySig[0] = crypto.AlgMLDSA44
	rescueData, err := auth_registry.ABI().PackMethod(
		"RescueWithPoKoS",
		targetAddr,
		crypto.AlgMLDSA44,
		sponsorKP.PublicKeyWire()[1:],
		dummySig,
	)
	if err != nil {
		t.Fatal(err)
	}
	strippedSend := &nom.AccountBlock{
		Version:                    2,
		ChainIdentifier:            1,
		BlockType:                  nom.BlockTypeUserSend,
		Address:                    sponsorAddr,
		ToAddress:                  types.AuthRegistryContract,
		Height:                     1,
		Data:                       rescueData,
		HasStoredWitnessCommitment: true,
		StoredWitnessCommitment:    types.Hash{0xde, 0xad, 0xbe, 0xef},
		ProofWitness:               nil,
	}
	_, recvErr := rescueM.ReceiveBlock(ctx, strippedSend)
	if recvErr == nil || !vmerr.IsInternalError(recvErr) || !errors.Is(recvErr, nom.ErrMissingWitnessSidecar) {
		t.Fatalf("stripped v2 sendBlock ReceiveBlock err = %v, want InternalError wrapping ErrMissingWitnessSidecar", recvErr)
	}

	// 2. F-01: Genuine underlying KVReader I/O errors in ResolveLegacyEd25519Exposure and
	// ResolveGenesisHashChecked MUST propagate as vmerr.IsInternalError, whereas malformed stored
	// bytes (ErrCorruptEncoding, ErrInvalidAuthRecord, ErrInvalidSporkRecord) remain deterministic.
	diskErr := errors.New("injected pebble I/O read failure")
	errOv := storage.NewFlatOverlay(failingKVReader{err: diskErr}, nil, nil)
	errMS := chain.NewMomentumStoreOverlay(errOv, nil, nil)
	_, _, expErr := auth_registry.ResolveLegacyEd25519Exposure(errMS, nil, targetAddr)
	if expErr == nil || !vmerr.IsInternalError(expErr) || !errors.Is(expErr, diskErr) {
		t.Fatalf("DB I/O error in ResolveLegacyEd25519Exposure = %v, want InternalError wrapping diskErr", expErr)
	}
	if _, gErr := auth_registry.ResolveGenesisHashChecked(errMS, ctx.params); gErr == nil || !vmerr.IsInternalError(gErr) || !errors.Is(gErr, diskErr) {
		t.Fatalf("DB I/O error in ResolveGenesisHashChecked = %v, want InternalError wrapping diskErr", gErr)
	}

	ctxCorrupt, _ := newAuthTestCtx(50, pqMask)
	revKey := chain.AuthExternalRevealStorageKey(targetAddr)
	if err := ctxCorrupt.SetStorage(revKey[:], []byte{0x01, 0x02}); err != nil {
		t.Fatal(err)
	}
	_, _, corruptErr := auth_registry.ResolveLegacyEd25519Exposure(ctxCorrupt.ms, ctxCorrupt, targetAddr)
	if !errors.Is(corruptErr, vmerr.ErrAuthUnknownExposure) || vmerr.IsInternalError(corruptErr) {
		t.Fatalf("corrupt [0x03] encoding err = %v, want deterministic ErrAuthUnknownExposure (non-internal)", corruptErr)
	}

	// Corrupt [0x00] account frontier identifier -> deterministic chain.ErrCorruptEncoding (not InternalError).
	ctxBadFrontier, badFrontierOv := newAuthTestCtx(50, pqMask)
	acctPrefix := chain.AccountStorePrefix(targetAddr)
	badFrontierKey := append(acctPrefix[:], 0x00)
	badFrontierOv.Put(badFrontierKey, []byte{0xff, 0xff})
	if _, _, fErr := auth_registry.ResolveLegacyEd25519Exposure(ctxBadFrontier.ms, ctxBadFrontier, targetAddr); !errors.Is(fErr, chain.ErrCorruptEncoding) || vmerr.IsInternalError(fErr) {
		t.Fatalf("corrupt [0x00] frontier err = %v, want deterministic ErrCorruptEncoding", fErr)
	}

	// A-01: Successful stripped v2 block read followed by a witness-sidecar storage I/O error
	// MUST propagate as vmerr.IsInternalError (not ErrCorruptEncoding), whereas a genuinely
	// corrupt sidecar (nom.ErrCorruptWitnessSidecar) remains deterministic ErrCorruptEncoding.
	_, sidecarOv := newAuthTestCtx(50, pqMask)
	stageMS := chain.NewMomentumStoreOverlay(sidecarOv, nil, nil)
	v2SendH1 := &nom.AccountBlock{
		Version:         2,
		ChainIdentifier: 1,
		BlockType:       nom.BlockTypeUserSend,
		Address:         targetAddr,
		ToAddress:       sponsorAddr,
		Height:          1,
		Hash:            types.Hash{0xaa, 0xbb, 0xcc, 0x01},
		PublicKey:       append([]byte{crypto.AlgEd25519}, targetEdPub...),
		Signature:       make([]byte, 1+crypto.Ed25519SigSize),
	}
	if err := stageMS.GetAccountStore(targetAddr).SetFrontier(v2SendH1); err != nil {
		t.Fatal(err)
	}
	witnessIOErr := errors.New("injected witness sidecar pebble read failure")
	msWitnessIO := chain.NewMomentumStoreOverlay(sidecarOv, nil, nil)
	msWitnessIO.SetWitnessReader(failingWitnessReader{err: witnessIOErr})
	if _, _, wIOErr := auth_registry.ResolveLegacyEd25519Exposure(msWitnessIO, nil, targetAddr); wIOErr == nil || !vmerr.IsInternalError(wIOErr) || !errors.Is(wIOErr, witnessIOErr) || errors.Is(wIOErr, chain.ErrCorruptEncoding) {
		t.Fatalf("witness sidecar I/O err in ResolveLegacyEd25519Exposure = %v, want InternalError wrapping witnessIOErr without ErrCorruptEncoding", wIOErr)
	}
	if _, moreIOErr := msWitnessIO.GetAccountStore(targetAddr).MoreByHeight(1, 1); moreIOErr == nil || !errors.Is(moreIOErr, witnessIOErr) || errors.Is(moreIOErr, chain.ErrCorruptEncoding) {
		t.Fatalf("MoreByHeight witness I/O err = %v, want witnessIOErr without ErrCorruptEncoding", moreIOErr)
	}
	msWitnessCorrupt := chain.NewMomentumStoreOverlay(sidecarOv, nil, nil)
	msWitnessCorrupt.SetWitnessReader(failingWitnessReader{err: nom.ErrCorruptWitnessSidecar})
	if _, _, wCorruptErr := auth_registry.ResolveLegacyEd25519Exposure(msWitnessCorrupt, nil, targetAddr); !errors.Is(wCorruptErr, chain.ErrCorruptEncoding) || !errors.Is(wCorruptErr, nom.ErrCorruptWitnessSidecar) || vmerr.IsInternalError(wCorruptErr) {
		t.Fatalf("corrupt witness sidecar err = %v, want deterministic ErrCorruptEncoding wrapping ErrCorruptWitnessSidecar", wCorruptErr)
	}

	// Corrupt [0x01] AuthRecord -> deterministic chain.ErrInvalidAuthRecord (not InternalError).
	ctxBadRec, _ := newAuthTestCtx(50, pqMask)
	badRecKey := chain.AuthRecordStorageKey(targetAddr)
	if err := ctxBadRec.SetStorage(badRecKey[:], []byte{0xde, 0xad}); err != nil {
		t.Fatal(err)
	}
	validRescueSend := strippedSend.Copy()
	validRescueSend.HasStoredWitnessCommitment = false
	validRescueSend.StoredWitnessCommitment = types.ZeroHash
	validRescueSend.ProofWitness = []byte{crypto.AlgProofWHIRSha3V1, 0x00}
	if _, rErr := rescueM.ReceiveBlock(ctxBadRec, validRescueSend); !errors.Is(rErr, chain.ErrInvalidAuthRecord) || vmerr.IsInternalError(rErr) {
		t.Fatalf("corrupt [0x01] AuthRecord err = %v, want deterministic ErrInvalidAuthRecord", rErr)
	}

	// 3. F-02: VerifyRescueSendProof MUST reject AlgHybridEdMLDSA44 (0x81) with ErrABLegacyCryptoDisabled
	// once LegacyCryptoSunsetSpork is active at incHeight, before running PoP / STARK verification.
	sunsetID := types.Hash(ctx.params.Config().LegacyCryptoSunsetSporkID)
	rawSunset, err := (chain.SporkRecord{
		ID:                sunsetID,
		Name:              "pq-sunset",
		Activated:         true,
		EnforcementHeight: 10,
	}).EncodeABI()
	if err != nil {
		t.Fatal(err)
	}
	var sporkKey [1 + types.HashSize]byte
	sporkKey[0] = 0x01
	copy(sporkKey[1:], sunsetID[:])
	if err := ctx.ms.GetAccountStore(types.SporkContract).SetStorage(sporkKey[:], rawSunset); err != nil {
		t.Fatal(err)
	}

	hybS1 := makeSeed(0x83)
	hybS2 := makeSeed(0x84)
	hybKP, err := crypto.NewHybridEdMLDSA44KeyPair(hybS1[:], hybS2[:])
	if err != nil {
		t.Fatal(err)
	}
	dummyHybSig := make([]byte, crypto.WireHybridSigSize)
	dummyHybSig[0] = crypto.AlgHybridEdMLDSA44
	hybRescueData, err := auth_registry.ABI().PackMethod(
		"RescueWithPoKoS",
		targetAddr,
		crypto.AlgHybridEdMLDSA44,
		hybKP.PublicKeyWire()[1:],
		dummyHybSig,
	)
	if err != nil {
		t.Fatal(err)
	}
	hybRescueSend := &nom.AccountBlock{
		Version:         2,
		ChainIdentifier: 1,
		BlockType:       nom.BlockTypeUserSend,
		Address:         sponsorAddr,
		ToAddress:       types.AuthRegistryContract,
		Height:          1,
		Data:            hybRescueData,
		ProofWitness:    []byte{crypto.AlgProofWHIRSha3V1, 0x00},
	}
	if err := auth_registry.VerifyRescueSendProof(ctx.ms, ctx.params, 50, hybRescueSend); !errors.Is(err, vmerr.ErrABLegacyCryptoDisabled) {
		t.Fatalf("post-sunset VerifyRescueSendProof(0x81) err = %v, want ErrABLegacyCryptoDisabled", err)
	}

	// Corrupt [0x01] SporkRecord -> deterministic chain.ErrInvalidSporkRecord (not InternalError).
	ctxBadSpork, _ := newAuthTestCtx(50, pqMask)
	if err := ctxBadSpork.ms.GetAccountStore(types.SporkContract).SetStorage(sporkKey[:], []byte{0xba, 0xad}); err != nil {
		t.Fatal(err)
	}
	if sErr := auth_registry.VerifyRescueSendProof(ctxBadSpork.ms, ctxBadSpork.params, 50, hybRescueSend); !errors.Is(sErr, chain.ErrInvalidSporkRecord) || vmerr.IsInternalError(sErr) {
		t.Fatalf("corrupt SporkRecord err = %v, want deterministic ErrInvalidSporkRecord", sErr)
	}

	// 4. F-03: Write-once external Ed25519 reveal semantics across RecordExposedEd25519Key and RecordExternalEd25519Reveal,
	// preserving exact 1-write FlatOverlay.Changes() patch hashes on identical re-submission.
	recData, err := auth_registry.ABI().PackMethod("RecordExposedEd25519Key", []byte(targetEdPub))
	if err != nil {
		t.Fatal(err)
	}
	recSend := &nom.AccountBlock{
		Version: 2, ChainIdentifier: 1, BlockType: nom.BlockTypeUserSend,
		Address: sponsorAddr, ToAddress: types.AuthRegistryContract, Height: 2, Data: recData,
	}
	if _, err := recExpM.ReceiveBlock(ctx, recSend); err != nil {
		t.Fatalf("first RecordExposedEd25519Key: %v", err)
	}
	// Layer a fresh transaction FlatOverlay over committed state and verify duplicate submission still stages 1 write.
	baseMem := storage.NewMemEngine()
	authPrefix := chain.AccountStorePrefix(types.AuthRegistryContract)
	rawRevKey := make([]byte, 0, len(authPrefix)+1+len(revKey))
	rawRevKey = append(rawRevKey, authPrefix[:]...)
	rawRevKey = append(rawRevKey, 0x04) // PrefixAccountContractStorage
	rawRevKey = append(rawRevKey, revKey[:]...)
	batch := baseMem.NewBatch()
	if err := batch.Set(rawRevKey, []byte(targetEdPub)); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(false); err != nil {
		t.Fatal(err)
	}
	_ = batch.Close()
	txOv := storage.NewFlatOverlay(baseMem, nil, nil)
	txMS := chain.NewMomentumStoreOverlay(txOv, nil, nil)
	txCtx := &authTestCtx{
		authAS:   txMS.GetAccountStore(types.AuthRegistryContract),
		ms:       txMS,
		frontier: ctx.frontier,
		incH:     50,
		mask:     pqMask,
		params:   ctx.params,
	}
	if _, err := recExpM.ReceiveBlock(txCtx, recSend); err != nil {
		t.Fatalf("idempotent RecordExposedEd25519Key on txOverlay: %v", err)
	}
	if gotWrites := txOv.Changes().Len(); gotWrites != 1 {
		t.Fatalf("duplicate RecordExposedEd25519Key staged %d writes, want 1 (preserve ChangesHash)", gotWrites)
	}
	if err := auth_registry.RecordExternalEd25519Reveal(ctx.authAS, targetEdPub); err != nil {
		t.Fatalf("idempotent RecordExternalEd25519Reveal: %v", err)
	}
	var wantPK32 [32]byte
	copy(wantPK32[:], targetEdPub)
	gotPK, found, err := ctx.ms.GetExternalEd25519Reveal(targetAddr)
	if err != nil || !found || gotPK != wantPK32 {
		t.Fatalf("stored external reveal = (%x, %v, %v), want (%x, true, nil)", gotPK, found, err, wantPK32)
	}
}
