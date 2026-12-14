package pillar

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/consensus/election"
	"github.com/zenon-network/go-zenon/internal/consensus/engine"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/pow"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/abi_common"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/auth_registry"
	pillar_contract "github.com/zenon-network/go-zenon/internal/vm/contracts/pillar"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/plasma"
	"github.com/zenon-network/go-zenon/internal/vm/supervisor"
	"github.com/zenon-network/go-zenon/internal/vm/verifier"
	"github.com/zenon-network/go-zenon/internal/vm/vmerr"
	"github.com/zenon-network/go-zenon/internal/wallet"
)

type pq06SimpleEpochProvider struct {
	ticker      election.Ticker
	tickerCalls atomic.Uint32
}

func (p *pq06SimpleEpochProvider) EpochTicker() election.Ticker {
	p.tickerCalls.Add(1)
	return p.ticker
}
func (p *pq06SimpleEpochProvider) GetPillarWeights(*chain.MomentumStore) (map[string]common.Uint256, error) {
	return nil, nil
}
func (p *pq06SimpleEpochProvider) EpochStats(*chain.MomentumStore, uint64) (*engine.EpochStats, error) {
	return &engine.EpochStats{TotalWeight: common.ZeroUint256()}, nil
}
func (p *pq06SimpleEpochProvider) GetPillarDelegationsByEpoch(*chain.MomentumStore, uint64) (map[string]*engine.PillarDelegationDetail, error) {
	return nil, nil
}

func pq06SeedActivePillarPatch(
	t *testing.T,
	p *storage.Patch,
	name string,
	prodAddr, stakeAddr types.Address,
	amount common.Uint256,
	regTime int64,
) {
	t.Helper()
	rawInfo, err := pillar_contract.ABI().PackVariable(
		"pillarInfo",
		name,
		prodAddr,
		stakeAddr,
		stakeAddr,
		amount,
		regTime,
		int64(0),
		uint8(10),
		uint8(50),
		pillar_contract.PillarTypeNormal,
	)
	if err != nil {
		t.Fatal(err)
	}
	kInfo := pillar_contract.PillarInfoKey(name)
	putContractStorage(p, types.PillarContract, kInfo[:], rawInfo)

	rawProd, err := pillar_contract.ABI().PackVariable("producingPillarName", name)
	if err != nil {
		t.Fatal(err)
	}
	kProd := pillar_contract.ProducingPillarNameKey(prodAddr)
	putContractStorage(p, types.PillarContract, kProd[:], rawProd)
}

func pq06NewTestStack(
	t *testing.T,
	params *common.ProtocolParams,
	genesisTs uint64,
	seedFn func(p *storage.Patch),
) (*chain.MomentumPool, *chain.AccountPool, *supervisor.Supervisor, *supervisor.MomentumVM) {
	t.Helper()
	eng := storage.NewMemEngine()
	t.Cleanup(func() { _ = eng.Close() })
	nomStore, err := storage.NewVersionedStore(eng, storage.DefaultVersionedOptions())
	if err != nil {
		t.Fatal(err)
	}
	ap := chain.NewAccountPool(nomStore)
	impl := chain.ImplementedSporksMap()
	for _, def := range params.Config().Phase1ASporks {
		impl[types.Hash(def.ID)] = true
	}
	mp, err := chain.NewMomentumPool(chain.MomentumPoolConfig{
		NomStore:    nomStore,
		AccountPool: ap,
		SporkIndex:  chain.NewSporkIndexWithImplemented(impl),
		Params:      params,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mp.Close() })

	epochProv := &pq06SimpleEpochProvider{ticker: election.NewTicker(genesisTs)}
	sup := supervisor.NewSupervisor(supervisor.SupervisorConfig{
		Registry:   supervisor.NewFullRegistry(params),
		Params:     params,
		EpochStats: epochProv,
	})
	mvm := supervisor.NewMomentumVM(sup)

	genPatch := storage.NewPatch()
	if seedFn != nil {
		seedFn(genPatch)
	}
	genProducer := testKeyPair(t, 0x05)
	genMom := &nom.Momentum{
		Version:         1,
		ChainIdentifier: params.ChainIdentifier(),
		Height:          1,
		TimestampUnix:   genesisTs,
		ChangesHash:     genPatch.PatchHash(),
		PublicKey:       append([]byte(nil), genProducer.Public...),
	}
	genMom.Hash = genMom.ComputeHash()
	genSig, _ := genProducer.Sign(genMom.Hash[:])
	genMom.Signature = genSig[:]
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: genMom},
		Changes:  genPatch,
	}); err != nil {
		t.Fatal(err)
	}
	return mp, ap, sup, mvm
}

// TestPQ06_UnfusedPillarAutoAttestsMaxProtocolVersionAndPersistsOnChain verifies D-2 & H-1:
// using common.RealClock{}, an active Pillar whose BlockProducingAddress has ZERO
// fused QSR post-Spork #9 NEVER stalls or misses its 3s broadcast cutoff while
// background PoW searches off-slot, submits EXACTLY ONE SetMaxProtocolVersion(3)
// send once background PoW completes (no duplicate send while confirmed-but-unreceived!),
// and persists [0x08] PillarProtocolVersion{MaxVersion: 3} on chain.
func TestPQ06_UnfusedPillarAutoAttestsMaxProtocolVersionAndPersistsOnChain(t *testing.T) {
	t.Parallel()

	nowUnix := uint64(time.Now().UTC().Unix()) - 60
	genesisTs := nowUnix
	sporkOwner := testKeyPair(t, 0x71)
	params := pqPillarParams(t, sporkOwner.Address)
	cfg := params.Config()

	unfusedProd := testKeyPair(t, 0x11)
	stakeOwner := testKeyPair(t, 0x12)

	mp, ap, sup, mvm := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
		// Deliberately do NOT fuse any QSR to unfusedProd.Address!
		pq06SeedActivePillarPatch(t, p, "UnfusedAlpha", unfusedProd.Address, stakeOwner.Address, cfg.PillarRegisterZnnAmount, int64(genesisTs))
		pqPutSporkPatch(t, p, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
	})

	worker, err := NewPillarWorker(WorkerConfig{
		MomentumPool: mp,
		AccountPool:  ap,
		MomentumVM:   mvm,
		Supervisor:   sup,
		ProducerKey:  unfusedProd,
		Params:       params,
		Clock:        common.RealClock{},
	})
	if err != nil {
		t.Fatalf("NewPillarWorker: %v", err)
	}
	t.Cleanup(worker.Stop)

	runRealClockSlot := func(slotIdx int) *ProduceResult {
		t.Helper()
		start := time.Now().UTC().Truncate(time.Second)
		t0 := time.Now()
		res, sErr := worker.ProduceSlot(context.Background(), SlotEvent{
			Producer:  unfusedProd.Address,
			StartTime: start,
			EndTime:   start.Add(10 * time.Second),
		})
		elapsed := time.Since(t0)
		if sErr != nil || res == nil || res.Detailed == nil || res.Detailed.Momentum.Version != 3 {
			t.Fatalf("RealClock Slot %d failed after %s: res=%+v err=%v", slotIdx, elapsed, res, sErr)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("H-1 regression: RealClock Slot %d took %s (> 2s; PoW leaked onto slot path!)", slotIdx, elapsed)
		}
		return res
	}

	// Slot 1 (H=2, activates Spork #9 at H_inc=2):
	_ = runRealClockSlot(1)

	// Ensure monotonic slot timestamps (>= prev + 1s).
	time.Sleep(1100 * time.Millisecond)

	// Slot 2 (H=3, frontier H=2 NOW has SporkBitStateRoot):
	// ContractUpdater starts off-slot background PoW and returns immediately without missing the slot!
	res2 := runRealClockSlot(2)

	// Exercise worker.Stop() mid-search to verify StopBackgroundPoW is NOT permanent
	// and subsequent slot runs resume background PoW from the saved counter!
	worker.Stop()
	time.Sleep(1100 * time.Millisecond)
	res2b := runRealClockSlot(20)

	// Wait off-slot for resumed background PoW to solve (simulating inter-slot wall time).
	waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := worker.WaitBackgroundTasks(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundTasks: %v", err)
	}

	time.Sleep(1100 * time.Millisecond)

	// Slot 3 (H=5): consumes pre-mined PoW in 0ms and commits SetMaxProtocolVersion(3) send!
	res3 := runRealClockSlot(3)

	time.Sleep(1100 * time.Millisecond)

	// Slot 4 (H=6): AutoReceiver commits PillarContract's ContractReceive WITHOUT
	// ContractUpdater submitting a duplicate 2nd SetMaxProtocolVersion send!
	res4 := runRealClockSlot(4)

	attestSendCount := 0
	for _, r := range []*ProduceResult{res2, res2b, res3, res4} {
		for _, b := range r.Detailed.AccountBlocks {
			if b.Address == unfusedProd.Address &&
				b.ToAddress == types.PillarContract &&
				b.Difficulty > 0 &&
				len(b.Data) >= 4 &&
				bytes.Equal(b.Data[:4], pillar_contract.SelectorSetMaxProtocolVersion[:]) {
				attestSendCount++
			}
		}
	}
	if attestSendCount != 1 {
		t.Fatalf("expected EXACTLY 1 PoW SetMaxProtocolVersion send across slots 2..4 (no duplicate send!), got %d", attestSendCount)
	}

	msFinal, relFinal := mp.GetFrontierMomentumStore()
	defer relFinal()
	kPV := pillar_contract.PillarProtocolVersionKey("UnfusedAlpha")
	rawPV, ok, err := msFinal.GetAccountStore(types.PillarContract).GetStorage(kPV[:])
	if err != nil || !ok {
		t.Fatalf("[0x08] UnfusedAlpha missing after Slot 4: ok=%v err=%v", ok, err)
	}
	var pv pillar_contract.PillarProtocolVersion
	if err := pillar_contract.ABI().UnpackVariable(&pv, "pillarProtocolVersion", rawPV); err != nil {
		t.Fatalf("UnpackVariable(pillarProtocolVersion): %v", err)
	}
	if pv.MaxVersion != params.EffectiveMaxProtocolVersion() {
		t.Fatalf("persisted MaxVersion = %d, want %d", pv.MaxVersion, params.EffectiveMaxProtocolVersion())
	}
}

// TestPQ06_PQPillarWorker_Native02AndRotated00FNDSA_ChainedAuthRegistryAutoReceive_AndV2Update
// verifies F-02 & F-10.3:
//  1. Post-Spork #10 & post-Spork #14 (H_sunset), a native 0x02 ML-DSA-44 Pillar
//     worker services MULTIPLE chained AuthRegistryContract (#14) ContractReceives
//     in one slot, authors AccountBlock v2 Update() sends (including PublicKey on
//     height 1 and omitting PublicKey on height 2+ once [0x09] is cached), and
//     seals Momentum v3 headers with BoundSigningDigest.
//  2. An in-place AuthRegistry-rotated 0x00 FN-DSA-512 Pillar producer authors
//     AccountBlock v2 Update() sends omitting PublicKey on height 1 (Path A) with
//     exact v4 WitnessPlasma (17 plasma/excess-byte above 96B + FN-DSA surcharge)
//     and seals Momentum v3 post-sunset.
func TestPQ06_PQPillarWorker_Native02AndRotated00FNDSA_ChainedAuthRegistryAutoReceive_AndV2Update(t *testing.T) {
	t.Parallel()

	const genesisTs = 1_700_000_000
	var sporkSeed, mlProdSeed, userSeed [32]byte
	sporkSeed[0], mlProdSeed[0], userSeed[0] = 0x81, 0x82, 0x83

	sporkCore, err := crypto.NewMLDSA44PQKeyPair(sporkSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	sporkPQ, err := wallet.NewPQKeyPair(sporkCore)
	if err != nil {
		t.Fatal(err)
	}
	mlProdCore, err := crypto.NewMLDSA44PQKeyPair(mlProdSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	mlProdSigner, err := wallet.NewPQKeyPair(mlProdCore)
	if err != nil {
		t.Fatal(err)
	}
	userKP, err := crypto.NewMLDSA44PQKeyPair(userSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	userAddr, _ := types.DerivePQAddressFromWire(userKP.PublicKeyWire())

	// In-place rotated 0x00 FN-DSA-512 Pillar producer:
	legacy00 := testKeyPair(t, 0x84)
	fnKeygenSeed := crypto.DeriveFNDSA512KeygenSeed([32]byte{0: 0x85})
	fnCore, err := crypto.NewFNDSA512PQKeyPair(fnKeygenSeed)
	if err != nil {
		t.Fatal(err)
	}
	fnProdSigner, err := wallet.NewPQKeyPairForAddress(legacy00.Address, fnCore)
	if err != nil {
		t.Fatal(err)
	}

	baseParams := pqPillarParams(t, sporkPQ.Address)
	params, err := baseParams.With(func(c *common.ProtocolParamsConfig) {
		c.UpdateMinMomentumHeightDiff = 1
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := params.Config()

	mp, ap, sup, mvm := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
		pqFundAndFusePatch(t, p, mlProdSigner.Address, fnProdSigner.Address, userAddr)
		pq06SeedActivePillarPatch(t, p, "NativePQ", mlProdSigner.Address, mlProdSigner.Address, cfg.PillarRegisterZnnAmount, genesisTs)
		pq06SeedActivePillarPatch(t, p, "RotatedFN", fnProdSigner.Address, fnProdSigner.Address, cfg.PillarRegisterZnnAmount, genesisTs)

		// Stage active FN-DSA-512 AuthRecord on legacy00.Address (Path A).
		encRec, rErr := chain.EncodeAuthRecord(chain.AuthRecord{
			ActiveAlgId:      crypto.AlgFNDSA512,
			ActivePublicKey:  fnCore.PublicKeyWire()[1:],
			ActivePubKeyHash: crypto.SHA3256(fnCore.PublicKeyWire()),
			RotationNonce:    1,
		})
		if rErr != nil {
			t.Fatal(rErr)
		}
		kAuth := chain.NomAuthRecordLogicalKey(legacy00.Address)
		p.Put(kAuth[:], encRec)

		// Activate Phase-0 + Sporks #9, #10, and #14 (LegacyCryptoSunset) at H=2!
		pqPutSporkPatch(t, p, types.Hash(cfg.AcceleratorSporkID), "accel", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.EpochRewardTermsSporkID), "ert", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.PQAccountsSporkID), "pq", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.LegacyCryptoSunsetSporkID), "sunset", 2)

		// Advance Pillar/Stake/Sentinel/Liquidity LastEpoch to 10 so ONLY AcceleratorContract
		// is due for Update() when we cross epoch boundaries (fast, focused Update() test!).
		rawLE, _ := abi_common.CommonABI().PackVariable("lastEpochUpdate", int64(10))
		leKey := [1]byte{abi_common.PrefixLastEpochUpdate}
		for _, c := range []types.Address{types.PillarContract, types.StakeContract, types.SentinelContract, types.LiquidityContract} {
			putContractStorage(p, c, leKey[:], rawLE)
		}
	})

	clk := common.NewMockClock(time.Unix(genesisTs+10, 0).UTC())
	mlWorker, err := NewPillarWorker(WorkerConfig{
		MomentumPool:   mp,
		AccountPool:    ap,
		MomentumVM:     mvm,
		Supervisor:     sup,
		ProducerSigner: mlProdSigner,
		Params:         params,
		Clock:          clk,
	})
	if err != nil {
		t.Fatalf("NewPillarWorker(mlProdSigner): %v", err)
	}
	fnWorker, err := NewPillarWorker(WorkerConfig{
		MomentumPool:   mp,
		AccountPool:    ap,
		MomentumVM:     mvm,
		Supervisor:     sup,
		ProducerSigner: fnProdSigner,
		Params:         params,
		Clock:          clk,
	})
	if err != nil {
		t.Fatalf("NewPillarWorker(fnProdSigner): %v", err)
	}

	// H=2 (post-Spork #9, #10, #14!): mlWorker produces initial Momentum v3!
	s2 := time.Unix(genesisTs+10, 0).UTC()
	clk.Set(s2)
	r2, err := mlWorker.ProduceSlot(context.Background(), SlotEvent{
		Producer:  mlProdSigner.Address,
		StartTime: s2,
		EndTime:   s2.Add(10 * time.Second),
	})
	if err != nil || r2.Detailed == nil || r2.Detailed.Momentum.Version != 3 {
		t.Fatalf("H=2 PQ mlWorker ProduceSlot: res=%+v err=%v", r2, err)
	}

	// Pool 2 chained AuthRegistry.RecordExposedEd25519Key sends from userAddr into H=3!
	{
		ms2, rel2 := mp.GetFrontierMomentumStore()
		ma2, _ := ms2.Identifier()
		vctx3 := verifier.NewStoreContext(ms2, mp, ap, params).WithInclusionHeight(3)
		var prevH types.Hash
		for idx, seedB := range []byte{0x91, 0x92} {
			edK := testKeyPair(t, seedB)
			d, _ := auth_registry.ABI().PackMethod("RecordExposedEd25519Key", edK.Public)
			blk := &nom.AccountBlock{
				Version:              2,
				ChainIdentifier:      params.ChainIdentifier(),
				BlockType:            nom.BlockTypeUserSend,
				PreviousHash:         prevH,
				Height:               uint64(idx + 1),
				MomentumAcknowledged: ma2,
				Address:              userAddr,
				ToAddress:            types.AuthRegistryContract,
				Data:                 d,
				FusedPlasma:          150_000,
			}
			pqSignV2(t, blk, userKP, idx == 0)
			txS, aErr := sup.ApplyBlock(vctx3, blk, supervisor.ApplyOptions{ContractReceiveRules: true, MomentumStore: ms2, InclusionHeight: 3})
			if aErr != nil {
				rel2()
				t.Fatalf("ApplyBlock(RecordExposedEd25519Key #%d): %v", idx, aErr)
			}
			if pErr := ap.AddAccountBlockTransaction(txS, true, pow.MinResourcePrice, pow.MinResourcePrice); pErr != nil {
				rel2()
				t.Fatal(pErr)
			}
			prevH = txS.Block.Hash
		}
		rel2()
	}

	// H=3 (advance into Epoch 1 + grace so AcceleratorContract.Update() AND SetMaxProtocolVersion(3) are due!):
	s3 := time.Unix(genesisTs+86_400+4_000, 0).UTC()
	clk.Set(s3)
	r3, err := mlWorker.ProduceSlot(context.Background(), SlotEvent{
		Producer:  mlProdSigner.Address,
		StartTime: s3,
		EndTime:   s3.Add(10 * time.Second),
	})
	if err != nil || r3.Detailed == nil {
		t.Fatalf("H=3 mlWorker ProduceSlot: res=%+v err=%v", r3, err)
	}
	var mlFirstHeight1 *nom.AccountBlock
	for _, b := range r3.Detailed.AccountBlocks {
		if b.Address == mlProdSigner.Address && b.Height == 1 {
			mlFirstHeight1 = b
		}
	}
	if mlFirstHeight1 == nil || mlFirstHeight1.Version != 2 || !bytes.Equal(mlFirstHeight1.PublicKey, mlProdSigner.PublicKeyWire()) {
		t.Fatalf("expected mlProdSigner height-1 v2 block with PublicKeyWire(), got %+v", mlFirstHeight1)
	}

	// H=4 (still Epoch 1):
	// - AutoReceiver MUST service BOTH chained AuthRegistryContract (#14) receives + Accelerator/Pillar receives!
	s4 := s3.Add(10 * time.Second)
	clk.Set(s4)
	r4, err := mlWorker.ProduceSlot(context.Background(), SlotEvent{
		Producer:  mlProdSigner.Address,
		StartTime: s4,
		EndTime:   s4.Add(10 * time.Second),
	})
	if err != nil || r4.Detailed == nil {
		t.Fatalf("H=4 mlWorker ProduceSlot (AutoReceiver AuthRegistry x2): res=%+v err=%v", r4, err)
	}
	var authRecvCount int
	for _, b := range r4.Detailed.AccountBlocks {
		if b.Address == types.AuthRegistryContract && b.BlockType == nom.BlockTypeContractReceive {
			if b.Version != 2 || !bytes.Equal(b.Data, []byte{0, 0, 0, 0, 0, 0, 0, 1}) {
				t.Fatalf("unexpected AuthRegistry ContractReceive: ver=%d data=%x", b.Version, b.Data)
			}
			authRecvCount++
		}
	}
	if authRecvCount != 2 {
		t.Fatalf("expected AutoReceiver to include 2 chained AuthRegistryContract receives in H=4, got %d", authRecvCount)
	}

	// H=5 (advance into Epoch 2 + grace):
	// - mlProdSigner authors height-3+ AccountBlock v2 Update() OMITTING PublicKey (since [0x09] is cached!).
	s5 := time.Unix(genesisTs+2*86_400+4_000, 0).UTC()
	clk.Set(s5)
	r5, err := mlWorker.ProduceSlot(context.Background(), SlotEvent{
		Producer:  mlProdSigner.Address,
		StartTime: s5,
		EndTime:   s5.Add(10 * time.Second),
	})
	if err != nil || r5.Detailed == nil {
		t.Fatalf("H=5 mlWorker ProduceSlot (height 2+ omit PK): res=%+v err=%v", r5, err)
	}
	var mlOmittedPK bool
	for _, b := range r5.Detailed.AccountBlocks {
		if b.Address == mlProdSigner.Address && b.Height >= 2 {
			if b.Version != 2 || len(b.PublicKey) != 0 {
				t.Fatalf("expected mlProdSigner height-%d v2 block to omit PublicKey, got len=%d", b.Height, len(b.PublicKey))
			}
			mlOmittedPK = true
		}
	}
	if !mlOmittedPK {
		t.Fatalf("expected mlProdSigner height >= 2 block in H=5, got %+v", r5.Detailed.AccountBlocks)
	}

	// H=6 (flush H=5 receives, then advance into Epoch 3 + grace for fnWorker!):
	s6 := s5.Add(10 * time.Second)
	clk.Set(s6)
	if _, err := fnWorker.ProduceSlot(context.Background(), SlotEvent{
		Producer:  fnProdSigner.Address,
		StartTime: s6,
		EndTime:   s6.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("H=6 fnWorker ProduceSlot: %v", err)
	}

	// H=7 (Epoch 3 + grace): Rotated 0x00 FN-DSA-512 producer authors AccountBlock v2
	// OMITTING PublicKey EVEN ON HEIGHT 1 (Path A AuthRecord!) and seals Momentum v3 post-sunset!
	s7 := time.Unix(genesisTs+3*86_400+4_000, 0).UTC()
	clk.Set(s7)
	r7, err := fnWorker.ProduceSlot(context.Background(), SlotEvent{
		Producer:  fnProdSigner.Address,
		StartTime: s7,
		EndTime:   s7.Add(10 * time.Second),
	})
	if err != nil || r7.Detailed == nil {
		t.Fatalf("H=7 fnWorker ProduceSlot (Path A FN-DSA-512): res=%+v err=%v", r7, err)
	}
	if r7.Detailed.Momentum.Version != 3 ||
		!bytes.Equal(r7.Detailed.Momentum.PublicKey, fnProdSigner.PublicKeyWire()) ||
		r7.Detailed.Momentum.Signature[0] != crypto.AlgFNDSA512 {
		t.Fatalf("unexpected H=7 FN-DSA-512 Momentum v3 seal: ver=%d pkLen=%d sig0=0x%02x",
			r7.Detailed.Momentum.Version, len(r7.Detailed.Momentum.PublicKey), r7.Detailed.Momentum.Signature[0])
	}
	var fnUpdateSawOmittedPK bool
	for _, b := range r7.Detailed.AccountBlocks {
		if b.Address == fnProdSigner.Address {
			if b.Version != 2 || len(b.PublicKey) != 0 || b.Signature[0] != crypto.AlgFNDSA512 {
				t.Fatalf("expected rotated 0x00 FN-DSA-512 block to omit PublicKey on height %d, got pkLen=%d sig0=0x%02x",
					b.Height, len(b.PublicKey), b.Signature[0])
			}
			wantWitness := (uint64(len(b.Signature))-pow.WitnessBaselineFreeBytes)*pow.ABWitnessBytePlasma + pow.SigVerifyPlasmaFNDSA512
			if b.BasePlasma < pow.AccountBlockBasePlasma+wantWitness {
				t.Fatalf("FN-DSA-512 block BasePlasma = %d, want >= %d (witness=%d)",
					b.BasePlasma, pow.AccountBlockBasePlasma+wantWitness, wantWitness)
			}
			fnUpdateSawOmittedPK = true
		}
	}
	if !fnUpdateSawOmittedPK {
		t.Fatalf("expected fnProdSigner coinbase block in H=7, got %+v", r7.Detailed.AccountBlocks)
	}
}

// TestPQ06_SelectorSlot0PoKoSAntiStarvation_SkipsInvalidDecoyAndRescuesAt1xFloor
// verifies Gate ZP-Q17:
//   - 40 ordinary users bid 10x min price (5_000_000 fused for 500_000 base plasma each =
//     20,000,000 base plasma > 16,800,000 MaxUserPlasma).
//   - 1 attacker submits an INVALID 20x-priced RescueWithPoKoS decoy.
//   - 1 genuine rescue sponsor submits a VALID 1.0x-priced RescueWithPoKoS send
//     ( PLUS a 2nd valid 1.0x-priced RescueWithPoKoS send to verify AT MOST 1
//     Slot-0 rescue bypasses the 10x fee flood!).
func TestPQ06_SelectorSlot0PoKoSAntiStarvation_SkipsInvalidDecoyAndRescuesAt1xFloor(t *testing.T) {
	t.Parallel()

	sporkOwner := testKeyPair(t, 0xa1)
	params := pqPillarParams(t, sporkOwner.Address)
	incMask := uint64(pow.SporkBitDynamicPlasma | pow.SporkBitStateRoot | pow.SporkBitPQAccounts)
	vars := pow.DefaultPlasmaVariablesForSporkMask(params, incMask)
	budgets := ComputeBudgets(true, vars, params)

	mkRescueBlock := func(seedByte byte, basePlasma, fusedPlasma uint64, validTag byte) (*nom.AccountBlock, types.Address) {
		var seed [32]byte
		seed[0] = seedByte
		kp, err := crypto.NewMLDSA44PQKeyPair(seed[:])
		if err != nil {
			t.Fatal(err)
		}
		addr, _ := types.DerivePQAddressFromWire(kp.PublicKeyWire())
		pw := make([]byte, 4096)
		pw[0] = crypto.AlgProofWHIRSha3V1
		pw[1] = validTag
		d := make([]byte, 68)
		copy(d[:4], auth_registry.SelectorRescueWithPoKoS[:])
		b := &nom.AccountBlock{
			Version:         2,
			ChainIdentifier: params.ChainIdentifier(),
			BlockType:       nom.BlockTypeUserSend,
			Height:          1,
			Address:         addr,
			ToAddress:       types.AuthRegistryContract,
			Data:            d,
			ProofWitness:    pw,
			FusedPlasma:     fusedPlasma,
		}
		pqSignV2(t, b, kp, true)
		_ = basePlasma
		return b, addr
	}

	const rescueBase = 2_550_000
	decoyBlk, decoyAddr := mkRescueBlock(0xb1, rescueBase, rescueBase*20, 0xee)      // 20x unit price, INVALID proof!
	genuine1Blk, genuine1Addr := mkRescueBlock(0xb2, rescueBase, rescueBase*1, 0x01) // 1.0x unit price, VALID proof!
	genuine2Blk, genuine2Addr := mkRescueBlock(0xb3, rescueBase, rescueBase*1, 0x02) // 1.0x unit price, VALID proof (pushed after Slot 0 -> loses to 10x flood!)

	baseByHash := map[types.Hash]uint64{
		decoyBlk.Hash:    rescueBase,
		genuine1Blk.Hash: rescueBase,
		genuine2Blk.Hash: rescueBase,
	}

	var userQueues []CandidateQueue
	userQueues = append(userQueues,
		CandidateQueue{Address: decoyAddr, Blocks: []*nom.AccountBlock{decoyBlk}},
		CandidateQueue{Address: genuine1Addr, Blocks: []*nom.AccountBlock{genuine1Blk}},
		CandidateQueue{Address: genuine2Addr, Blocks: []*nom.AccountBlock{genuine2Blk}},
	)

	// 40 ordinary users each consuming 500,000 base plasma at 10x unit price (5,000,000 fused):
	// 40 * 500,000 = 20,000,000 > 16,800,000 MaxUserPlasma!
	const floodBase = 500_000
	for i := 0; i < 40; i++ {
		var seed [32]byte
		seed[0] = 0xc0 + byte(i)
		kp, _ := crypto.NewMLDSA44PQKeyPair(seed[:])
		addr, _ := types.DerivePQAddressFromWire(kp.PublicKeyWire())
		fb := &nom.AccountBlock{
			Version:         2,
			ChainIdentifier: params.ChainIdentifier(),
			BlockType:       nom.BlockTypeUserSend,
			Height:          1,
			Address:         addr,
			ToAddress:       sporkOwner.Address,
			FusedPlasma:     floodBase * 10, // 10x unit price!
		}
		pqSignV2(t, fb, kp, true)
		baseByHash[fb.Hash] = floodBase
		userQueues = append(userQueues, CandidateQueue{Address: addr, Blocks: []*nom.AccountBlock{fb}})
	}

	winnerBlk, winnerAddr := genuine1Blk, genuine1Addr
	loserBlk, loserAddr := genuine2Blk, genuine2Addr
	if bytes.Compare(genuine2Blk.Hash[:], genuine1Blk.Hash[:]) > 0 {
		winnerBlk, winnerAddr = genuine2Blk, genuine2Addr
		loserBlk, loserAddr = genuine1Blk, genuine1Addr
	}

	sel := SelectCandidates(context.Background(), SelectionRequest{
		Budgets:     budgets,
		IsDP:        true,
		FusionPrice: pow.MinResourcePrice,
		WorkPrice:   pow.MinResourcePrice,
		UserQueues:  userQueues,
		ResolveBasePlasma: func(b *nom.AccountBlock) (uint64, error) {
			return baseByHash[b.Hash], nil
		},
		ValidateBlock: func(b *nom.AccountBlock) error {
			if b.Hash == decoyBlk.Hash {
				return errors.New("invalid R_PoKoS proof")
			}
			return nil
		},
	})
	if len(sel.Selected) == 0 {
		t.Fatal("expected non-empty selection")
	}
	// Slot 0 MUST be won by winnerBlk (the higher-hash 1.0x valid PoKoS rescue), NOT the 10x flood and NOT the invalid 20x decoy!
	if sel.Selected[0].Hash != winnerBlk.Hash {
		t.Fatalf("Slot 0 winner = %s (addr=%s), want %s (addr=%s)",
			sel.Selected[0].Hash, sel.Selected[0].Address, winnerBlk.Hash, winnerAddr)
	}
	if sel.SkippedAddresses[decoyAddr] != SkipValidation {
		t.Fatalf("decoyAddr skip reason = %q, want %q", sel.SkippedAddresses[decoyAddr], SkipValidation)
	}
	// And loserBlk (the 2nd 1.0x rescue) MUST have been drained into ordinary pq after Slot 0 was granted,
	// losing to the 10x-priced flood once MaxUserPlasma filled up!
	for _, b := range sel.Selected {
		if b.Hash == loserBlk.Hash {
			t.Fatal("at most 1 RescueWithPoKoS send may bypass the fee auction per momentum (Slot-0 cap!)")
		}
	}
	if sel.SkippedAddresses[loserAddr] != SkipUserPlasma {
		t.Fatalf("loserAddr skip reason = %q, want %q", sel.SkippedAddresses[loserAddr], SkipUserPlasma)
	}
}

func TestPQ08_SetCoinbaseSignerAndSetProducerSignerGuardsLockingAndCoinbaseTxSwap(t *testing.T) {
	t.Parallel()

	const genesisTs = 1_700_000_000
	sporkOwner := testKeyPair(t, 0xd1)
	legacyProd := testKeyPair(t, 0xd2)
	otherProd := testKeyPair(t, 0xd3)
	zeroizedKP := testKeyPair(t, 0xd4)
	zeroizedKP.Zeroize()

	var mlSeed [32]byte
	mlSeed[0] = 0xd5
	mlCore, err := crypto.NewMLDSA44PQKeyPair(mlSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	boundML, err := wallet.NewPQKeyPairForAddress(legacyProd.Address, mlCore)
	if err != nil {
		t.Fatal(err)
	}
	wrongAddrML, err := wallet.NewPQKeyPairForAddress(otherProd.Address, mlCore)
	if err != nil {
		t.Fatal(err)
	}

	params, err := pqPillarParams(t, sporkOwner.Address).With(func(c *common.ProtocolParamsConfig) {
		c.UpdateMinMomentumHeightDiff = 1
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := params.Config()

	mp, ap, sup, mvm := pq06NewTestStack(t, params, uint64(genesisTs), func(p *storage.Patch) {
		pqFundAndFusePatch(t, p, legacyProd.Address)
		pq06SeedActivePillarPatch(t, p, "HotSwapPillar", legacyProd.Address, legacyProd.Address, cfg.PillarRegisterZnnAmount, genesisTs)

		// Stage PendingEffectiveHeight = 3 ML-DSA-44 rotation on legacyProd.Address so
		// H=2 is classical Ed25519 while H=3 requires ML-DSA-44 for BOTH Momentum seal AND coinbase txs!
		encRec, rErr := chain.EncodeAuthRecord(chain.AuthRecord{
			PendingAlgId:           crypto.AlgMLDSA44,
			PendingPublicKey:       mlCore.PublicKeyWire()[1:],
			PendingEffectiveHeight: 3,
			RotationNonce:          1,
		})
		if rErr != nil {
			t.Fatal(rErr)
		}
		kAuth := chain.NomAuthRecordLogicalKey(legacyProd.Address)
		p.Put(kAuth[:], encRec)

		pqPutSporkPatch(t, p, types.Hash(cfg.AcceleratorSporkID), "accel", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.EpochRewardTermsSporkID), "ert", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.PQAccountsSporkID), "pq", 2)
	})

	readyEntered := make(chan struct{})
	readyRelease := make(chan struct{})
	var readyCalls int

	clk := common.NewMockClock(time.Unix(genesisTs+10, 0).UTC())
	worker, err := NewPillarWorker(WorkerConfig{
		MomentumPool: mp,
		AccountPool:  ap,
		MomentumVM:   mvm,
		Supervisor:   sup,
		ProducerKey:  legacyProd,
		Params:       params,
		Clock:        clk,
		ReadyToProduce: func() bool {
			readyCalls++
			if readyCalls == 2 { // 2nd call in ProduceSlot runs WHILE holding w.working!
				close(readyEntered)
				<-readyRelease
			}
			return true
		},
	})
	if err != nil {
		t.Fatalf("NewPillarWorker: %v", err)
	}
	defer worker.Stop()

	// 1. Nil receiver, nil signer, zeroized signer, and mismatched address MUST all fail closed!
	var nilWorker *PillarWorker
	if err := nilWorker.SetProducerSigner(boundML); !errors.Is(err, ErrNilProducerKey) {
		t.Fatalf("nilWorker.SetProducerSigner = %v, want ErrNilProducerKey", err)
	}
	var nilUpdater *ContractUpdater
	if err := nilUpdater.SetCoinbaseSigner(boundML); err != nil {
		t.Fatalf("nilUpdater.SetCoinbaseSigner = %v, want nil", err)
	}
	for _, bad := range []wallet.BlockSigner{nil, zeroizedKP, otherProd, wrongAddrML} {
		if err := worker.SetProducerSigner(bad); err == nil {
			t.Fatalf("SetProducerSigner(%v) unexpectedly succeeded", bad)
		}
		if err := worker.updater.SetCoinbaseSigner(bad); err == nil {
			t.Fatalf("SetCoinbaseSigner(%v) unexpectedly succeeded", bad)
		}
	}

	// 2. H=2 produces with classical Ed25519 while simultaneously proving SetProducerSigner
	//    serializes on w.working (cannot swap mid-slot while ProduceSlot holds w.working!).
	s2 := time.Unix(genesisTs+10, 0).UTC()
	clk.Set(s2)
	slot2ErrCh := make(chan error, 1)
	go func() {
		_, sErr := worker.ProduceSlot(context.Background(), SlotEvent{
			Producer:  legacyProd.Address,
			StartTime: s2,
			EndTime:   s2.Add(10 * time.Second),
		})
		slot2ErrCh <- sErr
	}()
	<-readyEntered

	swapDone := make(chan error, 1)
	go func() {
		swapDone <- worker.SetProducerSigner(boundML)
	}()
	select {
	case sErr := <-swapDone:
		close(readyRelease)
		t.Fatalf("SetProducerSigner returned (%v) while ProduceSlot held w.working!", sErr)
	case <-time.After(40 * time.Millisecond):
		// Expected: blocked on w.working!
	}

	close(readyRelease)
	if sErr := <-slot2ErrCh; sErr != nil {
		t.Fatalf("H=2 ProduceSlot: %v", sErr)
	}
	if sErr := <-swapDone; sErr != nil {
		t.Fatalf("SetProducerSigner(boundML) after slot 2: %v", sErr)
	}
	if worker.producerKey != nil || worker.updater.coinbase != nil {
		t.Fatal("swapping to PQKeyPair must clear legacy producerKey and updater.coinbase")
	}

	// 3. H=3 (advance into Epoch 1 + grace so ContractUpdater schedules coinbase Update()/SetMaxProtocolVersion):
	//    BOTH Momentum v3 seal AND ContractUpdater's coinbase AccountBlock v2 MUST be signed with boundML (0x01)!
	s3 := time.Unix(genesisTs+86_400+4_000, 0).UTC()
	clk.Set(s3)
	res3, err := worker.ProduceSlot(context.Background(), SlotEvent{
		Producer:  legacyProd.Address,
		StartTime: s3,
		EndTime:   s3.Add(10 * time.Second),
	})
	if err != nil || res3 == nil || res3.Detailed == nil {
		t.Fatalf("H=3 ProduceSlot after SetProducerSigner: res=%+v err=%v", res3, err)
	}
	if !bytes.Equal(res3.Detailed.Momentum.PublicKey, boundML.PublicKeyWire()) ||
		len(res3.Detailed.Momentum.Signature) != crypto.WireMLDSA44SigSize ||
		res3.Detailed.Momentum.Signature[0] != crypto.AlgMLDSA44 {
		t.Fatalf("H=3 Momentum not sealed with hot-swapped ML-DSA-44 key: pkLen=%d sigLen=%d",
			len(res3.Detailed.Momentum.PublicKey), len(res3.Detailed.Momentum.Signature))
	}
	sawMLCoinbaseTx := false
	for _, b := range res3.Detailed.AccountBlocks {
		if b.Address == legacyProd.Address {
			if b.Version != 2 || len(b.Signature) != crypto.WireMLDSA44SigSize || b.Signature[0] != crypto.AlgMLDSA44 {
				t.Fatalf("ContractUpdater did not use hot-swapped ML-DSA-44 signer on coinbase tx: ver=%d sigLen=%d",
					b.Version, len(b.Signature))
			}
			sawMLCoinbaseTx = true
		}
	}
	if !sawMLCoinbaseTx {
		t.Fatalf("expected ContractUpdater to emit ML-DSA-44-signed coinbase tx in H=3, got %+v", res3.Detailed.AccountBlocks)
	}

	// 4. Swapping back to a *wallet.KeyPair matching producerAddr restores producerKey & updater.coinbase.
	if err := worker.SetProducerSigner(legacyProd); err != nil {
		t.Fatalf("SetProducerSigner(legacyProd): %v", err)
	}
	if worker.producerKey != legacyProd || worker.updater.coinbase != legacyProd {
		t.Fatal("swapping back to *wallet.KeyPair must restore producerKey and updater.coinbase")
	}
}

// TestPQ06_SelectorPreflightsIneligibleProducerSignerBeforePoolMutation verifies T2-01:
//  1. ContentSelector.SelectAndBuildMomentum rejects ALL ineligible producer signers
//     at nextHeight with engine.ErrMProducerInvalid (even when SealVerifier == nil):
//     - pre-Spork-#10 PQ signer and pre-Spork-#10 mismatched-address Ed25519 signer;
//     - post-Spork-#10 native unrotated 0x02 signer with mismatched explicit address,
//     native unrotated 0x02 signer mismatching [0x09] cached public key, and
//     unrotated 0x00 address using a PQ signer with no active AuthRecord;
//     - post-Spork-#14 classical Ed25519 signer, 0x81 hybrid signer, and wrong-key
//     AuthRecord-rotated 0x00 signer.
//  2. Preflight executes BEFORE SelectCandidates and BEFORE MomentumVM.ApplyMomentum:
//     with a pooled delayed ContractReceive (acknowledging MA=H=1 at frontier H=2)
//     that triggers ContentSelectorConfig.StoreLoader during both candidate validation
//     and VM execution, storeLoaderCalls remains 0 across every rejected signer and
//     increments (> 0) as soon as a valid producer signer runs.
func TestPQ06_SelectorPreflightsIneligibleProducerSignerBeforePoolMutation(t *testing.T) {
	t.Parallel()

	const genesisTs = 1_700_000_000
	sporkOwner := testKeyPair(t, 0xe1)
	legacyProd := testKeyPair(t, 0xe2)
	rotatedAddrKP := testKeyPair(t, 0xe3)
	unrotated00KP := testKeyPair(t, 0xe6)

	var mlSeed1, mlSeed2, mlSeed3 [32]byte
	mlSeed1[0], mlSeed2[0], mlSeed3[0] = 0xe4, 0xe5, 0xe7
	mlCore1, err := crypto.NewMLDSA44PQKeyPair(mlSeed1[:])
	if err != nil {
		t.Fatal(err)
	}
	mlSigner1, err := wallet.NewPQKeyPair(mlCore1)
	if err != nil {
		t.Fatal(err)
	}
	mlCore2, err := crypto.NewMLDSA44PQKeyPair(mlSeed2[:])
	if err != nil {
		t.Fatal(err)
	}
	mlSigner2, err := wallet.NewPQKeyPair(mlCore2)
	if err != nil {
		t.Fatal(err)
	}
	mlCore3, err := crypto.NewMLDSA44PQKeyPair(mlSeed3[:])
	if err != nil {
		t.Fatal(err)
	}
	mlSigner3, err := wallet.NewPQKeyPair(mlCore3)
	if err != nil {
		t.Fatal(err)
	}
	wrongRotatedSigner, err := wallet.NewPQKeyPairForAddress(rotatedAddrKP.Address, mlCore2)
	if err != nil {
		t.Fatal(err)
	}
	// Native unrotated 0x02 signer bound to mlSigner3.Address (NO [0x09] cached key in storage ->
	// exercises the uncached DerivePQAddressFromWire mismatch branch independently!):
	mismatched02Signer, err := wallet.NewPQKeyPairForAddress(mlSigner3.Address, mlCore1)
	if err != nil {
		t.Fatal(err)
	}
	// Native unrotated 0x02 signer bound to mlSigner2.Address where [0x09] cached key is mlCore3:
	cachedMismatch02Signer, err := wallet.NewPQKeyPairForAddress(mlSigner2.Address, mlCore2)
	if err != nil {
		t.Fatal(err)
	}
	// Unrotated 0x00 address attempting to sign with a PQ key when no AuthRecord exists:
	unrotated00PQSigner, err := wallet.NewPQKeyPairForAddress(unrotated00KP.Address, mlCore1)
	if err != nil {
		t.Fatal(err)
	}
	hybCore, err := crypto.NewHybridEdMLDSA44KeyPair(bytes.Repeat([]byte{0x11}, 32), bytes.Repeat([]byte{0x22}, 32))
	if err != nil {
		t.Fatal(err)
	}
	hybSigner, err := wallet.NewPQKeyPairForAddress(legacyProd.Address, hybCore)
	if err != nil {
		t.Fatal(err)
	}

	params, err := pqPillarParams(t, sporkOwner.Address).With(func(c *common.ProtocolParamsConfig) {
		c.UpdateMinMomentumHeightDiff = 1
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := params.Config()

	// Case 1: Pre-Spork-#10 (PQAccounts NOT active at H=2): PQ signer rejected before execution!
	{
		mp, ap, _, mvm := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
			pqFundAndFusePatch(t, p, legacyProd.Address)
			pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
		})
		sel := NewContentSelector(ContentSelectorConfig{
			AccountPool:  ap,
			MomentumPool: mp,
			MomentumVM:   mvm,
			Params:       params,
		})
		_, bErr := sel.SelectAndBuildMomentum(context.Background(), BuildRequest{
			SlotStartTime:  time.Unix(genesisTs+10, 0).UTC(),
			ProducerSigner: mlSigner1,
		})
		if !errors.Is(bErr, engine.ErrMProducerInvalid) {
			t.Fatalf("pre-Spork-#10 PQ signer SelectAndBuildMomentum = %v, want ErrMProducerInvalid", bErr)
		}
	}

	// Case 2: Post-Spork-#10 (pre-sunset at H=3, sunset at H=4) WITH observable execution-ordering proof!
	{
		mp, ap, sup, mvm := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
			pqFundAndFusePatch(t, p, legacyProd.Address, mlSigner1.Address)
			pq06SeedActivePillarPatch(t, p, "OrderPillar", legacyProd.Address, legacyProd.Address, cfg.PillarRegisterZnnAmount, genesisTs)

			// Seed active AuthRecord on rotatedAddrKP.Address -> mlCore1.
			encRec, rErr := chain.EncodeAuthRecord(chain.AuthRecord{
				ActiveAlgId:      crypto.AlgMLDSA44,
				ActivePublicKey:  mlCore1.PublicKeyWire()[1:],
				ActivePubKeyHash: crypto.SHA3256(mlCore1.PublicKeyWire()),
				RotationNonce:    1,
			})
			if rErr != nil {
				t.Fatal(rErr)
			}
			kAuth := chain.NomAuthRecordLogicalKey(rotatedAddrKP.Address)
			p.Put(kAuth[:], encRec)

			// Seed [0x09] cached public key on mlSigner2.Address -> mlCore3 (so mlCore2 mismatches [0x09]!).
			pref2 := chain.AccountStorePrefix(mlSigner2.Address)
			kCached := append(append([]byte(nil), pref2[:]...), chain.KeyAccountCachedPublicKey)
			p.Put(kCached, mlCore3.PublicKeyWire())

			pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
			pqPutSporkPatch(t, p, types.Hash(cfg.PQAccountsSporkID), "pq", 2)
			pqPutSporkPatch(t, p, types.Hash(cfg.LegacyCryptoSunsetSporkID), "sunset", 4)
		})
		countedEpoch := &pq06SimpleEpochProvider{ticker: election.NewTicker(genesisTs)}
		sup = supervisor.NewSupervisor(supervisor.SupervisorConfig{
			Registry:   supervisor.NewFullRegistry(params),
			Params:     params,
			EpochStats: countedEpoch,
		})
		mvm = supervisor.NewMomentumVM(sup)

		// Commit H=2 containing a legacyProd send to PillarContract (acknowledging MA = H=1),
		// WITHOUT including PillarContract's ContractReceive yet!
		ms1, rel1 := mp.GetFrontierMomentumStore()
		ma1, _ := ms1.Identifier()
		updData := abi_common.PackUpdate()
		send1 := &nom.AccountBlock{
			Version:              1,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			Height:               1,
			MomentumAcknowledged: ma1,
			Address:              legacyProd.Address,
			ToAddress:            types.PillarContract,
			Data:                 updData,
			FusedPlasma:          120_000,
			PublicKey:            append([]byte(nil), legacyProd.Public...),
		}
		send1.Hash = send1.ComputeHash()
		sig1, _ := legacyProd.Sign(send1.Hash[:])
		send1.Signature = sig1[:]
		vctx2 := verifier.NewStoreContext(ms1, mp, ap, params).WithInclusionHeight(2)
		txS1, err := sup.ApplyBlock(vctx2, send1, supervisor.ApplyOptions{ContractReceiveRules: true, MomentumStore: ms1, InclusionHeight: 2})
		rel1()
		if err != nil {
			t.Fatal(err)
		}
		if err := ap.AddAccountBlockTransaction(txS1, false, pow.MinResourcePrice, pow.MinResourcePrice); err != nil {
			t.Fatal(err)
		}

		baseSel := NewContentSelector(ContentSelectorConfig{
			AccountPool:  ap,
			MomentumPool: mp,
			MomentumVM:   mvm,
			Params:       params,
		})
		built2, err := baseSel.SelectAndBuildMomentum(context.Background(), BuildRequest{
			SlotStartTime: time.Unix(genesisTs+10, 0).UTC(),
			ProducerKey:   legacyProd,
		})
		if err != nil {
			t.Fatalf("build H=2: %v", err)
		}
		if err := mp.AddMomentumTransaction(built2.Tx); err != nil {
			t.Fatalf("commit H=2: %v", err)
		}

		// Enqueue PillarContract's ContractReceive into AccountPool at frontier H=2 so ANY
		// candidate validation (SelectCandidates) or VM execution (ApplyMomentum) invokes
		// Pillar.Update() -> countedEpoch.EpochTicker()!
		ar, err := NewAutoReceiver(AutoReceiverConfig{
			MomentumPool: mp,
			AccountPool:  ap,
			Supervisor:   sup,
		})
		if err != nil {
			t.Fatal(err)
		}
		recvs, err := ar.GenerateRoundRobin(context.Background(), 10)
		if err != nil || len(recvs) != 1 {
			t.Fatalf("AutoReceiver queued at H=2 = (%d, %v), want 1 ContractReceive", len(recvs), err)
		}
		countedEpoch.tickerCalls.Store(0)

		sel := NewContentSelector(ContentSelectorConfig{
			AccountPool:  ap,
			MomentumPool: mp,
			MomentumVM:   mvm,
			Params:       params,
		})

		// At H_inc = 3 (post-Spork-#10, pre-sunset): native unrotated 0x02 mismatched address,
		// [0x09] cached-key mismatch, unrotated 0x00 PQ signer, and wrong-key rotated 0x00 signer
		// MUST all fail preflight with ErrMProducerInvalid AND zero VM/candidate executions!
		slot3 := time.Unix(genesisTs+20, 0).UTC()
		for _, bad := range []struct {
			name   string
			signer wallet.BlockSigner
		}{
			{"mismatched-explicit-0x02", mismatched02Signer},
			{"cached-pubkey-mismatch-0x02", cachedMismatch02Signer},
			{"unrotated-0x00-with-PQ-key", unrotated00PQSigner},
			{"wrong-rotated-0x00-key", wrongRotatedSigner},
		} {
			if _, bErr := sel.SelectAndBuildMomentum(context.Background(), BuildRequest{
				SlotStartTime:  slot3,
				ProducerSigner: bad.signer,
			}); !errors.Is(bErr, engine.ErrMProducerInvalid) {
				t.Fatalf("H=3 %s SelectAndBuildMomentum = %v, want ErrMProducerInvalid", bad.name, bErr)
			}
			if got := countedEpoch.tickerCalls.Load(); got != 0 {
				t.Fatalf("H=3 %s ran candidate validation or VM before preflight! tickerCalls=%d, want 0", bad.name, got)
			}
		}

		// Queue a 2nd Pillar.Update() send from mlSigner1 so H=3 BOTH executes recvs[0] (proving
		// tickerCalls >= 2 on valid H=3!) AND leaves a fresh pending send for H=4 post-sunset!
		ms2, rel2 := mp.GetFrontierMomentumStore()
		ma2, _ := ms2.Identifier()
		send2 := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			Height:               1,
			MomentumAcknowledged: ma2,
			Address:              mlSigner1.Address,
			ToAddress:            types.PillarContract,
			Data:                 updData,
			FusedPlasma:          120_000,
		}
		pqSignV2(t, send2, mlCore1, true)
		vctx3 := verifier.NewStoreContext(ms2, mp, ap, params).WithInclusionHeight(3)
		txS2, err := sup.ApplyBlock(vctx3, send2, supervisor.ApplyOptions{ContractReceiveRules: true, MomentumStore: ms2, InclusionHeight: 3})
		rel2()
		if err != nil {
			t.Fatal(err)
		}
		if err := ap.AddAccountBlockTransaction(txS2, true, pow.MinResourcePrice, pow.MinResourcePrice); err != nil {
			t.Fatal(err)
		}
		countedEpoch.tickerCalls.Store(0)

		built3, err := sel.SelectAndBuildMomentum(context.Background(), BuildRequest{
			SlotStartTime:  slot3,
			ProducerSigner: mlSigner1,
		})
		if err != nil {
			t.Fatalf("valid H=3 SelectAndBuildMomentum: %v", err)
		}
		if got := countedEpoch.tickerCalls.Load(); got < 2 {
			t.Fatalf("expected valid H=3 SelectAndBuildMomentum to execute Pillar.Update in selection + VM (tickerCalls=%d, want >= 2)", got)
		}
		if err := mp.AddMomentumTransaction(built3.Tx); err != nil {
			t.Fatalf("commit H=3: %v", err)
		}

		// Enqueue send2's ContractReceive at frontier H=3, reset tickerCalls, and verify post-sunset
		// H_inc = 4 rejects classical Ed25519 and 0x81 hybrid signers BEFORE selection/VM execution!
		recvs4, err := ar.GenerateRoundRobin(context.Background(), 10)
		if err != nil || len(recvs4) != 1 {
			t.Fatalf("AutoReceiver queued at H=3 = (%d, %v), want 1 ContractReceive", len(recvs4), err)
		}
		countedEpoch.tickerCalls.Store(0)

		slot4 := time.Unix(genesisTs+30, 0).UTC()
		for _, bad := range []wallet.BlockSigner{legacyProd, hybSigner} {
			if _, bErr := sel.SelectAndBuildMomentum(context.Background(), BuildRequest{
				SlotStartTime:  slot4,
				ProducerSigner: bad,
			}); !errors.Is(bErr, engine.ErrMProducerInvalid) {
				t.Fatalf("H=4 post-sunset badSigner(alg=0x%02x) = %v, want ErrMProducerInvalid", bad.AlgID(), bErr)
			}
			if got := countedEpoch.tickerCalls.Load(); got != 0 {
				t.Fatalf("H=4 post-sunset badSigner invoked VM/selection tickerCalls=%d, want 0", got)
			}
		}

		// Valid pure-PQ mlSigner1 at H_inc = 4 succeeds and executes recvs4[0] (tickerCalls >= 2)!
		built4, err := sel.SelectAndBuildMomentum(context.Background(), BuildRequest{
			SlotStartTime:  slot4,
			ProducerSigner: mlSigner1,
		})
		if err != nil {
			t.Fatalf("valid H=4 SelectAndBuildMomentum: %v", err)
		}
		if got := countedEpoch.tickerCalls.Load(); got < 2 {
			t.Fatalf("expected valid H=4 SelectAndBuildMomentum tickerCalls >= 2, got %d", got)
		}
		if err := mp.AddMomentumTransaction(built4.Tx); err != nil {
			t.Fatalf("commit H=4: %v", err)
		}
	}
}

// TestPQ06_ContractUpdater_PostSunsetEarlyReturn_ReAttestAfterReceive_AndLockFreeCallback
// verifies T2-05, T2-06, and T2-07:
//  1. T2-05: When SporkBitLegacyCryptoSunset activates at H_inc (even with custom
//     params SporkIDs and pre-sunset frontier H_sunset-1 where SporkBitPQAccounts
//     is already active), an unfused Pillar with a classical or hybrid signer
//     returns early from ContractUpdater.Run without starting background Equi-X PoW workers.
//  2. T2-06: After SetMaxProtocolVersion(3) is confirmed AND received by PillarContract
//     (clearing Pillar mailbox pending without setting account [0x06] IsReceived),
//     a subsequent downgrade of [0x08] within 32 blocks immediately triggers a fresh
//     SetMaxProtocolVersion(3) re-attestation instead of being suppressed.
//  3. T2-07: ContractUpdater.OnGenerated runs outside cu.runMu so a callback may
//     safely invoke cu.SetCoinbaseSigner without deadlocking.
func TestPQ06_ContractUpdater_PostSunsetEarlyReturn_ReAttestAfterReceive_AndLockFreeCallback(t *testing.T) {
	t.Parallel()

	const genesisTs = 1_700_000_000
	sporkOwner := testKeyPair(t, 0xf1)
	unfusedLegacy := testKeyPair(t, 0xf2)
	hybCore, err := crypto.NewHybridEdMLDSA44KeyPair(bytes.Repeat([]byte{0x31}, 32), bytes.Repeat([]byte{0x32}, 32))
	if err != nil {
		t.Fatal(err)
	}
	unfusedHybrid, err := wallet.NewPQKeyPairForAddress(unfusedLegacy.Address, hybCore)
	if err != nil {
		t.Fatal(err)
	}

	// 1. T2-05: Custom LegacyCryptoSunsetSporkID activating at H_inc = 3 while frontier H = 2
	// already has Sporks #9 & #10 active (useV2 == true, frontier pre-sunset, H_inc post-sunset!):
	customSunsetID := [32]byte{0x99, 0x88, 0x77, 0x66}
	customParams, err := pqPillarParams(t, sporkOwner.Address).With(func(c *common.ProtocolParamsConfig) {
		c.LegacyCryptoSunsetSporkID = customSunsetID
		for i := range c.Phase1ASporks {
			if c.Phase1ASporks[i].Name == "LegacyCryptoSunsetSpork" {
				c.Phase1ASporks[i].ID = customSunsetID
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	customCfg := customParams.Config()
	{
		mp, ap, sup, mvm := pq06NewTestStack(t, customParams, genesisTs, func(p *storage.Patch) {
			pq06SeedActivePillarPatch(t, p, "UnfusedSunset", unfusedLegacy.Address, unfusedLegacy.Address, customCfg.PillarRegisterZnnAmount, genesisTs)
			pqPutSporkPatch(t, p, types.Hash(customCfg.DynamicPlasmaSporkID), "dp", 2)
			pqPutSporkPatch(t, p, types.Hash(customCfg.StateRootSporkID), "sr", 2)
			pqPutSporkPatch(t, p, types.Hash(customCfg.PQAccountsSporkID), "pq", 2)
			pqPutSporkPatch(t, p, types.Hash(customSunsetID), "custom-sunset", 3)
		})
		// Advance frontier to H=2 (pre-sunset, Sporks #9 & #10 active so useV2 == true at frontier H=2).
		sel := NewContentSelector(ContentSelectorConfig{
			AccountPool:  ap,
			MomentumPool: mp,
			MomentumVM:   mvm,
			Params:       customParams,
		})
		built2, bErr := sel.SelectAndBuildMomentum(context.Background(), BuildRequest{
			SlotStartTime: time.Unix(genesisTs+10, 0).UTC(),
			ProducerKey:   unfusedLegacy,
		})
		if bErr != nil {
			t.Fatalf("build H=2: %v", bErr)
		}
		if err := mp.AddMomentumTransaction(built2.Tx); err != nil {
			t.Fatalf("commit H=2: %v", err)
		}

		cu, err := NewContractUpdater(ContractUpdaterConfig{
			MomentumPool: mp,
			AccountPool:  ap,
			Supervisor:   sup,
			CoinbaseKey:  unfusedLegacy,
			Params:       customParams,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cu.Close)

		// Frontier is H=2 (useV2 == true, pre-sunset), while H_inc = 3 activates customSunsetID!
		for _, disallowed := range []wallet.BlockSigner{unfusedLegacy, unfusedHybrid} {
			if err := cu.SetCoinbaseSigner(disallowed); err != nil {
				t.Fatal(err)
			}
			res, rErr := cu.Run(context.Background())
			if rErr != nil || (res != nil && len(res.Scheduled) != 0) {
				t.Fatalf("post-sunset ContractUpdater.Run(alg=0x%02x) = (%+v, %v), want empty no-op",
					disallowed.AlgID(), res, rErr)
			}
			cu.powMu.Lock()
			powRunning := cu.powRunning
			cu.powMu.Unlock()
			if powRunning {
				t.Fatalf("T2-05 regression: background Equi-X PoW started post-sunset for disallowed signer alg=0x%02x!",
					disallowed.AlgID())
			}
		}
	}

	// 2. T2-06 & T2-07: Fused PQ Pillar worker attests v3 -> receives v3 -> downgrades to v2 ->
	// immediately re-attests v3 (T2-06), while OnGenerated callback invokes SetCoinbaseSigner
	// synchronously without deadlocking on cu.runMu (T2-07)!
	var mlSeed [32]byte
	mlSeed[0] = 0xf5
	mlCore, err := crypto.NewMLDSA44PQKeyPair(mlSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	mlProd, err := wallet.NewPQKeyPair(mlCore)
	if err != nil {
		t.Fatal(err)
	}
	params, err := pqPillarParams(t, sporkOwner.Address).With(func(c *common.ProtocolParamsConfig) {
		c.UpdateMinMomentumHeightDiff = 1
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := params.Config()

	mp, ap, sup, mvm := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
		pqFundAndFusePatch(t, p, mlProd.Address)
		pq06SeedActivePillarPatch(t, p, "ReAttestPQ", mlProd.Address, mlProd.Address, cfg.PillarRegisterZnnAmount, genesisTs)
		pqPutSporkPatch(t, p, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
		pqPutSporkPatch(t, p, types.Hash(cfg.PQAccountsSporkID), "pq", 2)
	})

	var callbackSwapCount atomic.Uint32
	var cuRef *ContractUpdater
	cu, err := NewContractUpdater(ContractUpdaterConfig{
		MomentumPool:   mp,
		AccountPool:    ap,
		Supervisor:     sup,
		CoinbaseSigner: mlProd,
		Params:         params,
		OnGenerated: func(_ *nom.AccountBlock) {
			// T2-07: Calling SetCoinbaseSigner inside OnGenerated acquires cu.runMu!
			// Prior to T2-07, OnGenerated fired while cu.Run held cu.runMu -> instant deadlock.
			if err := cuRef.SetCoinbaseSigner(mlProd); err != nil {
				t.Errorf("OnGenerated -> SetCoinbaseSigner: %v", err)
			}
			callbackSwapCount.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cuRef = cu
	t.Cleanup(cu.Close)

	clk := common.NewMockClock(time.Unix(genesisTs+10, 0).UTC())
	worker, err := NewPillarWorker(WorkerConfig{
		MomentumPool:   mp,
		AccountPool:    ap,
		MomentumVM:     mvm,
		Supervisor:     sup,
		ProducerSigner: mlProd,
		Params:         params,
		Clock:          clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(worker.Stop)
	// Replace worker's updater with our callback-instrumented cu so every slot exercises both T2-06 and T2-07!
	worker.updater.Close()
	worker.updater = cu

	runSlot := func(ts uint64) *ProduceResult {
		t.Helper()
		st := time.Unix(int64(ts), 0).UTC()
		clk.Set(st)
		res, sErr := worker.ProduceSlot(context.Background(), SlotEvent{
			Producer:  mlProd.Address,
			StartTime: st,
			EndTime:   st.Add(10 * time.Second),
		})
		if sErr != nil || res == nil || res.Detailed == nil {
			t.Fatalf("ProduceSlot(ts=%d): res=%+v err=%v", ts, res, sErr)
		}
		return res
	}

	// H=2: commits initial Momentum v3 so frontier H=2 has Sporks #9 & #10 active (useV2 == true for mlProd).
	_ = runSlot(genesisTs + 10)

	// H=3: ContractUpdater emits initial SetMaxProtocolVersion(3) send (and fires OnGenerated outside runMu)!
	r3 := runSlot(genesisTs + 20)
	if callbackSwapCount.Load() == 0 {
		t.Fatal("expected OnGenerated callback to fire on H=3 SetMaxProtocolVersion(3) send")
	}
	var firstAttestHash types.Hash
	for _, b := range r3.Detailed.AccountBlocks {
		if b.Address == mlProd.Address && bytes.HasPrefix(b.Data, pillar_contract.SelectorSetMaxProtocolVersion[:]) {
			firstAttestHash = b.Hash
		}
	}
	if firstAttestHash == types.ZeroHash {
		t.Fatalf("expected SetMaxProtocolVersion(3) send in H=3, got %+v", r3.Detailed.AccountBlocks)
	}

	// H=4: AutoReceiver confirms PillarContract's ContractReceive for firstAttestHash -> [0x08].MaxVersion = 3.
	_ = runSlot(genesisTs + 30)
	{
		ms4, rel4 := mp.GetFrontierMomentumStore()
		// Crucial invariant driving T2-06: embedded receives clear mailbox IsPending, NOT account [0x06] IsReceived!
		if pend, pErr := ms4.GetAccountMailbox(types.PillarContract).IsPending(firstAttestHash); pErr != nil || pend {
			rel4()
			t.Fatalf("expected firstAttestHash to no longer be pending in PillarContract mailbox after H=4 (pend=%v err=%v)", pend, pErr)
		}
		isRecv, _ := ms4.GetAccountStore(types.PillarContract).IsReceived(firstAttestHash)
		if isRecv {
			rel4()
			t.Fatal("expected PillarContract AccountStore.IsReceived to remain false for embedded mailbox receives")
		}
		// Submit manual SetMaxProtocolVersion(2) downgrade into AccountPool for H=5!
		ma4, _ := ms4.Identifier()
		prevHH, _ := ms4.GetAccountStore(mlProd.Address).Identifier()
		downData, _ := pillar_contract.ABI().PackMethod("SetMaxProtocolVersion", uint16(2))
		downBlk := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			PreviousHash:         prevHH.Hash,
			Height:               prevHH.Height + 1,
			MomentumAcknowledged: ma4,
			Address:              mlProd.Address,
			ToAddress:            types.PillarContract,
			Data:                 downData,
			FusedPlasma:          120_000,
		}
		pqSignV2(t, downBlk, mlCore, false)
		vctx5 := verifier.NewStoreContext(ms4, mp, ap, params).WithInclusionHeight(5)
		txDown, dErr := sup.ApplyBlock(vctx5, downBlk, supervisor.ApplyOptions{ContractReceiveRules: true, MomentumStore: ms4, InclusionHeight: 5})
		rel4()
		if dErr != nil {
			t.Fatalf("ApplyBlock(SetMaxProtocolVersion(2)): %v", dErr)
		}
		if err := ap.AddAccountBlockTransaction(txDown, true, pow.MinResourcePrice, pow.MinResourcePrice); err != nil {
			t.Fatal(err)
		}
	}

	// H=5: confirms SetMaxProtocolVersion(2) send; H=6: AutoReceiver executes PillarContract receive -> [0x08].MaxVersion = 2!
	_ = runSlot(genesisTs + 40)
	_ = runSlot(genesisTs + 50)

	// H=7: ContractUpdater sees [0x08].MaxVersion == 2 < 3 and MUST re-attest SetMaxProtocolVersion(3)
	// immediately (even though firstAttestHash is only 2 blocks behind on mlProd's account chain)!
	swapsBeforeH7 := callbackSwapCount.Load()
	r7 := runSlot(genesisTs + 60)
	var reAttested bool
	for _, b := range r7.Detailed.AccountBlocks {
		if b.Address == mlProd.Address && bytes.HasPrefix(b.Data, pillar_contract.SelectorSetMaxProtocolVersion[:]) {
			reAttested = true
		}
	}
	if !reAttested || callbackSwapCount.Load() <= swapsBeforeH7 {
		t.Fatalf("T2-06 regression: ContractUpdater failed to re-attest SetMaxProtocolVersion(3) in H=7 (reAttested=%v, callbacks=%d->%d)",
			reAttested, swapsBeforeH7, callbackSwapCount.Load())
	}

	// H=8: AutoReceiver executes re-attestation receive -> [0x08].MaxVersion restored to 3!
	_ = runSlot(genesisTs + 70)
	ms8, rel8 := mp.GetFrontierMomentumStore()
	defer rel8()
	kPV := pillar_contract.PillarProtocolVersionKey("ReAttestPQ")
	rawPV, ok, err := ms8.GetAccountStore(types.PillarContract).GetStorage(kPV[:])
	if err != nil || !ok {
		t.Fatalf("[0x08] ReAttestPQ missing after H=8: ok=%v err=%v", ok, err)
	}
	var pv pillar_contract.PillarProtocolVersion
	if err := pillar_contract.ABI().UnpackVariable(&pv, "pillarProtocolVersion", rawPV); err != nil {
		t.Fatal(err)
	}
	if pv.MaxVersion != params.EffectiveMaxProtocolVersion() {
		t.Fatalf("[0x08].MaxVersion after re-attestation = %d, want %d", pv.MaxVersion, params.EffectiveMaxProtocolVersion())
	}
}

func TestPQ06_UpdaterRejectsCorruptAndOverlongStoredRecords(t *testing.T) {
	t.Parallel()
	var user types.Address
	user[0] = types.PQUserAddrByte
	user[19] = 0x91
	fk := plasma.FusedAmountKey(user)
	lk := abi_common.LastUpdateKey()

	for _, bad := range [][]byte{
		{},
		{0x01, 0x02},
		bytes.Repeat([]byte{0x01}, 31),
		bytes.Repeat([]byte{0x01}, 33),
		bytes.Repeat([]byte{0x01}, 64),
	} {
		ms := chain.NewMomentumStoreOverlay(storage.NewFlatOverlay(nil, nil, nil), nil, nil)
		if err := ms.GetAccountStore(types.PlasmaContract).SetStorage(fk[:], bad); err != nil {
			t.Fatal(err)
		}
		if _, err := readBeneficiaryFusedQsr(ms, user); err == nil || !vmerr.IsInternalError(err) {
			t.Fatalf("readBeneficiaryFusedQsr(len=%d) = %v, want vmerr.InternalError", len(bad), err)
		}

		if err := ms.GetAccountStore(types.PillarContract).SetStorage(lk[:], bad); err != nil {
			t.Fatal(err)
		}
		if _, err := readContractLastUpdateHeight(ms, types.PillarContract); err == nil || !vmerr.IsInternalError(err) {
			t.Fatalf("readContractLastUpdateHeight(len=%d) = %v, want vmerr.InternalError", len(bad), err)
		}
	}

	// Absent defaults remain zero without error; canonical 32-byte encodings round-trip cleanly.
	msClean := chain.NewMomentumStoreOverlay(storage.NewFlatOverlay(nil, nil, nil), nil, nil)
	if qsr, err := readBeneficiaryFusedQsr(msClean, user); err != nil || !qsr.IsZero() {
		t.Fatalf("absent readBeneficiaryFusedQsr = (%v, %v), want (0, nil)", qsr, err)
	}
	if h, err := readContractLastUpdateHeight(msClean, types.PillarContract); err != nil || h != 0 {
		t.Fatalf("absent readContractLastUpdateHeight = (%d, %v), want (0, nil)", h, err)
	}

	// End-to-end ContractUpdater.Run() MUST propagate both update-read corruption (e.g. 33-byte
	// lastUpdate) and attestation-read corruption (e.g. overlong producingPillarName) as
	// vmerr.InternalError instead of silently succeeding!
	const genesisTs = uint64(1_700_000_000)
	sporkOwner := testKeyPair(t, 0xd1)
	legacyProd := testKeyPair(t, 0xd2)
	params, err := pqPillarParams(t, sporkOwner.Address).With(func(c *common.ProtocolParamsConfig) {
		c.UpdateMinMomentumHeightDiff = 1
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := params.Config()
	advanceToH2 := func(mp *chain.MomentumPool, extraPatch *storage.Patch) {
		ms1, rel1 := mp.GetFrontierMomentumStore()
		fh1, err := ms1.FrontierHeader()
		rel1()
		if err != nil || fh1 == nil {
			t.Fatalf("FrontierHeader H=1: (%v, %v)", fh1, err)
		}
		if extraPatch == nil {
			extraPatch = storage.NewPatch()
		}
		m2 := &nom.Momentum{
			Version:         1,
			ChainIdentifier: params.ChainIdentifier(),
			PreviousHash:    fh1.Hash,
			Height:          2,
			TimestampUnix:   genesisTs + 10,
			ChangesHash:     extraPatch.PatchHash(),
			PublicKey:       append([]byte(nil), legacyProd.Public...),
		}
		m2.Hash = m2.ComputeHash()
		sig2, _ := legacyProd.Sign(m2.Hash[:])
		m2.Signature = sig2[:]
		if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
			Detailed: &nom.DetailedMomentum{Momentum: m2},
			Changes:  extraPatch,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Case A: 33-byte lastUpdate on PillarContract (while attestation already satisfied at MaxVersion).
	{
		mp, ap, sup, _ := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
			pqFundAndFusePatch(t, p, legacyProd.Address)
			pq06SeedActivePillarPatch(t, p, "CorruptLUPQ", legacyProd.Address, legacyProd.Address, cfg.PillarRegisterZnnAmount, int64(genesisTs))
			pqPutSporkPatch(t, p, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
			pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
			pvPacked, pErr := pillar_contract.ABI().PackVariable("pillarProtocolVersion", params.EffectiveMaxProtocolVersion(), uint16(0), uint64(0), uint64(0))
			if pErr != nil {
				t.Fatal(pErr)
			}
			pvKey := pillar_contract.PillarProtocolVersionKey("CorruptLUPQ")
			putContractStorage(p, types.PillarContract, pvKey[:], pvPacked)
			putContractStorage(p, types.PillarContract, lk[:], bytes.Repeat([]byte{0x01}, 33))
		})
		advanceToH2(mp, nil)
		cu, err := NewContractUpdater(ContractUpdaterConfig{
			MomentumPool:   mp,
			AccountPool:    ap,
			Supervisor:     sup,
			CoinbaseSigner: legacyProd,
			Params:         params,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cu.Close)
		if _, runErr := cu.Run(context.Background()); runErr == nil || !vmerr.IsInternalError(runErr) {
			t.Fatalf("ContractUpdater.Run(33-byte lastUpdate) = %v, want vmerr.InternalError", runErr)
		}
	}

	// Case B: Overlong producingPillarName (+1 trailing byte) during needsProtocolVersionAttestation.
	{
		mp, ap, sup, _ := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
			pqFundAndFusePatch(t, p, legacyProd.Address)
			pq06SeedActivePillarPatch(t, p, "CorruptAttestPQ", legacyProd.Address, legacyProd.Address, cfg.PillarRegisterZnnAmount, int64(genesisTs))
			pqPutSporkPatch(t, p, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
			pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
			prodKey := pillar_contract.ProducingPillarNameKey(legacyProd.Address)
			canonName, pErr := pillar_contract.ABI().PackVariable("producingPillarName", "CorruptAttestPQ")
			if pErr != nil {
				t.Fatal(pErr)
			}
			putContractStorage(p, types.PillarContract, prodKey[:], append(canonName, 0x00))
		})
		advanceToH2(mp, nil)
		cu, err := NewContractUpdater(ContractUpdaterConfig{
			MomentumPool:   mp,
			AccountPool:    ap,
			Supervisor:     sup,
			CoinbaseSigner: legacyProd,
			Params:         params,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cu.Close)
		if _, runErr := cu.Run(context.Background()); runErr == nil || !vmerr.IsInternalError(runErr) {
			t.Fatalf("ContractUpdater.Run(overlong producingPillarName) = %v, want vmerr.InternalError", runErr)
		}
	}

	// Case C: Malformed 33-byte coinbase balance during Step 2 Update() submission MUST propagate
	// vmerr.InternalError from ContractUpdater.Run() instead of returning empty schedule & nil error!
	{
		mp, ap, sup, _ := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
			pqFundAndFusePatch(t, p, legacyProd.Address)
			pq06SeedActivePillarPatch(t, p, "CorruptBalPQ", legacyProd.Address, legacyProd.Address, cfg.PillarRegisterZnnAmount, int64(genesisTs))
			pqPutSporkPatch(t, p, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
			pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
			pvPacked, pErr := pillar_contract.ABI().PackVariable("pillarProtocolVersion", params.EffectiveMaxProtocolVersion(), uint16(0), uint64(0), uint64(0))
			if pErr != nil {
				t.Fatal(pErr)
			}
			pvKey := pillar_contract.PillarProtocolVersionKey("CorruptBalPQ")
			putContractStorage(p, types.PillarContract, pvKey[:], pvPacked)

			pref := chain.AccountStorePrefix(legacyProd.Address)
			balKey := make([]byte, 0, len(pref)+1+len(types.ZeroTokenStandard))
			balKey = append(balKey, pref[:]...)
			balKey = append(balKey, chain.PrefixAccountBalance)
			balKey = append(balKey, types.ZeroTokenStandard[:]...)
			p.Put(balKey, bytes.Repeat([]byte{0x01}, 33))
		})
		advanceToH2(mp, nil)
		cu, err := NewContractUpdater(ContractUpdaterConfig{
			MomentumPool:   mp,
			AccountPool:    ap,
			Supervisor:     sup,
			CoinbaseSigner: legacyProd,
			Params:         params,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cu.Close)
		if _, runErr := cu.Run(context.Background()); runErr == nil || !vmerr.IsInternalError(runErr) {
			t.Fatalf("ContractUpdater.Run(33-byte coinbase balance) = %v, want vmerr.InternalError", runErr)
		}
	}

	// Case D: Present-empty []byte{} coinbase AuthRegistry[0x01] authRecord in signerMatchesActiveAuth
	// MUST return vmerr.IsInternalError(err) == true from ContractUpdater.Run()!
	{
		mp, ap, sup, _ := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
			pqFundAndFusePatch(t, p, legacyProd.Address)
			pq06SeedActivePillarPatch(t, p, "CorruptAuthPQ", legacyProd.Address, legacyProd.Address, cfg.PillarRegisterZnnAmount, int64(genesisTs))
			authKey := chain.AuthRecordStorageKey(legacyProd.Address)
			putContractStorage(p, types.AuthRegistryContract, authKey[:], []byte{})
		})
		advanceToH2(mp, nil)
		cu, err := NewContractUpdater(ContractUpdaterConfig{
			MomentumPool:   mp,
			AccountPool:    ap,
			Supervisor:     sup,
			CoinbaseSigner: legacyProd,
			Params:         params,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cu.Close)
		if _, runErr := cu.Run(context.Background()); runErr == nil || !vmerr.IsInternalError(runErr) {
			t.Fatalf("ContractUpdater.Run(present-empty coinbase authRecord) = %v, want vmerr.InternalError", runErr)
		}
	}

	// Case E: Malformed 2-byte coinbase [0x00] frontier identifier in coinbaseFrontier MUST return
	// vmerr.IsInternalError(err) == true from ContractUpdater.Run()!
	{
		mp, ap, sup, _ := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
			pqFundAndFusePatch(t, p, legacyProd.Address)
			pq06SeedActivePillarPatch(t, p, "CorruptFrontPQ", legacyProd.Address, legacyProd.Address, cfg.PillarRegisterZnnAmount, int64(genesisTs))
			pref := chain.AccountStorePrefix(legacyProd.Address)
			frontKey := append(pref[:], 0x00)
			p.Put(frontKey, []byte{0xde, 0xad})
		})
		advanceToH2(mp, nil)
		cu, err := NewContractUpdater(ContractUpdaterConfig{
			MomentumPool:   mp,
			AccountPool:    ap,
			Supervisor:     sup,
			CoinbaseSigner: legacyProd,
			Params:         params,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cu.Close)
		if _, runErr := cu.Run(context.Background()); runErr == nil || !vmerr.IsInternalError(runErr) {
			t.Fatalf("ContractUpdater.Run(malformed coinbase frontier) = %v, want vmerr.InternalError", runErr)
		}
	}

	// Case F: Fault-injected frontier read failure inside AccountPool admission (triggered right after
	// the 1st scheduled Update() is admitted, failing on the 2nd Update()'s NewAcknowledgementRequirement)
	// MUST return vmerr.InternalError from ContractUpdater.Run() instead of silently returning 3 scheduled
	// updates & nil error, while ordinary pool rejections preserve non-internal rejection semantics!
	{
		if rejErr := wrapUpdaterAdmissionErr(chain.ErrBlockAlreadyInPool); !errors.Is(rejErr, chain.ErrBlockAlreadyInPool) || vmerr.IsInternalError(rejErr) {
			t.Fatalf("wrapUpdaterAdmissionErr(ErrBlockAlreadyInPool) = %v, want non-internal ErrBlockAlreadyInPool", rejErr)
		}
		if worseErr := wrapUpdaterAdmissionErr(pow.ErrBlockPriceWorse); !errors.Is(worseErr, pow.ErrBlockPriceWorse) || vmerr.IsInternalError(worseErr) {
			t.Fatalf("wrapUpdaterAdmissionErr(ErrBlockPriceWorse) = %v, want non-internal ErrBlockPriceWorse", worseErr)
		}
		cleanEng := storage.NewMemEngine()
		t.Cleanup(func() { _ = cleanEng.Close() })
		cleanStore, err := storage.NewVersionedStore(cleanEng, storage.DefaultVersionedOptions())
		if err != nil {
			t.Fatal(err)
		}
		corruptEng := storage.NewMemEngine()
		t.Cleanup(func() { _ = corruptEng.Close() })
		corruptStore, err := storage.NewVersionedStore(corruptEng, storage.DefaultVersionedOptions())
		if err != nil {
			t.Fatal(err)
		}
		// Seed corruptStore at height 2 with a malformed MomentumStore frontier key [0x00] while
		// keeping the account frontier clean, so Update #2 passes availableFusionAt and ApplyBlock
		// (against cleanStore's frontierStore) and fails specifically inside AccountPool admission
		// (NewAcknowledgementRequirement at view.Height == 2 > 1 -> wrapUpdaterAdmissionErr)!
		if err := corruptStore.Add(1, types.Hash{0xaa}, storage.NewPatch()); err != nil {
			t.Fatal(err)
		}
		badPatch := storage.NewPatch()
		badPatch.Put([]byte{0x00}, []byte{0xde, 0xad})
		if err := corruptStore.Add(2, types.Hash{0xbb}, badPatch); err != nil {
			t.Fatal(err)
		}

		faultStable := &pq06SwitchableStableProvider{clean: cleanStore, corrupt: corruptStore}
		ap := chain.NewAccountPool(faultStable)
		impl := chain.ImplementedSporksMap()
		for _, def := range cfg.Phase1ASporks {
			impl[types.Hash(def.ID)] = true
		}
		mp, err := chain.NewMomentumPool(chain.MomentumPoolConfig{
			NomStore:    cleanStore,
			AccountPool: ap,
			SporkIndex:  chain.NewSporkIndexWithImplemented(impl),
			Params:      params,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mp.Close() })
		epochProv := &pq06SimpleEpochProvider{ticker: election.NewTicker(genesisTs)}
		sup := supervisor.NewSupervisor(supervisor.SupervisorConfig{
			Registry:   supervisor.NewFullRegistry(params),
			Params:     params,
			EpochStats: epochProv,
		})
		genPatch := storage.NewPatch()
		pqFundAndFusePatch(t, genPatch, legacyProd.Address)
		pq06SeedActivePillarPatch(t, genPatch, "FaultAdmitPQ", legacyProd.Address, legacyProd.Address, cfg.PillarRegisterZnnAmount, int64(genesisTs))
		pqPutSporkPatch(t, genPatch, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
		pqPutSporkPatch(t, genPatch, types.Hash(cfg.StateRootSporkID), "sr", 2)
		pvPacked, pErr := pillar_contract.ABI().PackVariable("pillarProtocolVersion", params.EffectiveMaxProtocolVersion(), uint16(0), uint64(0), uint64(0))
		if pErr != nil {
			t.Fatal(pErr)
		}
		pvKey := pillar_contract.PillarProtocolVersionKey("FaultAdmitPQ")
		putContractStorage(genPatch, types.PillarContract, pvKey[:], pvPacked)

		genMom := &nom.Momentum{
			Version:         1,
			ChainIdentifier: params.ChainIdentifier(),
			Height:          1,
			TimestampUnix:   genesisTs,
			ChangesHash:     genPatch.PatchHash(),
			PublicKey:       append([]byte(nil), legacyProd.Public...),
		}
		genMom.Hash = genMom.ComputeHash()
		genSig, _ := legacyProd.Sign(genMom.Hash[:])
		genMom.Signature = genSig[:]
		if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
			Detailed: &nom.DetailedMomentum{Momentum: genMom},
			Changes:  genPatch,
		}); err != nil {
			t.Fatal(err)
		}
		advanceToH2(mp, nil)

		// Flip AccountPool's stable view provider right after the 1st Update() block is inserted,
		// so the 2nd Update()'s AddAccountBlockTransactionWithTicket -> NewAcknowledgementRequirement fails!
		ap.RegisterListener(&pq06FlipAfterFirstInsertListener{provider: faultStable})

		cu, err := NewContractUpdater(ContractUpdaterConfig{
			MomentumPool:   mp,
			AccountPool:    ap,
			Supervisor:     sup,
			CoinbaseSigner: legacyProd,
			Params:         params,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cu.Close)

		if _, runErr := cu.Run(context.Background()); runErr == nil || !vmerr.IsInternalError(runErr) || !errors.Is(runErr, chain.ErrCorruptEncoding) {
			t.Fatalf("ContractUpdater.Run(admission frontier read failure) = %v, want vmerr.InternalError wrapping ErrCorruptEncoding", runErr)
		}
		if gotAdmitted := len(ap.GetUncommittedAccountBlocksByAddress(legacyProd.Address)); gotAdmitted != 1 {
			t.Fatalf("expected Update #1 admitted before Update #2 admission failure, got %d uncommitted blocks", gotAdmitted)
		}
	}

	// Case G: buildProbeBlock with incHeight == 0 MUST propagate frontierStore.Identifier() read/decode
	// failures as vmerr.InternalError instead of silently falling back to incH = 0!
	{
		mp, ap, sup, _ := pq06NewTestStack(t, params, genesisTs, nil)
		var mlSeed [32]byte
		mlSeed[0] = 0xd7
		mlCore, err := crypto.NewMLDSA44PQKeyPair(mlSeed[:])
		if err != nil {
			t.Fatal(err)
		}
		mlProd, err := wallet.NewPQKeyPair(mlCore)
		if err != nil {
			t.Fatal(err)
		}
		cu, err := NewContractUpdater(ContractUpdaterConfig{
			MomentumPool:   mp,
			AccountPool:    ap,
			Supervisor:     sup,
			CoinbaseSigner: mlProd,
			Params:         params,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cu.Close)

		corruptOv := storage.NewFlatOverlay(nil, nil, nil)
		corruptOv.Put([]byte{0x00}, []byte{0xde, 0xad}) // corrupt MomentumStore [0x00] frontier identifier
		corruptMS := chain.NewMomentumStoreOverlay(corruptOv, nil, nil)
		if _, pErr := cu.buildProbeBlock(corruptMS, types.ZeroHashHeight, types.PillarContract, abi_common.PackUpdate(), 0, true, false); pErr == nil || !vmerr.IsInternalError(pErr) {
			t.Fatalf("buildProbeBlock(corrupt frontier Identifier) = %v, want vmerr.InternalError", pErr)
		}
	}

	// Case H: Competing higher-priced valid coinbase send admitted concurrently (causing
	// AddAccountBlockTransactionWithTicket to return pow.ErrBlockPriceWorse in BOTH Step 1.5
	// SetMaxProtocolVersion AND Step 2 Update()) MUST complete cleanly (runErr == nil), never
	// misclassifying pow.ErrBlockPriceWorse as vmerr.InternalError!
	for _, step15Active := range []bool{true, false} {
		mp, ap, sup, _ := pq06NewTestStack(t, params, genesisTs, func(p *storage.Patch) {
			pqFundAndFusePatch(t, p, legacyProd.Address)
			pq06SeedActivePillarPatch(t, p, "CompetePricePQ", legacyProd.Address, legacyProd.Address, cfg.PillarRegisterZnnAmount, int64(genesisTs))
			pqPutSporkPatch(t, p, types.Hash(cfg.DynamicPlasmaSporkID), "dp", 2)
			pqPutSporkPatch(t, p, types.Hash(cfg.StateRootSporkID), "sr", 2)
			if !step15Active {
				// Already at MaxVersion so Step 1.5 is skipped and Step 2 Update() hits ErrBlockPriceWorse.
				pvPacked, pErr := pillar_contract.ABI().PackVariable("pillarProtocolVersion", params.EffectiveMaxProtocolVersion(), uint16(0), uint64(0), uint64(0))
				if pErr != nil {
					t.Fatal(pErr)
				}
				pvKey := pillar_contract.PillarProtocolVersionKey("CompetePricePQ")
				putContractStorage(p, types.PillarContract, pvKey[:], pvPacked)
			}
		})
		advanceToH2(mp, nil)

		// Pre-build a valid higher-priced height-1 user send from legacyProd so our signer hook can
		// admit it into AccountPool right when buildAndSubmitCoinbaseSend signs height-1 blk
		// (outside all pool locks, right before ApplyBlock + AddAccountBlockTransactionWithTicket).
		ms2, rel2 := mp.GetFrontierMomentumStore()
		fh2, _ := ms2.FrontierHeader()
		competeBlk := &nom.AccountBlock{
			Version:              1,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			Height:               1,
			MomentumAcknowledged: fh2.Identifier(),
			Address:              legacyProd.Address,
			ToAddress:            sporkOwner.Address,
			TokenStandard:        types.ZnnTokenStandard,
			Amount:               common.ZeroUint256(),
			FusedPlasma:          500_000,
			PublicKey:            append([]byte(nil), legacyProd.Public...),
		}
		competeBlk.Hash = competeBlk.ComputeHash()
		cSig, _ := legacyProd.Sign(competeBlk.Hash[:])
		competeBlk.Signature = cSig[:]
		vctx2 := verifier.NewStoreContext(ms2, mp, ap, params)
		competeTx, cErr := sup.ApplyBlock(vctx2, competeBlk, supervisor.ApplyOptions{
			StrictPoW:            true,
			ContractReceiveRules: true,
			External:             true,
			MomentumStore:        ms2,
		})
		rel2()
		if cErr != nil {
			t.Fatalf("ApplyBlock(competeBlk): %v", cErr)
		}

		var injectedOnce atomic.Bool
		wrappedSigner := &pq06OnSignSigner{
			BlockSigner: legacyProd,
			onSign: func() {
				if injectedOnce.CompareAndSwap(false, true) {
					if aErr := ap.AddAccountBlockTransaction(competeTx, true, pow.MinResourcePrice, pow.MinResourcePrice); aErr != nil {
						t.Errorf("inject competeTx: %v", aErr)
					}
				}
			},
		}
		cu, err := NewContractUpdater(ContractUpdaterConfig{
			MomentumPool:   mp,
			AccountPool:    ap,
			Supervisor:     sup,
			CoinbaseSigner: wrappedSigner,
			Params:         params,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cu.Close)

		res, runErr := cu.Run(context.Background())
		if runErr != nil {
			t.Fatalf("ContractUpdater.Run(step15=%v, competing higher-priced send) = %v, want nil", step15Active, runErr)
		}
		if !injectedOnce.Load() {
			t.Fatalf("expected competing higher-priced send hook to fire (step15=%v)", step15Active)
		}
		uncomm := ap.GetUncommittedAccountBlocksByAddress(legacyProd.Address)
		if len(uncomm) == 0 || uncomm[0].Hash != competeBlk.Hash {
			t.Fatalf("expected competeBlk to win height-1 slot over lower-priced updater send (step15=%v), got res=%+v uncomm=%d",
				step15Active, res, len(uncomm))
		}
	}
}

type pq06OnSignSigner struct {
	wallet.BlockSigner
	onSign func()
}

func (s *pq06OnSignSigner) SignV1(msg []byte) ([]byte, error) {
	if s.onSign != nil {
		s.onSign()
	}
	return s.BlockSigner.SignV1(msg)
}

type pq06SwitchableStableProvider struct {
	clean      *storage.VersionedStore
	corrupt    *storage.VersionedStore
	useCorrupt atomic.Bool
}

func (s *pq06SwitchableStableProvider) AcquireView() *storage.FrontierView {
	if s.useCorrupt.Load() {
		return s.corrupt.AcquireView()
	}
	return s.clean.AcquireView()
}

type pq06FlipAfterFirstInsertListener struct {
	provider *pq06SwitchableStableProvider
}

func (l *pq06FlipAfterFirstInsertListener) InsertAccountBlock(_ types.Address, _ *nom.AccountBlock) {
	l.provider.useCorrupt.Store(true)
}

func (l *pq06FlipAfterFirstInsertListener) DeleteAccountBlock(_ types.Address, _ *nom.AccountBlock) {}
