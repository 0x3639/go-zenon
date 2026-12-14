package pillar_test

import (
	"crypto/mlkem"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/consensus/election"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/abi_common"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/bridge"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/pillar"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/ptlc"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/spork"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/swap"
	"github.com/zenon-network/go-zenon/internal/vm/vmerr"
)

func pq06MLKEM768PubKey(t *testing.T, seedByte byte) []byte {
	t.Helper()
	var seed [mlkem.SeedSize]byte
	for i := range seed {
		seed[i] = seedByte + byte(i)
	}
	dk, err := mlkem.NewDecapsulationKey768(seed[:])
	if err != nil {
		t.Fatalf("NewDecapsulationKey768: %v", err)
	}
	return dk.EncapsulationKey().Bytes()
}

func pq06LegacySecpSig(t *testing.T, privByte byte, sender types.Address) (pubB64, sigB64 string, keyIdHash types.Hash) {
	t.Helper()
	var priv [32]byte
	priv[31] = privByte
	var probe [32]byte
	probe[0] = 0x55
	probeSig, err := crypto.SignRecoverable(probe[:], priv[:])
	if err != nil {
		t.Fatalf("SignRecoverable(probe): %v", err)
	}
	pub65, err := crypto.RecoverPubkey(probe[:], probeSig[:])
	if err != nil {
		t.Fatalf("RecoverPubkey(probe): %v", err)
	}
	pubB64 = base64.StdEncoding.EncodeToString(pub65[:])
	body := "ZNN swap retrieve legacy pillar " + pubB64 + " " + sender.String()
	hdr := "Zenon secp256k1 signature:"
	pre := make([]byte, 0, 2+len(hdr)+len(body))
	pre = append(pre, byte(len(hdr)))
	pre = append(pre, hdr...)
	pre = append(pre, uint8(len(body)&0xff))
	pre = append(pre, body...)
	h1 := sha256.Sum256(pre)
	digest := sha256.Sum256(h1[:])
	recSig, err := crypto.SignRecoverable(digest[:], priv[:])
	if err != nil {
		t.Fatalf("SignRecoverable: %v", err)
	}
	var wire [65]byte
	wire[0] = 31 + recSig[64]
	copy(wire[1:], recSig[:64])
	sigB64 = base64.StdEncoding.EncodeToString(wire[:])
	comp33, err := crypto.CompressPubkey(pub65[:])
	if err != nil {
		t.Fatalf("CompressPubkey: %v", err)
	}
	h160 := crypto.Hash160(comp33[:])
	keyIdHash = types.Hash(sha256.Sum256(h160[:]))
	return pubB64, sigB64, keyIdHash
}

func TestPQ06_PillarNewSelectorsAndEraGating(t *testing.T) {
	t.Parallel()

	params := common.AlphanetParams()
	pre := pillar.NewContractForEra(params, false)
	post := pillar.NewContractForEra(params, true)

	cases := []struct {
		name string
		sig  string
		sel  [4]byte
	}{
		{"SetMaxProtocolVersion", "SetMaxProtocolVersion(uint16)", pillar.SelectorSetMaxProtocolVersion},
		{"SetConsensusKeys", "SetConsensusKeys(uint8,bytes,bytes,bytes,bytes,bytes,bytes)", pillar.SelectorSetConsensusKeys},
		{"TransferStakeAddress", "TransferStakeAddress(string,address)", pillar.SelectorTransferStakeAddress},
	}
	a := pillar.ABI()
	for _, tc := range cases {
		m, ok := a.Methods[tc.name]
		if !ok || m.Sig() != tc.sig {
			t.Fatalf("ABI method %s sig = %q, want %q", tc.name, m.Sig(), tc.sig)
		}
		sum := crypto.SHA3256([]byte(tc.sig))
		var got [4]byte
		copy(got[:], sum[:4])
		if got != tc.sel || m.Id() != tc.sel {
			t.Fatalf("method %s selector = %x, want %x", tc.name, got, tc.sel)
		}
		if _, exists := pre.GetMethod(tc.sel); exists {
			t.Fatalf("pre-Spork-#9 PillarContract unexpectedly exposes %s", tc.name)
		}
		if _, exists := post.GetMethod(tc.sel); !exists {
			t.Fatalf("post-Spork-#9 PillarContract missing %s", tc.name)
		}
	}
}

func TestPQ06_OneStakeAddressOneActivePillarAndTransferStakeAddress(t *testing.T) {
	t.Parallel()

	params := common.AlphanetParams()
	cfg := params.Config()
	ctx := newPillarTestCtx(100, 1_700_000_000, params)
	contract := pillar.NewContractForEra(params, true)

	regM, _ := contract.GetMethod(pillar.SelectorRegister)
	regLegM, _ := contract.GetMethod(pillar.SelectorRegisterLegacy)
	revokeM, _ := contract.GetMethod(pillar.SelectorRevoke)
	transferM, _ := contract.GetMethod(pillar.SelectorTransferStakeAddress)

	whale := types.Address{0x00, 0x11}
	prod1 := types.Address{0x00, 0x21}
	prod2 := types.Address{0x00, 0x22}
	prod3 := types.Address{0x00, 0x23}
	rew := types.Address{0x00, 0x31}
	vault0 := types.Address{0x00, 0x41}
	vaultPQ := types.Address{types.PQUserAddrByte, 0x51}

	_ = abi_common.SaveQsrDeposit(ctx, whale, common.FromUint64(1_000_000_00000000))
	_ = abi_common.SaveQsrDeposit(ctx, vault0, common.FromUint64(1_000_000_00000000))

	// 1. Pre-Spork #9: same StakeAddress CAN register 2 active Pillars (Genesis/2021 parity, no [0x07] written!).
	reg1Data, _ := pillar.ABI().PackMethod("Register", "WhaleOne", prod1, rew, uint8(0), uint8(50))
	if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: whale, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: reg1Data,
	}); err != nil {
		t.Fatalf("pre-Spork-#9 Register #1: %v", err)
	}
	reg2Data, _ := pillar.ABI().PackMethod("Register", "WhaleTwo", prod2, rew, uint8(0), uint8(50))
	if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: whale, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: reg2Data,
	}); err != nil {
		t.Fatalf("pre-Spork-#9 Register #2: %v", err)
	}
	if _, ok, _ := pillar.GetStakePillarName(ctx, whale); ok {
		t.Fatal("pre-Spork-#9 Register must NOT write [0x07] stakePillarName (preserves Phase-0 ChangesHash)")
	}

	// 2. Activate Spork #9 (StateRootSpork): 3rd Register AND RegisterLegacy by whale fail with ErrNotUnique
	// even though whale's pre-Spork-#9 Pillars had no [0x07] index entry!
	ctx.sporks[types.Hash(cfg.StateRootSporkID)] = true

	reg3Data, _ := pillar.ABI().PackMethod("Register", "WhaleThree", prod3, rew, uint8(0), uint8(50))
	if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: whale, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: reg3Data,
	}); !errors.Is(err, vmerr.ErrNotUnique) {
		t.Fatalf("post-Spork-#9 duplicate StakeAddress Register = %v, want ErrNotUnique", err)
	}

	pubB64, sigB64, keyIdHash := pq06LegacySecpSig(t, 0x07, whale)
	_ = pillar.SaveLegacyPillarEntry(ctx, keyIdHash, 2)
	legData, _ := pillar.ABI().PackMethod("RegisterLegacy", "WhaleLeg", prod3, rew, uint8(0), uint8(50), pubB64, sigB64)
	if _, err := regLegM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: whale, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: legData,
	}); !errors.Is(err, vmerr.ErrNotUnique) {
		t.Fatalf("post-Spork-#9 duplicate StakeAddress RegisterLegacy = %v, want ErrNotUnique", err)
	}

	// Cross-Pillar collision: prod1 (active BlockProducingAddress of WhaleOne) cannot register its own Pillar!
	_ = abi_common.SaveQsrDeposit(ctx, prod1, common.FromUint64(500_000_00000000))
	if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: prod1, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: reg3Data,
	}); !errors.Is(err, vmerr.ErrNotUnique) {
		t.Fatalf("post-Spork-#9 active ProducerAddress registering Pillar = %v, want ErrNotUnique", err)
	}

	// 3. TransferStakeAddress:
	// - Non-owner rejected with ErrPermissionDenied.
	txToVault0, _ := pillar.ABI().PackMethod("TransferStakeAddress", "WhaleTwo", vault0)
	if _, err := transferM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: vault0, ToAddress: types.PillarContract, Data: txToVault0,
	}); !errors.Is(err, vmerr.ErrPermissionDenied) {
		t.Fatalf("non-owner TransferStakeAddress = %v, want ErrPermissionDenied", err)
	}
	// - 0x02 target BEFORE Spork #10 rejected with ErrABUnsupportedAddressClass.
	txToPQ, _ := pillar.ABI().PackMethod("TransferStakeAddress", "WhaleTwo", vaultPQ)
	if _, err := transferM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: whale, ToAddress: types.PillarContract, Data: txToPQ,
	}); !errors.Is(err, vmerr.ErrABUnsupportedAddressClass) {
		t.Fatalf("pre-Spork-#10 0x02 TransferStakeAddress = %v, want ErrABUnsupportedAddressClass", err)
	}
	// - Once Spork #10 activates, whale de-duplicates WhaleTwo onto 0x02 vaultPQ with ZERO QSR burn!
	ctx.sporks[types.Hash(cfg.PQAccountsSporkID)] = true
	if _, err := transferM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: whale, ToAddress: types.PillarContract, Data: txToPQ,
	}); err != nil {
		t.Fatalf("TransferStakeAddress(WhaleTwo -> vaultPQ): %v", err)
	}
	infoTwo, _ := pillar.GetPillarInfo(ctx, "WhaleTwo")
	if infoTwo.StakeAddress != vaultPQ {
		t.Fatalf("WhaleTwo.StakeAddress = %s, want %s", infoTwo.StakeAddress, vaultPQ)
	}
	if got, ok, _ := pillar.GetStakePillarName(ctx, vaultPQ); !ok || got != "WhaleTwo" {
		t.Fatalf("[0x07] vaultPQ = (%q, %v), want WhaleTwo", got, ok)
	}
	// Because whale still owns pre-Spork-#9 WhaleOne, [0x07] whale now indexes WhaleOne!
	if got, ok, _ := pillar.GetStakePillarName(ctx, whale); !ok || got != "WhaleOne" {
		t.Fatalf("[0x07] whale after splitting 1 of 2 legacy Pillars = (%q, %v), want WhaleOne", got, ok)
	}
	// Transferring WhaleOne onto vaultPQ (which now already owns WhaleTwo) fails with ErrNotUnique!
	txOneToPQ, _ := pillar.ABI().PackMethod("TransferStakeAddress", "WhaleOne", vaultPQ)
	if _, err := transferM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: whale, ToAddress: types.PillarContract, Data: txOneToPQ,
	}); !errors.Is(err, vmerr.ErrNotUnique) {
		t.Fatalf("TransferStakeAddress onto already-owning 0x02 address = %v, want ErrNotUnique", err)
	}

	// 4. Advance into revoke window of WhaleOne, revoke WhaleOne, verify [0x07] whale is deleted
	// and whale can subsequently register a single new Pillar!
	ctx.frontier.TimestampUnix = 1_700_000_000 + uint64(cfg.PillarRevokeThresholdSec) + 10
	revData, _ := pillar.ABI().PackMethod("Revoke", "WhaleOne")
	if _, err := revokeM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: whale, ToAddress: types.PillarContract, Data: revData,
	}); err != nil {
		t.Fatalf("Revoke(WhaleOne): %v", err)
	}
	if _, ok, _ := pillar.GetStakePillarName(ctx, whale); ok {
		t.Fatal("[0x07] whale should be deleted once whale owns 0 active Pillars")
	}
	if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: whale, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: reg3Data,
	}); err != nil {
		t.Fatalf("re-Register after Revoke should succeed: %v", err)
	}
	if got, ok, _ := pillar.GetStakePillarName(ctx, whale); !ok || got != "WhaleThree" {
		t.Fatalf("[0x07] whale after re-Register = (%q, %v), want WhaleThree", got, ok)
	}

	// 5. Spork #14 (LegacyCryptoSunsetSpork): RegisterLegacy is disabled at H_inc (ErrABLegacyCryptoDisabled).
	ctx.sporks[types.Hash(cfg.LegacyCryptoSunsetSporkID)] = true
	pubB64V0, sigB64V0, keyIdV0 := pq06LegacySecpSig(t, 0x09, vault0)
	_ = pillar.SaveLegacyPillarEntry(ctx, keyIdV0, 1)
	legDataV0, _ := pillar.ABI().PackMethod("RegisterLegacy", "PostSunsetLeg", types.Address{0x00, 0x99}, rew, uint8(0), uint8(50), pubB64V0, sigB64V0)
	if _, err := regLegM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: vault0, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: legDataV0,
	}); !errors.Is(err, vmerr.ErrABLegacyCryptoDisabled) {
		t.Fatalf("post-sunset RegisterLegacy = %v, want ErrABLegacyCryptoDisabled", err)
	}
}

type pq06StoreBackedPillarCtx struct {
	*pillarTestCtx
	ms   *chain.MomentumStore
	incH uint64
}

func (c *pq06StoreBackedPillarCtx) GetMomentumStore() *chain.MomentumStore       { return c.ms }
func (c *pq06StoreBackedPillarCtx) InclusionMomentumStore() *chain.MomentumStore { return c.ms }
func (c *pq06StoreBackedPillarCtx) InclusionHeight() uint64                      { return c.incH }

func TestPQ06_SetMaxProtocolVersion_SetConsensusKeys_AndPostSunsetTransferGuard(t *testing.T) {
	t.Parallel()

	const genesisTs = 1_700_000_000
	params := common.AlphanetParams().WithGenesis(genesisTs, [20]byte{0x00, 0xaa})
	cfg := params.Config()
	ctx := newPillarTestCtx(200, genesisTs+2*86400+100, params) // Epoch 2
	ctx.provider = &mockEpochStats{
		ticker: election.NewTicker(uint64(genesisTs)),
	}
	ctx.sporks[types.Hash(cfg.StateRootSporkID)] = true

	contract := pillar.NewContractForEra(params, true)
	regM, _ := contract.GetMethod(pillar.SelectorRegister)
	updPillarM, _ := contract.GetMethod(pillar.SelectorUpdatePillar)
	setVerM, _ := contract.GetMethod(pillar.SelectorSetMaxProtocolVersion)
	setKeysM, _ := contract.GetMethod(pillar.SelectorSetConsensusKeys)
	transferM, _ := contract.GetMethod(pillar.SelectorTransferStakeAddress)

	stakeAddr := types.Address{0x00, 0x10}
	prodAddr := types.Address{0x00, 0x20}
	newProdAddr := types.Address{0x00, 0x21}
	rewAddr := types.Address{0x00, 0x30}
	_ = abi_common.SaveQsrDeposit(ctx, stakeAddr, common.FromUint64(500_000_00000000))

	regData, _ := pillar.ABI().PackMethod("Register", "SentinelPrime", prodAddr, rewAddr, uint8(10), uint8(50))
	if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: stakeAddr, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: regData,
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// 1. SetMaxProtocolVersion:
	// - maxVersion == 0 rejected in ValidateSendBlock (ErrForbiddenParam).
	badZeroVer, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(0))
	if err := setVerM.ValidateSendBlock(&nom.AccountBlock{Address: prodAddr, Data: badZeroVer}); !errors.Is(err, vmerr.ErrForbiddenParam) {
		t.Fatalf("SetMaxProtocolVersion(0) = %v, want ErrForbiddenParam", err)
	}
	// - StakeAddress (not BlockProducingAddress) rejected with ErrPermissionDenied!
	ver2Data, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(2))
	if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: stakeAddr, Data: ver2Data}); !errors.Is(err, vmerr.ErrPermissionDenied) {
		t.Fatalf("StakeAddress calling SetMaxProtocolVersion = %v, want ErrPermissionDenied", err)
	}
	// - BlockProducingAddress sets v2 at Epoch 2.
	if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: ver2Data}); err != nil {
		t.Fatalf("SetMaxProtocolVersion(2) at epoch 2: %v", err)
	}
	pv, ok, _ := pillar.GetPillarProtocolVersion(ctx, "SentinelPrime")
	if !ok || pv.MaxVersion != 2 || pv.UpdatedEpoch != 2 {
		t.Fatalf("pv after epoch-2 v2 = (%+v, %v)", pv, ok)
	}
	if pv.IsReadyForVersion(2, 3, 2) || pv.IsReadyForVersion(2, 4, 2) {
		t.Fatal("v2 signaled partway through epoch 2 must NOT be ready at epoch 3 or epoch 4 (requires 2 FULL completed epochs [3, 4]!)")
	}
	if !pv.IsReadyForVersion(2, 5, 2) {
		t.Fatal("v2 signaled at epoch 2 MUST be ready at epoch 5 (2 full completed epochs [3, 4])")
	}

	// - Advance to Epoch 5 and upgrade monotonically to v3: v2 readiness MUST remain true at Epoch 5,
	//   while v3 readiness requires Epoch 8 (2 full completed epochs [6, 7])!
	ctx.frontier.TimestampUnix = genesisTs + 5*86400 + 100
	ver3Data, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(3))
	if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: ver3Data}); err != nil {
		t.Fatalf("SetMaxProtocolVersion(3) at epoch 5: %v", err)
	}
	pv, _, _ = pillar.GetPillarProtocolVersion(ctx, "SentinelPrime")
	if !pv.IsReadyForVersion(2, 5, 2) {
		t.Fatal("monotonic upgrade v2->v3 at epoch 5 must NOT reset prior v2 readiness!")
	}
	if pv.IsReadyForVersion(3, 6, 2) || pv.IsReadyForVersion(3, 7, 2) || !pv.IsReadyForVersion(3, 8, 2) {
		t.Fatalf("v3 readiness at epochs 6/7/8 unexpected for pv=%+v", pv)
	}
	// - Downgrade v3 -> v2 MUST clear PrevVersion/PrevUpdatedEpoch!
	if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: ver2Data}); err != nil {
		t.Fatalf("SetMaxProtocolVersion(2 downgrade): %v", err)
	}
	pvDown, _, _ := pillar.GetPillarProtocolVersion(ctx, "SentinelPrime")
	if pvDown.PrevVersion != 0 || pvDown.PrevUpdatedEpoch != 0 || pvDown.IsReadyForVersion(2, 6, 2) {
		t.Fatalf("downgrade must clear PrevVersion readiness, got %+v", pvDown)
	}

	// 2. SetConsensusKeys with FN-DSA-512 (0x02) consensus key + ML-KEM-768 + ML-DSA-44 transport + 32B XMSS roots.
	fnSeed := crypto.DeriveFNDSA512KeygenSeed([32]byte{0: 0x42})
	fnKP, err := crypto.NewFNDSA512PQKeyPair(fnSeed)
	if err != nil {
		t.Fatalf("NewFNDSA512PQKeyPair: %v", err)
	}
	mlKP, err := crypto.NewMLDSA44PQKeyPair(make([]byte, 32))
	if err != nil {
		t.Fatalf("NewMLDSA44PQKeyPair: %v", err)
	}
	kemPub := pq06MLKEM768PubKey(t, 0x33)
	dagRoot := bytesRepeat32(0xa1)
	qcRoot := bytesRepeat32(0xb2)

	consensusRaw := fnKP.PublicKeyWire()[1:]
	transportRaw := mlKP.PublicKeyWire()[1:]
	popDigest := pillar.BuildConsensusKeysPopDigest(1, prodAddr, crypto.AlgFNDSA512, consensusRaw, dagRoot[:], qcRoot[:], kemPub, transportRaw)
	popSig, err := fnKP.SignBoundDeterministic(pillar.DomainPillarConsensusKeysV1, popDigest[:])
	if err != nil {
		t.Fatalf("SignBoundDeterministic: %v", err)
	}

	keysData, err := pillar.ABI().PackMethod(
		"SetConsensusKeys",
		crypto.AlgFNDSA512,
		consensusRaw,
		dagRoot[:],
		qcRoot[:],
		kemPub,
		transportRaw,
		popSig,
	)
	if err != nil {
		t.Fatalf("PackMethod(SetConsensusKeys): %v", err)
	}
	if err := setKeysM.ValidateSendBlock(&nom.AccountBlock{ChainIdentifier: 1, Address: prodAddr, Data: keysData}); err != nil {
		t.Fatalf("SetConsensusKeys ValidateSendBlock: %v", err)
	}
	// Wrong sender fails PoP verification (senderAddr is bound into PoP digest!).
	if err := setKeysM.ValidateSendBlock(&nom.AccountBlock{ChainIdentifier: 1, Address: stakeAddr, Data: keysData}); !errors.Is(err, vmerr.ErrInvalidSignature) {
		t.Fatalf("SetConsensusKeys wrong sender = %v, want ErrInvalidSignature", err)
	}
	// Non-pure-PQ consensusAlgId (0x00 Ed25519 or 0x81 Hybrid), malformed ML-KEM-768 key, and malformed transport ML-DSA-44 key all rejected!
	for _, badAlg := range []uint8{crypto.AlgEd25519, crypto.AlgHybridEdMLDSA44} {
		badAlgData, _ := pillar.ABI().PackMethod("SetConsensusKeys", badAlg, consensusRaw, dagRoot[:], qcRoot[:], kemPub, transportRaw, popSig)
		if err := setKeysM.ValidateSendBlock(&nom.AccountBlock{ChainIdentifier: 1, Address: prodAddr, Data: badAlgData}); !errors.Is(err, vmerr.ErrForbiddenParam) {
			t.Fatalf("SetConsensusKeys(alg=0x%02x) = %v, want ErrForbiddenParam", badAlg, err)
		}
	}
	badKemData, _ := pillar.ABI().PackMethod("SetConsensusKeys", crypto.AlgFNDSA512, consensusRaw, dagRoot[:], qcRoot[:], make([]byte, 32), transportRaw, popSig)
	if err := setKeysM.ValidateSendBlock(&nom.AccountBlock{ChainIdentifier: 1, Address: prodAddr, Data: badKemData}); !errors.Is(err, vmerr.ErrForbiddenParam) {
		t.Fatalf("SetConsensusKeys(bad ML-KEM-768) = %v, want ErrForbiddenParam", err)
	}
	badTransData, _ := pillar.ABI().PackMethod("SetConsensusKeys", crypto.AlgFNDSA512, consensusRaw, dagRoot[:], qcRoot[:], kemPub, make([]byte, 32), popSig)
	if err := setKeysM.ValidateSendBlock(&nom.AccountBlock{ChainIdentifier: 1, Address: prodAddr, Data: badTransData}); !errors.Is(err, vmerr.ErrForbiddenParam) {
		t.Fatalf("SetConsensusKeys(bad transport ML-DSA-44) = %v, want ErrForbiddenParam", err)
	}
	if _, err := setKeysM.ReceiveBlock(ctx, &nom.AccountBlock{ChainIdentifier: 1, Address: prodAddr, Data: keysData}); err != nil {
		t.Fatalf("SetConsensusKeys ReceiveBlock: %v", err)
	}
	ck, hasCK, err := pillar.GetPillarConsensusKeys(ctx, "SentinelPrime")
	if err != nil || !hasCK || ck.ConsensusAlgId != crypto.AlgFNDSA512 {
		t.Fatalf("GetPillarConsensusKeys = (%+v, %v, %v)", ck, hasCK, err)
	}

	// Cross-Pillar collision on UpdatePillar: setting BlockProducingAddress to another active Pillar's StakeAddress fails with ErrNotUnique!
	otherStake := types.Address{0x00, 0x61}
	otherProd := types.Address{0x00, 0x62}
	_ = abi_common.SaveQsrDeposit(ctx, otherStake, common.FromUint64(500_000_00000000))
	regOtherData, _ := pillar.ABI().PackMethod("Register", "OtherActive", otherProd, rewAddr, uint8(0), uint8(50))
	if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: otherStake, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: regOtherData,
	}); err != nil {
		t.Fatalf("Register(OtherActive): %v", err)
	}
	collideUpd, _ := pillar.ABI().PackMethod("UpdatePillar", "SentinelPrime", otherStake, rewAddr, uint8(10), uint8(50))
	if _, err := updPillarM.ReceiveBlock(ctx, &nom.AccountBlock{Address: stakeAddr, Data: collideUpd}); !errors.Is(err, vmerr.ErrNotUnique) {
		t.Fatalf("UpdatePillar(BlockProducingAddress == other Pillar StakeAddress) = %v, want ErrNotUnique", err)
	}

	// Revoke MUST delete [0x08] and [0x09] too!
	if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: otherProd, Data: ver3Data}); err != nil {
		t.Fatalf("SetMaxProtocolVersion(OtherActive): %v", err)
	}
	otherPop := pillar.BuildConsensusKeysPopDigest(1, otherProd, crypto.AlgFNDSA512, consensusRaw, dagRoot[:], qcRoot[:], kemPub, transportRaw)
	otherSig, _ := fnKP.SignBoundDeterministic(pillar.DomainPillarConsensusKeysV1, otherPop[:])
	otherKeysData, _ := pillar.ABI().PackMethod("SetConsensusKeys", crypto.AlgFNDSA512, consensusRaw, dagRoot[:], qcRoot[:], kemPub, transportRaw, otherSig)
	if _, err := setKeysM.ReceiveBlock(ctx, &nom.AccountBlock{ChainIdentifier: 1, Address: otherProd, Data: otherKeysData}); err != nil {
		t.Fatalf("SetConsensusKeys(OtherActive): %v", err)
	}
	revokeM, _ := contract.GetMethod(pillar.SelectorRevoke)
	ctx.frontier.TimestampUnix = (genesisTs + 5*86400 + 100) + uint64(cfg.PillarRevokeThresholdSec) + 10
	revOtherData, _ := pillar.ABI().PackMethod("Revoke", "OtherActive")
	if _, err := revokeM.ReceiveBlock(ctx, &nom.AccountBlock{Address: otherStake, Data: revOtherData}); err != nil {
		t.Fatalf("Revoke(OtherActive): %v", err)
	}
	if _, hasVer, _ := pillar.GetPillarProtocolVersion(ctx, "OtherActive"); hasVer {
		t.Fatal("Revoke must delete [0x08] PillarProtocolVersion")
	}
	if _, hasKeys, _ := pillar.GetPillarConsensusKeys(ctx, "OtherActive"); hasKeys {
		t.Fatal("Revoke must delete [0x09] PillarConsensusKeys")
	}

	// 3. UpdatePillar rotating BlockProducingAddress MUST reset [0x08] and [0x09], AND old prodAddr is locked out!
	updData, _ := pillar.ABI().PackMethod("UpdatePillar", "SentinelPrime", newProdAddr, rewAddr, uint8(10), uint8(50))
	if _, err := updPillarM.ReceiveBlock(ctx, &nom.AccountBlock{Address: stakeAddr, Data: updData}); err != nil {
		t.Fatalf("UpdatePillar: %v", err)
	}
	if _, hasVer, _ := pillar.GetPillarProtocolVersion(ctx, "SentinelPrime"); hasVer {
		t.Fatal("rotating BlockProducingAddress must reset [0x08] PillarProtocolVersion")
	}
	if _, hasKeys, _ := pillar.GetPillarConsensusKeys(ctx, "SentinelPrime"); hasKeys {
		t.Fatal("rotating BlockProducingAddress must reset [0x09] PillarConsensusKeys")
	}
	if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: ver3Data}); !errors.Is(err, vmerr.ErrPermissionDenied) {
		t.Fatalf("stale rotated-out ProducerAddress SetMaxProtocolVersion = %v, want ErrPermissionDenied", err)
	}

	// 4. Post-sunset TransferStakeAddress guard: unrotated 0x00 and 0x81 hybrid targets rejected,
	// while rotated pure-PQ 0x00 and pure-PQ 0x02 targets succeed!
	eng := storage.NewMemEngine()
	defer eng.Close()
	vs, err := storage.NewVersionedStore(eng, storage.DefaultVersionedOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer vs.Close()

	patch := storage.NewPatch()
	for _, id := range []struct {
		id   [32]byte
		name string
	}{
		{cfg.StateRootSporkID, "StateRootSpork"},
		{cfg.PQAccountsSporkID, "PQAccountsSpork"},
		{cfg.LegacyCryptoSunsetSporkID, "LegacyCryptoSunsetSpork"},
	} {
		raw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(id.id), id.name, id.name, true, uint64(2))
		var sk [1 + types.HashSize]byte
		sk[0] = 0x01
		copy(sk[1:], id.id[:])
		nk := make([]byte, 0, 22+len(sk))
		pref := chain.AccountStorePrefix(types.SporkContract)
		nk = append(nk, pref[:]...)
		nk = append(nk, chain.PrefixAccountContractStorage)
		nk = append(nk, sk[:]...)
		patch.Put(nk, raw)
	}

	unrotated00 := types.Address{0x00, 0x71}
	rotatedPure00 := types.Address{0x00, 0x72}
	hybrid00 := types.Address{0x00, 0x73}
	purePQ02, _ := types.DerivePQAddressFromWire(mlKP.PublicKeyWire())

	encPure, _ := chain.EncodeAuthRecord(chain.AuthRecord{
		ActiveAlgId:      crypto.AlgMLDSA44,
		ActivePublicKey:  mlKP.PublicKeyWire()[1:],
		ActivePubKeyHash: crypto.SHA3256(mlKP.PublicKeyWire()),
		RotationNonce:    1,
	})
	hybKP, _ := crypto.NewHybridEdMLDSA44KeyPair(bytesRepeatSlice(32, 0x11), bytesRepeatSlice(32, 0x22))
	encHyb, _ := chain.EncodeAuthRecord(chain.AuthRecord{
		ActiveAlgId:      crypto.AlgHybridEdMLDSA44,
		ActivePublicKey:  hybKP.PublicKeyWire()[1:],
		ActivePubKeyHash: crypto.SHA3256(hybKP.PublicKeyWire()),
		RotationNonce:    1,
	})
	kPure := chain.NomAuthRecordLogicalKey(rotatedPure00)
	kHyb := chain.NomAuthRecordLogicalKey(hybrid00)
	patch.Put(kPure[:], encPure)
	patch.Put(kHyb[:], encHyb)

	mp, err := chain.NewMomentumPool(chain.MomentumPoolConfig{NomStore: vs, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	defer mp.Close()
	m1 := &nom.Momentum{Version: 1, ChainIdentifier: 1, Height: 1, TimestampUnix: genesisTs}
	m1.Hash = m1.ComputeHash()
	if _, err := mp.AddMomentumTransactionDeferred(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: m1},
		Changes:  patch,
	}); err != nil {
		t.Fatal(err)
	}
	ms, rel := mp.GetFrontierMomentumStore()
	defer rel()

	sbCtx := &pq06StoreBackedPillarCtx{pillarTestCtx: ctx, ms: ms, incH: 5}
	for _, badTarget := range []types.Address{unrotated00, hybrid00} {
		d, _ := pillar.ABI().PackMethod("TransferStakeAddress", "SentinelPrime", badTarget)
		if _, err := transferM.ReceiveBlock(sbCtx, &nom.AccountBlock{Address: stakeAddr, Data: d}); !errors.Is(err, vmerr.ErrABLegacyCryptoDisabled) {
			t.Fatalf("post-sunset TransferStakeAddress(%s) = %v, want ErrABLegacyCryptoDisabled", badTarget, err)
		}
	}
	dPure00, _ := pillar.ABI().PackMethod("TransferStakeAddress", "SentinelPrime", rotatedPure00)
	if _, err := transferM.ReceiveBlock(sbCtx, &nom.AccountBlock{Address: stakeAddr, Data: dPure00}); err != nil {
		t.Fatalf("post-sunset TransferStakeAddress(rotatedPure00): %v", err)
	}
	dPure02, _ := pillar.ABI().PackMethod("TransferStakeAddress", "SentinelPrime", purePQ02)
	if _, err := transferM.ReceiveBlock(sbCtx, &nom.AccountBlock{Address: rotatedPure00, Data: dPure02}); err != nil {
		t.Fatalf("post-sunset TransferStakeAddress(purePQ02): %v", err)
	}
}

func bytesRepeat32(b byte) [32]byte {
	var out [32]byte
	for i := range out {
		out[i] = b
	}
	return out
}

func bytesRepeatSlice(n int, b byte) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

// TestPQ06_SetMaxProtocolVersion_PreservesReadyPrevBaselineAcrossMonotonicUpgrades
// verifies T2-02:
//  1. Same-epoch double upgrade (v2@1 -> v3@5 -> v4@5) preserves PrevVersion=2@1
//     so IsReadyForVersion(2, 5, 2) remains true at Epoch 5 (and v3/v4 mature at Epoch 8).
//  2. Cross-epoch rapid upgrade before v3 matures (v2@1 -> v3@4 -> v4@5) ALSO preserves
//     already-ready PrevVersion=2@1 so IsReadyForVersion(2, 5, 2) remains true at Epoch 5!
//  3. Once v3 matures (at Epoch 7 = 4+3), upgrading to v4@7 promotes PrevVersion to 3@4.
func TestPQ06_SetMaxProtocolVersion_PreservesReadyPrevBaselineAcrossMonotonicUpgrades(t *testing.T) {
	t.Parallel()

	const genesisTs = 1_700_000_000
	params := common.AlphanetParams().WithGenesis(genesisTs, [20]byte{0x00, 0xbb})
	cfg := params.Config()

	runScenario := func(name string, upgradeV3Epoch, upgradeV4Epoch uint64, checkFn func(pv pillar.PillarProtocolVersion)) {
		t.Helper()
		ctx := newPillarTestCtx(100, genesisTs+1*86400+100, params) // Epoch 1
		ctx.provider = &mockEpochStats{ticker: election.NewTicker(uint64(genesisTs))}
		ctx.sporks[types.Hash(cfg.StateRootSporkID)] = true

		contract := pillar.NewContractForEra(params, true)
		regM, _ := contract.GetMethod(pillar.SelectorRegister)
		setVerM, _ := contract.GetMethod(pillar.SelectorSetMaxProtocolVersion)

		stakeAddr := types.Address{0x00, 0x11}
		prodAddr := types.Address{0x00, 0x22}
		_ = abi_common.SaveQsrDeposit(ctx, stakeAddr, common.FromUint64(500_000_00000000))
		regData, _ := pillar.ABI().PackMethod("Register", name, prodAddr, stakeAddr, uint8(0), uint8(50))
		if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
			Address: stakeAddr, ToAddress: types.PillarContract,
			TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: regData,
		}); err != nil {
			t.Fatalf("%s Register: %v", name, err)
		}

		v2Data, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(2))
		v3Data, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(3))
		v4Data, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(4))

		// Signal v2 at Epoch 1.
		if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: v2Data}); err != nil {
			t.Fatalf("%s v2@1: %v", name, err)
		}
		// Upgrade to v3 at upgradeV3Epoch.
		ctx.frontier.TimestampUnix = genesisTs + upgradeV3Epoch*86400 + 100
		if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: v3Data}); err != nil {
			t.Fatalf("%s v3@%d: %v", name, upgradeV3Epoch, err)
		}
		// Upgrade to v4 at upgradeV4Epoch.
		ctx.frontier.TimestampUnix = genesisTs + upgradeV4Epoch*86400 + 200
		if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: v4Data}); err != nil {
			t.Fatalf("%s v4@%d: %v", name, upgradeV4Epoch, err)
		}
		pv, ok, err := pillar.GetPillarProtocolVersion(ctx, name)
		if err != nil || !ok {
			t.Fatalf("%s GetPillarProtocolVersion: ok=%v err=%v", name, ok, err)
		}
		checkFn(*pv)
	}

	// Scenario A: v2@1 -> v3@5 -> v4@5 (same-epoch double upgrade).
	var hashSameEpoch, hashCrossRapid, hashCrossMatured types.Hash
	runScenarioWithDeltaHash := func(name string, upgradeV3Epoch, upgradeV4Epoch uint64) (pillar.PillarProtocolVersion, types.Hash) {
		t.Helper()
		baseStore := storage.NewMemEngine()
		t.Cleanup(func() { _ = baseStore.Close() })

		ovInit := storage.NewFlatOverlay(baseStore, nil, nil)
		ctx := &pillarTestCtx{
			overlay:  ovInit,
			as:       chain.NewAccountStoreOverlay(types.PillarContract, ovInit),
			frontier: &nom.Momentum{ChainIdentifier: 1, Height: 100, TimestampUnix: genesisTs + 1*86400 + 100},
			params:   params,
			sporks:   map[types.Hash]bool{types.Hash(cfg.StateRootSporkID): true},
			provider: &mockEpochStats{ticker: election.NewTicker(uint64(genesisTs))},
		}
		contract := pillar.NewContractForEra(params, true)
		regM, _ := contract.GetMethod(pillar.SelectorRegister)
		setVerM, _ := contract.GetMethod(pillar.SelectorSetMaxProtocolVersion)

		stakeAddr := types.Address{0x00, 0x11}
		prodAddr := types.Address{0x00, 0x22}
		_ = abi_common.SaveQsrDeposit(ctx, stakeAddr, common.FromUint64(500_000_00000000))
		regData, _ := pillar.ABI().PackMethod("Register", name, prodAddr, stakeAddr, uint8(0), uint8(50))
		if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
			Address: stakeAddr, ToAddress: types.PillarContract,
			TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: regData,
		}); err != nil {
			t.Fatalf("%s Register: %v", name, err)
		}

		v2Data, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(2))
		v3Data, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(3))
		v4Data, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(4))

		if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: v2Data}); err != nil {
			t.Fatalf("%s v2@1: %v", name, err)
		}
		ctx.frontier.TimestampUnix = genesisTs + upgradeV3Epoch*86400 + 100
		if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: v3Data}); err != nil {
			t.Fatalf("%s v3@%d: %v", name, upgradeV3Epoch, err)
		}
		// Flush pre-v4 state into baseStore so ovStep measures the exact per-tx PatchHash of SetMaxProtocolVersion(4)!
		wb := baseStore.NewBatch()
		for _, e := range ovInit.Changes().Entries() {
			if e.Deleted {
				_ = wb.Delete(e.Key)
			} else {
				_ = wb.Set(e.Key, e.Value)
			}
		}
		if err := wb.Commit(false); err != nil {
			t.Fatal(err)
		}

		ovStep := storage.NewFlatOverlay(baseStore, nil, nil)
		ctx.overlay = ovStep
		ctx.as = chain.NewAccountStoreOverlay(types.PillarContract, ovStep)
		ctx.frontier.TimestampUnix = genesisTs + upgradeV4Epoch*86400 + 200
		if _, err := setVerM.ReceiveBlock(ctx, &nom.AccountBlock{Address: prodAddr, Data: v4Data}); err != nil {
			t.Fatalf("%s v4@%d: %v", name, upgradeV4Epoch, err)
		}
		pv, ok, err := pillar.GetPillarProtocolVersion(ctx, name)
		if err != nil || !ok {
			t.Fatalf("%s GetPillarProtocolVersion: ok=%v err=%v", name, ok, err)
		}
		return *pv, ovStep.Changes().PatchHash()
	}

	_ = runScenario
	pvA, hashSameEpoch := runScenarioWithDeltaHash("SharedVecPillar", 5, 5)
	if pvA.MaxVersion != 4 || pvA.UpdatedEpoch != 5 || pvA.PrevVersion != 2 || pvA.PrevUpdatedEpoch != 1 || len(pvA.History) != 0 || !pvA.IsReadyForVersion(2, 5, 2) {
		t.Fatalf("SameEpochDouble pv = %+v", pvA)
	}
	if pvA.IsReadyForVersion(3, 5, 2) || pvA.IsReadyForVersion(3, 7, 2) || !pvA.IsReadyForVersion(3, 8, 2) || !pvA.IsReadyForVersion(4, 8, 2) {
		t.Fatalf("SameEpochDouble unexpected v3/v4 readiness for pv=%+v", pvA)
	}

	// Scenario B: v2@1 -> v3@4 -> v4@5 MUST preserve BOTH:
	//  - v2 readiness at Epoch 5 (from checkpoint (2, 1) stored in [0x0a] History), AND
	//  - intermediate v3 readiness at Epoch 7 (from PrevVersion=3, PrevUpdatedEpoch=4 in [0x08],
	//    because the Pillar continuously advertised >= v3 across full completed epochs 5 and 6!),
	//  - while v4 remains NOT ready at Epoch 7 and becomes ready at Epoch 8!
	pvB, hashCrossRapid := runScenarioWithDeltaHash("SharedVecPillar", 4, 5)
	if pvB.MaxVersion != 4 || pvB.UpdatedEpoch != 5 || pvB.PrevVersion != 3 || pvB.PrevUpdatedEpoch != 4 ||
		len(pvB.History) != 1 || pvB.History[0] != (pillar.ProtocolVersionCheckpoint{Version: 2, UpdatedEpoch: 1}) {
		t.Fatalf("CrossEpochRapid pv = %+v, want {Max:4@5 Prev:3@4 History:[{2 1}]}", pvB)
	}
	if !pvB.IsReadyForVersion(2, 5, 2) {
		t.Fatal("CrossEpochRapid lost already-earned v2 readiness at Epoch 5!")
	}
	if pvB.IsReadyForVersion(3, 5, 2) || pvB.IsReadyForVersion(3, 6, 2) || !pvB.IsReadyForVersion(3, 7, 2) {
		t.Fatalf("CrossEpochRapid intermediate v3 readiness at epochs 5/6/7 unexpected for pv=%+v (must be ready at epoch 7!)", pvB)
	}
	if pvB.IsReadyForVersion(4, 7, 2) || !pvB.IsReadyForVersion(4, 8, 2) {
		t.Fatalf("CrossEpochRapid v4 readiness at epochs 7/8 unexpected for pv=%+v", pvB)
	}
	if hashCrossRapid == hashSameEpoch {
		t.Fatalf("CrossEpochRapid PatchHash (%s) must differ from SameEpochDouble (%s)", hashCrossRapid, hashSameEpoch)
	}

	// Scenario B2: v1@1 -> v2@4 -> v3@5 (actual Spork #10 reqVer=2 readiness gate!), plus subsequent
	// maturation pruning at Epoch 7/8 and [0x0a] deletion on downgrade!
	{
		ctxSpork10 := newPillarTestCtx(100, genesisTs+1*86400+100, params)
		ctxSpork10.provider = &mockEpochStats{ticker: election.NewTicker(uint64(genesisTs))}
		ctxSpork10.sporks[types.Hash(cfg.StateRootSporkID)] = true
		contract := pillar.NewContractForEra(params, true)
		regM, _ := contract.GetMethod(pillar.SelectorRegister)
		setVerM, _ := contract.GetMethod(pillar.SelectorSetMaxProtocolVersion)
		stakeS, prodS := types.Address{0x00, 0x41}, types.Address{0x00, 0x42}
		_ = abi_common.SaveQsrDeposit(ctxSpork10, stakeS, common.FromUint64(500_000_00000000))
		regS, _ := pillar.ABI().PackMethod("Register", "Spork10Gate", prodS, stakeS, uint8(0), uint8(50))
		if _, err := regM.ReceiveBlock(ctxSpork10, &nom.AccountBlock{
			Address: stakeS, ToAddress: types.PillarContract,
			TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: regS,
		}); err != nil {
			t.Fatal(err)
		}
		d1, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(1))
		d2, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(2))
		d3, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(3))
		d4, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(4))
		d5, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(5))
		_, _ = setVerM.ReceiveBlock(ctxSpork10, &nom.AccountBlock{Address: prodS, Data: d1})
		ctxSpork10.frontier.TimestampUnix = genesisTs + 4*86400 + 100
		_, _ = setVerM.ReceiveBlock(ctxSpork10, &nom.AccountBlock{Address: prodS, Data: d2})
		ctxSpork10.frontier.TimestampUnix = genesisTs + 5*86400 + 100
		_, _ = setVerM.ReceiveBlock(ctxSpork10, &nom.AccountBlock{Address: prodS, Data: d3})

		pv10, ok, err := pillar.GetPillarProtocolVersion(ctxSpork10, "Spork10Gate")
		if err != nil || !ok {
			t.Fatalf("GetPillarProtocolVersion(Spork10Gate): ok=%v err=%v", ok, err)
		}
		if !pv10.IsReadyForVersion(1, 5, 2) || pv10.IsReadyForVersion(2, 6, 2) || !pv10.IsReadyForVersion(2, 7, 2) || pv10.IsReadyForVersion(3, 7, 2) || !pv10.IsReadyForVersion(3, 8, 2) {
			t.Fatalf("v1@1 -> v2@4 -> v3@5 readiness mismatch: %+v", pv10)
		}
		// Upgrading to v4@7 (where v2@4 has now matured: 4 < 7-2=5) prunes dominated (1,1), leaving [(2,4),(3,5),(4,7)]!
		ctxSpork10.frontier.TimestampUnix = genesisTs + 7*86400 + 100
		if _, err := setVerM.ReceiveBlock(ctxSpork10, &nom.AccountBlock{Address: prodS, Data: d4}); err != nil {
			t.Fatal(err)
		}
		pv10At7, _, _ := pillar.GetPillarProtocolVersion(ctxSpork10, "Spork10Gate")
		if len(pv10At7.History) != 1 || pv10At7.History[0] != (pillar.ProtocolVersionCheckpoint{Version: 2, UpdatedEpoch: 4}) {
			t.Fatalf("expected matured (1,1) pruned at epoch 7 leaving [(2,4)], got %+v", pv10At7)
		}
		// Upgrading to v5@10 (where v4@7 has matured: 7 < 10-2=8) collapses to 2 checkpoints [(4,7),(5,10)] and deletes [0x0a]!
		ctxSpork10.frontier.TimestampUnix = genesisTs + 10*86400 + 100
		if _, err := setVerM.ReceiveBlock(ctxSpork10, &nom.AccountBlock{Address: prodS, Data: d5}); err != nil {
			t.Fatal(err)
		}
		hk10 := pillar.PillarProtocolVersionHistoryKey("Spork10Gate")
		if rawH, err := ctxSpork10.GetStorage(hk10[:]); err != nil || rawH != nil {
			t.Fatalf("expected [0x0a] history deleted once checkpoints collapse to 2, got (%x, %v)", rawH, err)
		}
	}

	// Scenario C: v2@1 -> v3@4 -> v4@7 promotes PrevVersion to 3@4 (with [0x0a] absent) and produces a distinct PatchHash!
	pvC, hashCrossMatured := runScenarioWithDeltaHash("SharedVecPillar", 4, 7)
	if pvC.MaxVersion != 4 || pvC.UpdatedEpoch != 7 || pvC.PrevVersion != 3 || pvC.PrevUpdatedEpoch != 4 || len(pvC.History) != 0 {
		t.Fatalf("CrossEpochMatured pv = %+v, want {Max:4 Updated:7 Prev:3 PrevUpdated:4 History:[]}", pvC)
	}
	if !pvC.IsReadyForVersion(2, 7, 2) || !pvC.IsReadyForVersion(3, 7, 2) || hashCrossMatured == hashSameEpoch || hashCrossMatured == hashCrossRapid {
		t.Fatalf("CrossEpochMatured unexpected readiness or hash collision: pv=%+v hash=%s", pvC, hashCrossMatured)
	}

	// Compute canonical expected PatchHashes directly from ABI-packed [0x08] (and [0x0a]) storage mutations and pin exact hex vectors!
	kShared := pillar.PillarProtocolVersionKey("SharedVecPillar")
	hkShared := pillar.PillarProtocolVersionHistoryKey("SharedVecPillar")
	rawWantA, err := pillar.ABI().PackVariable("pillarProtocolVersion", uint16(4), uint64(5), uint16(2), uint64(1))
	if err != nil {
		t.Fatal(err)
	}
	wantPatchA := storage.NewPatch()
	wantPatchA.Put(append([]byte{chain.PrefixAccountContractStorage}, kShared[:]...), rawWantA)

	rawWantB, err := pillar.ABI().PackVariable("pillarProtocolVersion", uint16(4), uint64(5), uint16(3), uint64(4))
	if err != nil {
		t.Fatal(err)
	}
	rawWantBHist, err := pillar.ABI().PackVariable("pillarProtocolVersionHistory", []uint16{2}, []uint64{1})
	if err != nil {
		t.Fatal(err)
	}
	wantPatchB := storage.NewPatch()
	wantPatchB.Put(append([]byte{chain.PrefixAccountContractStorage}, kShared[:]...), rawWantB)
	wantPatchB.Put(append([]byte{chain.PrefixAccountContractStorage}, hkShared[:]...), rawWantBHist)

	const (
		wantHexA = "44775b47b20d478477951a7241aeb41e42691fd2c117ab09df85304768fda8a4"
		wantHexB = "cb44231dd8a42c4c940821c6bf4251718d54c23b57ed44d2ab6ee0f43d9ae244"
		wantHexC = "c2c65856ec8ac4b87e0dfb1028ed47f349e7ab8d7bc73af7fd0624cbd98f2642"
	)
	if hashSameEpoch != wantPatchA.PatchHash() || hashSameEpoch.String() != wantHexA {
		t.Fatalf("SameEpochDouble PatchHash = %s, want %s", hashSameEpoch, wantHexA)
	}
	if hashCrossRapid != wantPatchB.PatchHash() || hashCrossRapid.String() != wantHexB {
		t.Fatalf("CrossEpochRapid PatchHash = %s, want %s", hashCrossRapid, wantHexB)
	}
	rawWantC, err := pillar.ABI().PackVariable("pillarProtocolVersion", uint16(4), uint64(7), uint16(3), uint64(4))
	if err != nil {
		t.Fatal(err)
	}
	wantPatchC := storage.NewPatch()
	wantPatchC.Put(append([]byte{chain.PrefixAccountContractStorage}, kShared[:]...), rawWantC)
	if hashCrossMatured != wantPatchC.PatchHash() || hashCrossMatured.String() != wantHexC {
		t.Fatalf("CrossEpochMatured PatchHash = %s, want %s", hashCrossMatured, wantHexC)
	}

	// Verify BOTH GetPillarProtocolVersion and GetPillarProtocolVersionFromStoreWithParams reject
	// impossible stored protocol-version tuples and overlong / unpruned histories with vmerr.InternalError!
	type invalidPVCase struct {
		name     string
		maxV     uint16
		updE     uint64
		prevV    uint16
		prevE    uint64
		histVers []uint16
		histEps  []uint64
	}
	vers366 := make([]uint16, 366)
	eps366 := make([]uint64, 366)
	for i := range vers366 {
		vers366[i] = uint16(i + 1)
		eps366[i] = uint64(i + 1)
	}
	badCases := []invalidPVCase{
		{"zero-max-version", 0, 5, 0, 0, nil, nil},
		{"nonzero-prev-epoch-with-zero-prev-ver", 2, 5, 0, 3, nil, nil},
		{"prev-version-gt-max-version", 3, 6, 4, 5, nil, nil},
		{"prev-version-eq-max-version", 3, 6, 3, 5, nil, nil},
		{"prev-epoch-gt-updated-epoch", 4, 5, 3, 6, nil, nil},
		{"prev-epoch-eq-updated-epoch", 4, 5, 3, 5, nil, nil},
		{"history-with-zero-prev-version", 4, 6, 0, 0, []uint16{2}, []uint64{1}},
		{"five-checkpoints-on-alphanet-req2", 5, 7, 4, 6, []uint16{1, 2, 3}, []uint64{3, 4, 5}},
		{"368-checkpoints-exceeds-all-configs", 368, 368, 367, 367, vers366, eps366},
		{"unpruned-two-matured-checkpoints", 4, 7, 3, 4, []uint16{2}, []uint64{1}}, // both 1 < 5 and 4 < 5!
	}
	for _, bc := range badCases {
		badCtx := newPillarTestCtx(100, genesisTs+10*86400, params)
		rawPV, pErr := pillar.ABI().PackVariable("pillarProtocolVersion", bc.maxV, bc.updE, bc.prevV, bc.prevE)
		if pErr != nil {
			t.Fatalf("%s pack pv: %v", bc.name, pErr)
		}
		kpv := pillar.PillarProtocolVersionKey("BadStoredPV")
		_ = badCtx.SetStorage(kpv[:], rawPV)
		var rawHist []byte
		if bc.histVers != nil {
			rawHist, pErr = pillar.ABI().PackVariable("pillarProtocolVersionHistory", bc.histVers, bc.histEps)
			if pErr != nil {
				t.Fatalf("%s pack hist: %v", bc.name, pErr)
			}
			kh := pillar.PillarProtocolVersionHistoryKey("BadStoredPV")
			_ = badCtx.SetStorage(kh[:], rawHist)
		}
		if _, _, gErr := pillar.GetPillarProtocolVersion(badCtx, "BadStoredPV"); gErr == nil || !vmerr.IsInternalError(gErr) {
			t.Fatalf("%s GetPillarProtocolVersion = %v, want vmerr.InternalError", bc.name, gErr)
		}

		// Also verify GetPillarProtocolVersionFromStoreWithParams over a live MomentumStore!
		eng := storage.NewMemEngine()
		vs, _ := storage.NewVersionedStore(eng, storage.DefaultVersionedOptions())
		mpS, _ := chain.NewMomentumPool(chain.MomentumPoolConfig{NomStore: vs, Params: params})
		pS := storage.NewPatch()
		prefP := chain.AccountStorePrefix(types.PillarContract)
		pS.Put(append(append(append([]byte(nil), prefP[:]...), chain.PrefixAccountContractStorage), kpv[:]...), rawPV)
		if rawHist != nil {
			kh := pillar.PillarProtocolVersionHistoryKey("BadStoredPV")
			pS.Put(append(append(append([]byte(nil), prefP[:]...), chain.PrefixAccountContractStorage), kh[:]...), rawHist)
		}
		m1 := &nom.Momentum{Version: 1, ChainIdentifier: 1, Height: 1, TimestampUnix: genesisTs}
		m1.Hash = m1.ComputeHash()
		_, _ = mpS.AddMomentumTransactionDeferred(&chain.MomentumTransaction{
			Detailed: &nom.DetailedMomentum{Momentum: m1},
			Changes:  pS,
		})
		msB, relB := mpS.GetFrontierMomentumStore()
		_, _, sErr := pillar.GetPillarProtocolVersionFromStoreWithParams(msB, "BadStoredPV", params)
		relB()
		_ = mpS.Close()
		_ = eng.Close()
		if sErr == nil || !vmerr.IsInternalError(sErr) {
			t.Fatalf("%s GetPillarProtocolVersionFromStoreWithParams = %v, want vmerr.InternalError", bc.name, sErr)
		}
	}
}

type pq06FaultyCtx struct {
	*pillarTestCtx
	readErr error
}

func (c *pq06FaultyCtx) GetStorage(key []byte) ([]byte, error) {
	if c.readErr != nil {
		return nil, c.readErr
	}
	return c.pillarTestCtx.GetStorage(key)
}

// TestPQ06_InternalErrorClassification_AndNilInclusionStoreFailClosed verifies T2-03 & T2-04:
//  1. T2-04: TransferStakeAddress post-sunset when InclusionMomentumStore() == nil
//     fails closed with vmerr.IsInternalError(err) == true (chain.ErrNilStore).
//  2. T2-03: Storage read errors and corrupt stored record bytes across pillar,
//     spork, ptlc, swap, and bridge propagate as vmerr.IsInternalError(err) == true,
//     while missing records preserve deterministic vmerr.ErrDataNonExistent.
func TestPQ06_InternalErrorClassification_AndNilInclusionStoreFailClosed(t *testing.T) {
	t.Parallel()

	params := common.AlphanetParams()
	cfg := params.Config()
	ctx := newPillarTestCtx(100, 1_700_000_000, params)
	ctx.sporks[types.Hash(cfg.StateRootSporkID)] = true
	ctx.sporks[types.Hash(cfg.PQAccountsSporkID)] = true
	ctx.sporks[types.Hash(cfg.LegacyCryptoSunsetSporkID)] = true

	contract := pillar.NewContractForEra(params, true)
	regM, _ := contract.GetMethod(pillar.SelectorRegister)
	transferM, _ := contract.GetMethod(pillar.SelectorTransferStakeAddress)

	stakeAddr := types.Address{0x00, 0x31}
	prodAddr := types.Address{0x00, 0x32}
	targetAddr := types.Address{types.PQUserAddrByte, 0x33}
	_ = abi_common.SaveQsrDeposit(ctx, stakeAddr, common.FromUint64(500_000_00000000))
	regData, _ := pillar.ABI().PackMethod("Register", "NilStoreGuard", prodAddr, stakeAddr, uint8(0), uint8(50))
	if _, err := regM.ReceiveBlock(ctx, &nom.AccountBlock{
		Address: stakeAddr, ToAddress: types.PillarContract,
		TokenStandard: types.ZnnTokenStandard, Amount: cfg.PillarRegisterZnnAmount, Data: regData,
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// 1. T2-04: ctx has GetMomentumStore() == nil and Sunset active -> TransferStakeAddress MUST fail closed as InternalError!
	txData, _ := pillar.ABI().PackMethod("TransferStakeAddress", "NilStoreGuard", targetAddr)
	_, tErr := transferM.ReceiveBlock(ctx, &nom.AccountBlock{Address: stakeAddr, Data: txData})
	if tErr == nil || !vmerr.IsInternalError(tErr) || !errors.Is(tErr, chain.ErrNilStore) {
		t.Fatalf("post-sunset TransferStakeAddress with nil store = %v, want InternalError(ErrNilStore)", tErr)
	}

	// 2. T2-03: Missing records return deterministic ErrDataNonExistent (NOT InternalError).
	missingID := types.Hash{0xaa, 0xbb}
	if _, err := pillar.GetPillarInfo(ctx, "DoesNotExist"); !errors.Is(err, vmerr.ErrDataNonExistent) || vmerr.IsInternalError(err) {
		t.Fatalf("missing GetPillarInfo = %v, want non-internal ErrDataNonExistent", err)
	}
	if _, err := spork.GetSporkInfo(ctx, missingID); !errors.Is(err, vmerr.ErrDataNonExistent) || vmerr.IsInternalError(err) {
		t.Fatalf("missing GetSporkInfo = %v, want non-internal ErrDataNonExistent", err)
	}
	if _, err := ptlc.GetPtlcInfo(ctx, missingID); !errors.Is(err, vmerr.ErrDataNonExistent) || vmerr.IsInternalError(err) {
		t.Fatalf("missing GetPtlcInfo = %v, want non-internal ErrDataNonExistent", err)
	}
	if _, err := swap.GetSwapEntry(ctx, missingID); !errors.Is(err, vmerr.ErrDataNonExistent) || vmerr.IsInternalError(err) {
		t.Fatalf("missing GetSwapEntry = %v, want non-internal ErrDataNonExistent", err)
	}

	// 3. T2-03: Storage read errors propagate as vmerr.IsInternalError(err) == true across all 5 contracts + abi_common!
	simDiskErr := errors.New("simulated kv disk read failure")
	faultCtx := &pq06FaultyCtx{pillarTestCtx: ctx, readErr: simDiskErr}
	checkInternal := func(label string, err error) {
		t.Helper()
		if err == nil || !vmerr.IsInternalError(err) {
			t.Fatalf("%s err = %v, want vmerr.InternalError", label, err)
		}
	}
	_, err := abi_common.GetQsrDeposit(faultCtx, stakeAddr)
	checkInternal("abi_common.GetQsrDeposit(readErr)", err)
	_, err = pillar.GetPillarInfo(faultCtx, "NilStoreGuard")
	checkInternal("pillar.GetPillarInfo(readErr)", err)
	_, err = spork.GetSporkInfo(faultCtx, missingID)
	checkInternal("spork.GetSporkInfo(readErr)", err)
	_, err = ptlc.GetPtlcInfo(faultCtx, missingID)
	checkInternal("ptlc.GetPtlcInfo(readErr)", err)
	_, err = swap.GetSwapEntry(faultCtx, missingID)
	checkInternal("swap.GetSwapEntry(readErr)", err)
	_, err = bridge.GetBridgeInfo(faultCtx)
	checkInternal("bridge.GetBridgeInfo(readErr)", err)

	// 4. T2-03: BOTH truncated bytes AND present-empty ([]byte{}) stored records
	// propagate as vmerr.IsInternalError(err) == true across abi_common, bridge,
	// pillar, spork, ptlc, and swap (never silently substituting defaults or
	// returning non-internal errors)!
	for _, badPayload := range [][]byte{{0x01, 0x02}, {}} {
		corruptCtx := newPillarTestCtx(100, 1_700_000_000, params)

		// Shared abi_common 0x80..0x88 codecs:
		rdKey := abi_common.RewardDepositKey(stakeAddr)
		_ = corruptCtx.SetStorage(rdKey[:], badPayload)
		_, err = abi_common.GetRewardDeposit(corruptCtx, stakeAddr)
		checkInternal("abi_common.GetRewardDeposit", err)

		luKey := abi_common.LastUpdateKey()
		_ = corruptCtx.SetStorage(luKey[:], badPayload)
		_, err = abi_common.GetLastUpdate(corruptCtx)
		checkInternal("abi_common.GetLastUpdate", err)

		qdKey := abi_common.QsrDepositKey(stakeAddr)
		_ = corruptCtx.SetStorage(qdKey[:], badPayload)
		_, err = abi_common.GetQsrDeposit(corruptCtx, stakeAddr)
		checkInternal("abi_common.GetQsrDeposit", err)

		leKey := abi_common.LastEpochUpdateKey()
		_ = corruptCtx.SetStorage(leKey[:], badPayload)
		_, err = abi_common.GetLastEpochUpdate(corruptCtx)
		checkInternal("abi_common.GetLastEpochUpdate", err)

		rhKey := abi_common.RewardDepositHistoryKey(stakeAddr, 1)
		_ = corruptCtx.SetStorage(rhKey[:], badPayload)
		_, err = abi_common.GetRewardDepositHistory(corruptCtx, stakeAddr, 1)
		checkInternal("abi_common.GetRewardDepositHistory", err)

		pvKey := abi_common.PillarVoteKey(missingID, "P")
		_ = corruptCtx.SetStorage(pvKey[:], badPayload)
		_, err = abi_common.GetPillarVote(corruptCtx, missingID, "P")
		checkInternal("abi_common.GetPillarVote", err)

		vhKey := abi_common.VotableHashKey(missingID)
		_ = corruptCtx.SetStorage(vhKey[:], badPayload)
		_, err = abi_common.GetVotableHash(corruptCtx, missingID)
		checkInternal("abi_common.GetVotableHash", err)

		tcKey := abi_common.TimeChallengeKey("ChangeAdmin")
		_ = corruptCtx.SetStorage(tcKey[:], badPayload)
		_, err = abi_common.GetTimeChallengeInfo(corruptCtx, "ChangeAdmin")
		checkInternal("abi_common.GetTimeChallengeInfo", err)

		siKey := abi_common.SecurityInfoKey()
		_ = corruptCtx.SetStorage(siKey[:], badPayload)
		_, err = abi_common.GetSecurityInfo(corruptCtx)
		checkInternal("abi_common.GetSecurityInfo", err)

		// Contract-specific codecs (pillar, spork, ptlc, swap, bridge):
		pk := pillar.PillarInfoKey("CorruptP")
		_ = corruptCtx.SetStorage(pk[:], badPayload)
		_, err = pillar.GetPillarInfo(corruptCtx, "CorruptP")
		checkInternal("pillar.GetPillarInfo", err)

		var sk1 [1 + types.HashSize]byte
		sk1[0] = 0x01
		copy(sk1[1:], missingID[:])
		_ = corruptCtx.SetStorage(sk1[:], badPayload)
		_, err = spork.GetSporkInfo(corruptCtx, missingID)
		checkInternal("spork.GetSporkInfo", err)
		_, err = ptlc.GetPtlcInfo(corruptCtx, missingID)
		checkInternal("ptlc.GetPtlcInfo", err)

		swk := swap.SwapEntryKey(missingID)
		_ = corruptCtx.SetStorage(swk[:], badPayload)
		_, err = swap.GetSwapEntry(corruptCtx, missingID)
		checkInternal("swap.GetSwapEntry", err)

		bk := bridge.BridgeInfoKey()
		_ = corruptCtx.SetStorage(bk[:], badPayload)
		_, err = bridge.GetBridgeInfo(corruptCtx)
		checkInternal("bridge.GetBridgeInfo", err)

		okKey := bridge.OrchestratorInfoKey()
		_ = corruptCtx.SetStorage(okKey[:], badPayload)
		_, err = bridge.GetOrchestratorInfo(corruptCtx)
		checkInternal("bridge.GetOrchestratorInfo", err)

		nk := bridge.NetworkInfoKey(2, 1)
		_ = corruptCtx.SetStorage(nk[:], badPayload)
		_, err = bridge.GetNetworkInfo(corruptCtx, 2, 1)
		checkInternal("bridge.GetNetworkInfo", err)

		uk := bridge.UnwrapRequestKey(missingID, 0)
		_ = corruptCtx.SetStorage(uk[:], badPayload)
		_, err = bridge.GetUnwrapTokenRequest(corruptCtx, missingID, 0)
		checkInternal("bridge.GetUnwrapTokenRequest", err)

		fk := bridge.FeeTokenPairKey(types.ZnnTokenStandard)
		_ = corruptCtx.SetStorage(fk[:], badPayload)
		_, err = bridge.GetFeeTokenPair(corruptCtx, types.ZnnTokenStandard)
		checkInternal("bridge.GetFeeTokenPair", err)
	}
}
