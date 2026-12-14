package rpc_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/chain/cache"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/consensus/election"
	"github.com/zenon-network/go-zenon/internal/consensus/engine"
	"github.com/zenon-network/go-zenon/internal/consensus/points"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/pow"
	"github.com/zenon-network/go-zenon/internal/rpc"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/storage/smt"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/pillar"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/plasma"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/spork"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/token"
	"github.com/zenon-network/go-zenon/internal/vm/supervisor"
	"github.com/zenon-network/go-zenon/internal/wallet"
)

// pqRPCTestParams returns Alphanet params with the PQ sporks enabled, which Alphanet
// leaves off.
func pqRPCTestParams(t *testing.T) *common.ProtocolParams {
	t.Helper()
	params, err := common.AlphanetParams().With(func(c *common.ProtocolParamsConfig) {
		c.Phase1ASporksEnabled = true
	})
	if err != nil {
		t.Fatalf("enable PQ sporks: %v", err)
	}
	return params
}

func TestPQ07StateProofEmbeddedAuthPillarAndPublishV2(t *testing.T) {
	params := pqRPCTestParams(t)
	genTs := uint64(params.Config().GenesisTimestampSec)
	producer := makeKey(1)
	alice := makeKey(41)

	pqKS, err := wallet.NewRandomPQSeedKeyStore(crypto.AlgMLDSA44)
	if err != nil {
		t.Fatalf("NewRandomPQSeedKeyStore: %v", err)
	}
	defer pqKS.Zeroize()
	pqAlice, err := pqKS.DerivePQForIndex(crypto.AlgMLDSA44, 0)
	if err != nil {
		t.Fatalf("DerivePQForIndex: %v", err)
	}
	defer pqAlice.Zeroize()

	nomEng := storage.NewMemEngine()
	nomStore, err := storage.NewVersionedStore(nomEng, storage.DefaultVersionedOptions())
	if err != nil {
		t.Fatalf("NewVersionedStore: %v", err)
	}
	cacheEng := storage.NewMemEngine()
	cc, err := cache.NewChainCache(cacheEng)
	if err != nil {
		t.Fatalf("NewChainCache: %v", err)
	}
	ap := chain.NewAccountPool(nomStore)
	mp, err := chain.NewMomentumPool(chain.MomentumPoolConfig{
		NomStore:    nomStore,
		ChainCache:  cc,
		AccountPool: ap,
		Params:      params,
	})
	if err != nil {
		t.Fatalf("NewMomentumPool: %v", err)
	}
	defer func() {
		_ = mp.Close()
		_ = cc.Close()
		_ = nomStore.Close()
	}()

	patch := storage.NewPatch()

	// Seed ZNN & QSR tokens.
	znnRaw, _ := token.ABI().PackVariable("tokenInfo",
		types.TokenContract, "Zenon", "ZNN", "zenon.network",
		common.FromUint64(10_000_000_000), common.FromUint64(100_000_000_000),
		uint8(8), true, true, true,
	)
	qsrRaw, _ := token.ABI().PackVariable("tokenInfo",
		types.TokenContract, "Quasar", "QSR", "zenon.network",
		common.FromUint64(50_000_000_000), common.FromUint64(500_000_000_000),
		uint8(8), true, true, true,
	)
	zk := token.TokenInfoKey(types.ZnnTokenStandard)
	qk := token.TokenInfoKey(types.QsrTokenStandard)
	patch.Put(contractStorageKey(types.TokenContract, zk[:]), znnRaw)
	patch.Put(contractStorageKey(types.TokenContract, qk[:]), qsrRaw)

	// Pre-activate StateRootSpork (0x09) and PQAccountsSpork (0x0a) + Phase-0 sporks in genesis!
	for _, spID := range []types.SporkId{
		types.AcceleratorSpork,
		types.HtlcSpork,
		types.BridgeAndLiquiditySpork,
		types.EmbeddedRefundSpork,
		types.DynamicPlasmaSpork,
		types.EpochRewardTermsSpork,
		types.PtlcSpork,
		types.Libp2pSpork,
		types.StateRootSpork,
		types.PQAccountsSpork,
	} {
		spRaw, sErr := spork.ABI().PackVariable("sporkInfo", types.Hash(spID), "pq-spork", "pq-spork", true, uint64(0))
		if sErr != nil {
			t.Fatalf("pack spork %s: %v", spID, sErr)
		}
		sk := spork.SporkInfoKey(spID)
		patch.Put(contractStorageKey(types.SporkContract, sk[:]), spRaw)
	}

	// Fund both classical alice and 0x02 pqAlice with ZNN + ample fused plasma.
	for _, addr := range []types.Address{alice.addr, pqAlice.Address} {
		balKey := make([]byte, 1+types.AddressSize+1+types.ZTSSize)
		balKey[0] = chain.PrefixMomentumAccountStore
		copy(balKey[1:], addr[:])
		balKey[1+types.AddressSize] = chain.PrefixAccountBalance
		copy(balKey[1+types.AddressSize+1:], types.ZnnTokenStandard[:])
		balBytes := common.FromUint64(5_000_000).ToBytes32()
		patch.Put(balKey, balBytes[:])

		znnMirror := make([]byte, 1+types.AddressSize)
		znnMirror[0] = chain.PrefixMomentumZnnBalance
		copy(znnMirror[1:], addr[:])
		patch.Put(znnMirror, balBytes[:])

		fusedRaw, _ := plasma.ABI().PackVariable("fusedAmount", common.FromUint64(5_000_000_000_000))
		fak := plasma.FusedAmountKey(addr)
		patch.Put(contractStorageKey(types.PlasmaContract, fak[:]), fusedRaw)
	}

	// Seed an active Pillar "AlphaPillar" with protocolVersion (v2) and PQ consensusKeys.
	piRaw, err := pillar.ABI().PackVariable("pillarInfo",
		"AlphaPillar", producer.addr, producer.addr, producer.addr,
		common.FromUint64(15_000*100_000_000), int64(genTs), int64(0),
		uint8(0), uint8(100), uint8(1),
	)
	if err != nil {
		t.Fatalf("pack pillarInfo: %v", err)
	}
	pik := pillar.PillarInfoKey("AlphaPillar")
	patch.Put(contractStorageKey(types.PillarContract, pik[:]), piRaw)

	pvRaw, err := pillar.ABI().PackVariable("pillarProtocolVersion", uint16(2), uint64(1), uint16(1), uint64(0))
	if err != nil {
		t.Fatalf("pack pillarProtocolVersion: %v", err)
	}
	pvk := pillar.PillarProtocolVersionKey("AlphaPillar")
	patch.Put(contractStorageKey(types.PillarContract, pvk[:]), pvRaw)

	ckRaw, err := pillar.ABI().PackVariable("pillarConsensusKeys",
		uint8(crypto.AlgMLDSA44), pqAlice.PublicKeyWire()[1:], []byte(nil), []byte(nil), []byte(nil), pqAlice.PublicKeyWire()[1:],
	)
	if err != nil {
		t.Fatalf("pack pillarConsensusKeys: %v", err)
	}
	ckk := pillar.PillarConsensusKeysKey("AlphaPillar")
	patch.Put(contractStorageKey(types.PillarContract, ckk[:]), ckRaw)

	genMom := &nom.Momentum{
		Version:         1,
		ChainIdentifier: params.ChainIdentifier(),
		Height:          1,
		TimestampUnix:   genTs,
		ChangesHash:     patch.PatchHash(),
		PublicKey:       append([]byte(nil), producer.pub...),
	}
	genMom.Hash = genMom.ComputeHash()
	sig1, _ := crypto.SignEd25519(producer.priv, genMom.Hash[:])
	genMom.Signature = sig1[:]
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: genMom},
		Changes:  patch,
	}); err != nil {
		t.Fatalf("commit genesis: %v", err)
	}

	// Commit Momentum Height 2 (Version 3) where StateRootSpork & PQAccountsSpork become active!
	view1 := nomStore.AcquireView()
	emptyPatch2 := storage.NewPatch()
	stagedSMT, stateRoot, err := mp.StateTree().StageFromLogicalReaderAndPatch(view1, emptyPatch2)
	view1.Release()
	if err != nil {
		t.Fatalf("StageFromLogicalReaderAndPatch: %v", err)
	}
	mom2 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    genMom.Hash,
		Height:          2,
		TimestampUnix:   genTs + 10,
		ChangesHash:     types.ZeroHash,
		NextFusionPrice: pow.MinResourcePrice,
		NextWorkPrice:   pow.MinResourcePrice,
		StateRoot:       stateRoot,
		PublicKey:       append([]byte(nil), producer.pub...),
	}
	mom2.Hash = mom2.ComputeHash()
	sig2, _ := crypto.SignEd25519(producer.priv, mom2.Hash[:])
	mom2.Signature = sig2[:]
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed:  &nom.DetailedMomentum{Momentum: mom2},
		Changes:   emptyPatch2,
		StagedSMT: stagedSMT,
	}); err != nil {
		t.Fatalf("commit v3 momentum 2: %v", err)
	}

	sup := supervisor.NewSupervisor(supervisor.SupervisorConfig{
		Params:     params,
		Registry:   supervisor.NewFullRegistry(params),
		ChainCache: cc,
	})
	consEng := storage.NewMemEngine()
	elStore, err := election.NewElectionStore(consEng, 16)
	if err != nil {
		t.Fatalf("NewElectionStore: %v", err)
	}
	ticker := election.NewTickerFromParams(params)
	ptStore, err := points.NewPointStore(consEng, elStore, ticker, nil, mp, 16)
	if err != nil {
		t.Fatalf("NewPointStore: %v", err)
	}
	dpos, err := engine.NewLegacyDposV1(elStore, ptStore, ticker, nil, nil, mp)
	if err != nil {
		t.Fatalf("NewLegacyDposV1: %v", err)
	}
	srv := rpc.NewServer(rpc.DefaultConfig(), rpc.Backend{
		MomentumPool: mp,
		AccountPool:  ap,
		ChainCache:   cc,
		Supervisor:   sup,
		Consensus:    dpos,
		Params:       params,
		Clock:        common.NewMockClock(time.Unix(int64(genTs)+30, 0)),
	})

	// 1. Verify ledger.getFrontierMomentum includes stateRoot on Momentum v3.
	rawFront, rpcErr := callRPC(t, srv.Dispatcher(), "ledger.getFrontierMomentum", []any{})
	if rpcErr != nil {
		t.Fatalf("getFrontierMomentum: %v", rpcErr)
	}
	var rpcMom struct {
		Version   uint64 `json:"version"`
		StateRoot string `json:"stateRoot"`
	}
	if err := json.Unmarshal(rawFront, &rpcMom); err != nil {
		t.Fatalf("unmarshal frontier momentum: %v", err)
	}
	if rpcMom.Version != 3 || rpcMom.StateRoot != stateRoot.String() {
		t.Fatalf("frontier momentum = %+v, want version=3 stateRoot=%s", rpcMom, stateRoot)
	}

	// 2. Verify ledger.getStateProof (both inclusion and non-inclusion) against stateRoot!
	znnLogicalKey := make([]byte, 1+types.AddressSize)
	znnLogicalKey[0] = chain.PrefixMomentumZnnBalance
	copy(znnLogicalKey[1:], pqAlice.Address[:])
	rawProofJSON, rpcErr := callRPC(t, srv.Dispatcher(), "ledger.getStateProof", []any{"0x" + hex.EncodeToString(znnLogicalKey)})
	if rpcErr != nil {
		t.Fatalf("ledger.getStateProof (inclusion): %v", rpcErr)
	}
	var spResp struct {
		Height    uint64 `json:"height"`
		StateRoot string `json:"stateRoot"`
		Value     string `json:"value"`
		Proof     string `json:"proof"`
		Exists    bool   `json:"exists"`
	}
	if err := json.Unmarshal(rawProofJSON, &spResp); err != nil {
		t.Fatalf("unmarshal state proof: %v", err)
	}
	if !spResp.Exists || spResp.StateRoot != stateRoot.String() {
		t.Fatalf("unexpected inclusion proof response: %+v", spResp)
	}
	valBytes, _ := base64.StdEncoding.DecodeString(spResp.Value)
	proofBytes, _ := base64.StdEncoding.DecodeString(spResp.Proof)
	if !smt.VerifySMTInclusionBytes(stateRoot, znnLogicalKey, valBytes, proofBytes) {
		t.Fatalf("smt.VerifySMTInclusionBytes failed on RPC state proof")
	}

	// Non-inclusion proof for an unfunded address.
	unfunded := makeKey(99).addr
	unfundedKey := make([]byte, 1+types.AddressSize)
	unfundedKey[0] = chain.PrefixMomentumZnnBalance
	copy(unfundedKey[1:], unfunded[:])
	rawNonInc, rpcErr := callRPC(t, srv.Dispatcher(), "ledger.getStateProof", []any{hex.EncodeToString(unfundedKey), uint64(2)})
	if rpcErr != nil {
		t.Fatalf("ledger.getStateProof (non-inclusion): %v", rpcErr)
	}
	var nonIncResp struct {
		Value  *string `json:"value"`
		Proof  string  `json:"proof"`
		Exists bool    `json:"exists"`
	}
	if err := json.Unmarshal(rawNonInc, &nonIncResp); err != nil {
		t.Fatalf("unmarshal non-inclusion proof: %v", err)
	}
	if nonIncResp.Exists || nonIncResp.Value != nil {
		t.Fatalf("expected non-inclusion proof Exists=false Value=null, got %+v", nonIncResp)
	}
	nonIncProofBytes, _ := base64.StdEncoding.DecodeString(nonIncResp.Proof)
	if !smt.VerifySMTNonInclusionBytes(stateRoot, unfundedKey, nonIncProofBytes) {
		t.Fatalf("smt.VerifySMTNonInclusionBytes failed on RPC state proof")
	}

	// 3. Verify embedded.auth.{getSecurityInfo, getExposureStatus, getAuthInfo}.
	rawSec, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getSecurityInfo", []any{})
	if rpcErr != nil {
		t.Fatalf("embedded.auth.getSecurityInfo: %v", rpcErr)
	}
	var secInfo struct {
		StateRootSporkActive          bool `json:"stateRootSporkActive"`
		PQAccountsSporkActive         bool `json:"pqAccountsSporkActive"`
		LegacyCryptoSunsetSporkActive bool `json:"legacyCryptoSunsetSporkActive"`
	}
	_ = json.Unmarshal(rawSec, &secInfo)
	if !secInfo.StateRootSporkActive || !secInfo.PQAccountsSporkActive || secInfo.LegacyCryptoSunsetSporkActive {
		t.Fatalf("unexpected embedded.auth.getSecurityInfo: %+v", secInfo)
	}

	rawExp, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getExposureStatus", []any{alice.addr.String()})
	if rpcErr != nil {
		t.Fatalf("embedded.auth.getExposureStatus: %v", rpcErr)
	}
	var expInfo struct {
		Status              string `json:"status"`
		HasExposedPublicKey bool   `json:"hasExposedPublicKey"`
	}
	_ = json.Unmarshal(rawExp, &expInfo)
	if expInfo.Status != "unexposed" || expInfo.HasExposedPublicKey {
		t.Fatalf("expected unexposed status for height-0 alice, got %+v", expInfo)
	}

	rawAuth, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getAuthInfo", []any{pqAlice.Address.String()})
	if rpcErr != nil {
		t.Fatalf("embedded.auth.getAuthInfo: %v", rpcErr)
	}
	var authInfo struct {
		HasRecord       bool   `json:"hasRecord"`
		ChainIdentifier uint64 `json:"chainIdentifier"`
	}
	_ = json.Unmarshal(rawAuth, &authInfo)
	if authInfo.HasRecord || authInfo.ChainIdentifier != params.ChainIdentifier() {
		t.Fatalf("unexpected initial authInfo: %+v", authInfo)
	}

	// 4. Verify embedded.pillar.{getProtocolVersion, getConsensusKeys}.
	rawPV, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.pillar.getProtocolVersion", []any{"AlphaPillar"})
	if rpcErr != nil {
		t.Fatalf("embedded.pillar.getProtocolVersion: %v", rpcErr)
	}
	var pvResp struct {
		Name       string `json:"name"`
		MaxVersion uint16 `json:"maxVersion"`
	}
	_ = json.Unmarshal(rawPV, &pvResp)
	if pvResp.Name != "AlphaPillar" || pvResp.MaxVersion != 2 {
		t.Fatalf("unexpected pillar protocol version: %+v", pvResp)
	}

	rawCK, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.pillar.getConsensusKeys", []any{"AlphaPillar"})
	if rpcErr != nil {
		t.Fatalf("embedded.pillar.getConsensusKeys: %v", rpcErr)
	}
	var ckResp struct {
		ConsensusAlgId uint8 `json:"consensusAlgId"`
	}
	_ = json.Unmarshal(rawCK, &ckResp)
	if ckResp.ConsensusAlgId != crypto.AlgMLDSA44 {
		t.Fatalf("unexpected pillar consensus keys: %+v", ckResp)
	}

	// 5. Publish an AccountBlock v2 signed with ML-DSA-44 (0x02 PQ address) over ledger.publishRawTransaction!
	v2Send := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		Height:               1,
		MomentumAcknowledged: mom2.Identifier(),
		Address:              pqAlice.Address,
		ToAddress:            alice.addr,
		Amount:               common.FromUint64(250),
		TokenStandard:        types.ZnnTokenStandard,
		FusedPlasma:          120_000,
	}
	v2Send.PublicKey = pqAlice.PublicKeyWire()
	v2Send.Signature = make([]byte, crypto.WireMLDSA44SigSize)
	v2Send.Signature[0] = crypto.AlgMLDSA44
	basePlasma, err := pow.GetBasePlasmaForAccountBlock(v2Send, uint64(pow.SporkBitStateRoot|pow.SporkBitPQAccounts))
	if err != nil {
		t.Fatalf("GetBasePlasmaForAccountBlock: %v", err)
	}
	v2Send.BasePlasma = basePlasma
	v2Send.FusedPlasma = basePlasma
	v2Send.TotalPlasma = v2Send.FusedPlasma
	v2Send.Hash = v2Send.ComputeHash()
	pubW, sigW, err := wallet.SignAccountBlockHashV2(pqAlice, v2Send.Hash)
	if err != nil {
		t.Fatalf("SignAccountBlockHashV2: %v", err)
	}
	v2Send.PublicKey = pubW
	v2Send.Signature = sigW

	wireJSON := rpc.ToRPCAccountBlock(v2Send, nil, params, false)
	if _, rpcErr := callRPC(t, srv.Dispatcher(), "ledger.publishRawTransaction", []any{wireJSON}); rpcErr != nil {
		t.Fatalf("ledger.publishRawTransaction (AccountBlock v2 ML-DSA-44): %v", rpcErr)
	}

	// 6. Verify v1 Momentum JSON omits "stateRoot" completely while 33B SLH-DSA-128s derives 0x02 Producer (LOW-1, LOW-6).
	v1MomJSON, err := json.Marshal(rpc.ToRPCMomentum(genMom))
	if err != nil {
		t.Fatalf("json.Marshal v1 RPCMomentum: %v", err)
	}
	if bytes.Contains(v1MomJSON, []byte(`"stateRoot"`)) {
		t.Fatalf("Version 1 RPCMomentum unexpectedly emitted stateRoot: %s", v1MomJSON)
	}
	slhKS, err := wallet.NewRandomPQSeedKeyStore(crypto.AlgSLHDSA128s)
	if err != nil {
		t.Fatalf("NewRandomPQSeedKeyStore(SLH-DSA-128s): %v", err)
	}
	defer slhKS.Zeroize()
	slhKP, err := slhKS.DerivePQForIndex(crypto.AlgSLHDSA128s, 0)
	if err != nil {
		t.Fatalf("DerivePQForIndex(SLH-DSA-128s): %v", err)
	}
	defer slhKP.Zeroize()
	slhMom := &nom.Momentum{
		Version:   3,
		Height:    5,
		PublicKey: slhKP.PublicKeyWire(), // 33 bytes ([0x03] || pk32)
		StateRoot: stateRoot,
	}
	if gotProd := rpc.ToRPCMomentum(slhMom).Producer; gotProd != slhKP.Address.String() {
		t.Fatalf("SLH-DSA-128s ToRPCMomentum Producer = %s, want %s", gotProd, slhKP.Address)
	}

	// 7. Verify AuthRegistry-rotated 0x00 Pillar sealing Momentum v3 resolves its 0x00 Producer via Consensus!
	view2 := nomStore.AcquireView()
	emptyPatch3 := storage.NewPatch()
	stagedSMT3, stateRoot3, err := mp.StateTree().StageFromLogicalReaderAndPatch(view2, emptyPatch3)
	view2.Release()
	if err != nil {
		t.Fatalf("StageFromLogicalReaderAndPatch 3: %v", err)
	}
	mom3 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    mom2.Hash,
		Height:          3,
		TimestampUnix:   genTs + 20,
		ChangesHash:     types.ZeroHash,
		NextFusionPrice: pow.MinResourcePrice,
		NextWorkPrice:   pow.MinResourcePrice,
		StateRoot:       stateRoot3,
		PublicKey:       pqAlice.PublicKeyWire(),
	}
	mom3.Hash = mom3.ComputeHash()
	_, mom3Sig, err := wallet.SignMomentumHashV3(pqAlice, mom3.Hash)
	if err != nil {
		t.Fatalf("SignMomentumHashV3: %v", err)
	}
	mom3.Signature = mom3Sig
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed:  &nom.DetailedMomentum{Momentum: mom3},
		Changes:   emptyPatch3,
		StagedSMT: stagedSMT3,
	}); err != nil {
		t.Fatalf("commit rotated v3 momentum 3: %v", err)
	}
	rawMom3, rpcErr := callRPC(t, srv.Dispatcher(), "ledger.getMomentumByHash", []any{mom3.Hash.String()})
	if rpcErr != nil {
		t.Fatalf("getMomentumByHash(mom3): %v", rpcErr)
	}
	var rpcMom3 struct {
		Producer string `json:"producer"`
	}
	_ = json.Unmarshal(rawMom3, &rpcMom3)
	if rpcMom3.Producer != producer.addr.String() {
		t.Fatalf("rotated 0x00 Pillar Momentum v3 Producer = %s, want %s", rpcMom3.Producer, producer.addr)
	}

	// 8. Verify embedded.plasma.getRequiredPoWForAccountBlock on v2 WITHOUT signature synthesizes suite dummy sig (LOW-5).
	rawPoW, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   2,
		"address":   pqAlice.Address.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": alice.addr.String(),
		"publicKey": rpc.NullableB64Bytes(pqAlice.PublicKeyWire()),
	}})
	if rpcErr != nil {
		t.Fatalf("getRequiredPoWForAccountBlock v2 without signature: %v", rpcErr)
	}
	var powResp struct {
		BasePlasma uint64 `json:"basePlasma"`
	}
	_ = json.Unmarshal(rawPoW, &powResp)
	if powResp.BasePlasma != basePlasma {
		t.Fatalf("v2 getRequiredPoWForAccountBlock without signature basePlasma = %d, want %d", powResp.BasePlasma, basePlasma)
	}

	// 9. Verify ParseIncomingAccountBlockJSON round-trips proofWitness and equiXSolution (LOW-6).
	v2WithProof := v2Send.Copy()
	v2WithProof.ProofWitness = bytes.Repeat([]byte{0xcd}, 128)
	v2WithProof.EquiXSolution = bytes.Repeat([]byte{0xef}, 16)
	marshaledV2, err := json.Marshal(rpc.ToRPCAccountBlock(v2WithProof, nil, params, false))
	if err != nil {
		t.Fatalf("json.Marshal v2WithProof: %v", err)
	}
	parsedV2, err := rpc.ParseIncomingAccountBlockJSON(marshaledV2)
	if err != nil {
		t.Fatalf("ParseIncomingAccountBlockJSON: %v", err)
	}
	if !bytes.Equal(parsedV2.ProofWitness, v2WithProof.ProofWitness) || !bytes.Equal(parsedV2.EquiXSolution, v2WithProof.EquiXSolution) {
		t.Fatalf("ParseIncomingAccountBlockJSON failed to round-trip ProofWitness/EquiXSolution")
	}
}

type tier4FaultEngine struct {
	inner              storage.KVEngine
	failSuffix         atomic.Pointer[[]byte]
	failNotFoundSuffix atomic.Pointer[[]byte]
}

type tier4FaultSnapshot struct {
	inner storage.KVSnapshot
	eng   *tier4FaultEngine
}

func (e *tier4FaultEngine) shouldFail(key []byte) bool {
	suf := e.failSuffix.Load()
	return suf != nil && len(*suf) > 0 && bytes.HasSuffix(key, *suf)
}

func (e *tier4FaultEngine) shouldFailNotFound(key []byte) bool {
	suf := e.failNotFoundSuffix.Load()
	return suf != nil && len(*suf) > 0 && bytes.HasSuffix(key, *suf)
}

func (e *tier4FaultEngine) Get(key []byte) ([]byte, io.Closer, error) {
	if e.shouldFail(key) {
		return nil, nil, errors.New("injected tier4 kv read failure")
	}
	if e.shouldFailNotFound(key) {
		return nil, nil, storage.ErrNotFound
	}
	return e.inner.Get(key)
}

func (e *tier4FaultEngine) NewIter(lower, upper []byte) (storage.KVIterator, error) {
	return e.inner.NewIter(lower, upper)
}

func (e *tier4FaultEngine) NewSnapshot() storage.KVSnapshot {
	return &tier4FaultSnapshot{inner: e.inner.NewSnapshot(), eng: e}
}

func (e *tier4FaultEngine) NewBatch() storage.KVBatch       { return e.inner.NewBatch() }
func (e *tier4FaultEngine) Compact(start, end []byte) error { return e.inner.Compact(start, end) }
func (e *tier4FaultEngine) Flush() error                    { return e.inner.Flush() }
func (e *tier4FaultEngine) Close() error                    { return e.inner.Close() }
func (s *tier4FaultSnapshot) Close() error                  { return s.inner.Close() }
func (s *tier4FaultSnapshot) NewIter(l, u []byte) (storage.KVIterator, error) {
	return s.inner.NewIter(l, u)
}
func (s *tier4FaultSnapshot) Get(key []byte) ([]byte, io.Closer, error) {
	if s.eng.shouldFail(key) {
		return nil, nil, errors.New("injected tier4 snapshot read failure")
	}
	if s.eng.shouldFailNotFound(key) {
		return nil, nil, storage.ErrNotFound
	}
	return s.inner.Get(key)
}

func TestTier4RPCPlasmaAuthAndPublishHardening(t *testing.T) {
	params := pqRPCTestParams(t)
	genTs := uint64(params.Config().GenesisTimestampSec)
	producer := makeKey(11)
	fundedUnrevealedEd := makeKey(42)
	unfundedUnrevealedEd := makeKey(43)
	pendingOnlyEd := makeKey(44)
	recipient := makeKey(45)

	pqKS, err := wallet.NewRandomPQSeedKeyStore(crypto.AlgMLDSA44)
	if err != nil {
		t.Fatalf("NewRandomPQSeedKeyStore: %v", err)
	}
	defer pqKS.Zeroize()
	unfundedPQ, err := pqKS.DerivePQForIndex(crypto.AlgMLDSA44, 0)
	if err != nil {
		t.Fatalf("DerivePQForIndex(0): %v", err)
	}
	defer unfundedPQ.Zeroize()
	pendingDestPQ, err := pqKS.DerivePQForIndex(crypto.AlgMLDSA44, 1)
	if err != nil {
		t.Fatalf("DerivePQForIndex(1): %v", err)
	}
	defer pendingDestPQ.Zeroize()

	faultEng := &tier4FaultEngine{inner: storage.NewMemEngine()}
	nomStore, err := storage.NewVersionedStore(faultEng, storage.DefaultVersionedOptions())
	if err != nil {
		t.Fatalf("NewVersionedStore: %v", err)
	}
	cc, err := cache.NewChainCache(storage.NewMemEngine())
	if err != nil {
		t.Fatalf("NewChainCache: %v", err)
	}
	ap := chain.NewAccountPool(nomStore)
	mp, err := chain.NewMomentumPool(chain.MomentumPoolConfig{
		NomStore:    nomStore,
		ChainCache:  cc,
		AccountPool: ap,
		Params:      params,
	})
	if err != nil {
		t.Fatalf("NewMomentumPool: %v", err)
	}
	defer func() {
		_ = mp.Close()
		_ = cc.Close()
		_ = nomStore.Close()
	}()

	patch := storage.NewPatch()
	znnRaw, _ := token.ABI().PackVariable("tokenInfo",
		types.TokenContract, "Zenon", "ZNN", "zenon.network",
		common.FromUint64(10_000_000_000), common.FromUint64(100_000_000_000),
		uint8(8), true, true, true,
	)
	qsrRaw, _ := token.ABI().PackVariable("tokenInfo",
		types.TokenContract, "Quasar", "QSR", "zenon.network",
		common.FromUint64(50_000_000_000), common.FromUint64(500_000_000_000),
		uint8(8), true, true, true,
	)
	zk := token.TokenInfoKey(types.ZnnTokenStandard)
	qk := token.TokenInfoKey(types.QsrTokenStandard)
	patch.Put(contractStorageKey(types.TokenContract, zk[:]), znnRaw)
	patch.Put(contractStorageKey(types.TokenContract, qk[:]), qsrRaw)

	// Activate Phase-0 sporks at EH=0, StateRootSpork & PQAccountsSpork at EH=3,
	// and LegacyCryptoSunsetSpork at EH=4 so height 2 tests the EH-1 boundary!
	for _, spID := range []types.SporkId{
		types.AcceleratorSpork,
		types.HtlcSpork,
		types.BridgeAndLiquiditySpork,
		types.EmbeddedRefundSpork,
		types.DynamicPlasmaSpork,
		types.EpochRewardTermsSpork,
		types.PtlcSpork,
		types.Libp2pSpork,
	} {
		spRaw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(spID), "p0", "p0", true, uint64(0))
		sk := spork.SporkInfoKey(spID)
		patch.Put(contractStorageKey(types.SporkContract, sk[:]), spRaw)
	}
	for _, spec := range []struct {
		id types.SporkId
		eh uint64
	}{
		{types.StateRootSpork, 3},
		{types.PQAccountsSpork, 3},
		{types.LegacyCryptoSunsetSpork, 5},
	} {
		spRaw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(spec.id), "pq", "pq", true, spec.eh)
		sk := spork.SporkInfoKey(spec.id)
		patch.Put(contractStorageKey(types.SporkContract, sk[:]), spRaw)
	}

	// Fund accounts: fundedUnrevealedEd gets 100 QSR fused; unfunded accounts get 0 QSR fused.
	for _, spec := range []struct {
		addr     types.Address
		fusedQSR uint64
	}{
		{fundedUnrevealedEd.addr, 100 * 100_000_000},
		{unfundedUnrevealedEd.addr, 0},
		{unfundedPQ.Address, 0},
		{pendingOnlyEd.addr, 100 * 100_000_000},
	} {
		balKey := make([]byte, 1+types.AddressSize+1+types.ZTSSize)
		balKey[0] = chain.PrefixMomentumAccountStore
		copy(balKey[1:], spec.addr[:])
		balKey[1+types.AddressSize] = chain.PrefixAccountBalance
		copy(balKey[1+types.AddressSize+1:], types.ZnnTokenStandard[:])
		balBytes := common.FromUint64(5_000_000).ToBytes32()
		patch.Put(balKey, balBytes[:])
		if spec.fusedQSR > 0 {
			fusedRaw, _ := plasma.ABI().PackVariable("fusedAmount", common.FromUint64(spec.fusedQSR))
			fak := plasma.FusedAmountKey(spec.addr)
			patch.Put(contractStorageKey(types.PlasmaContract, fak[:]), fusedRaw)
		}
	}

	// Seed a pending-only AuthRecord on pendingOnlyEd (ActiveAlgId == 0, PendingEffectiveHeight == 50).
	pendingRawPub := pendingDestPQ.PublicKeyWire()[1:]
	pendingRec := chain.AuthRecord{
		PendingAlgId:           crypto.AlgMLDSA44,
		PendingPublicKey:       pendingRawPub,
		PendingEffectiveHeight: 50,
		RotationNonce:          1,
	}
	encRec, err := chain.EncodeAuthRecord(pendingRec)
	if err != nil {
		t.Fatalf("EncodeAuthRecord: %v", err)
	}
	recKey := chain.AuthRecordStorageKey(pendingOnlyEd.addr)
	patch.Put(contractStorageKey(types.AuthRegistryContract, recKey[:]), encRec)

	genMom := &nom.Momentum{
		Version:         1,
		ChainIdentifier: params.ChainIdentifier(),
		Height:          1,
		TimestampUnix:   genTs,
		ChangesHash:     patch.PatchHash(),
		PublicKey:       append([]byte(nil), producer.pub...),
	}
	genMom.Hash = genMom.ComputeHash()
	sig1, _ := crypto.SignEd25519(producer.priv, genMom.Hash[:])
	genMom.Signature = sig1[:]
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: genMom},
		Changes:  patch,
	}); err != nil {
		t.Fatalf("commit genesis: %v", err)
	}

	// Commit Momentum 2 (v1, frontierH == 2 == EH_StateRoot - 1; nextIncH == 3 == EH_StateRoot).
	emptyPatch2 := storage.NewPatch()
	mom2 := &nom.Momentum{
		Version:       1,
		PreviousHash:  genMom.Hash,
		Height:        2,
		TimestampUnix: genTs + 10,
		ChangesHash:   types.ZeroHash,
		PublicKey:     append([]byte(nil), producer.pub...),
	}
	mom2.Hash = mom2.ComputeHash()
	sig2, _ := crypto.SignEd25519(producer.priv, mom2.Hash[:])
	mom2.Signature = sig2[:]
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: mom2},
		Changes:  emptyPatch2,
	}); err != nil {
		t.Fatalf("commit momentum 2: %v", err)
	}

	sup := supervisor.NewSupervisor(supervisor.SupervisorConfig{
		Params:     params,
		Registry:   supervisor.NewFullRegistry(params),
		ChainCache: cc,
	})
	// Leave SubmitTx nil so publishRawTransaction exercises the direct-Supervisor NewStoreContext path (T4-03).
	srv := rpc.NewServer(rpc.DefaultConfig(), rpc.Backend{
		MomentumPool: mp,
		AccountPool:  ap,
		ChainCache:   cc,
		Supervisor:   sup,
		Params:       params,
		Clock:        common.NewMockClock(time.Unix(int64(genTs)+40, 0)),
	})

	// 1. At frontierH == 2 (EH_StateRoot - 1):
	//    - getSecurityInfo reports frontier StateRoot/PQAccounts false and nextInclusion StateRoot/PQAccounts true (T4-02).
	//    - getRequiredPoWForAccountBlock evaluates acknowledged-height sporkMask (frontierH=2), rejecting SetMaxProtocolVersion
	//      so it stays 100% consistent with Supervisor's MomentumAcknowledged.Height VM evaluation (T4-01).
	rawSec2, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getSecurityInfo", []any{})
	if rpcErr != nil {
		t.Fatalf("getSecurityInfo at height 2: %v", rpcErr)
	}
	var sec2 struct {
		StateRootSporkActive                             bool `json:"stateRootSporkActive"`
		PQAccountsSporkActive                            bool `json:"pqAccountsSporkActive"`
		LegacyCryptoSunsetSporkActive                    bool `json:"legacyCryptoSunsetSporkActive"`
		NextInclusionStateRootSporkActive                bool `json:"nextInclusionStateRootSporkActive"`
		NextInclusionPQAccountsSporkActive               bool `json:"nextInclusionPQAccountsSporkActive"`
		NextInclusionLegacyCryptoSunsetSporkActive       bool `json:"nextInclusionLegacyCryptoSunsetSporkActive"`
		NextContractReceiveLegacyCryptoSunsetSporkActive bool `json:"nextContractReceiveLegacyCryptoSunsetSporkActive"`
	}
	if err := json.Unmarshal(rawSec2, &sec2); err != nil {
		t.Fatalf("unmarshal sec2: %v", err)
	}
	if sec2.StateRootSporkActive || sec2.PQAccountsSporkActive || sec2.LegacyCryptoSunsetSporkActive ||
		!sec2.NextInclusionStateRootSporkActive || !sec2.NextInclusionPQAccountsSporkActive || sec2.NextInclusionLegacyCryptoSunsetSporkActive {
		t.Fatalf("unexpected height-2 getSecurityInfo flags: %+v", sec2)
	}

	setMaxData, _ := pillar.ABI().PackMethod("SetMaxProtocolVersion", uint16(2))
	if _, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   1,
		"address":   fundedUnrevealedEd.addr.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": types.PillarContract.String(),
		"data":      rpc.B64Bytes(setMaxData),
	}}); rpcErr == nil {
		t.Fatal("expected getRequiredPoWForAccountBlock for SetMaxProtocolVersion to fail at acknowledged height 2 < EH_StateRoot(3)")
	}

	// Commit Momentum 3 (v3, frontierH == 3 == EH_StateRoot & EH_PQAccounts, and EH_Sunset - 1!).
	view2 := nomStore.AcquireView()
	emptyPatch3 := storage.NewPatch()
	stagedSMT3, stateRoot3, err := mp.StateTree().StageFromLogicalReaderAndPatch(view2, emptyPatch3)
	view2.Release()
	if err != nil {
		t.Fatalf("StageFromLogicalReaderAndPatch: %v", err)
	}
	mom3 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    mom2.Hash,
		Height:          3,
		TimestampUnix:   genTs + 20,
		ChangesHash:     types.ZeroHash,
		NextFusionPrice: pow.MinResourcePrice,
		NextWorkPrice:   pow.MinResourcePrice,
		StateRoot:       stateRoot3,
		PublicKey:       append([]byte(nil), producer.pub...),
	}
	mom3.Hash = mom3.ComputeHash()
	sig3, _ := crypto.SignEd25519(producer.priv, mom3.Hash[:])
	mom3.Signature = sig3[:]
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed:  &nom.DetailedMomentum{Momentum: mom3},
		Changes:   emptyPatch3,
		StagedSMT: stagedSMT3,
	}); err != nil {
		t.Fatalf("commit momentum 3: %v", err)
	}

	// 2. At frontierH == 3 (EH_StateRoot & EH_PQAccounts active; nextIncH=4 < EH_Sunset=5; nextRecvH=5 == EH_Sunset!):
	rawSec3, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getSecurityInfo", []any{})
	if rpcErr != nil {
		t.Fatalf("getSecurityInfo at height 3: %v", rpcErr)
	}
	if err := json.Unmarshal(rawSec3, &sec2); err != nil {
		t.Fatalf("unmarshal sec3: %v", err)
	}
	if !sec2.StateRootSporkActive || !sec2.PQAccountsSporkActive ||
		sec2.LegacyCryptoSunsetSporkActive || sec2.NextInclusionLegacyCryptoSunsetSporkActive ||
		!sec2.NextContractReceiveLegacyCryptoSunsetSporkActive {
		t.Fatalf("unexpected height-3 (EH_Sunset-2) getSecurityInfo flags: %+v", sec2)
	}

	// 3. T4-01: First-reveal unrevealed 0x00 Ed25519 v2 getRequiredPoWForAccountBlock without PublicKey or Signature:
	//    - Funded (>= 21,034 plasma): synthesizes 33B PublicKey + 65B Signature -> BasePlasma = 21,034, RequiredDifficulty = 0.
	//    - Unfunded (0 plasma): mining required -> automatically adds 16B EquiXSolution (+272 plasma) -> BasePlasma = 21,306!
	var quote struct {
		AvailablePlasma     uint64 `json:"availablePlasma"`
		BasePlasma          uint64 `json:"basePlasma"`
		RequiredDifficulty  uint64 `json:"requiredDifficulty"`
		RequiredFusedPlasma uint64 `json:"requiredFusedPlasma"`
	}
	rawFundedQuote, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   2,
		"address":   fundedUnrevealedEd.addr.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": recipient.addr.String(),
	}})
	if rpcErr != nil {
		t.Fatalf("funded unrevealed 0x00 v2 quote: %v", rpcErr)
	}
	_ = json.Unmarshal(rawFundedQuote, &quote)
	if quote.BasePlasma != 21_034 || quote.RequiredFusedPlasma != 21_034 || quote.RequiredDifficulty != 0 {
		t.Fatalf("funded unrevealed 0x00 v2 quote = %+v, want base=21034 reqFused=21034 diff=0", quote)
	}

	rawUnfundedEdQuote, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   2,
		"address":   unfundedUnrevealedEd.addr.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": recipient.addr.String(),
	}})
	if rpcErr != nil {
		t.Fatalf("unfunded unrevealed 0x00 v2 quote: %v", rpcErr)
	}
	_ = json.Unmarshal(rawUnfundedEdQuote, &quote)
	if quote.BasePlasma != 21_306 || quote.RequiredFusedPlasma != 21_306 || quote.RequiredDifficulty != 21_306*pow.PoWDifficultyPerPlasma {
		t.Fatalf("unfunded unrevealed 0x00 v2 quote = %+v, want base=21306 diff=%d", quote, 21_306*pow.PoWDifficultyPerPlasma)
	}

	// Signature-only first-reveal 0x00 Ed25519 v2 probes (PublicKey omitted, Signature supplied) MUST also infer the
	// mandatory 33-byte wire PublicKey and quote 21,034 funded / 21,306 mined instead of 21,000!
	dummyEdSig := make([]byte, 1+crypto.Ed25519SigSize)
	dummyEdSig[0] = crypto.AlgEd25519
	rawSigOnlyFunded, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   2,
		"address":   fundedUnrevealedEd.addr.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": recipient.addr.String(),
		"signature": rpc.NullableB64Bytes(dummyEdSig),
	}})
	if rpcErr != nil {
		t.Fatalf("signature-only funded unrevealed 0x00 v2 quote: %v", rpcErr)
	}
	_ = json.Unmarshal(rawSigOnlyFunded, &quote)
	if quote.BasePlasma != 21_034 || quote.RequiredFusedPlasma != 21_034 || quote.RequiredDifficulty != 0 {
		t.Fatalf("signature-only funded unrevealed 0x00 v2 quote = %+v, want base=21034 reqFused=21034 diff=0", quote)
	}

	rawSigOnlyUnfunded, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   2,
		"address":   unfundedUnrevealedEd.addr.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": recipient.addr.String(),
		"signature": rpc.NullableB64Bytes(dummyEdSig),
	}})
	if rpcErr != nil {
		t.Fatalf("signature-only unfunded unrevealed 0x00 v2 quote: %v", rpcErr)
	}
	_ = json.Unmarshal(rawSigOnlyUnfunded, &quote)
	if quote.BasePlasma != 21_306 || quote.RequiredFusedPlasma != 21_306 || quote.RequiredDifficulty != 21_306*pow.PoWDifficultyPerPlasma {
		t.Fatalf("signature-only unfunded unrevealed 0x00 v2 quote = %+v, want base=21306 diff=%d", quote, 21_306*pow.PoWDifficultyPerPlasma)
	}

	// Unfunded 0x02 ML-DSA-44 v2 quote must also include +272 EquiXSolution surcharge in BasePlasma and RequiredDifficulty.
	noEqProbe := &nom.AccountBlock{
		Version:   2,
		Address:   unfundedPQ.Address,
		ToAddress: recipient.addr,
		BlockType: nom.BlockTypeUserSend,
		PublicKey: unfundedPQ.PublicKeyWire(),
		Signature: make([]byte, crypto.WireMLDSA44SigSize),
	}
	noEqProbe.Signature[0] = crypto.AlgMLDSA44
	baseNoEq, err := pow.GetBasePlasmaForAccountBlock(noEqProbe, uint64(pow.SporkBitDynamicPlasma|pow.SporkBitStateRoot|pow.SporkBitPQAccounts))
	if err != nil {
		t.Fatalf("GetBasePlasmaForAccountBlock(noEqProbe): %v", err)
	}
	rawUnfundedPQQuote, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   2,
		"address":   unfundedPQ.Address.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": recipient.addr.String(),
		"publicKey": rpc.NullableB64Bytes(unfundedPQ.PublicKeyWire()),
	}})
	if rpcErr != nil {
		t.Fatalf("unfunded 0x02 ML-DSA-44 v2 quote: %v", rpcErr)
	}
	_ = json.Unmarshal(rawUnfundedPQQuote, &quote)
	wantPQBase := baseNoEq + uint64(crypto.EquiXSolutionSize)*pow.ABWitnessBytePlasma
	if quote.BasePlasma != wantPQBase || quote.RequiredDifficulty != wantPQBase*pow.PoWDifficultyPerPlasma {
		t.Fatalf("unfunded 0x02 v2 quote = %+v, want base=%d diff=%d", quote, wantPQBase, wantPQBase*pow.PoWDifficultyPerPlasma)
	}

	// 4. T4-02: Pending-only AuthRecord without [0x09] cached key MUST report HasRecord=true, PublicKeyCached=false!
	rawPendingInfo, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getAuthInfo", []any{pendingOnlyEd.addr.String()})
	if rpcErr != nil {
		t.Fatalf("getAuthInfo(pendingOnlyEd): %v", rpcErr)
	}
	var authInfo struct {
		HasRecord       bool    `json:"hasRecord"`
		PublicKeyCached bool    `json:"publicKeyCached"`
		CachedPublicKey *string `json:"cachedPublicKey"`
	}
	if err := json.Unmarshal(rawPendingInfo, &authInfo); err != nil {
		t.Fatalf("unmarshal pendingOnlyEd authInfo: %v", err)
	}
	if !authInfo.HasRecord || authInfo.PublicKeyCached || authInfo.CachedPublicKey != nil {
		t.Fatalf("pending-only AuthRecord getAuthInfo = %+v, want hasRecord=true publicKeyCached=false cachedPublicKey=nil", authInfo)
	}

	// 5. T4-03 & T4-02: Publish a v2 UserSend via direct-Supervisor publishRawTransaction (SubmitTx == nil)
	//    and verify uncommitted AccountPool [0x09] CachedPublicKey bytes are populated in getAuthInfo!
	v2Send := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		Height:               1,
		MomentumAcknowledged: mom3.Identifier(),
		Address:              fundedUnrevealedEd.addr,
		ToAddress:            recipient.addr,
		Amount:               common.FromUint64(100),
		TokenStandard:        types.ZnnTokenStandard,
		FusedPlasma:          21_034,
		PublicKey:            append([]byte{crypto.AlgEd25519}, fundedUnrevealedEd.pub...),
	}
	v2Send.Hash = v2Send.ComputeHash()
	boundDig, err := crypto.BoundSigningDigest(crypto.DomainAccountBlockV2, v2Send.PublicKey, v2Send.Hash[:])
	if err != nil {
		t.Fatalf("BoundSigningDigest: %v", err)
	}
	edSig, _ := crypto.SignEd25519(fundedUnrevealedEd.priv, boundDig[:])
	v2Send.Signature = append([]byte{crypto.AlgEd25519}, edSig[:]...)

	if _, rpcErr := callRPC(t, srv.Dispatcher(), "ledger.publishRawTransaction", []any{rpc.ToRPCAccountBlock(v2Send, nil, params, false)}); rpcErr != nil {
		t.Fatalf("publishRawTransaction (direct Supervisor NewStoreContext): %v", rpcErr)
	}

	rawUncommInfo, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getAuthInfo", []any{fundedUnrevealedEd.addr.String()})
	if rpcErr != nil {
		t.Fatalf("getAuthInfo(fundedUnrevealedEd after uncommitted reveal): %v", rpcErr)
	}
	authInfo = struct {
		HasRecord       bool    `json:"hasRecord"`
		PublicKeyCached bool    `json:"publicKeyCached"`
		CachedPublicKey *string `json:"cachedPublicKey"`
	}{}
	if err := json.Unmarshal(rawUncommInfo, &authInfo); err != nil {
		t.Fatalf("unmarshal uncommitted reveal authInfo: %v", err)
	}
	if !authInfo.PublicKeyCached || authInfo.CachedPublicKey == nil {
		t.Fatalf("uncommitted reveal getAuthInfo missing CachedPublicKey bytes: %+v", authInfo)
	}
	gotCachedBytes, err := base64.StdEncoding.DecodeString(*authInfo.CachedPublicKey)
	if err != nil || !bytes.Equal(gotCachedBytes, v2Send.PublicKey) {
		t.Fatalf("CachedPublicKey decoded = %x (err=%v), want %x", gotCachedBytes, err, v2Send.PublicKey)
	}

	// Also verify deferred negative-amount probe in publishRawTransaction executes cleanly via NewStoreContext.
	negWire := rpc.ToRPCAccountBlock(v2Send, nil, params, false)
	negMapBytes, _ := json.Marshal(negWire)
	var negMap map[string]any
	_ = json.Unmarshal(negMapBytes, &negMap)
	negMap["height"] = uint64(2)
	negMap["previousHash"] = v2Send.Hash.String()
	negMap["amount"] = "-1"
	if _, rpcErr := callRPC(t, srv.Dispatcher(), "ledger.publishRawTransaction", []any{negMap}); rpcErr == nil {
		t.Fatal("expected negative amount publishRawTransaction to fail")
	}

	// Commit Momentum 4 (frontierH == 4 == EH_Sunset - 1) and verify nextInclusionLegacyCryptoSunsetSporkActive flips true while frontier stays false!
	view3 := nomStore.AcquireView()
	emptyPatch4 := storage.NewPatch()
	stagedSMT4, stateRoot4, err := mp.StateTree().StageFromLogicalReaderAndPatch(view3, emptyPatch4)
	view3.Release()
	if err != nil {
		t.Fatalf("StageFromLogicalReaderAndPatch(4): %v", err)
	}
	mom4 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    mom3.Hash,
		Height:          4,
		TimestampUnix:   genTs + 30,
		ChangesHash:     types.ZeroHash,
		NextFusionPrice: pow.MinResourcePrice,
		NextWorkPrice:   pow.MinResourcePrice,
		StateRoot:       stateRoot4,
		PublicKey:       append([]byte(nil), producer.pub...),
	}
	mom4.Hash = mom4.ComputeHash()
	sig4, _ := crypto.SignEd25519(producer.priv, mom4.Hash[:])
	mom4.Signature = sig4[:]
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed:  &nom.DetailedMomentum{Momentum: mom4},
		Changes:   emptyPatch4,
		StagedSMT: stagedSMT4,
	}); err != nil {
		t.Fatalf("commit momentum 4: %v", err)
	}
	rawSec4, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getSecurityInfo", []any{})
	if rpcErr != nil {
		t.Fatalf("getSecurityInfo at height 4: %v", rpcErr)
	}
	if err := json.Unmarshal(rawSec4, &sec2); err != nil {
		t.Fatalf("unmarshal sec4: %v", err)
	}
	if sec2.LegacyCryptoSunsetSporkActive || !sec2.NextInclusionLegacyCryptoSunsetSporkActive {
		t.Fatalf("expected EH_Sunset-1 flags (legacy=false, nextInc=true), got %+v", sec2)
	}

	// 6. T4-01 & T4-02:
	//    (a) Commit Momentum 5 under 2x Dynamic Plasma congestion (NextFusionPrice=2000), inject a frontier-header
	//        read error BEFORE FrontierHeader() caches height 5, and verify getRequiredPoWForAccountBlock fails closed
	//        instead of silently returning 1x (21,034); then clear the fault and verify 2x (42,068) is returned!
	pqProd, err := pqKS.DerivePQForIndex(crypto.AlgMLDSA44, 5)
	if err != nil {
		t.Fatalf("DerivePQForIndex(5): %v", err)
	}
	defer pqProd.Zeroize()
	view4 := nomStore.AcquireView()
	emptyPatch5 := storage.NewPatch()
	stagedSMT5, stateRoot5, err := mp.StateTree().StageFromLogicalReaderAndPatch(view4, emptyPatch5)
	view4.Release()
	if err != nil {
		t.Fatalf("StageFromLogicalReaderAndPatch(5): %v", err)
	}
	mom5 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    mom4.Hash,
		Height:          5,
		TimestampUnix:   genTs + 40,
		ChangesHash:     types.ZeroHash,
		NextFusionPrice: 2 * pow.MinResourcePrice,
		NextWorkPrice:   pow.MinResourcePrice,
		StateRoot:       stateRoot5,
		PublicKey:       pqProd.PublicKeyWire(),
	}
	mom5.Hash = mom5.ComputeHash()
	_, sig5, err := wallet.SignMomentumHashV3(pqProd, mom5.Hash)
	if err != nil {
		t.Fatalf("SignMomentumHashV3(5): %v", err)
	}
	mom5.Signature = sig5
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed:  &nom.DetailedMomentum{Momentum: mom5},
		Changes:   emptyPatch5,
		StagedSMT: stagedSMT5,
	}); err != nil {
		t.Fatalf("commit momentum 5: %v", err)
	}

	var h5Key [9]byte
	h5Key[0] = chain.PrefixEntryByHeight
	binary.BigEndian.PutUint64(h5Key[1:9], 5)
	suf5 := h5Key[:]
	faultEng.failSuffix.Store(&suf5)
	if _, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   2,
		"address":   pendingOnlyEd.addr.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": recipient.addr.String(),
	}}); rpcErr == nil {
		faultEng.failSuffix.Store(nil)
		t.Fatal("expected getRequiredPoWForAccountBlock to fail closed on frontier header read error")
	}
	faultEng.failSuffix.Store(nil)

	// Missing frontier header (storage.ErrNotFound -> (nil, nil) from HeaderByHeight despite nonzero frontier height)
	// MUST also fail closed instead of falling back to height 0 / 1x uncongested pricing!
	faultEng.failNotFoundSuffix.Store(&suf5)
	if _, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   2,
		"address":   pendingOnlyEd.addr.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": recipient.addr.String(),
	}}); rpcErr == nil {
		faultEng.failNotFoundSuffix.Store(nil)
		t.Fatal("expected getRequiredPoWForAccountBlock to fail closed on missing frontier header (ErrNotFound)")
	}
	faultEng.failNotFoundSuffix.Store(nil)

	rawCongQuote, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.plasma.getRequiredPoWForAccountBlock", []any{map[string]any{
		"version":   2,
		"address":   pendingOnlyEd.addr.String(),
		"blockType": nom.BlockTypeUserSend,
		"toAddress": recipient.addr.String(),
	}})
	if rpcErr != nil {
		t.Fatalf("healthy 2x congested quote: %v", rpcErr)
	}
	_ = json.Unmarshal(rawCongQuote, &quote)
	if quote.RequiredFusedPlasma != 42_068 {
		t.Fatalf("healthy 2x congested RequiredFusedPlasma = %d, want 42068", quote.RequiredFusedPlasma)
	}

	//    (b) Inject a height-1 genesis header read error and verify getSecurityInfo / getAuthInfo fail closed.
	var h1Key [9]byte
	h1Key[0] = chain.PrefixEntryByHeight
	binary.BigEndian.PutUint64(h1Key[1:9], 1)
	suf := h1Key[:]
	faultEng.failSuffix.Store(&suf)
	defer faultEng.failSuffix.Store(nil)

	if _, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getSecurityInfo", []any{}); rpcErr == nil {
		t.Fatal("expected getSecurityInfo to fail closed on height-1 genesis read error")
	}
	if _, rpcErr := callRPC(t, srv.Dispatcher(), "embedded.auth.getAuthInfo", []any{recipient.addr.String()}); rpcErr == nil {
		t.Fatal("expected getAuthInfo to fail closed on height-1 genesis read error")
	}

	// 7. T4-03 + AccountPool custom DynamicPlasmaSporkID:
	//    Under a configured custom DynamicPlasmaSporkID with 2x NextFusionPrice (2000), AccountPool admission
	//    via publishRawTransaction MUST reject an underpriced 1x (21,034) block and accept 2x (42,068)!
	customDPID := [32]byte{0xde, 0xad, 0xbe, 0xef, 0x55}
	customDPParams, err := pqRPCTestParams(t).With(func(c *common.ProtocolParamsConfig) {
		c.DynamicPlasmaSporkID = customDPID
		c.ImplementedSporks[5].ID = customDPID
	})
	if err != nil {
		t.Fatalf("customDPParams: %v", err)
	}
	dpStore, err := storage.NewVersionedStore(storage.NewMemEngine(), storage.DefaultVersionedOptions())
	if err != nil {
		t.Fatalf("NewVersionedStore(dp): %v", err)
	}
	dpCC, err := cache.NewChainCache(storage.NewMemEngine())
	if err != nil {
		t.Fatalf("NewChainCache(dp): %v", err)
	}
	dpAP := chain.NewAccountPool(dpStore)
	dpMP, err := chain.NewMomentumPool(chain.MomentumPoolConfig{
		NomStore:    dpStore,
		ChainCache:  dpCC,
		AccountPool: dpAP,
		Params:      customDPParams,
	})
	if err != nil {
		t.Fatalf("NewMomentumPool(dp): %v", err)
	}
	defer func() {
		_ = dpMP.Close()
		_ = dpCC.Close()
		_ = dpStore.Close()
	}()
	dpSender := makeKey(91)
	dpPatch := storage.NewPatch()
	dpPatch.Put(contractStorageKey(types.TokenContract, zk[:]), znnRaw)
	dpPatch.Put(contractStorageKey(types.TokenContract, qk[:]), qsrRaw)
	for _, spID := range []types.SporkId{
		types.AcceleratorSpork,
		types.HtlcSpork,
		types.BridgeAndLiquiditySpork,
		types.EmbeddedRefundSpork,
		types.SporkId(customDPID),
		types.EpochRewardTermsSpork,
		types.PtlcSpork,
		types.Libp2pSpork,
		types.StateRootSpork,
		types.PQAccountsSpork,
	} {
		spRaw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(spID), "sp", "sp", true, uint64(0))
		sk := spork.SporkInfoKey(spID)
		dpPatch.Put(contractStorageKey(types.SporkContract, sk[:]), spRaw)
	}
	{
		balKey := make([]byte, 1+types.AddressSize+1+types.ZTSSize)
		balKey[0] = chain.PrefixMomentumAccountStore
		copy(balKey[1:], dpSender.addr[:])
		balKey[1+types.AddressSize] = chain.PrefixAccountBalance
		copy(balKey[1+types.AddressSize+1:], types.ZnnTokenStandard[:])
		b32 := common.FromUint64(5_000_000).ToBytes32()
		dpPatch.Put(balKey, b32[:])
		fusedRaw, _ := plasma.ABI().PackVariable("fusedAmount", common.FromUint64(500*100_000_000))
		fak := plasma.FusedAmountKey(dpSender.addr)
		dpPatch.Put(contractStorageKey(types.PlasmaContract, fak[:]), fusedRaw)
	}
	dpGen := &nom.Momentum{
		Version:         1,
		ChainIdentifier: customDPParams.ChainIdentifier(),
		Height:          1,
		TimestampUnix:   genTs,
		ChangesHash:     dpPatch.PatchHash(),
		PublicKey:       append([]byte(nil), producer.pub...),
	}
	dpGen.Hash = dpGen.ComputeHash()
	dpSig1, _ := crypto.SignEd25519(producer.priv, dpGen.Hash[:])
	dpGen.Signature = dpSig1[:]
	if err := dpMP.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: dpGen},
		Changes:  dpPatch,
	}); err != nil {
		t.Fatalf("dpMP genesis: %v", err)
	}
	dpView1 := dpStore.AcquireView()
	dpEmpty2 := storage.NewPatch()
	dpSMT2, dpRoot2, err := dpMP.StateTree().StageFromLogicalReaderAndPatch(dpView1, dpEmpty2)
	dpView1.Release()
	if err != nil {
		t.Fatalf("dpMP StageFromLogicalReaderAndPatch: %v", err)
	}
	dpMom2 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: customDPParams.ChainIdentifier(),
		PreviousHash:    dpGen.Hash,
		Height:          2,
		TimestampUnix:   genTs + 10,
		ChangesHash:     types.ZeroHash,
		NextFusionPrice: 2 * pow.MinResourcePrice,
		NextWorkPrice:   pow.MinResourcePrice,
		StateRoot:       dpRoot2,
		PublicKey:       append([]byte(nil), producer.pub...),
	}
	dpMom2.Hash = dpMom2.ComputeHash()
	dpSig2, _ := crypto.SignEd25519(producer.priv, dpMom2.Hash[:])
	dpMom2.Signature = dpSig2[:]
	if err := dpMP.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed:  &nom.DetailedMomentum{Momentum: dpMom2},
		Changes:   dpEmpty2,
		StagedSMT: dpSMT2,
	}); err != nil {
		t.Fatalf("dpMP mom2: %v", err)
	}
	dpSup := supervisor.NewSupervisor(supervisor.SupervisorConfig{
		Params:     customDPParams,
		Registry:   supervisor.NewFullRegistry(customDPParams),
		ChainCache: dpCC,
	})
	dpSrv := rpc.NewServer(rpc.DefaultConfig(), rpc.Backend{
		MomentumPool: dpMP,
		AccountPool:  dpAP,
		ChainCache:   dpCC,
		Supervisor:   dpSup,
		Params:       customDPParams,
		Clock:        common.NewMockClock(time.Unix(int64(genTs)+20, 0)),
	})
	signDPBlk := func(fused uint64) *nom.AccountBlock {
		blk := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      customDPParams.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			Height:               1,
			MomentumAcknowledged: dpMom2.Identifier(),
			Address:              dpSender.addr,
			ToAddress:            recipient.addr,
			Amount:               common.FromUint64(10),
			TokenStandard:        types.ZnnTokenStandard,
			FusedPlasma:          fused,
			PublicKey:            append([]byte{crypto.AlgEd25519}, dpSender.pub...),
		}
		blk.Hash = blk.ComputeHash()
		dig, _ := crypto.BoundSigningDigest(crypto.DomainAccountBlockV2, blk.PublicKey, blk.Hash[:])
		s, _ := crypto.SignEd25519(dpSender.priv, dig[:])
		blk.Signature = append([]byte{crypto.AlgEd25519}, s[:]...)
		return blk
	}
	if _, rpcErr := callRPC(t, dpSrv.Dispatcher(), "ledger.publishRawTransaction", []any{rpc.ToRPCAccountBlock(signDPBlk(21_034), nil, customDPParams, false)}); rpcErr == nil {
		t.Fatal("expected custom-DynamicPlasmaSporkID 2x congested admission to reject 1x (21,034) FusedPlasma")
	}
	if _, rpcErr := callRPC(t, dpSrv.Dispatcher(), "ledger.publishRawTransaction", []any{rpc.ToRPCAccountBlock(signDPBlk(42_068), nil, customDPParams, false)}); rpcErr != nil {
		t.Fatalf("custom-DynamicPlasmaSporkID 2x congested admission rejected valid 42,068 FusedPlasma: %v", rpcErr)
	}
}
