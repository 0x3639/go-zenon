package supervisor

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/pow"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/abi_common"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/auth_registry"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/bridge"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/pillar"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/plasma"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/ptlc"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/sentinel"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/swap"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/token"
	"github.com/zenon-network/go-zenon/internal/vm/verifier"
	"github.com/zenon-network/go-zenon/internal/vm/vmerr"
)

func pq06SwapSecpSig(t *testing.T, privByte byte, msgPrefix string, sender types.Address) (pubB64, sigB64 string) {
	t.Helper()
	var priv, probe [32]byte
	priv[31], probe[0] = privByte, 0x55
	probeSig, err := crypto.SignRecoverable(probe[:], priv[:])
	if err != nil {
		t.Fatal(err)
	}
	pub65, err := crypto.RecoverPubkey(probe[:], probeSig[:])
	if err != nil {
		t.Fatal(err)
	}
	pubB64 = base64.StdEncoding.EncodeToString(pub65[:])
	body := msgPrefix + pubB64 + " " + sender.String()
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
		t.Fatal(err)
	}
	var wire [65]byte
	wire[0] = 31 + recSig[64]
	copy(wire[1:], recSig[:64])
	return pubB64, base64.StdEncoding.EncodeToString(wire[:])
}

func signMomentumPQ(t *testing.T, m *nom.Momentum, kp *crypto.PQKeyPair) {
	t.Helper()
	m.PublicKey = kp.PublicKeyWire()
	m.Hash = m.ComputeHash()
	sig, err := kp.SignBoundDeterministic(crypto.DomainMomentumV3, m.Hash[:])
	if err != nil {
		t.Fatalf("SignBoundDeterministic(MomentumV3): %v", err)
	}
	m.Signature = sig
}

// TestPQ06_SunsetInclusionSendRejects_DelayedReceiveRollbacks_AndPtlcReclaimCleanup
// covers Gates ZP-Q23, ZP-Q24, ZP-Q26, and R4-03:
//  1. User sends acknowledging MA < H_sunset included at H_inc >= H_sunset are
//     rejected in VM.ApplySend with ErrABLegacyCryptoDisabled across all sunset
//     Bridge, Swap, Pillar, and classical PTLC selectors (while PQ-admin Bridge.Halt("")
//     remains callable!).
//  2. Pre-sunset sends confirmed at H = H_sunset - 1 whose ContractReceives execute
//     at H_inc >= H_sunset roll back cleanly with ErrABLegacyCryptoDisabled, emit
//     Version=2 ContractReceive + Version=2 refund ContractSend, and advance [0x07]
//     mailbox cursors without stalling.
//  3. Pre-sunset CreateWithReclaimLock (classical pointType 0 / reclaimPointType 0)
//     rejects Unlock & ReclaimWithSignature post-sunset, while allowing TimeLocked
//     to call Ptlc.Reclaim(id) post-expiry to recover 100% of funds and delete BOTH
//     [0x01] ptlcInfo and [0x02] ptlcReclaimLock (zero stranded funds, zero key leaks).
func TestPQ06_SunsetInclusionSendRejects_DelayedReceiveRollbacks_AndPtlcReclaimCleanup(t *testing.T) {
	t.Parallel()

	var prodSeed, adminSeed, userSeed [32]byte
	prodSeed[0], adminSeed[0], userSeed[0] = 0x31, 0x32, 0x33
	pqProd, err := crypto.NewMLDSA44PQKeyPair(prodSeed[:])
	if err != nil {
		t.Fatal(err)
	}

	pqAdmin, err := crypto.NewMLDSA44PQKeyPair(adminSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	pqAdminAddr, _ := types.DerivePQAddressFromWire(pqAdmin.PublicKeyWire())

	pqUser, err := crypto.NewMLDSA44PQKeyPair(userSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	pqUserAddr, _ := types.DerivePQAddressFromWire(pqUser.PublicKeyWire())

	legacyLockKP := newKP(0x44)
	legacyReclaimKP := newKP(0x45)

	baseParams := pqTestParams(t, pqAdminAddr)
	params, err := baseParams.With(func(c *common.ProtocolParamsConfig) {
		c.InitialBridgeAdministrator = [20]byte(pqAdminAddr)
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := params.Config()
	h := newSupHarness(t, params)

	const (
		genesisTs = 1_700_000_000
		hSunset   = 6
	)
	beSuccess := []byte{0, 0, 0, 0, 0, 0, 0, 1}
	beRollback := []byte{0, 0, 0, 0, 0, 0, 0, 2}

	// Genesis H=1:
	// - Phase-0 sporks + StateRoot (#9) + PQAccounts (#10) active at H=2
	// - LegacyCryptoSunset (#14) active at H_sunset = 6
	h.commitGenesis(func(ms *chain.MomentumStore) {
		fundZnnAndFusionInGenesis(t, ms, pqAdminAddr, pqUserAddr)
		putActiveSporkInStore(t, ms, types.Hash(cfg.AcceleratorSporkID), "accel", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.HtlcSporkID), "htlc", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.BridgeAndLiquiditySporkID), "bridge", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.EpochRewardTermsSporkID), "ert", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.PtlcSporkID), "ptlc", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.EmbeddedRefundSporkID), "refund", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.StateRootSporkID), "stateroot", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.PQAccountsSporkID), "pqaccounts", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.LegacyCryptoSunsetSporkID), "sunset", hSunset)

		// Seed BridgeInfo with pqAdminAddr as BridgeAdministrator.
		biRaw, pErr := bridge.ABI().PackVariable("bridgeInfo", pqAdminAddr, "", "", false, false, uint64(0), uint64(10), uint64(0), "{}")
		if pErr != nil {
			t.Fatal(pErr)
		}
		biKey := bridge.BridgeInfoKey()
		if sErr := ms.GetAccountStore(types.BridgeContract).SetStorage(biKey[:], biRaw); sErr != nil {
			t.Fatal(sErr)
		}
	})

	sup := NewSupervisor(SupervisorConfig{
		Registry:   NewFullRegistry(params),
		Params:     params,
		ChainCache: h.chainCache,
	})
	mvm := NewMomentumVM(sup)

	buildAndCommit := func(ts uint64, blocks []*nom.AccountBlock) *nom.Momentum {
		t.Helper()
		parentMS, rel := h.mp.GetFrontierMomentumStore()
		defer rel()
		prevM, err := parentMS.FrontierHeader()
		if err != nil || prevM == nil {
			t.Fatalf("FrontierHeader: %v", err)
		}
		nextH := prevM.Height + 1
		incMask, err := parentMS.SporkMaskAtHeight(nextH, params)
		if err != nil {
			t.Fatal(err)
		}
		ordered := sortAccountBlocks(blocks)
		content := make(nom.MomentumContent, len(ordered))
		pF, pW := pow.ActivePrices(prevM.Version, prevM.NextFusionPrice, prevM.NextWorkPrice)
		vars := pow.DefaultPlasmaVariablesForSporkMask(params, incMask)
		var usedFused, usedWork uint64
		for i, b := range ordered {
			content[i] = b.Header()
			if !types.IsEmbeddedAddress(b.Address) {
				bMask, _ := parentMS.SporkMaskAtHeight(b.MomentumAcknowledged.Height, params)
				cb, cErr := pow.GetBasePlasmaForAccountBlock(b, bMask)
				if cErr != nil {
					t.Fatalf("GetBasePlasmaForAccountBlock: %v", cErr)
				}
				bf, bw := pow.ComputeBasePlasma(false, b.FusedPlasma, b.Difficulty, cb, pF, pW, true)
				usedFused += bf
				usedWork += bw
			}
		}
		cand := &nom.Momentum{
			Version:         3,
			ChainIdentifier: params.ChainIdentifier(),
			PreviousHash:    prevM.Hash,
			Height:          nextH,
			TimestampUnix:   ts,
			Content:         content,
			NextFusionPrice: pow.NextResourcePrice(pF, usedFused, vars.FusedPlasmaTarget, vars),
			NextWorkPrice:   pow.NextResourcePrice(pW, usedWork, vars.PowPlasmaTarget, vars),
		}
		dm := &nom.DetailedMomentum{Momentum: cand, AccountBlocks: ordered}
		tx, err := mvm.ApplyMomentum(parentMS, dm, ApplyMomentumOptions{
			NowUnix:          ts,
			StoreLoader:      h.mp.GetMomentumStoreAt,
			BuildChangesHash: true,
		})
		if err != nil {
			t.Fatalf("ApplyMomentum(BuildChangesHash, H=%d): %v", nextH, err)
		}
		signMomentumPQ(t, tx.Detailed.Momentum, pqProd)
		verifiedTx, err := mvm.ApplyMomentum(parentMS, tx.Detailed, ApplyMomentumOptions{
			NowUnix:     ts,
			StoreLoader: h.mp.GetMomentumStoreAt,
		})
		if err != nil {
			t.Fatalf("ApplyMomentum(Verify, H=%d): %v", nextH, err)
		}
		if err := h.mp.AddMomentumTransaction(verifiedTx); err != nil {
			t.Fatalf("AddMomentumTransaction(H=%d): %v", nextH, err)
		}
		return verifiedTx.Detailed.Momentum
	}

	makePQSend := func(
		ms *chain.MomentumStore,
		kp *crypto.PQKeyPair,
		addr types.Address,
		prevHash types.Hash,
		height uint64,
		ma types.HashHeight,
		to types.Address,
		zts types.ZenonTokenStandard,
		amt common.Uint256,
		data []byte,
	) *nom.AccountBlock {
		t.Helper()
		includePK := height == 1
		var pk []byte
		if includePK {
			pk = kp.PublicKeyWire()
		}
		probeSig := make([]byte, crypto.WireMLDSA44SigSize)
		probeSig[0] = kp.AlgID()
		probe := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			PreviousHash:         prevHash,
			Height:               height,
			MomentumAcknowledged: ma,
			Address:              addr,
			ToAddress:            to,
			Amount:               amt,
			TokenStandard:        zts,
			Data:                 data,
			PublicKey:            pk,
			Signature:            probeSig,
		}
		maMask, _ := ms.SporkMaskAtHeight(ma.Height, params)
		base, err := pow.GetBasePlasmaForAccountBlock(probe, maMask)
		if err != nil {
			t.Fatalf("GetBasePlasmaForAccountBlock: %v", err)
		}
		blk := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			PreviousHash:         prevHash,
			Height:               height,
			MomentumAcknowledged: ma,
			Address:              addr,
			ToAddress:            to,
			Amount:               amt,
			TokenStandard:        zts,
			Data:                 data,
			FusedPlasma:          base,
		}
		signV2Block(t, blk, kp, includePK)
		return blk
	}

	// H=2 (empty Momentum v3): activates Phase-0 + Sporks #9 & #10 for MA >= 2.
	m2 := buildAndCommit(genesisTs+10, nil)
	ma2 := m2.Identifier()

	// H=3 (pre-sunset): pqUser sends CreateWithReclaimLock (classical pointType 0 / reclaimPointType 0).
	const ptlcExp = genesisTs + 500
	ptlcAmount := common.FromUint64(5_00000000)
	createLockData, err := ptlc.ABI().PackMethod(
		"CreateWithReclaimLock",
		int64(ptlcExp),
		ptlc.PointTypeEd25519,
		[]byte(legacyLockKP.pub),
		types.ZeroAddress,
		ptlc.PointTypeEd25519,
		[]byte(legacyReclaimKP.pub),
	)
	if err != nil {
		t.Fatal(err)
	}
	var userSend1 *nom.AccountBlock
	{
		ms2, rel2 := h.mp.GetFrontierMomentumStore()
		vctx3 := verifier.NewStoreContext(ms2, h.mp, nil, params).WithInclusionHeight(3)
		rawSend1 := makePQSend(ms2, pqUser, pqUserAddr, types.ZeroHash, 1, ma2, types.PtlcContract, types.ZnnTokenStandard, ptlcAmount, createLockData)
		execSend1, sErr := sup.ApplyBlock(vctx3, rawSend1, ApplyOptions{ContractReceiveRules: true, InclusionHeight: 3})
		rel2()
		if sErr != nil {
			t.Fatalf("ApplyBlock(CreateWithReclaimLock pre-sunset): %v", sErr)
		}
		userSend1 = execSend1.Block
	}
	m3 := buildAndCommit(genesisTs+20, []*nom.AccountBlock{userSend1})
	ma3 := m3.Identifier()
	createdPtlcID := userSend1.Hash

	// H=4 (pre-sunset): PtlcContract executes CreateWithReclaimLock -> writes [0x01] and [0x02].
	{
		ms3, rel3 := h.mp.GetFrontierMomentumStore()
		vctx4 := verifier.NewStoreContext(ms3, h.mp, nil, params).WithInclusionHeight(4)
		recvTx1, rb1, rErr := sup.GenerateContractReceive(vctx4, types.PtlcContract, userSend1.Hash, ma3, h.mp.GetMomentumStoreAt)
		rel3()
		if rErr != nil || rb1 != nil {
			t.Fatalf("GenerateContractReceive(CreateWithReclaimLock): err=%v rb=%v", rErr, rb1)
		}
		_ = buildAndCommit(genesisTs+25, []*nom.AccountBlock{recvTx1.Block})
	}

	// Verify both [0x01] ptlcInfo and [0x02] ptlcReclaimLock exist at H=4.
	{
		ms4Check, rel4Check := h.mp.GetFrontierMomentumStore()
		var k1, k2 [1 + types.HashSize]byte
		k1[0], k2[0] = 0x01, 0x02
		copy(k1[1:], createdPtlcID[:])
		copy(k2[1:], createdPtlcID[:])
		if _, ok, _ := ms4Check.GetAccountStore(types.PtlcContract).GetStorage(k1[:]); !ok {
			rel4Check()
			t.Fatal("missing [0x01] ptlcInfo after pre-sunset CreateWithReclaimLock")
		}
		if _, ok, _ := ms4Check.GetAccountStore(types.PtlcContract).GetStorage(k2[:]); !ok {
			rel4Check()
			t.Fatal("missing [0x02] ptlcReclaimLock after pre-sunset CreateWithReclaimLock")
		}
		rel4Check()
	}

	// H=5 (= H_sunset - 1, LAST pre-sunset momentum!):
	// Confirm 5 user sends WITHOUT including their ContractReceives yet, so their
	// ContractReceives execute at H_inc >= 6 (= H_sunset) while targetMA < H_sunset!
	//   - userSend2: Ptlc.Create (classical PointTypeEd25519, locking 2 ZNN)
	//   - userSend3: Swap.RetrieveAssets
	//   - userSend4: Ptlc.ReclaimWithSignature on createdPtlcID
	//   - userSend5: Bridge.WrapToken (locking 1 ZNN)
	//   - userSend6: Pillar.RegisterLegacy (locking 15,000 ZNN)
	delayedPtlcAmt := common.FromUint64(2_00000000)
	delayedBridgeAmt := common.FromUint64(1_00000000)
	delayedPillarAmt := cfg.PillarRegisterZnnAmount
	delayedCreateData, _ := ptlc.ABI().PackMethod("Create", int64(genesisTs+900), ptlc.PointTypeEd25519, []byte(legacyLockKP.pub), types.ZeroAddress)
	swapPubB64, swapSigB64 := pq06SwapSecpSig(t, 0x07, "ZNN swap retrieve assets ", pqUserAddr)
	swapData, _ := swap.ABI().PackMethod("RetrieveAssets", swapPubB64, swapSigB64)
	reclaimSigData, _ := ptlc.ABI().PackMethod("ReclaimWithSignature", createdPtlcID, make([]byte, 64))
	wrapData, _ := bridge.ABI().PackMethod("WrapToken", uint32(1), uint32(1), "0x1111111111111111111111111111111111111111")
	legPubB64, legSigB64 := pq06SwapSecpSig(t, 0x08, "ZNN swap retrieve legacy pillar ", pqUserAddr)
	regLegacyData, _ := pillar.ABI().PackMethod("RegisterLegacy", "LegSun", pqUserAddr, pqUserAddr, uint8(0), uint8(0), legPubB64, legSigB64)

	var userSend2, userSend3, userSend4, userSend5, userSend6 *nom.AccountBlock
	{
		ms4, rel4 := h.mp.GetFrontierMomentumStore()
		ma4, _ := ms4.Identifier()
		raw2 := makePQSend(ms4, pqUser, pqUserAddr, userSend1.Hash, 2, ma4, types.PtlcContract, types.ZnnTokenStandard, delayedPtlcAmt, delayedCreateData)
		raw3 := makePQSend(ms4, pqUser, pqUserAddr, raw2.Hash, 3, ma4, types.SwapContract, types.ZnnTokenStandard, common.ZeroUint256(), swapData)
		raw4 := makePQSend(ms4, pqUser, pqUserAddr, raw3.Hash, 4, ma4, types.PtlcContract, types.ZnnTokenStandard, common.ZeroUint256(), reclaimSigData)
		raw5 := makePQSend(ms4, pqUser, pqUserAddr, raw4.Hash, 5, ma4, types.BridgeContract, types.ZnnTokenStandard, delayedBridgeAmt, wrapData)
		raw6 := makePQSend(ms4, pqUser, pqUserAddr, raw5.Hash, 6, ma4, types.PillarContract, types.ZnnTokenStandard, delayedPillarAmt, regLegacyData)
		rel4()

		// Execute through MomentumVM BuildChangesHash in buildAndCommit(H=5)!
		m5Pre := buildAndCommit(genesisTs+30, []*nom.AccountBlock{raw2, raw3, raw4, raw5, raw6})
		ms5Check, rel5Check := h.mp.GetFrontierMomentumStore()
		b2, _ := ms5Check.GetAccountStore(pqUserAddr).ByHeight(2)
		b3, _ := ms5Check.GetAccountStore(pqUserAddr).ByHeight(3)
		b4, _ := ms5Check.GetAccountStore(pqUserAddr).ByHeight(4)
		b5, _ := ms5Check.GetAccountStore(pqUserAddr).ByHeight(5)
		b6, _ := ms5Check.GetAccountStore(pqUserAddr).ByHeight(6)
		rel5Check()
		userSend2, userSend3, userSend4, userSend5, userSend6 = b2, b3, b4, b5, b6
		_ = m5Pre
	}

	ms5, rel5 := h.mp.GetFrontierMomentumStore()
	ma5, _ := ms5.Identifier() // ma5.Height == 5 < hSunset (6)!

	// -------------------------------------------------------------------------
	// PART 1: Inclusion-time send rejection at H_inc = 6 = H_sunset EVEN WHEN
	//         the send acknowledges pre-sunset MA = ma5 (Height 5 < 6)!
	// -------------------------------------------------------------------------
	type sunsetSendCase struct {
		name string
		to   types.Address
		amt  common.Uint256
		data []byte
	}
	b64Sig65 := base64.StdEncoding.EncodeToString(make([]byte, 65))
	updWrapData, _ := bridge.ABI().PackMethod("UpdateWrapRequest", types.Hash{0x01}, b64Sig65)
	unwrapData, pErr := bridge.ABI().PackMethod("UnwrapToken", uint32(2), uint32(1), types.Hash{0x02}, uint32(0), pqUserAddr, "0x1111111111111111111111111111111111111111", common.FromUint64(100), b64Sig65)
	if pErr != nil {
		t.Fatal(pErr)
	}
	redeemData, _ := bridge.ABI().PackMethod("Redeem", types.Hash{0x02}, uint32(0))
	rawPub65, _ := base64.StdEncoding.DecodeString(swapPubB64)
	compPub33, cErr := crypto.CompressPubkey(rawPub65)
	if cErr != nil {
		t.Fatal(cErr)
	}
	compPubB64 := base64.StdEncoding.EncodeToString(compPub33[:])
	changeTssData, _ := bridge.ABI().PackMethod("ChangeTssECDSAPubKey", compPubB64, b64Sig65, b64Sig65)
	haltNonAdminData, _ := bridge.ABI().PackMethod("Halt", b64Sig65)
	unlockData, _ := ptlc.ABI().PackMethod("Unlock", createdPtlcID, make([]byte, 64))
	proxyUnlockData, pErr := ptlc.ABI().PackMethod("ProxyUnlock", createdPtlcID, pqUserAddr, make([]byte, 64))
	if pErr != nil {
		t.Fatal(pErr)
	}

	rejectedSends := []sunsetSendCase{
		{"Bridge.WrapToken", types.BridgeContract, common.FromUint64(1_00000000), wrapData},
		{"Bridge.UpdateWrapRequest", types.BridgeContract, common.ZeroUint256(), updWrapData},
		{"Bridge.UnwrapToken", types.BridgeContract, common.ZeroUint256(), unwrapData},
		{"Bridge.Redeem", types.BridgeContract, common.ZeroUint256(), redeemData},
		{"Bridge.ChangeTssECDSAPubKey", types.BridgeContract, common.ZeroUint256(), changeTssData},
		{"Bridge.Halt(non-admin TSS)", types.BridgeContract, common.ZeroUint256(), haltNonAdminData},
		{"Swap.RetrieveAssets", types.SwapContract, common.ZeroUint256(), swapData},
		{"Pillar.RegisterLegacy", types.PillarContract, cfg.PillarRegisterZnnAmount, regLegacyData},
		{"Ptlc.Create(Ed25519)", types.PtlcContract, common.FromUint64(1_00000000), delayedCreateData},
		{"Ptlc.CreateWithReclaimLock(Ed25519)", types.PtlcContract, common.FromUint64(1_00000000), createLockData},
		{"Ptlc.Unlock", types.PtlcContract, common.ZeroUint256(), unlockData},
		{"Ptlc.ProxyUnlock", types.PtlcContract, common.ZeroUint256(), proxyUnlockData},
		{"Ptlc.ReclaimWithSignature", types.PtlcContract, common.ZeroUint256(), reclaimSigData},
	}

	vctx6Reject := verifier.NewStoreContext(ms5, h.mp, nil, params).WithInclusionHeight(hSunset)
	for _, tc := range rejectedSends {
		badSend := makePQSend(ms5, pqUser, pqUserAddr, userSend6.Hash, 7, ma5, tc.to, types.ZnnTokenStandard, tc.amt, tc.data)
		// Run with External: false first so ApplySend runs directly without pre-ChangesHash check!
		if _, applyErr := sup.ApplyBlock(vctx6Reject, badSend, ApplyOptions{ContractReceiveRules: true, InclusionHeight: hSunset}); !errors.Is(applyErr, vmerr.ErrABLegacyCryptoDisabled) {
			rel5()
			t.Fatalf("%s with MA=5 included at H_inc=6 err = %v, want ErrABLegacyCryptoDisabled", tc.name, applyErr)
		}
	}

	balBeforeH6, err := ms5.GetAccountStore(pqUserAddr).GetBalance(types.ZnnTokenStandard)
	if err != nil {
		rel5()
		t.Fatal(err)
	}

	// -------------------------------------------------------------------------
	// PART 2: At H_inc = 6 (= H_sunset):
	//   - PQ-admin Bridge.Halt("") send SUCCEEDS even with MA = ma5 (< H_sunset)!
	//   - SwapContract delayed receive for userSend3 (targetMA = ma5 < H_sunset)
	//     rolls back cleanly with ErrABLegacyCryptoDisabled!
	//   - PtlcContract delayed receive #1 (userSend2: Create 2 ZNN, targetMA = ma5 < H_sunset)
	//     rolls back cleanly with ErrABLegacyCryptoDisabled and emits a Version=2
	//     2-ZNN refund ContractSend!
	// -------------------------------------------------------------------------
	haltAdminData, _ := bridge.ABI().PackMethod("Halt", "")
	rawAdminHalt := makePQSend(ms5, pqAdmin, pqAdminAddr, types.ZeroHash, 1, ma5, types.BridgeContract, types.ZnnTokenStandard, common.ZeroUint256(), haltAdminData)
	execAdminHalt, err := sup.ApplyBlock(vctx6Reject, rawAdminHalt, ApplyOptions{ContractReceiveRules: true, InclusionHeight: hSunset})
	if err != nil {
		rel5()
		t.Fatalf("ApplyBlock(PQ-admin Bridge.Halt at H_sunset): %v", err)
	}

	swapRecvTx, rbSwap, err := sup.GenerateContractReceive(vctx6Reject, types.SwapContract, userSend3.Hash, ma5, h.mp.GetMomentumStoreAt)
	if err != nil || !errors.Is(rbSwap, vmerr.ErrABLegacyCryptoDisabled) {
		rel5()
		t.Fatalf("Swap delayed receive = (err=%v, rb=%v), want rb=ErrABLegacyCryptoDisabled", err, rbSwap)
	}
	if swapRecvTx.Block.Version != 2 || !bytes.Equal(swapRecvTx.Block.Data, beRollback) {
		rel5()
		t.Fatalf("Swap delayed receive block = (ver=%d, data=%x), want (2, %x)", swapRecvTx.Block.Version, swapRecvTx.Block.Data, beRollback)
	}

	bridgeDelayedWrapTx, rbBridgeWrap, err := sup.GenerateContractReceive(vctx6Reject, types.BridgeContract, userSend5.Hash, ma5, h.mp.GetMomentumStoreAt)
	if err != nil || !errors.Is(rbBridgeWrap, vmerr.ErrABLegacyCryptoDisabled) || len(bridgeDelayedWrapTx.Block.DescendantBlocks) != 1 {
		rel5()
		t.Fatalf("Bridge.WrapToken delayed receive = (err=%v, rb=%v, desc=%d)", err, rbBridgeWrap, len(bridgeDelayedWrapTx.Block.DescendantBlocks))
	}
	bridgeRefundDesc := bridgeDelayedWrapTx.Block.DescendantBlocks[0]
	if bridgeDelayedWrapTx.Block.Version != 2 || !bytes.Equal(bridgeDelayedWrapTx.Block.Data, beRollback) ||
		bridgeRefundDesc.Version != 2 || bridgeRefundDesc.ToAddress != pqUserAddr || bridgeRefundDesc.Amount != delayedBridgeAmt {
		rel5()
		t.Fatalf("Bridge.WrapToken delayed refund = %+v", bridgeRefundDesc)
	}
	bridgeRefundHash := bridgeRefundDesc.Hash

	pillarDelayedLegTx, rbPillarLeg, err := sup.GenerateContractReceive(vctx6Reject, types.PillarContract, userSend6.Hash, ma5, h.mp.GetMomentumStoreAt)
	if err != nil || !errors.Is(rbPillarLeg, vmerr.ErrABLegacyCryptoDisabled) || len(pillarDelayedLegTx.Block.DescendantBlocks) != 1 {
		rel5()
		t.Fatalf("Pillar.RegisterLegacy delayed receive = (err=%v, rb=%v, desc=%d)", err, rbPillarLeg, len(pillarDelayedLegTx.Block.DescendantBlocks))
	}
	pillarRefundDesc := pillarDelayedLegTx.Block.DescendantBlocks[0]
	if pillarDelayedLegTx.Block.Version != 2 || !bytes.Equal(pillarDelayedLegTx.Block.Data, beRollback) ||
		pillarRefundDesc.Version != 2 || pillarRefundDesc.ToAddress != pqUserAddr || pillarRefundDesc.Amount != delayedPillarAmt {
		rel5()
		t.Fatalf("Pillar.RegisterLegacy delayed refund = %+v", pillarRefundDesc)
	}
	pillarRefundHash := pillarRefundDesc.Hash

	ptlcRecvTx1, rbPtlc1, err := sup.GenerateContractReceive(vctx6Reject, types.PtlcContract, userSend2.Hash, ma5, h.mp.GetMomentumStoreAt)
	rel5()
	if err != nil || !errors.Is(rbPtlc1, vmerr.ErrABLegacyCryptoDisabled) || len(ptlcRecvTx1.Block.DescendantBlocks) != 1 {
		t.Fatalf("Ptlc.Create delayed receive = (err=%v, rb=%v, desc=%d)", err, rbPtlc1, len(ptlcRecvTx1.Block.DescendantBlocks))
	}
	refundDesc := ptlcRecvTx1.Block.DescendantBlocks[0]
	if ptlcRecvTx1.Block.Version != 2 || !bytes.Equal(ptlcRecvTx1.Block.Data, beRollback) ||
		refundDesc.Version != 2 || refundDesc.ToAddress != pqUserAddr || refundDesc.Amount != delayedPtlcAmt {
		t.Fatalf("Ptlc.Create delayed refund = %+v", refundDesc)
	}
	refundSendHash := refundDesc.Hash

	m6 := buildAndCommit(ptlcExp+10, []*nom.AccountBlock{
		execAdminHalt.Block,
		swapRecvTx.Block,
		bridgeDelayedWrapTx.Block,
		pillarDelayedLegTx.Block,
		ptlcRecvTx1.Block,
	})
	ma6 := m6.Identifier()

	// H=7 (> H_sunset, post-expiry):
	//   - BridgeContract receives PQ-admin Bridge.Halt("") -> SUCCEEDS (rbBridge == nil, Data == beSuccess)!
	//   - PtlcContract delayed receive #2 (userSend4: ReclaimWithSignature, targetMA = ma5 < H_sunset!)
	//     rolls back cleanly with ErrABLegacyCryptoDisabled AND advances [0x07] cursor!
	//   - pqUser receives 2-ZNN refund (refundSendHash) AND submits Ptlc.Reclaim(createdPtlcID)!
	var reclaimSend, userRecvRefund *nom.AccountBlock
	var recvBase uint64
	{
		ms6, rel6 := h.mp.GetFrontierMomentumStore()
		vctx7 := verifier.NewStoreContext(ms6, h.mp, nil, params).WithInclusionHeight(7)

		bridgeRecvTx, rbBridge, bErr := sup.GenerateContractReceive(vctx7, types.BridgeContract, execAdminHalt.Block.Hash, ma6, h.mp.GetMomentumStoreAt)
		if bErr != nil || rbBridge != nil || bridgeRecvTx.Block.Version != 2 || !bytes.Equal(bridgeRecvTx.Block.Data, beSuccess) {
			rel6()
			t.Fatalf("PQ-admin Bridge.Halt receive = (err=%v, rb=%v, ver=%d, data=%x)", bErr, rbBridge, bridgeRecvTx.Block.Version, bridgeRecvTx.Block.Data)
		}

		// Notice targetMA = ma5 (< H_sunset)! Even with pre-sunset targetMA, H_inc = 7 enforces sunset!
		ptlcRecvTx2, rbPtlc2, pErr2 := sup.GenerateContractReceive(vctx7, types.PtlcContract, userSend4.Hash, ma5, h.mp.GetMomentumStoreAt)
		if pErr2 != nil || !errors.Is(rbPtlc2, vmerr.ErrABLegacyCryptoDisabled) || !bytes.Equal(ptlcRecvTx2.Block.Data, beRollback) {
			rel6()
			t.Fatalf("Ptlc.ReclaimWithSignature delayed receive = (err=%v, rb=%v, data=%x)", pErr2, rbPtlc2, ptlcRecvTx2.Block.Data)
		}

		reclaimData, _ := ptlc.ABI().PackMethod("Reclaim", createdPtlcID)
		rawReclaim := makePQSend(ms6, pqUser, pqUserAddr, userSend6.Hash, 7, ma6, types.PtlcContract, types.ZnnTokenStandard, common.ZeroUint256(), reclaimData)

		mkUserRecv := func(prev types.Hash, h uint64, from types.Hash) *nom.AccountBlock {
			rb := &nom.AccountBlock{
				Version:              2,
				ChainIdentifier:      params.ChainIdentifier(),
				BlockType:            nom.BlockTypeUserReceive,
				PreviousHash:         prev,
				Height:               h,
				MomentumAcknowledged: ma6,
				Address:              pqUserAddr,
				FromBlockHash:        from,
			}
			pr := rb.Copy()
			pr.Signature = make([]byte, crypto.WireMLDSA44SigSize)
			pr.Signature[0] = pqUser.AlgID()
			ma6Mask, _ := ms6.SporkMaskAtHeight(ma6.Height, params)
			var bErr error
			recvBase, bErr = pow.GetBasePlasmaForAccountBlock(pr, ma6Mask)
			if bErr != nil {
				rel6()
				t.Fatal(bErr)
			}
			rb.FusedPlasma = recvBase
			signV2Block(t, rb, pqUser, false)
			return rb
		}
		rawRecvRefund1 := mkUserRecv(rawReclaim.Hash, 8, refundSendHash)
		rawRecvRefund2 := mkUserRecv(rawRecvRefund1.Hash, 9, bridgeRefundHash)
		rawRecvRefund3 := mkUserRecv(rawRecvRefund2.Hash, 10, pillarRefundHash)
		rel6()

		// Notice BridgeContract ALSO advances cleanly past userSend5's rollback to receive PQ-admin Bridge.Halt("")!
		m7 := buildAndCommit(ptlcExp+20, []*nom.AccountBlock{
			bridgeRecvTx.Block,
			ptlcRecvTx2.Block,
			rawReclaim,
			rawRecvRefund1,
			rawRecvRefund2,
			rawRecvRefund3,
		})
		_ = m7
		ms7Check, rel7Check := h.mp.GetFrontierMomentumStore()
		reclaimSend, _ = ms7Check.GetAccountStore(pqUserAddr).ByHeight(7)
		userRecvRefund, _ = ms7Check.GetAccountStore(pqUserAddr).ByHeight(10)
		rel7Check()
	}

	// -------------------------------------------------------------------------
	// PART 3: At H=8 (> H_sunset, post-expiry):
	//   - PtlcContract executes Ptlc.Reclaim(createdPtlcID): SUCCEEDS despite
	//     classical [0x02] PtlcReclaimLock, emits Version=2 5-ZNN refund ContractSend,
	//     and deletes BOTH [0x01] ptlcInfo and [0x02] ptlcReclaimLock!
	// -------------------------------------------------------------------------
	var ptlcReclaimRecv *nom.AccountBlock
	{
		ms7, rel7 := h.mp.GetFrontierMomentumStore()
		ma7, _ := ms7.Identifier()
		vctx8 := verifier.NewStoreContext(ms7, h.mp, nil, params).WithInclusionHeight(8)
		reclaimRecvTx, rbRec, prErr := sup.GenerateContractReceive(vctx8, types.PtlcContract, reclaimSend.Hash, ma7, h.mp.GetMomentumStoreAt)
		rel7()
		if prErr != nil || rbRec != nil || !bytes.Equal(reclaimRecvTx.Block.Data, beSuccess) {
			t.Fatalf("GenerateContractReceive(Ptlc.Reclaim post-sunset): err=%v rb=%v data=%x", prErr, rbRec, reclaimRecvTx.Block.Data)
		}
		if len(reclaimRecvTx.Block.DescendantBlocks) != 1 || reclaimRecvTx.Block.DescendantBlocks[0].Amount != ptlcAmount {
			t.Fatalf("Ptlc.Reclaim post-sunset descendants = %+v, want %s refund", reclaimRecvTx.Block.DescendantBlocks, ptlcAmount)
		}
		ptlcReclaimRecv = reclaimRecvTx.Block
	}
	m8 := buildAndCommit(ptlcExp+30, []*nom.AccountBlock{ptlcReclaimRecv})
	ma8 := m8.Identifier()

	// H=9: pqUser receives the 5-ZNN PTLC reclaim refund -> verify 100% balance recovery + zero [0x01]/[0x02] keys!
	rawRecvPtlc := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserReceive,
		PreviousHash:         userRecvRefund.Hash,
		Height:               11,
		MomentumAcknowledged: ma8,
		Address:              pqUserAddr,
		FromBlockHash:        ptlcReclaimRecv.DescendantBlocks[0].Hash,
		FusedPlasma:          recvBase,
	}
	signV2Block(t, rawRecvPtlc, pqUser, false)
	_ = buildAndCommit(ptlcExp+40, []*nom.AccountBlock{rawRecvPtlc})

	ms9, rel9 := h.mp.GetFrontierMomentumStore()
	defer rel9()
	var k1, k2 [1 + types.HashSize]byte
	k1[0], k2[0] = 0x01, 0x02
	copy(k1[1:], createdPtlcID[:])
	copy(k2[1:], createdPtlcID[:])
	if _, ok, _ := ms9.GetAccountStore(types.PtlcContract).GetStorage(k1[:]); ok {
		t.Fatal("[0x01] ptlcInfo must be deleted after post-sunset Ptlc.Reclaim")
	}
	if _, ok, _ := ms9.GetAccountStore(types.PtlcContract).GetStorage(k2[:]); ok {
		t.Fatal("[0x02] ptlcReclaimLock must be deleted after post-sunset Ptlc.Reclaim (no smt-v1 key leak!)")
	}
	balAfterH9, err := ms9.GetAccountStore(pqUserAddr).GetBalance(types.ZnnTokenStandard)
	if err != nil {
		t.Fatal(err)
	}
	wantBal, _ := balBeforeH6.Add(delayedPtlcAmt)
	wantBal, _ = wantBal.Add(delayedBridgeAmt)
	wantBal, _ = wantBal.Add(delayedPillarAmt)
	wantBal, _ = wantBal.Add(ptlcAmount)
	if balAfterH9 != wantBal {
		t.Fatalf("pqUser final ZNN balance = %s, want %s (100%% refunded + reclaimed)", balAfterH9, wantBal)
	}
}

// TestPQ06_SunsetBridgeHaltCorruptStorageAndReceiveCorruptRecord_FailClosedInternalError
// verifies T2-03:
//  1. Corrupt bridgeInfo bytes in BridgeContract storage during a post-sunset
//     Bridge.Halt("") ApplyBlock check return vmerr.IsInternalError(err) == true
//     rather than silently substituting DefaultBridgeInfo.
//  2. Corrupt contract state bytes encountered during embedded ContractReceive
//     execution return fatalErr (vmerr.IsInternalError(fatalErr) == true,
//     rbErr == nil, tx == nil) rather than emitting a deterministic rollback
//     ContractReceive block (Data = be_u64(2)).
func TestPQ06_SunsetBridgeHaltCorruptStorageAndReceiveCorruptRecord_FailClosedInternalError(t *testing.T) {
	t.Parallel()

	var prodSeed, adminSeed, userSeed [32]byte
	prodSeed[0], adminSeed[0], userSeed[0] = 0x51, 0x52, 0x53
	pqProd, err := crypto.NewMLDSA44PQKeyPair(prodSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	pqAdmin, err := crypto.NewMLDSA44PQKeyPair(adminSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	pqAdminAddr, _ := types.DerivePQAddressFromWire(pqAdmin.PublicKeyWire())
	pqUser, err := crypto.NewMLDSA44PQKeyPair(userSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	pqUserAddr, _ := types.DerivePQAddressFromWire(pqUser.PublicKeyWire())

	// Note: configure DefaultBridgeInfo's InitialBridgeAdministrator to pqAdminAddr!
	// If VM.checkInclusionSunsetSendRules fell back to DefaultBridgeInfo on corrupt
	// bridgeInfo bytes, pqAdmin's Bridge.Halt("") would SUCCEED instead of failing closed!
	baseParams := pqTestParams(t, pqAdminAddr)
	params, err := baseParams.With(func(c *common.ProtocolParamsConfig) {
		c.InitialBridgeAdministrator = [20]byte(pqAdminAddr)
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := params.Config()
	h := newSupHarness(t, params)

	const genesisTs = 1_700_000_000
	corruptPtlcID := types.Hash{0xca, 0xfe, 0xba, 0xbe}

	h.commitGenesis(func(ms *chain.MomentumStore) {
		fundZnnAndFusionInGenesis(t, ms, pqAdminAddr, pqUserAddr)
		putActiveSporkInStore(t, ms, types.Hash(cfg.BridgeAndLiquiditySporkID), "bridge", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.PtlcSporkID), "ptlc", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.EmbeddedRefundSporkID), "refund", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.StateRootSporkID), "stateroot", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.PQAccountsSporkID), "pqaccounts", 2)
		putActiveSporkInStore(t, ms, types.Hash(cfg.LegacyCryptoSunsetSporkID), "sunset", 2)

		// 1. Seed CORRUPT bridgeInfo bytes (truncated 3 bytes).
		biKey := bridge.BridgeInfoKey()
		if sErr := ms.GetAccountStore(types.BridgeContract).SetStorage(biKey[:], []byte{0xff, 0x01, 0x02}); sErr != nil {
			t.Fatal(sErr)
		}
		// 2. Seed CORRUPT [0x01] ptlcInfo bytes for corruptPtlcID.
		var pk1 [1 + types.HashSize]byte
		pk1[0] = 0x01
		copy(pk1[1:], corruptPtlcID[:])
		if sErr := ms.GetAccountStore(types.PtlcContract).SetStorage(pk1[:], []byte{0xde, 0xad}); sErr != nil {
			t.Fatal(sErr)
		}
	})

	sup := NewSupervisor(SupervisorConfig{
		Registry:   NewFullRegistry(params),
		Params:     params,
		ChainCache: h.chainCache,
	})
	mvm := NewMomentumVM(sup)

	// Commit H=2 so Sporks #9, #10, #14 are active at H >= 2.
	ms1, rel1 := h.mp.GetFrontierMomentumStore()
	prev1, _ := ms1.FrontierHeader()
	incMask2, _ := ms1.SporkMaskAtHeight(2, params)
	pF, pW := pow.ActivePrices(prev1.Version, prev1.NextFusionPrice, prev1.NextWorkPrice)
	vars2 := pow.DefaultPlasmaVariablesForSporkMask(params, incMask2)
	cand2 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    prev1.Hash,
		Height:          2,
		TimestampUnix:   genesisTs + 10,
		NextFusionPrice: pow.NextResourcePrice(pF, 0, vars2.FusedPlasmaTarget, vars2),
		NextWorkPrice:   pow.NextResourcePrice(pW, 0, vars2.PowPlasmaTarget, vars2),
	}
	tx2, err := mvm.ApplyMomentum(ms1, &nom.DetailedMomentum{Momentum: cand2}, ApplyMomentumOptions{
		NowUnix:          genesisTs + 10,
		StoreLoader:      h.mp.GetMomentumStoreAt,
		BuildChangesHash: true,
	})
	rel1()
	if err != nil {
		t.Fatal(err)
	}
	signMomentumPQ(t, tx2.Detailed.Momentum, pqProd)
	ms1v, rel1v := h.mp.GetFrontierMomentumStore()
	vTx2, err := mvm.ApplyMomentum(ms1v, tx2.Detailed, ApplyMomentumOptions{
		NowUnix:     genesisTs + 10,
		StoreLoader: h.mp.GetMomentumStoreAt,
	})
	rel1v()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.mp.AddMomentumTransaction(vTx2); err != nil {
		t.Fatal(err)
	}
	ma2 := vTx2.Detailed.Momentum.Identifier()

	// Part 1: Post-sunset Bridge.Halt("") by pqAdmin with corrupt bridgeInfo storage MUST fail closed as InternalError!
	ms2, rel2 := h.mp.GetFrontierMomentumStore()
	vctx3 := verifier.NewStoreContext(ms2, h.mp, nil, params).WithInclusionHeight(3)
	haltData, _ := bridge.ABI().PackMethod("Halt", "")
	haltProbe := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		Height:               1,
		MomentumAcknowledged: ma2,
		Address:              pqAdminAddr,
		ToAddress:            types.BridgeContract,
		TokenStandard:        types.ZnnTokenStandard,
		Data:                 haltData,
		PublicKey:            pqAdmin.PublicKeyWire(),
		Signature:            append([]byte{pqAdmin.AlgID()}, make([]byte, crypto.WireMLDSA44SigSize-1)...),
	}
	ma2Mask, _ := ms2.SporkMaskAtHeight(ma2.Height, params)
	haltBase, err := pow.GetBasePlasmaForAccountBlock(haltProbe, ma2Mask)
	if err != nil {
		rel2()
		t.Fatal(err)
	}
	haltBlk := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		Height:               1,
		MomentumAcknowledged: ma2,
		Address:              pqAdminAddr,
		ToAddress:            types.BridgeContract,
		TokenStandard:        types.ZnnTokenStandard,
		Data:                 haltData,
		FusedPlasma:          haltBase,
	}
	signV2Block(t, haltBlk, pqAdmin, true)
	_, haltErr := sup.ApplyBlock(vctx3, haltBlk, ApplyOptions{ContractReceiveRules: true, InclusionHeight: 3})
	if haltErr == nil || !vmerr.IsInternalError(haltErr) {
		rel2()
		t.Fatalf("ApplyBlock(Bridge.Halt with corrupt bridgeInfo) = %v, want vmerr.InternalError", haltErr)
	}

	// Part 2: Confirm a valid Ptlc.Reclaim(corruptPtlcID) send at H=3, then verify
	// GenerateContractReceive at H=4 returns fatalErr (vmerr.IsInternalError) with tx == nil!
	reclaimData, _ := ptlc.ABI().PackMethod("Reclaim", corruptPtlcID)
	recProbe := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		Height:               1,
		MomentumAcknowledged: ma2,
		Address:              pqUserAddr,
		ToAddress:            types.PtlcContract,
		TokenStandard:        types.ZnnTokenStandard,
		Data:                 reclaimData,
		PublicKey:            pqUser.PublicKeyWire(),
		Signature:            append([]byte{pqUser.AlgID()}, make([]byte, crypto.WireMLDSA44SigSize-1)...),
	}
	recBase, err := pow.GetBasePlasmaForAccountBlock(recProbe, ma2Mask)
	if err != nil {
		rel2()
		t.Fatal(err)
	}
	recSend := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		Height:               1,
		MomentumAcknowledged: ma2,
		Address:              pqUserAddr,
		ToAddress:            types.PtlcContract,
		TokenStandard:        types.ZnnTokenStandard,
		Data:                 reclaimData,
		FusedPlasma:          recBase,
	}
	signV2Block(t, recSend, pqUser, true)
	cand3 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    ma2.Hash,
		Height:          3,
		TimestampUnix:   genesisTs + 20,
		Content:         nom.MomentumContent{recSend.Header()},
		NextFusionPrice: pow.NextResourcePrice(pF, recBase, vars2.FusedPlasmaTarget, vars2),
		NextWorkPrice:   pow.NextResourcePrice(pW, 0, vars2.PowPlasmaTarget, vars2),
	}
	tx3, err := mvm.ApplyMomentum(ms2, &nom.DetailedMomentum{Momentum: cand3, AccountBlocks: []*nom.AccountBlock{recSend}}, ApplyMomentumOptions{
		NowUnix:          genesisTs + 20,
		StoreLoader:      h.mp.GetMomentumStoreAt,
		BuildChangesHash: true,
	})
	rel2()
	if err != nil {
		t.Fatal(err)
	}
	signMomentumPQ(t, tx3.Detailed.Momentum, pqProd)
	ms2v, rel2v := h.mp.GetFrontierMomentumStore()
	vTx3, err := mvm.ApplyMomentum(ms2v, tx3.Detailed, ApplyMomentumOptions{
		NowUnix:     genesisTs + 20,
		StoreLoader: h.mp.GetMomentumStoreAt,
	})
	rel2v()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.mp.AddMomentumTransaction(vTx3); err != nil {
		t.Fatal(err)
	}
	ma3 := vTx3.Detailed.Momentum.Identifier()

	ms3, rel3 := h.mp.GetFrontierMomentumStore()
	defer rel3()
	confirmedSend, err := ms3.GetAccountStore(pqUserAddr).ByHeight(1)
	if err != nil {
		t.Fatal(err)
	}
	vctx4 := verifier.NewStoreContext(ms3, h.mp, nil, params).WithInclusionHeight(4)
	recvTx, recvErr, fatalErr := sup.GenerateContractReceive(vctx4, types.PtlcContract, confirmedSend.Hash, ma3, h.mp.GetMomentumStoreAt)
	if fatalErr == nil || !vmerr.IsInternalError(fatalErr) || recvErr == nil || !vmerr.IsInternalError(recvErr) || recvTx != nil {
		t.Fatalf("GenerateContractReceive(corrupt ptlcInfo) = (tx=%v, recvErr=%v, fatalErr=%v), want fatalErr=InternalError & tx=nil",
			recvTx, recvErr, fatalErr)
	}

	// Part 3: Present-EMPTY ([]byte{}) bridgeInfo record MUST ALSO fail closed as InternalError
	// in post-sunset Bridge.Halt("") ApplyBlock (while ABSENT/deleted bridgeInfo succeeds using DefaultBridgeInfo)!
	biKey := bridge.BridgeInfoKey()
	ovEmptyBridge := storage.NewFlatOverlay(ms3.GetAccountStore(types.BridgeContract).KVReader(), nil, nil)
	if err := chain.NewAccountStoreOverlay(types.BridgeContract, ovEmptyBridge).SetStorage(biKey[:], []byte{}); err != nil {
		t.Fatal(err)
	}
	msEmptyBridge := ms3.WithAccountOverlay(types.BridgeContract, ovEmptyBridge)
	vctxEmptyBridge := verifier.NewStoreContext(msEmptyBridge, h.mp, nil, params).WithInclusionHeight(4)
	haltBlk3 := haltBlk.Copy()
	haltBlk3.MomentumAcknowledged = ma3
	signV2Block(t, haltBlk3, pqAdmin, true)
	if _, emptyErr := sup.ApplyBlock(vctxEmptyBridge, haltBlk3, ApplyOptions{ContractReceiveRules: true, InclusionHeight: 4}); emptyErr == nil || !vmerr.IsInternalError(emptyErr) {
		t.Fatalf("ApplyBlock(Bridge.Halt with present-empty []byte{} bridgeInfo) = %v, want vmerr.InternalError", emptyErr)
	}
	// Deleting bridgeInfo (truly absent) allows DefaultBridgeInfo (pqAdminAddr) to succeed!
	if err := chain.NewAccountStoreOverlay(types.BridgeContract, ovEmptyBridge).DeleteStorage(biKey[:]); err != nil {
		t.Fatal(err)
	}
	if _, absentErr := sup.ApplyBlock(vctxEmptyBridge, haltBlk3, ApplyOptions{ContractReceiveRules: true, InclusionHeight: 4}); absentErr != nil {
		t.Fatalf("ApplyBlock(Bridge.Halt with absent bridgeInfo -> DefaultBridgeInfo) = %v, want nil", absentErr)
	}

	// Part 4: Corrupt AND present-empty ([]byte{}) shared abi_common [0x81] lastUpdate record
	// during GenerateContractReceive(PillarContract, Update()) MUST fail closed as fatal InternalError
	// (tx == nil) and NEVER emit a rollback ContractReceive block (Data = be_u64(2))!
	updData := abi_common.PackUpdate()
	updProbe := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		PreviousHash:         confirmedSend.Hash,
		Height:               2,
		MomentumAcknowledged: ma3,
		Address:              pqUserAddr,
		ToAddress:            types.PillarContract,
		TokenStandard:        types.ZnnTokenStandard,
		Data:                 updData,
		Signature:            append([]byte{pqUser.AlgID()}, make([]byte, crypto.WireMLDSA44SigSize-1)...),
	}
	ma3Mask, _ := ms3.SporkMaskAtHeight(ma3.Height, params)
	updBase, err := pow.GetBasePlasmaForAccountBlock(updProbe, ma3Mask)
	if err != nil {
		t.Fatal(err)
	}
	updSend := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		PreviousHash:         confirmedSend.Hash,
		Height:               2,
		MomentumAcknowledged: ma3,
		Address:              pqUserAddr,
		ToAddress:            types.PillarContract,
		TokenStandard:        types.ZnnTokenStandard,
		Data:                 updData,
		FusedPlasma:          updBase,
	}
	signV2Block(t, updSend, pqUser, false)
	cand4 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    ma3.Hash,
		Height:          4,
		TimestampUnix:   genesisTs + 30,
		Content:         nom.MomentumContent{updSend.Header()},
		NextFusionPrice: pow.NextResourcePrice(pF, updBase, vars2.FusedPlasmaTarget, vars2),
		NextWorkPrice:   pow.NextResourcePrice(pW, 0, vars2.PowPlasmaTarget, vars2),
	}
	tx4, err := mvm.ApplyMomentum(ms3, &nom.DetailedMomentum{Momentum: cand4, AccountBlocks: []*nom.AccountBlock{updSend}}, ApplyMomentumOptions{
		NowUnix:          genesisTs + 30,
		StoreLoader:      h.mp.GetMomentumStoreAt,
		BuildChangesHash: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	signMomentumPQ(t, tx4.Detailed.Momentum, pqProd)
	vTx4, err := mvm.ApplyMomentum(ms3, tx4.Detailed, ApplyMomentumOptions{
		NowUnix:     genesisTs + 30,
		StoreLoader: h.mp.GetMomentumStoreAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.mp.AddMomentumTransaction(vTx4); err != nil {
		t.Fatal(err)
	}
	ma4 := vTx4.Detailed.Momentum.Identifier()

	ms4, rel4 := h.mp.GetFrontierMomentumStore()
	defer rel4()
	confirmedUpd, err := ms4.GetAccountStore(pqUserAddr).ByHeight(2)
	if err != nil {
		t.Fatal(err)
	}
	luKey := abi_common.LastUpdateKey()
	for _, corruptLU := range [][]byte{
		{0xde, 0xad},
		{},
		bytes.Repeat([]byte{0x01}, 33),
		bytes.Repeat([]byte{0x01}, 64),
	} {
		ovPillar := storage.NewFlatOverlay(ms4.GetAccountStore(types.PillarContract).KVReader(), nil, nil)
		if err := chain.NewAccountStoreOverlay(types.PillarContract, ovPillar).SetStorage(luKey[:], corruptLU); err != nil {
			t.Fatal(err)
		}
		msCorruptLU := ms4.WithAccountOverlay(types.PillarContract, ovPillar)
		vctxLU := verifier.NewStoreContext(msCorruptLU, h.mp, nil, params).WithInclusionHeight(5)
		luTx, luRecvErr, luFatalErr := sup.GenerateContractReceive(vctxLU, types.PillarContract, confirmedUpd.Hash, ma4, func(hh types.HashHeight) (*chain.MomentumStore, func(), error) {
			if hh == ma4 {
				return msCorruptLU, func() {}, nil
			}
			return h.mp.GetMomentumStoreAt(hh)
		})
		if luFatalErr == nil || !vmerr.IsInternalError(luFatalErr) || luRecvErr == nil || !vmerr.IsInternalError(luRecvErr) || luTx != nil {
			t.Fatalf("GenerateContractReceive(corrupt lastUpdate len=%d) = (tx=%v, recvErr=%v, fatalErr=%v), want InternalError & tx=nil",
				len(corruptLU), luTx, luRecvErr, luFatalErr)
		}
	}

	// Part 5: Duplicate-existence checks in Sentinel.Register, Token.IssueToken, and Pillar.Register
	// MUST decode the stored [0x01] record so empty ([]byte{}) or truncated ([]byte{0xde, 0xad})
	// records fail closed as fatal InternalError (tx == nil) instead of deterministically rolling back!
	sentRegData := sentinel.SelectorRegister[:]
	tokIssueData, err := token.ABI().PackMethod("IssueToken", "ZeroStart", "ZST", "zenon.network", common.ZeroUint256(), common.FromUint64(1000), uint8(8), true, false, true)
	if err != nil {
		t.Fatal(err)
	}
	pilRegData, err := pillar.ABI().PackMethod("Register", "CorruptDupCheck", pqAdminAddr, pqUserAddr, uint8(0), uint8(50))
	if err != nil {
		t.Fatal(err)
	}
	mkPostSunsetSend := func(prev types.Hash, height uint64, to types.Address, amt common.Uint256, data []byte) *nom.AccountBlock {
		pr := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			PreviousHash:         prev,
			Height:               height,
			MomentumAcknowledged: ma4,
			Address:              pqUserAddr,
			ToAddress:            to,
			TokenStandard:        types.ZnnTokenStandard,
			Amount:               amt,
			Data:                 data,
			Signature:            append([]byte{pqUser.AlgID()}, make([]byte, crypto.WireMLDSA44SigSize-1)...),
		}
		m4Mask, _ := ms4.SporkMaskAtHeight(ma4.Height, params)
		baseP, bErr := pow.GetBasePlasmaForAccountBlock(pr, m4Mask)
		if bErr != nil {
			t.Fatal(bErr)
		}
		b := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			PreviousHash:         prev,
			Height:               height,
			MomentumAcknowledged: ma4,
			Address:              pqUserAddr,
			ToAddress:            to,
			TokenStandard:        types.ZnnTokenStandard,
			Amount:               amt,
			Data:                 data,
			FusedPlasma:          baseP,
		}
		signV2Block(t, b, pqUser, false)
		return b
	}
	// Flush confirmedUpd cleanly from PillarContract's FIFO mailbox in cand5 so pilSend is next in line!
	vctxFlushUpd := verifier.NewStoreContext(ms4, h.mp, nil, params).WithInclusionHeight(5)
	updCleanRecv, _, flushErr := sup.GenerateContractReceive(vctxFlushUpd, types.PillarContract, confirmedUpd.Hash, ma4, h.mp.GetMomentumStoreAt)
	if flushErr != nil || updCleanRecv == nil {
		t.Fatalf("flush Pillar.Update receive: %v", flushErr)
	}
	sentSend := mkPostSunsetSend(confirmedUpd.Hash, 3, types.SentinelContract, cfg.SentinelRegisterZnnAmount, sentRegData)
	tokSend := mkPostSunsetSend(sentSend.Hash, 4, types.TokenContract, cfg.TokenIssueFeeZnn, tokIssueData)
	pilSend := mkPostSunsetSend(tokSend.Hash, 5, types.PillarContract, cfg.PillarRegisterZnnAmount, pilRegData)
	used5 := sentSend.FusedPlasma + tokSend.FusedPlasma + pilSend.FusedPlasma
	cand5 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    ma4.Hash,
		Height:          5,
		TimestampUnix:   genesisTs + 40,
		NextFusionPrice: pow.NextResourcePrice(pF, used5, vars2.FusedPlasmaTarget, vars2),
		NextWorkPrice:   pow.NextResourcePrice(pW, 0, vars2.PowPlasmaTarget, vars2),
	}
	ord5 := sortAccountBlocks([]*nom.AccountBlock{updCleanRecv.Block, sentSend, tokSend, pilSend})
	for _, ob := range ord5 {
		cand5.Content = append(cand5.Content, ob.Header())
	}
	tx5, err := mvm.ApplyMomentum(ms4, &nom.DetailedMomentum{Momentum: cand5, AccountBlocks: ord5}, ApplyMomentumOptions{
		NowUnix:          genesisTs + 40,
		StoreLoader:      h.mp.GetMomentumStoreAt,
		BuildChangesHash: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	signMomentumPQ(t, tx5.Detailed.Momentum, pqProd)
	vTx5, err := mvm.ApplyMomentum(ms4, tx5.Detailed, ApplyMomentumOptions{
		NowUnix:     genesisTs + 40,
		StoreLoader: h.mp.GetMomentumStoreAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.mp.AddMomentumTransaction(vTx5); err != nil {
		t.Fatal(err)
	}
	ma5 := vTx5.Detailed.Momentum.Identifier()

	ms5, rel5 := h.mp.GetFrontierMomentumStore()
	defer rel5()
	sentConf, _ := ms5.GetAccountStore(pqUserAddr).ByHeight(3)
	tokConf, _ := ms5.GetAccountStore(pqUserAddr).ByHeight(4)
	pilConf, _ := ms5.GetAccountStore(pqUserAddr).ByHeight(5)

	sentInfoKey := sentinel.SentinelInfoKey(pqUserAddr)
	tokInfoKey := token.TokenInfoKey(types.NewZenonTokenStandard(tokConf.Hash[:]))
	pilInfoKey := pillar.PillarInfoKey("CorruptDupCheck")

	dupCases := []struct {
		name     string
		contract types.Address
		sendHash types.Hash
		key      []byte
	}{
		{"Sentinel.Register", types.SentinelContract, sentConf.Hash, sentInfoKey[:]},
		{"Token.IssueToken", types.TokenContract, tokConf.Hash, tokInfoKey[:]},
		{"Pillar.Register", types.PillarContract, pilConf.Hash, pilInfoKey[:]},
	}
	for _, dc := range dupCases {
		for _, corruptVal := range [][]byte{{}, {0xde, 0xad}} {
			ovC := storage.NewFlatOverlay(ms5.GetAccountStore(dc.contract).KVReader(), nil, nil)
			if err := chain.NewAccountStoreOverlay(dc.contract, ovC).SetStorage(dc.key, corruptVal); err != nil {
				t.Fatal(err)
			}
			msC := ms5.WithAccountOverlay(dc.contract, ovC)
			vctxC := verifier.NewStoreContext(msC, h.mp, nil, params).WithInclusionHeight(6)
			rTx, rErr, fErr := sup.GenerateContractReceive(vctxC, dc.contract, dc.sendHash, ma5, func(hh types.HashHeight) (*chain.MomentumStore, func(), error) {
				if hh == ma5 {
					return msC, func() {}, nil
				}
				return h.mp.GetMomentumStoreAt(hh)
			})
			if fErr == nil || !vmerr.IsInternalError(fErr) || rErr == nil || !vmerr.IsInternalError(rErr) || rTx != nil {
				t.Fatalf("%s with corrupt len=%d -> (tx=%v, rErr=%v, fErr=%v), want InternalError & tx=nil",
					dc.name, len(corruptVal), rTx, rErr, fErr)
			}
		}
	}
	// Absent-record control for Token.IssueToken succeeds cleanly (rbErr == nil, Data == be_u64(1))!
	vctxClean := verifier.NewStoreContext(ms5, h.mp, nil, params).WithInclusionHeight(6)
	tokCleanTx, tokRb, tokFatal := sup.GenerateContractReceive(vctxClean, types.TokenContract, tokConf.Hash, ma5, h.mp.GetMomentumStoreAt)
	if tokFatal != nil || tokRb != nil || tokCleanTx == nil || !bytes.Equal(tokCleanTx.Block.Data, []byte{0, 0, 0, 0, 0, 0, 0, 1}) {
		t.Fatalf("Token.IssueToken absent-record control = (tx=%v, rb=%v, fatal=%v)", tokCleanTx, tokRb, tokFatal)
	}

	// Part 6: Truncated / empty [0x02] fusedAmount records in PlasmaContract storage
	// (0 bytes, 4 bytes, 31 bytes) MUST fail closed as vmerr.InternalError during
	// ApplyBlock, while absent [0x02] fusedAmount returns normal deterministic ErrNotEnoughPlasma!
	fusedSend := mkPostSunsetSend(pilConf.Hash, 6, pqAdminAddr, common.ZeroUint256(), nil)
	fusedSend.MomentumAcknowledged = ma5
	signV2Block(t, fusedSend, pqUser, false)
	fkUser := plasma.FusedAmountKey(pqUserAddr)
	for _, badFused := range [][]byte{
		{},
		{0x0f, 0xff, 0xff, 0xff},
		bytes.Repeat([]byte{0xff}, 31),
		bytes.Repeat([]byte{0x01}, 33),
		bytes.Repeat([]byte{0x01}, 64),
	} {
		ovPlasma := storage.NewFlatOverlay(ms5.GetAccountStore(types.PlasmaContract).KVReader(), nil, nil)
		if err := chain.NewAccountStoreOverlay(types.PlasmaContract, ovPlasma).SetStorage(fkUser[:], badFused); err != nil {
			t.Fatal(err)
		}
		msBadPlasma := ms5.WithAccountOverlay(types.PlasmaContract, ovPlasma)
		vctxBadPlasma := verifier.NewStoreContext(msBadPlasma, nil, nil, params).WithInclusionHeight(6)
		if _, fErr := sup.ApplyBlock(vctxBadPlasma, fusedSend, ApplyOptions{ContractReceiveRules: true, InclusionHeight: 6, MomentumStore: msBadPlasma}); fErr == nil || !vmerr.IsInternalError(fErr) {
			t.Fatalf("ApplyBlock(fusedAmount len=%d) = %v, want vmerr.InternalError", len(badFused), fErr)
		}
	}
	ovAbsentPlasma := storage.NewFlatOverlay(ms5.GetAccountStore(types.PlasmaContract).KVReader(), nil, nil)
	if err := chain.NewAccountStoreOverlay(types.PlasmaContract, ovAbsentPlasma).DeleteStorage(fkUser[:]); err != nil {
		t.Fatal(err)
	}
	msAbsentPlasma := ms5.WithAccountOverlay(types.PlasmaContract, ovAbsentPlasma)
	vctxAbsentPlasma := verifier.NewStoreContext(msAbsentPlasma, nil, nil, params).WithInclusionHeight(6)
	if _, absErr := sup.ApplyBlock(vctxAbsentPlasma, fusedSend, ApplyOptions{ContractReceiveRules: true, InclusionHeight: 6, MomentumStore: msAbsentPlasma}); !errors.Is(absErr, vmerr.ErrNotEnoughPlasma) || vmerr.IsInternalError(absErr) {
		t.Fatalf("ApplyBlock(absent fusedAmount) = %v, want non-internal ErrNotEnoughPlasma", absErr)
	}

	// Part 7: Corrupt account balance records ([0x03] || zts[10] of 2, 31, or 33 bytes)
	// in TokenContract (both incoming sendBlock.TokenStandard and newly minted ZTS) or
	// sender AccountStore MUST fail closed as vmerr.InternalError (tx == nil, no rollback)!
	issuedZTS := types.NewZenonTokenStandard(tokConf.Hash[:])
	mkBalKey := func(zts types.ZenonTokenStandard) []byte {
		k := make([]byte, 1+types.ZTSSize)
		k[0] = chain.PrefixAccountBalance
		copy(k[1:], zts[:])
		return k
	}
	for _, badBal := range [][]byte{{0x01, 0x02}, bytes.Repeat([]byte{0x01}, 31), bytes.Repeat([]byte{0x01}, 33)} {
		for _, ztsTarget := range []types.ZenonTokenStandard{types.ZnnTokenStandard, issuedZTS} {
			ovTokBal := storage.NewFlatOverlay(ms5.GetAccountStore(types.TokenContract).KVReader(), nil, nil)
			ovTokBal.Put(mkBalKey(ztsTarget), badBal)
			msBadTokBal := ms5.WithAccountOverlay(types.TokenContract, ovTokBal)
			vctxBadTokBal := verifier.NewStoreContext(msBadTokBal, h.mp, nil, params).WithInclusionHeight(6)
			rTx, rErr, fErr := sup.GenerateContractReceive(vctxBadTokBal, types.TokenContract, tokConf.Hash, ma5, func(hh types.HashHeight) (*chain.MomentumStore, func(), error) {
				if hh == ma5 {
					return msBadTokBal, func() {}, nil
				}
				return h.mp.GetMomentumStoreAt(hh)
			})
			if fErr == nil || !vmerr.IsInternalError(fErr) || rErr == nil || !vmerr.IsInternalError(rErr) || rTx != nil {
				t.Fatalf("Token.IssueToken with corrupt balance zts=%s len=%d -> (tx=%v, rErr=%v, fErr=%v), want InternalError & tx=nil",
					ztsTarget, len(badBal), rTx, rErr, fErr)
			}
		}

		// Sender balance read/debit during ApplyBlock(UserSend with Amount > 0) also wraps in InternalError.
		amtSend := mkPostSunsetSend(pilConf.Hash, 6, pqAdminAddr, common.FromUint64(1), nil)
		amtSend.MomentumAcknowledged = ma5
		signV2Block(t, amtSend, pqUser, false)
		ovUserBal := storage.NewFlatOverlay(ms5.GetAccountStore(pqUserAddr).KVReader(), nil, nil)
		ovUserBal.Put(mkBalKey(types.ZnnTokenStandard), badBal)
		msBadUserBal := ms5.WithAccountOverlay(pqUserAddr, ovUserBal)
		vctxBadUserBal := verifier.NewStoreContext(msBadUserBal, nil, nil, params).WithInclusionHeight(6)
		if _, bErr := sup.ApplyBlock(vctxBadUserBal, amtSend, ApplyOptions{ContractReceiveRules: true, InclusionHeight: 6, MomentumStore: msBadUserBal}); bErr == nil || !vmerr.IsInternalError(bErr) {
			t.Fatalf("ApplyBlock(corrupt sender balance len=%d) = %v, want vmerr.InternalError", len(badBal), bErr)
		}
	}

	// Part 8: Malformed current-account [0x05] ChainPlasma records (2, 31, or 33 bytes)
	// MUST return vmerr.InternalError for BOTH FusedPlasma > 0 AND FusedPlasma == 0,
	// while arithmetic uint256 overflow preserves deterministic chain.ErrChainPlasmaOverflow.
	powSend := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		PreviousHash:         pilConf.Hash,
		Height:               6,
		MomentumAcknowledged: ma5,
		Address:              pqUserAddr,
		ToAddress:            pqAdminAddr,
		TokenStandard:        types.ZnnTokenStandard,
		Amount:               common.ZeroUint256(),
		FusedPlasma:          0,
		Signature:            append([]byte{pqUser.AlgID()}, make([]byte, crypto.WireMLDSA44SigSize-1)...),
	}
	m5Mask, _ := ms5.SporkMaskAtHeight(ma5.Height, params)
	basePow, bErr := pow.GetBasePlasmaForAccountBlock(powSend, m5Mask)
	if bErr != nil {
		t.Fatal(bErr)
	}
	// Post-sunset requires Equi-X when Difficulty > 0; account for +16B EquiXSolution witness bytes.
	powSend.Difficulty = 1
	powSend.EquiXSolution = make([]byte, crypto.EquiXSolutionSize)
	basePowWithSol, bErr := pow.GetBasePlasmaForAccountBlock(powSend, m5Mask)
	if bErr != nil {
		t.Fatal(bErr)
	}
	if basePowWithSol < basePow {
		t.Fatalf("unexpected base plasma decrease with EquiX solution")
	}
	powSend.Difficulty = basePowWithSol * pow.PoWDifficultyPerPlasma
	signV2Block(t, powSend, pqUser, false)

	for _, badCP := range [][]byte{{0x01, 0x02}, bytes.Repeat([]byte{0x01}, 31), bytes.Repeat([]byte{0x01}, 33)} {
		ovUserCP := storage.NewFlatOverlay(ms5.GetAccountStore(pqUserAddr).KVReader(), nil, nil)
		ovUserCP.Put([]byte{chain.KeyAccountChainPlasma}, badCP)
		msBadCP := ms5.WithAccountOverlay(pqUserAddr, ovUserCP)
		vctxBadCP := verifier.NewStoreContext(msBadCP, nil, nil, params).WithInclusionHeight(6)
		if _, cpErr := sup.ApplyBlock(vctxBadCP, fusedSend, ApplyOptions{ContractReceiveRules: true, InclusionHeight: 6, MomentumStore: msBadCP}); cpErr == nil || !vmerr.IsInternalError(cpErr) {
			t.Fatalf("ApplyBlock(FusedPlasma>0, corrupt ChainPlasma len=%d) = %v, want vmerr.InternalError", len(badCP), cpErr)
		}
		if _, cpErr0 := sup.ApplyBlock(vctxBadCP, powSend, ApplyOptions{SkipVerify: true, ContractReceiveRules: true, InclusionHeight: 6, MomentumStore: msBadCP}); cpErr0 == nil || !vmerr.IsInternalError(cpErr0) {
			t.Fatalf("ApplyBlock(FusedPlasma==0, corrupt ChainPlasma len=%d) = %v, want vmerr.InternalError", len(badCP), cpErr0)
		}
	}

	// Deterministic ChainPlasma overflow control: MaxUint256 current ChainPlasma + FusedPlasma > 0
	// (with sufficient fused QSR so AvailableFusionPlasma passes) returns chain.ErrChainPlasmaOverflow (NOT InternalError).
	ovMaxCP := storage.NewFlatOverlay(ms5.GetAccountStore(pqUserAddr).KVReader(), nil, nil)
	maxBytes := bytes.Repeat([]byte{0xff}, 32)
	ovMaxCP.Put([]byte{chain.KeyAccountChainPlasma}, maxBytes)
	// Baseline ChainPlasma at ma5 is smaller than MaxUint256; give PlasmaContract huge fusedAmount so AvailableFusionPlasma >= FusedPlasma.
	ovBigPlasma := storage.NewFlatOverlay(ms5.GetAccountStore(types.PlasmaContract).KVReader(), nil, nil)
	bigQsr, _ := plasma.ABI().PackVariable("fusedAmount", common.MaxUint256())
	if err := chain.NewAccountStoreOverlay(types.PlasmaContract, ovBigPlasma).SetStorage(fkUser[:], bigQsr); err != nil {
		t.Fatal(err)
	}
	// Also set baseline ChainPlasma at ma5 to MaxUint256 - 1_000_000 so usedSinceMA is small, while current overlay has MaxUint256!
	baseNearMax, _ := common.MaxUint256().Sub(common.FromUint64(1_000_000))
	baseBytes := baseNearMax.ToBytes32()
	ovBaseCP := storage.NewFlatOverlay(ms5.GetAccountStore(pqUserAddr).KVReader(), nil, nil)
	ovBaseCP.Put([]byte{chain.KeyAccountChainPlasma}, baseBytes[:])
	msBaseNearMax := ms5.WithAccountOverlay(pqUserAddr, ovBaseCP).WithAccountOverlay(types.PlasmaContract, ovBigPlasma)
	actxOverflow := NewAccountVmContext(AccountVmContextConfig{
		Address:                pqUserAddr,
		Overlay:                ovMaxCP,
		MomentumStore:          msBaseNearMax,
		FrontierMomentum:       vTx5.Detailed.Momentum,
		InclusionHeight:        6,
		InclusionMomentumStore: msBaseNearMax,
		Params:                 params,
	})
	ovfCopy := *fusedSend
	if ovErr := NewVM(nil).EnoughPlasma(actxOverflow, &ovfCopy); !errors.Is(ovErr, chain.ErrChainPlasmaOverflow) || vmerr.IsInternalError(ovErr) {
		t.Fatalf("EnoughPlasma(ChainPlasma overflow) = %v, want deterministic non-internal ErrChainPlasmaOverflow", ovErr)
	}

	// Part 9: Corrupt / empty / overlong AuthRegistry [0x01] authRecord entries MUST be
	// classified as fatal vmerr.InternalError at the VM receive boundary
	// (GenerateContractReceive(RotateKey) -> tx == nil, fatalErr != nil, never status=2 rollback),
	// PromoteDuePendingRotations MUST reject present-empty []byte{} [0x01] records without
	// deleting [0x02], and chain.{DecodeAuthRecord,DecodeSporkRecord,DecodePillarInfo,DecodeDelegationInfo}
	// MUST reject +1B and +32B trailing bytes!
	var rotSeed [32]byte
	rotSeed[0] = 0xa9
	rotKP, err := crypto.NewMLDSA44PQKeyPair(rotSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	curAuthRec, hasCurAuth, err := ms5.EffectiveAuthRecordAt(pqUserAddr, 6)
	if err != nil {
		t.Fatal(err)
	}
	var curNonce uint64
	var curHash types.Hash
	if hasCurAuth {
		curNonce = curAuthRec.RotationNonce
		curHash = curAuthRec.ActivePubKeyHash
	}
	genHdr, err := ms5.HeaderByHeight(1)
	if err != nil || genHdr == nil {
		t.Fatalf("HeaderByHeight(1): (%v, %v)", genHdr, err)
	}
	rotPopIn := auth_registry.AuthPopInput{
		ChainIdentifier:       params.ChainIdentifier(),
		GenesisMomentumHash:   genHdr.Hash,
		OpByte:                auth_registry.AuthPopOpRotateKey,
		TargetAddress:         pqUserAddr,
		SenderAddress:         pqUserAddr,
		SenderHeight:          6,
		ExpectedRotationNonce: curNonce,
		PrevActivePubKeyHash:  curHash,
		AlgId:                 crypto.AlgMLDSA44,
		NewPublicKeyRaw:       rotKP.PublicKeyWire()[1:],
	}
	rotDigest := auth_registry.AuthPopDigest(rotPopIn)
	rotPopSig, err := rotKP.SignBoundDeterministic(crypto.DomainAuthPopV3, rotDigest[:])
	if err != nil {
		t.Fatal(err)
	}
	rotData, err := auth_registry.ABI().PackMethod("RotateKey", uint8(crypto.AlgMLDSA44), curNonce, rotKP.PublicKeyWire()[1:], rotPopSig)
	if err != nil {
		t.Fatal(err)
	}
	rotSend := mkPostSunsetSend(pilConf.Hash, 6, types.AuthRegistryContract, common.ZeroUint256(), rotData)
	rotSend.MomentumAcknowledged = ma5
	signV2Block(t, rotSend, pqUser, false)

	pF5, pW5 := pow.ActivePrices(vTx5.Detailed.Momentum.Version, vTx5.Detailed.Momentum.NextFusionPrice, vTx5.Detailed.Momentum.NextWorkPrice)
	cand6 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    ma5.Hash,
		Height:          6,
		TimestampUnix:   genesisTs + 50,
		NextFusionPrice: pow.NextResourcePrice(pF5, rotSend.FusedPlasma, vars2.FusedPlasmaTarget, vars2),
		NextWorkPrice:   pow.NextResourcePrice(pW5, 0, vars2.PowPlasmaTarget, vars2),
	}
	cand6.Content = append(cand6.Content, rotSend.Header())
	tx6, err := mvm.ApplyMomentum(ms5, &nom.DetailedMomentum{Momentum: cand6, AccountBlocks: []*nom.AccountBlock{rotSend}}, ApplyMomentumOptions{
		NowUnix:          genesisTs + 50,
		StoreLoader:      h.mp.GetMomentumStoreAt,
		BuildChangesHash: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	signMomentumPQ(t, tx6.Detailed.Momentum, pqProd)
	vTx6, err := mvm.ApplyMomentum(ms5, tx6.Detailed, ApplyMomentumOptions{
		NowUnix:     genesisTs + 50,
		StoreLoader: h.mp.GetMomentumStoreAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.mp.AddMomentumTransaction(vTx6); err != nil {
		t.Fatal(err)
	}
	ma6 := vTx6.Detailed.Momentum.Identifier()
	ms6, rel6 := h.mp.GetFrontierMomentumStore()
	defer rel6()
	rotConf, err := ms6.GetAccountStore(pqUserAddr).ByHeight(6)
	if err != nil || rotConf == nil {
		t.Fatalf("rotConf ByHeight(6): (%v, %v)", rotConf, err)
	}

	canonAuthRec := chain.AuthRecord{
		ActiveAlgId:      crypto.AlgMLDSA44,
		ActivePublicKey:  append([]byte(nil), pqUser.PublicKeyWire()[1:]...),
		ActivePubKeyHash: types.Hash(crypto.SHA3256(pqUser.PublicKeyWire())),
		RotationNonce:    1,
	}
	canonAuthBytes, err := chain.EncodeAuthRecord(canonAuthRec)
	if err != nil {
		t.Fatal(err)
	}
	authRecKey := chain.AuthRecordStorageKey(pqUserAddr)
	for _, badAuthRaw := range [][]byte{
		{},
		{0xde, 0xad},
		append(append([]byte(nil), canonAuthBytes...), 0x00),
		append(append([]byte(nil), canonAuthBytes...), make([]byte, 32)...),
	} {
		if _, dErr := chain.DecodeAuthRecord(badAuthRaw); !errors.Is(dErr, chain.ErrInvalidAuthRecord) {
			t.Fatalf("DecodeAuthRecord(len=%d) = %v, want ErrInvalidAuthRecord", len(badAuthRaw), dErr)
		}
		ovAuth := storage.NewFlatOverlay(ms6.GetAccountStore(types.AuthRegistryContract).KVReader(), nil, nil)
		if err := chain.NewAccountStoreOverlay(types.AuthRegistryContract, ovAuth).SetStorage(authRecKey[:], badAuthRaw); err != nil {
			t.Fatal(err)
		}
		msBadAuth := ms6.WithAccountOverlay(types.AuthRegistryContract, ovAuth)
		if _, _, gErr := msBadAuth.GetAuthRecord(pqUserAddr); !errors.Is(gErr, chain.ErrInvalidAuthRecord) {
			t.Fatalf("GetAuthRecord(len=%d) = %v, want ErrInvalidAuthRecord", len(badAuthRaw), gErr)
		}
		vctxBadAuth := verifier.NewStoreContext(msBadAuth, h.mp, nil, params).WithInclusionHeight(7)
		rTx, rErr, fErr := sup.GenerateContractReceive(vctxBadAuth, types.AuthRegistryContract, rotConf.Hash, ma6, func(hh types.HashHeight) (*chain.MomentumStore, func(), error) {
			if hh == ma6 {
				return msBadAuth, func() {}, nil
			}
			return h.mp.GetMomentumStoreAt(hh)
		})
		if fErr == nil || !vmerr.IsInternalError(fErr) || rTx != nil {
			t.Fatalf("GenerateContractReceive(RotateKey, corrupt authRecord len=%d) = (tx=%v, rErr=%v, fErr=%v), want InternalError & tx=nil",
				len(badAuthRaw), rTx, rErr, fErr)
		}
	}

	// PromoteDuePendingRotations on a present-empty []byte{} [0x01] record MUST return
	// chain.ErrInvalidAuthRecord and leave the [0x02] pending index entry intact!
	ovPend := storage.NewFlatOverlay(nil, nil, nil)
	asPend := chain.NewAccountStoreOverlay(types.AuthRegistryContract, ovPend)
	pendIdxKey := chain.AuthPendingIndexStorageKey(7, pqUserAddr)
	if err := asPend.SetStorage(pendIdxKey[:], []byte{0, 0, 0, 0, 0, 0, 0, 1}); err != nil {
		t.Fatal(err)
	}
	if err := asPend.SetStorage(authRecKey[:], []byte{}); err != nil {
		t.Fatal(err)
	}
	if pErr := auth_registry.PromoteDuePendingRotations(asPend, 7); !errors.Is(pErr, chain.ErrInvalidAuthRecord) {
		t.Fatalf("PromoteDuePendingRotations(present-empty [0x01]) = %v, want ErrInvalidAuthRecord", pErr)
	}
	if _, stillThere, _ := asPend.GetStorage(pendIdxKey[:]); !stillThere {
		t.Fatal("PromoteDuePendingRotations deleted [0x02] pending index despite corrupt present-empty [0x01] record")
	}

	// Exact-length trailing-byte checks (+1B and +32B) on chain.{DecodeSporkRecord,DecodePillarInfo,DecodeDelegationInfo}.
	canonSporkBytes, err := (chain.SporkRecord{ID: types.Hash{0x11}, Name: "sp", Description: "desc", Activated: true, EnforcementHeight: 2}).EncodeABI()
	if err != nil {
		t.Fatal(err)
	}
	canonPillarBytes, err := (chain.PillarInfoRecord{
		Name: "PilExact", BlockProducingAddress: pqUserAddr, RewardWithdrawAddress: pqUserAddr, StakeAddress: pqUserAddr,
		Amount: common.FromUint64(15000), RegistrationTime: genesisTs, PillarType: 1,
	}).EncodeABI()
	if err != nil {
		t.Fatal(err)
	}
	canonDelBytes, err := chain.EncodeDelegationInfo("PilExact")
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []int{1, 32} {
		pad := make([]byte, extra)
		if _, err := chain.DecodeSporkRecord(append(append([]byte(nil), canonSporkBytes...), pad...)); !errors.Is(err, chain.ErrInvalidSporkRecord) {
			t.Fatalf("DecodeSporkRecord(+%dB) = %v, want ErrInvalidSporkRecord", extra, err)
		}
		if _, err := chain.DecodePillarInfo(append(append([]byte(nil), canonPillarBytes...), pad...)); !errors.Is(err, chain.ErrInvalidPillarRecord) {
			t.Fatalf("DecodePillarInfo(+%dB) = %v, want ErrInvalidPillarRecord", extra, err)
		}
		if _, err := chain.DecodeDelegationInfo(append(append([]byte(nil), canonDelBytes...), pad...)); !errors.Is(err, chain.ErrInvalidDelegationRecord) {
			t.Fatalf("DecodeDelegationInfo(+%dB) = %v, want ErrInvalidDelegationRecord", extra, err)
		}
	}

	// Part 10: Corrupt external reveal [0x03] (present-empty []byte{}, truncated 2B, overlong 33B)
	// and corrupt AccountStore [0x0a] legacy Ed25519 PK records MUST preserve chain.ErrCorruptEncoding
	// through ResolveLegacyEd25519Exposure so GenerateEmbeddedReceive(RescueWithPoKoS) fails closed
	// with tx == nil & vmerr.InternalError (never status=2 rollback), while genuinely unknown
	// exposure (e.g. valid [0x04] cursor that has not yet seeded targetAddr) deterministically
	// emits a status=2 rollback block with fatalErr == nil!
	var unexpTarget types.Address
	unexpTarget[0] = types.UserAddrByte
	unexpTarget[19] = 0xfe
	var rescueSeed [32]byte
	rescueSeed[0] = 0xb7
	rescuePQ, err := crypto.NewMLDSA44PQKeyPair(rescueSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	rescuePopIn := auth_registry.AuthPopInput{
		ChainIdentifier:       params.ChainIdentifier(),
		GenesisMomentumHash:   genHdr.Hash,
		OpByte:                auth_registry.AuthPopOpRescuePoKoS,
		TargetAddress:         unexpTarget,
		SenderAddress:         pqUserAddr,
		SenderHeight:          7,
		ExpectedRotationNonce: 0,
		PrevActivePubKeyHash:  types.ZeroHash,
		AlgId:                 crypto.AlgMLDSA44,
		NewPublicKeyRaw:       rescuePQ.PublicKeyWire()[1:],
	}
	rescueDigest := auth_registry.AuthPopDigest(rescuePopIn)
	rescuePopSig, err := rescuePQ.SignBoundDeterministic(crypto.DomainAuthPopV3, rescueDigest[:])
	if err != nil {
		t.Fatal(err)
	}
	rescueData, err := auth_registry.ABI().PackMethod("RescueWithPoKoS", unexpTarget, uint8(crypto.AlgMLDSA44), rescuePQ.PublicKeyWire()[1:], rescuePopSig)
	if err != nil {
		t.Fatal(err)
	}
	rescueSend := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		PreviousHash:         rotConf.Hash,
		Height:               7,
		MomentumAcknowledged: ma6,
		Address:              pqUserAddr,
		ToAddress:            types.AuthRegistryContract,
		TokenStandard:        types.ZnnTokenStandard,
		Amount:               common.ZeroUint256(),
		Data:                 rescueData,
		ProofWitness:         []byte{crypto.AlgProofWHIRSha3V1, 0x00},
		FusedPlasma:          120_000,
	}
	rescueSend.Hash = rescueSend.ComputeHash()

	// Stage rescueSend as confirmed in an overlay MomentumStore at height 6 so GenerateEmbeddedReceive
	// exercises RescueWithPoKoSMethod.ReceiveBlock end-to-end.
	stageRescueMS := func(mutate func(ms *chain.MomentumStore)) *chain.MomentumStore {
		momOv := storage.NewFlatOverlay(ms6.KVReader(), nil, nil)
		stMS := chain.NewMomentumStoreOverlay(momOv, nil, nil)
		if err := stMS.GetAccountStore(pqUserAddr).SetFrontier(rescueSend); err != nil {
			t.Fatal(err)
		}
		if err := stMS.SetBlockConfirmationHeight(rescueSend.Hash, 6); err != nil {
			t.Fatal(err)
		}
		if err := stMS.SetAccountHeaderByHash(rescueSend.Header()); err != nil {
			t.Fatal(err)
		}
		if err := stMS.GetAccountMailbox(types.AuthRegistryContract).ConfirmSend(rescueSend); err != nil {
			t.Fatal(err)
		}
		if mutate != nil {
			mutate(stMS)
		}
		return stMS
	}
	// Advance AuthRegistryContract sequencer past rotConf (which was confirmed at H=6) to rescueSend!
	flushRotFirst := func(stMS *chain.MomentumStore) *AccountVmContext {
		authOv := storage.NewFlatOverlay(stMS.GetAccountStore(types.AuthRegistryContract).KVReader(), nil, nil)
		actx := NewAccountVmContext(AccountVmContextConfig{
			Address:                types.AuthRegistryContract,
			Overlay:                authOv,
			MomentumStore:          stMS,
			FrontierMomentum:       vTx6.Detailed.Momentum,
			InclusionHeight:        8,
			InclusionMomentumStore: stMS,
			Params:                 params,
		})
		mbox := stMS.GetAccountMailbox(types.AuthRegistryContract)
		// Pop rotConf so rescueSend is at the front of the FIFO sequencer.
		hdr, err := actx.GetAccountStore().SequencerPopFront(mbox)
		if err != nil || hdr == nil || hdr.Hash != rotConf.Hash {
			t.Fatalf("expected rotConf at front of AuthRegistry mailbox, got (%v, %v)", hdr, err)
		}
		return actx
	}

	revKeyUnexp := chain.AuthExternalRevealStorageKey(unexpTarget)
	for _, badReveal := range [][]byte{{}, {0x01, 0x02}, bytes.Repeat([]byte{0xaa}, 33)} {
		stMS := stageRescueMS(func(ms *chain.MomentumStore) {
			if err := ms.GetAccountStore(types.AuthRegistryContract).SetStorage(revKeyUnexp[:], badReveal); err != nil {
				t.Fatal(err)
			}
		})
		actx := flushRotFirst(stMS)
		rTx, rErr, fErr := sup.VM().GenerateEmbeddedReceive(actx, rescueSend.Hash, ma6)
		if fErr == nil || !vmerr.IsInternalError(fErr) || rTx != nil {
			t.Fatalf("GenerateEmbeddedReceive(RescueWithPoKoS, corrupt [0x03] len=%d) = (tx=%v, rErr=%v, fErr=%v), want InternalError & tx=nil",
				len(badReveal), rTx, rErr, fErr)
		}
	}

	// Genuinely unknown exposure control: valid [0x04] seed cursor at LastSeededAddr < unexpTarget
	// MUST still produce a deterministic status=2 rollback block (tx != nil, fatalErr == nil)!
	var lowerSeeded types.Address
	lowerSeeded[0] = types.UserAddrByte
	lowerSeeded[19] = 0x01
	validCursor := chain.EncodeAuthSeedCursor(chain.AuthExternalSeedCursor{
		AnchorHeight:   5,
		NextOffset:     256,
		LastSeededAddr: lowerSeeded,
	})
	stMSUnseeded := stageRescueMS(func(ms *chain.MomentumStore) {
		if err := ms.GetAccountStore(types.AuthRegistryContract).SetStorage([]byte{chain.AuthRegistryPrefixSeedCursor}, validCursor[:]); err != nil {
			t.Fatal(err)
		}
	})
	actxUnseeded := flushRotFirst(stMSUnseeded)
	rbTx, rbCause, rbFatal := sup.VM().GenerateEmbeddedReceive(actxUnseeded, rescueSend.Hash, ma6)
	if rbFatal != nil || rbTx == nil || !errors.Is(rbCause, vmerr.ErrAuthUnknownExposure) || !bytes.Equal(rbTx.Block.Data, []byte{0, 0, 0, 0, 0, 0, 0, 2}) {
		t.Fatalf("GenerateEmbeddedReceive(RescueWithPoKoS, genuinely unseeded exposure) = (tx=%v, cause=%v, fatal=%v), want status=2 rollback",
			rbTx, rbCause, rbFatal)
	}

	// Part 11: Stored 32-byte small-order Ed25519 key in historical block (height 1 non-GenesisReceive)
	// whose SHA3-256 derives targetAddr MUST be rejected by crypto.ValidateEd25519PublicKey inside
	// ResolveLegacyEd25519Exposure while preserving chain.ErrCorruptEncoding so GenerateEmbeddedReceive
	// fails closed with tx == nil & vmerr.InternalError (never emitting a status=2 rollback block)!
	var smallOrderEdPK [32]byte
	smallOrderEdPK[0] = 0x01 // Ed25519 identity point (order 1, rejected by ValidateEd25519PublicKey)
	if vErr := crypto.ValidateEd25519PublicKey(smallOrderEdPK[:]); vErr == nil {
		t.Fatal("expected identity point to be rejected by ValidateEd25519PublicKey")
	}
	smallOrderAddr := types.PubKeyToAddress(smallOrderEdPK[:])
	smallPopIn := auth_registry.AuthPopInput{
		ChainIdentifier:       params.ChainIdentifier(),
		GenesisMomentumHash:   genHdr.Hash,
		OpByte:                auth_registry.AuthPopOpRescuePoKoS,
		TargetAddress:         smallOrderAddr,
		SenderAddress:         pqUserAddr,
		SenderHeight:          7,
		ExpectedRotationNonce: 0,
		PrevActivePubKeyHash:  types.ZeroHash,
		AlgId:                 crypto.AlgMLDSA44,
		NewPublicKeyRaw:       rescuePQ.PublicKeyWire()[1:],
	}
	smallDigest := auth_registry.AuthPopDigest(smallPopIn)
	smallPopSig, err := rescuePQ.SignBoundDeterministic(crypto.DomainAuthPopV3, smallDigest[:])
	if err != nil {
		t.Fatal(err)
	}
	smallRescueData, err := auth_registry.ABI().PackMethod("RescueWithPoKoS", smallOrderAddr, uint8(crypto.AlgMLDSA44), rescuePQ.PublicKeyWire()[1:], smallPopSig)
	if err != nil {
		t.Fatal(err)
	}
	smallRescueSend := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		PreviousHash:         rotConf.Hash,
		Height:               7,
		MomentumAcknowledged: ma6,
		Address:              pqUserAddr,
		ToAddress:            types.AuthRegistryContract,
		TokenStandard:        types.ZnnTokenStandard,
		Amount:               common.ZeroUint256(),
		Data:                 smallRescueData,
		ProofWitness:         []byte{crypto.AlgProofWHIRSha3V1, 0x00},
		FusedPlasma:          120_000,
	}
	smallRescueSend.Hash = smallRescueSend.ComputeHash()

	momOvSmall := storage.NewFlatOverlay(ms6.KVReader(), nil, nil)
	stMSSmall := chain.NewMomentumStoreOverlay(momOvSmall, nil, nil)
	histSmallBlk1 := &nom.AccountBlock{
		Version:         1,
		ChainIdentifier: params.ChainIdentifier(),
		BlockType:       nom.BlockTypeUserSend,
		Height:          1,
		Address:         smallOrderAddr,
		ToAddress:       pqUserAddr,
		TokenStandard:   types.ZnnTokenStandard,
		Amount:          common.ZeroUint256(),
		PublicKey:       smallOrderEdPK[:],
		Signature:       make([]byte, crypto.Ed25519SigSize),
	}
	histSmallBlk1.Hash = histSmallBlk1.ComputeHash()
	if err := stMSSmall.GetAccountStore(smallOrderAddr).SetFrontier(histSmallBlk1); err != nil {
		t.Fatal(err)
	}
	if _, _, expErr := auth_registry.ResolveLegacyEd25519Exposure(stMSSmall, nil, smallOrderAddr); !errors.Is(expErr, vmerr.ErrAuthUnknownExposure) || !errors.Is(expErr, chain.ErrCorruptEncoding) {
		t.Fatalf("ResolveLegacyEd25519Exposure(small-order historical PK) = %v, want ErrAuthUnknownExposure + ErrCorruptEncoding", expErr)
	}
	if err := stMSSmall.GetAccountStore(pqUserAddr).SetFrontier(smallRescueSend); err != nil {
		t.Fatal(err)
	}
	if err := stMSSmall.SetBlockConfirmationHeight(smallRescueSend.Hash, 6); err != nil {
		t.Fatal(err)
	}
	if err := stMSSmall.SetAccountHeaderByHash(smallRescueSend.Header()); err != nil {
		t.Fatal(err)
	}
	if err := stMSSmall.GetAccountMailbox(types.AuthRegistryContract).ConfirmSend(smallRescueSend); err != nil {
		t.Fatal(err)
	}
	actxSmall := flushRotFirst(stMSSmall)
	smTx, smCause, smFatal := sup.VM().GenerateEmbeddedReceive(actxSmall, smallRescueSend.Hash, ma6)
	if smFatal == nil || !vmerr.IsInternalError(smFatal) || smTx != nil {
		t.Fatalf("GenerateEmbeddedReceive(RescueWithPoKoS, small-order historical PK) = (tx=%v, cause=%v, fatal=%v), want InternalError & tx=nil",
			smTx, smCause, smFatal)
	}
}
