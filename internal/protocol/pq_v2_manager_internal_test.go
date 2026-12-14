package protocol

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0x3639/go-zenon-v1/internal/chain"
	"github.com/0x3639/go-zenon-v1/internal/common"
	"github.com/0x3639/go-zenon-v1/internal/crypto"
	"github.com/0x3639/go-zenon-v1/internal/nom"
	"github.com/0x3639/go-zenon-v1/internal/p2p"
	"github.com/0x3639/go-zenon-v1/internal/protocol/pipeline"
	"github.com/0x3639/go-zenon-v1/internal/storage"
	"github.com/0x3639/go-zenon-v1/internal/types"
	"github.com/0x3639/go-zenon-v1/internal/vm/supervisor"
	"github.com/0x3639/go-zenon-v1/internal/vm/verifier"
	"github.com/0x3639/go-zenon-v1/internal/vm/vmerr"
)

type stubPeer struct {
	id   p2p.NodeID
	addr string
	mu   sync.Mutex
	disc []p2p.DiscReason
}

func (p *stubPeer) ID() p2p.NodeID     { return p.id }
func (p *stubPeer) Name() string       { return "stub" }
func (p *stubPeer) RemoteAddr() string { return p.addr }
func (p *stubPeer) Inbound() bool      { return true }
func (p *stubPeer) Disconnect(r p2p.DiscReason) {
	p.mu.Lock()
	p.disc = append(p.disc, r)
	p.mu.Unlock()
}

type noopRW struct{}

func (noopRW) ReadMsg() (p2p.Msg, error) { return p2p.Msg{}, errors.New("eof") }
func (noopRW) WriteMsg(p2p.Msg) error    { return nil }

func newInternalPQTestManager(t *testing.T) (*ProtocolManager, *storage.VersionedStore) {
	t.Helper()
	eng := storage.NewMemEngine()
	t.Cleanup(func() { _ = eng.Close() })
	opts := storage.DefaultVersionedOptions()
	opts.KnownNewKey = storage.IsNomKnownNewKey
	vs, err := storage.NewVersionedStore(eng, opts)
	if err != nil {
		t.Fatalf("NewVersionedStore: %v", err)
	}
	t.Cleanup(func() { _ = vs.Close() })

	ap := chain.NewAccountPool(vs)
	mp, err := chain.NewMomentumPool(chain.MomentumPoolConfig{
		NomStore:    vs,
		AccountPool: ap,
		Params:      common.AlphanetParams(),
	})
	if err != nil {
		t.Fatalf("NewMomentumPool: %v", err)
	}
	t.Cleanup(func() { _ = mp.Close() })

	m1 := &nom.Momentum{
		Version:         1,
		ChainIdentifier: 1,
		Height:          1,
		TimestampUnix:   1_700_000_000,
		ChangesHash:     storage.NewPatch().PatchHash(),
	}
	m1.Hash = m1.ComputeHash()
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: m1},
		Changes:  storage.NewPatch(),
	}); err != nil {
		t.Fatalf("AddMomentumTransaction(1): %v", err)
	}

	sup := supervisor.NewSupervisor(supervisor.SupervisorConfig{Params: common.AlphanetParams()})
	mvm := supervisor.NewMomentumVM(sup)
	pm, err := NewProtocolManager(ManagerConfig{
		MomentumPool:                           mp,
		NomStore:                               vs,
		AccountPool:                            ap,
		Supervisor:                             sup,
		MomentumVM:                             mvm,
		Params:                                 common.AlphanetParams(),
		TxBroadcastFlushWindow:                 -1,
		InsecureSkipSealVerificationForTesting: true,
	})
	if err != nil {
		t.Fatalf("NewProtocolManager: %v", err)
	}
	return pm, vs
}

func makeInternalV2UserBlock(sigSeed byte) *nom.AccountBlock {
	pk := make([]byte, crypto.WireMLDSA44PubSize)
	pk[0] = crypto.AlgMLDSA44
	pk[1] = 0x42
	sig := make([]byte, crypto.WireMLDSA44SigSize)
	sig[0] = crypto.AlgMLDSA44
	for i := 1; i < len(sig); i++ {
		sig[i] = sigSeed ^ byte(i&0xff)
	}
	addr, _ := types.DerivePQAddressFromWire(pk)
	blk := &nom.AccountBlock{
		Version:         2,
		ChainIdentifier: 1,
		BlockType:       nom.BlockTypeUserSend,
		Height:          1,
		Address:         addr,
		ToAddress:       types.AuthRegistryContract,
		TokenStandard:   types.ZnnTokenStandard,
		PublicKey:       pk,
		Signature:       sig,
	}
	blk.Hash = blk.ComputeHash()
	return blk
}

type frozenClock struct {
	t time.Time
}

func (c frozenClock) Now() time.Time { return c.t }

func TestManagerHandleMessageEnforcesV2WitnessCapsPenaltiesDropsAndDedupKey(t *testing.T) {
	t.Parallel()

	pm, _ := newInternalPQTestManager(t)
	var pid p2p.NodeID
	pid[0] = 0x77
	sp := &stubPeer{id: pid, addr: "198.51.100.77:35995"}
	rb := NewRequestBudget(BudgetConfig{
		LookupRatePerSec: 8192,
		LookupBurst:      1024,
		LookupMaxDebt:    1024,
		MaxPaceWait:      -1,
		Clock:            frozenClock{t: time.Unix(1_700_000_000, 0)},
	})
	pp := newProtocolPeerWithBudget(sp, noopRW{}, rb)

	// 1. TxMsg with invalid v2 witness caps: charges InvalidWitnessPenalty (512),
	// marks ONLY TxGossipDedupKey(badBlk) in KnownTxs (NOT badBlk.Hash or goodBlk!).
	goodBlk := makeInternalV2UserBlock(0x11)
	badBlk := goodBlk.Copy()
	badBlk.Signature = badBlk.Signature[:10] // violates Stage-1 wire caps, keeps same Hash!

	txPayload, err := EncodeTxMsg([]*nom.AccountBlock{badBlk})
	if err != nil {
		t.Fatalf("EncodeTxMsg(badBlk): %v", err)
	}
	beforeSnap := rb.Snapshot()
	if err := pm.handleMessage(context.Background(), pp, p2p.Msg{
		Code:    TxMsg,
		Size:    uint32(len(txPayload)),
		Payload: txPayload,
	}); err != nil {
		t.Fatalf("handleMessage(TxMsg badBlk): %v", err)
	}
	afterTxSnap := rb.Snapshot()
	if beforeSnap.LookupTokens-afterTxSnap.LookupTokens != int64(InvalidWitnessPenalty) {
		t.Fatalf("TxMsg invalid witness charged %d lookups, want %d",
			beforeSnap.LookupTokens-afterTxSnap.LookupTokens, InvalidWitnessPenalty)
	}
	if !pp.Queue().KnownTxs().Has(TxGossipDedupKey(badBlk)) {
		t.Fatal("TxMsg did not record TxGossipDedupKey(badBlk) in KnownTxs")
	}
	if pp.Queue().KnownTxs().Has(badBlk.Hash) || pp.Queue().KnownTxs().Has(TxGossipDedupKey(goodBlk)) {
		t.Fatal("TxMsg poisoned raw blk.Hash or authentic TxGossipDedupKey(goodBlk) in KnownTxs")
	}

	// L-3: Valid-caps v2 block failing state/version admission MUST NOT charge InvalidWitnessPenalty!
	goodTxPayload, err := EncodeTxMsg([]*nom.AccountBlock{goodBlk})
	if err != nil {
		t.Fatalf("EncodeTxMsg(goodBlk): %v", err)
	}
	if err := pm.handleMessage(context.Background(), pp, p2p.Msg{
		Code:    TxMsg,
		Size:    uint32(len(goodTxPayload)),
		Payload: goodTxPayload,
	}); err != nil {
		t.Fatalf("handleMessage(TxMsg goodBlk): %v", err)
	}
	if got := rb.Snapshot().LookupTokens; got != afterTxSnap.LookupTokens {
		t.Fatalf("L-3 regression: valid-caps v2 block charged %d lookups", afterTxSnap.LookupTokens-got)
	}

	// 2. NewBlockMsg with v1 parent carrying invalid v2 descendant (L-1 + M-2):
	// charges 512 lookups AND drops without marking Momentum.Hash in KnownBlocks!
	v1ParentBadV2Desc := &nom.AccountBlock{
		Version:         1,
		ChainIdentifier: 1,
		BlockType:       nom.BlockTypeContractReceive,
		Height:          2,
		Address:         types.PlasmaContract,
		TokenStandard:   types.ZnnTokenStandard,
		DescendantBlocks: []*nom.AccountBlock{{
			Version:         2,
			ChainIdentifier: 1,
			BlockType:       nom.BlockTypeContractSend,
			Height:          1,
			Address:         types.PlasmaContract,
			TokenStandard:   types.ZnnTokenStandard,
			Signature:       []byte{0x01, 0x02}, // forbidden on ContractSend
		}},
	}
	v1ParentBadV2Desc.DescendantBlocks[0].Hash = v1ParentBadV2Desc.DescendantBlocks[0].ComputeHash()
	v1ParentBadV2Desc.Hash = v1ParentBadV2Desc.ComputeHash()

	candMom := &nom.Momentum{
		Version:         1,
		ChainIdentifier: 1,
		Height:          2,
		TimestampUnix:   1_700_000_010,
		Content:         nom.NewMomentumContent([]*nom.AccountBlock{v1ParentBadV2Desc}),
	}
	candMom.Hash = candMom.ComputeHash()
	nbPayload, err := EncodeNewBlockMsg(NewBlockData{
		Momentum:      candMom,
		AccountBlocks: []*nom.AccountBlock{v1ParentBadV2Desc},
	})
	if err != nil {
		t.Fatalf("EncodeNewBlockMsg: %v", err)
	}
	beforeNB := rb.Snapshot().LookupTokens
	if err := pm.handleMessage(context.Background(), pp, p2p.Msg{
		Code:    NewBlockMsg,
		Size:    uint32(len(nbPayload)),
		Payload: nbPayload,
	}); err != nil {
		t.Fatalf("handleMessage(NewBlockMsg): %v", err)
	}
	if beforeNB-rb.Snapshot().LookupTokens != int64(InvalidWitnessPenalty) {
		t.Fatalf("NewBlockMsg invalid descendant witness charged %d, want %d",
			beforeNB-rb.Snapshot().LookupTokens, InvalidWitnessPenalty)
	}
	if pp.Queue().KnownBlocks().Has(candMom.Hash) {
		t.Fatal("NewBlockMsg marked Momentum.Hash known despite malformed v2 descendant witness")
	}

	// 3. BlocksMsg with invalid v2 witness caps + a valid sibling in an active
	// outstanding blockReq (LOW-2): charges 512 lookups, drops the malformed
	// DetailedMomentum before Downloader caches it, DOES cache the valid sibling
	// from the same request, and disconnects + quarantines once debt crosses -1024!
	validMom := &nom.Momentum{
		Version:         1,
		ChainIdentifier: 1,
		Height:          3,
		TimestampUnix:   1_700_000_020,
	}
	validMom.Hash = validMom.ComputeHash()

	pm.downloader.RegisterPeer(pp)
	pm.downloader.mu.Lock()
	pm.downloader.syncing = true
	for _, m := range []*nom.Momentum{candMom, validMom} {
		if pm.downloader.insertOrderedHashLocked(m.Hash, m.Height) {
			pm.downloader.hashQueueSet[m.Hash] = m.Height
		}
	}
	req := &blockReq{
		peerID: pid,
		hashes: []types.Hash{candMom.Hash, validMom.Hash},
		sentAt: time.Unix(1_700_000_000, 0),
	}
	pm.downloader.peerBlockReqs[pid] = []*blockReq{req}
	pm.downloader.pendingBlocks[candMom.Hash] = req
	pm.downloader.pendingBlocks[validMom.Hash] = req
	pm.downloader.mu.Unlock()

	blocksPayload, err := EncodeBlocksMsg([]*nom.DetailedMomentum{
		{
			Momentum:      candMom,
			AccountBlocks: []*nom.AccountBlock{v1ParentBadV2Desc},
		},
		{
			Momentum: validMom,
		},
	})
	if err != nil {
		t.Fatalf("EncodeBlocksMsg: %v", err)
	}
	beforeBM := rb.Snapshot().LookupTokens
	if err := pm.handleMessage(context.Background(), pp, p2p.Msg{
		Code:    BlocksMsg,
		Size:    uint32(len(blocksPayload)),
		Payload: blocksPayload,
	}); err != nil {
		t.Fatalf("handleMessage(BlocksMsg #1): %v", err)
	}
	if beforeBM-rb.Snapshot().LookupTokens != int64(InvalidWitnessPenalty) {
		t.Fatalf("BlocksMsg invalid witness charged %d, want %d",
			beforeBM-rb.Snapshot().LookupTokens, InvalidWitnessPenalty)
	}
	pm.downloader.mu.Lock()
	_, cachedMalformed := pm.downloader.blockCache[candMom.Hash]
	_, cachedValid := pm.downloader.blockCache[validMom.Hash]
	pm.downloader.mu.Unlock()
	if cachedMalformed {
		t.Fatal("BlocksMsg delivered malformed-witness DetailedMomentum into Downloader cache!")
	}
	if !cachedValid {
		t.Fatal("BlocksMsg failed to deliver valid DetailedMomentum sibling from active blockReq into Downloader cache!")
	}

	// Exhaust remaining debt (tokens currently 1024 - 3*512 = -512; 2 more 512 charges cross -1024!).
	_ = pm.handleMessage(context.Background(), pp, p2p.Msg{Code: BlocksMsg, Size: uint32(len(blocksPayload)), Payload: blocksPayload})
	discErr := pm.handleMessage(context.Background(), pp, p2p.Msg{Code: BlocksMsg, Size: uint32(len(blocksPayload)), Payload: blocksPayload})
	if !errors.Is(discErr, p2p.DiscUselessPeer) {
		t.Fatalf("budget exhaustion err = %v, want DiscUselessPeer", discErr)
	}
	if !pm.reorg.Quarantine().IsQuarantined(pid) {
		t.Fatal("peer was not quarantined after crossing InvalidWitnessPenalty debt floor")
	}
}

func TestOutboundBroadcastBatcherAndRebroadcastUseTxGossipDedupKey(t *testing.T) {
	t.Parallel()

	pm, _ := newInternalPQTestManager(t)
	var id1, id2 p2p.NodeID
	id1[0], id2[0] = 0x11, 0x22
	pp1 := NewProtocolPeer(&stubPeer{id: id1, addr: "198.51.100.11:35995"}, noopRW{}, nil)
	pp2 := NewProtocolPeer(&stubPeer{id: id2, addr: "198.51.100.22:35995"}, noopRW{}, nil)

	pm.peerSetMu.Lock()
	pm.peers[id1] = pp1
	pm.peers[id2] = pp2
	pm.peerSetMu.Unlock()

	good := makeInternalV2UserBlock(0x31)
	corrupted := good.Copy()
	corrupted.Signature[5] ^= 0xff // same Hash, different WitnessCommitment

	// pp1 previously saw ONLY the corrupted witness (plus raw good.Hash to prove
	// raw Hash is NOT consulted for v2!); pp2 already knows good's exact TxGossipDedupKey.
	pp1.Queue().MarkKnownTx(TxGossipDedupKey(corrupted))
	pp1.Queue().MarkKnownTx(good.Hash)
	pp2.Queue().MarkKnownTx(TxGossipDedupKey(good))

	// 1. broadcastTxsSingleFrames (pre-DP path): pp1 MUST receive good; pp2 MUST be skipped!
	pm.broadcastTxsSingleFrames([]*nom.AccountBlock{good})
	if msgs1, _ := pp1.Queue().Stats(); msgs1 != 1 {
		t.Fatalf("broadcastTxsSingleFrames: pp1 queued %d msgs, want 1 (corrupted witness suppressed good!)", msgs1)
	}
	if msgs2, _ := pp2.Queue().Stats(); msgs2 != 0 {
		t.Fatalf("broadcastTxsSingleFrames: pp2 queued %d msgs, want 0", msgs2)
	}
	_, _ = pp1.Queue().Pop()
	pp1.Queue().KnownTxs().Delete(TxGossipDedupKey(good))

	// 2. txBroadcaster + broadcastTxsNow (post-DP coalesced path):
	// Enqueue both corrupted and good (same Hash!) into txBroadcaster — pendingSeen
	// MUST retain BOTH variants because their TxGossipDedupKeys differ!
	pm.enqueueTxBatch([]*nom.AccountBlock{corrupted, good})
	if got := pm.txBatch.pendingLen(); got != 2 {
		t.Fatalf("txBroadcaster deduplicated distinct v2 witnesses with same Hash: pendingLen=%d, want 2", got)
	}
	chunk := pm.txBatch.popChunk()
	pm.broadcastTxsNow(chunk)
	// pp1 already knew corrupted, so pp1 receives ONLY good (1 frame) and marks TxGossipDedupKey(good)!
	if msgs1, _ := pp1.Queue().Stats(); msgs1 != 1 || !pp1.Queue().KnownTxs().Has(TxGossipDedupKey(good)) {
		t.Fatalf("broadcastTxsNow: pp1 msgs=%d hasGood=%v, want (1, true)", msgs1, pp1.Queue().KnownTxs().Has(TxGossipDedupKey(good)))
	}
	_, _ = pp1.Queue().Pop()

	// 3. rebroadcastTxsWithDelivery: returns delivered[good.Hash] for head attempt
	// accounting while marking KnownTxs with TxGossipDedupKey(good)!
	pp1.Queue().KnownTxs().Delete(TxGossipDedupKey(good))
	pp1.Queue().KnownTxs().Delete(good.Hash)
	sentPeers, delivered := pm.rebroadcastTxsWithDelivery([]*nom.AccountBlock{good}, true)
	if sentPeers == 0 {
		t.Fatal("rebroadcastTxsWithDelivery sent to 0 peers")
	}
	if _, ok := delivered[good.Hash]; !ok {
		t.Fatal("rebroadcastTxsWithDelivery did not key delivered map by blk.Hash")
	}
	if !pp1.Queue().KnownTxs().Has(TxGossipDedupKey(good)) {
		t.Fatal("rebroadcastTxsWithDelivery did not mark TxGossipDedupKey(good) in KnownTxs")
	}
	if pp1.Queue().KnownTxs().Has(good.Hash) {
		t.Fatal("rebroadcastTxsWithDelivery marked raw good.Hash instead of TxGossipDedupKey(good)")
	}
}

type flatOvKVReader struct {
	ov *storage.FlatOverlay
}

func (r *flatOvKVReader) Get(key []byte) ([]byte, io.Closer, error) {
	val, ok, err := r.ov.Get(key)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, storage.ErrNotFound
	}
	return val, io.NopCloser(bytes.NewReader(nil)), nil
}

func (r *flatOvKVReader) NewIter(lower, upper []byte) (storage.KVIterator, error) {
	return r.ov.NewIter(lower, upper)
}

func TestCoalescedStageSidecarsRoundTripsThroughRealPipelineStore(t *testing.T) {
	t.Parallel()

	_, vs := newInternalPQTestManager(t)
	mp, err := chain.NewMomentumPool(chain.MomentumPoolConfig{NomStore: vs})
	if err != nil {
		t.Fatalf("NewMomentumPool: %v", err)
	}
	defer func() { _ = mp.Close() }()

	// Stage 3 contiguous heights (2, 3, 4) in a single coalesced BatchCommitter
	// with v2 blocks and verify every height's [0x11] sidecar rehydrates via
	// BuildBlocksResponse -> DecodeBlocksMsg!
	bc, err := vs.NewBatchCommitter()
	if err != nil {
		t.Fatalf("NewBatchCommitter: %v", err)
	}
	stagingOv := storage.NewFlatOverlay(bc.BaseView(), nil, nil)
	stagedWitnesses := nom.NewWitnessMemStore(nom.NewSidecarGetterWitnessReader(bc.BaseView()))

	prevHash := mp.Hash()
	var prevBlkHash types.Hash
	var items []chain.CoalescedMomentumItem
	expectedBlocks := make([]*nom.AccountBlock, 3)

	for idx := 0; idx < 3; idx++ {
		h := uint64(idx + 2)
		blk := makeInternalV2UserBlock(byte(0x40 + idx))
		blk.Height = uint64(idx + 1)
		blk.PreviousHash = prevBlkHash
		blk.ProofWitness = append([]byte{crypto.AlgProofWHIRSha3V1}, bytes.Repeat([]byte{byte(0x80 + idx)}, 256)...)
		blk.Hash = blk.ComputeHash()
		prevBlkHash = blk.Hash
		expectedBlocks[idx] = blk

		// Mid-chunk pre-flush read check: height > 2 reads height-1's v2 block from stagingOv + stagedWitnesses!
		ovReader := &flatOvKVReader{ov: stagingOv}
		parentMS := chain.NewMomentumStoreReader(ovReader, nil, nil, nil)
		parentMS.SetWitnessReader(stagedWitnesses)
		if idx > 0 {
			midRead, mErr := parentMS.GetAccountStore(blk.Address).ByHeight(uint64(idx))
			if mErr != nil || !expectedBlocks[idx-1].EqualBytes(midRead) {
				bc.Abort()
				t.Fatalf("mid-chunk staged ByHeight(%d) failed before bc.Commit: err=%v", idx, mErr)
			}
		}

		momOv := storage.NewFlatOverlay(ovReader, nil, nil)
		wMS := chain.NewMomentumStoreOverlay(momOv, nil, nil)
		wMS.SetWitnessReader(stagedWitnesses)
		acctOv := storage.NewFlatOverlay(wMS.GetAccountStore(blk.Address).KVReader(), nil, nil)
		as := chain.NewAccountStoreOverlay(blk.Address, acctOv)
		if err := as.SetFrontier(blk); err != nil {
			bc.Abort()
			t.Fatalf("SetFrontier: %v", err)
		}
		if err := wMS.ApplyAccountBlockCommit(blk, acctOv.Changes(), h); err != nil {
			bc.Abort()
			t.Fatalf("ApplyAccountBlockCommit: %v", err)
		}
		changes := wMS.MomentumChanges()
		m := &nom.Momentum{
			Version:         3,
			ChainIdentifier: 1,
			PreviousHash:    prevHash,
			Height:          h,
			TimestampUnix:   1_700_000_000 + h*10,
			Content:         nom.NewMomentumContent([]*nom.AccountBlock{blk}),
			ChangesHash:     changes.PatchHash(),
			StateRoot:       types.Hash{byte(h)},
		}
		m.Hash = m.ComputeHash()
		prevHash = m.Hash

		dm := &nom.DetailedMomentum{Momentum: m, AccountBlocks: []*nom.AccountBlock{blk}}
		if sErr := pipeline.ValidateStructuralCorrespondence(dm); sErr != nil {
			bc.Abort()
			t.Fatalf("ValidateStructuralCorrespondence: %v", sErr)
		}

		fullPatch := changes.Clone()
		mBytes, _ := m.SerializeProto()
		fullPatch.Put([]byte{chain.KeyFrontierIdentifier}, nom.SerializeHashHeightProto(m.Identifier()))
		var hKey [33]byte
		hKey[0] = chain.PrefixHeightByHash
		copy(hKey[1:], m.Hash[:])
		var hVal [8]byte
		hVal[7] = byte(h)
		var eKey [9]byte
		eKey[0] = chain.PrefixEntryByHeight
		eKey[8] = byte(h)
		fullPatch.Put(hKey[:], hVal[:])
		fullPatch.Put(eKey[:], mBytes)

		if err := bc.StageOwned(h, m.Hash, fullPatch); err != nil {
			bc.Abort()
			t.Fatalf("bc.StageOwned(%d): %v", h, err)
		}
		if err := stagedWitnesses.StageBlocks(dm.AccountBlocks); err != nil {
			bc.Abort()
			t.Fatalf("stagedWitnesses.StageBlocks: %v", err)
		}
		for _, e := range fullPatch.Entries() {
			if e.Deleted {
				stagingOv.Delete(e.Key)
			} else {
				stagingOv.Put(e.Key, e.Value)
			}
		}
		items = append(items, chain.CoalescedMomentumItem{Detailed: dm, FullPatch: fullPatch})
	}

	ev, err := mp.CommitCoalescedBatch(bc, items)
	if err != nil {
		t.Fatalf("CommitCoalescedBatch: %v", err)
	}
	ev.Notify()

	msFinal, relFinal := mp.GetFrontierMomentumStore()
	defer relFinal()
	hashes := []types.Hash{items[0].Detailed.Momentum.Hash, items[1].Detailed.Momentum.Hash, items[2].Detailed.Momentum.Hash}
	payload, count, _, misses, err := BuildBlocksResponse(msFinal, hashes)
	if err != nil || count != 3 || misses != 0 {
		t.Fatalf("BuildBlocksResponse(2..4): count=%d misses=%d err=%v", count, misses, err)
	}
	decoded, err := DecodeBlocksMsg(payload)
	if err != nil || len(decoded) != 3 {
		t.Fatalf("DecodeBlocksMsg: len=%d err=%v", len(decoded), err)
	}
	for i := 0; i < 3; i++ {
		if !expectedBlocks[i].EqualBytes(decoded[i].AccountBlocks[0]) {
			t.Fatalf("coalesced height %d rehydrated AccountBlock mismatch", i+2)
		}
	}
}

func TestTier3_GossipPreverifyWithView_StatelessV2Penalty_AndPoisonedNewBlockFallback(t *testing.T) {
	t.Parallel()

	eng := storage.NewMemEngine()
	t.Cleanup(func() { _ = eng.Close() })
	opts := storage.DefaultVersionedOptions()
	opts.KnownNewKey = storage.IsNomKnownNewKey
	vs, err := storage.NewVersionedStore(eng, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vs.Close() })

	params, err := common.AlphanetParams().With(func(c *common.ProtocolParamsConfig) {
		c.Phase1ASporksEnabled = true
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := params.Config()
	sporkIdx := chain.NewSporkIndex(params)
	ap := chain.NewAccountPool(vs)
	mp, err := chain.NewMomentumPool(chain.MomentumPoolConfig{
		NomStore:    vs,
		AccountPool: ap,
		SporkIndex:  sporkIdx,
		Params:      params,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mp.Close() })

	// Generate real ML-DSA-44 user accounts and cache [0x09] public keys in M1 genesis so key-omitted
	// (PublicKey == nil) v2 transactions resolve lock-free from FrontierView during preverifyGossipTxBatch!
	const batchCount = 8
	kps := make([]*crypto.PQKeyPair, batchCount)
	addrs := make([]types.Address, batchCount)
	p1 := storage.NewPatch()
	for _, sp := range []struct {
		id   types.Hash
		name string
	}{
		{types.Hash(cfg.StateRootSporkID), "sr"},
		{types.Hash(cfg.PQAccountsSporkID), "pq"},
	} {
		raw, sErr := chain.SporkRecord{ID: sp.id, Name: sp.name, Description: sp.name, Activated: true, EnforcementHeight: 0}.EncodeABI()
		if sErr != nil {
			t.Fatal(sErr)
		}
		k := chain.NomSporkKey(sp.id)
		p1.Put(k[:], raw)
	}
	for i := 0; i < batchCount; i++ {
		var seed [32]byte
		seed[0] = byte(0x61 + i)
		kp, kErr := crypto.NewMLDSA44PQKeyPair(seed[:])
		if kErr != nil {
			t.Fatal(kErr)
		}
		kps[i] = kp
		addr, aErr := types.DerivePQAddressFromWire(kp.PublicKeyWire())
		if aErr != nil {
			t.Fatal(aErr)
		}
		addrs[i] = addr
		ck := chain.NomCachedPubKeyLogicalKey(addr)
		p1.Put(ck[:], kp.PublicKeyWire())
	}
	m1 := &nom.Momentum{
		Version:         1,
		ChainIdentifier: params.ChainIdentifier(),
		Height:          1,
		TimestampUnix:   1_700_000_000,
		ChangesHash:     p1.PatchHash(),
	}
	m1.Hash = m1.ComputeHash()
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: m1},
		Changes:  p1,
	}); err != nil {
		t.Fatal(err)
	}

	sup := supervisor.NewSupervisor(supervisor.SupervisorConfig{Params: params})
	mvm := supervisor.NewMomentumVM(sup)
	pm, err := NewProtocolManager(ManagerConfig{
		MomentumPool:                           mp,
		NomStore:                               vs,
		AccountPool:                            ap,
		Supervisor:                             sup,
		MomentumVM:                             mvm,
		Params:                                 params,
		TxBroadcastFlushWindow:                 -1,
		InsecureSkipSealVerificationForTesting: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. T3-03(b): Key-omitted (PublicKey == nil) v2 gossip batch resolves [0x09] from pinned FrontierView!
	if runtime.GOMAXPROCS(0) < 2 {
		prevProcs := runtime.GOMAXPROCS(2)
		t.Cleanup(func() { runtime.GOMAXPROCS(prevProcs) })
	}
	keyOmittedBatch := make([]*nom.AccountBlock, batchCount)
	for i := 0; i < batchCount; i++ {
		blk := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			Height:               1,
			MomentumAcknowledged: m1.Identifier(),
			Address:              addrs[i],
			ToAddress:            types.PlasmaContract,
			TokenStandard:        types.ZnnTokenStandard,
		}
		blk.Hash = blk.ComputeHash()
		sig, sErr := kps[i].SignBound(crypto.DomainAccountBlockV2, blk.Hash[:])
		if sErr != nil {
			t.Fatal(sErr)
		}
		blk.Signature = sig
		keyOmittedBatch[i] = blk
	}
	verdicts := pm.preverifyGossipTxBatch(context.Background(), keyOmittedBatch)
	if len(verdicts) != batchCount {
		t.Fatalf("preverifyGossipTxBatch verdicts len = %d, want %d (must not pass vacuously)", len(verdicts), batchCount)
	}
	for i, blk := range keyOmittedBatch {
		pv := verdicts[blk]
		if pv == nil || (pv.ValidMask&verifier.PreverifyAuthSig) == 0 || !pv.SigOK {
			t.Fatalf("key-omitted block %d preverify verdict = %+v, want PreverifyAuthSig && SigOK", i, pv)
		}
	}

	// 2. T3-03(c): Post-Spork10 valid-caps v2 block with forged inline ML-DSA-44 signature charges
	//    InvalidWitnessPenalty on BOTH direct handleTxMsg AND deferred admitDeferredTxBatch,
	//    while key-omitted (PublicKey == nil) rotation-race signature mismatch charges 0!
	var pid p2p.NodeID
	pid[0] = 0x84
	rb := NewRequestBudget(BudgetConfig{
		LookupRatePerSec: 8192,
		LookupBurst:      2048,
		LookupMaxDebt:    2048,
		MaxPaceWait:      -1,
		Clock:            frozenClock{t: time.Unix(1_700_000_000, 0)},
	})
	pp := newProtocolPeerWithBudget(&stubPeer{id: pid, addr: "198.51.100.84:35995"}, noopRW{}, rb)

	var freshSeed [32]byte
	freshSeed[0] = 0xfe
	freshKP, err := crypto.NewMLDSA44PQKeyPair(freshSeed[:])
	if err != nil {
		t.Fatal(err)
	}
	freshAddr, _ := types.DerivePQAddressFromWire(freshKP.PublicKeyWire())
	forgedInline := &nom.AccountBlock{
		Version:              2,
		ChainIdentifier:      params.ChainIdentifier(),
		BlockType:            nom.BlockTypeUserSend,
		Height:               1,
		MomentumAcknowledged: m1.Identifier(),
		Address:              freshAddr,
		ToAddress:            types.PlasmaContract,
		TokenStandard:        types.ZnnTokenStandard,
		PublicKey:            freshKP.PublicKeyWire(),
		Signature:            append([]byte{crypto.AlgMLDSA44}, bytes.Repeat([]byte{0xa5}, crypto.MLDSA44SigSize)...),
	}
	forgedInline.Hash = forgedInline.ComputeHash()

	payloadForged, err := EncodeTxMsg([]*nom.AccountBlock{forgedInline})
	if err != nil {
		t.Fatal(err)
	}
	beforeDirect := rb.Snapshot().LookupTokens
	if err := pm.handleMessage(context.Background(), pp, p2p.Msg{
		Code:    TxMsg,
		Size:    uint32(len(payloadForged)),
		Payload: payloadForged,
	}); err != nil {
		t.Fatalf("handleMessage(forgedInline): %v", err)
	}
	if got := beforeDirect - rb.Snapshot().LookupTokens; got != int64(InvalidWitnessPenalty) {
		t.Fatalf("direct forged inline v2 sig charged %d lookups, want %d", got, InvalidWitnessPenalty)
	}

	beforeDeferred := rb.Snapshot().LookupTokens
	forgedInline2 := forgedInline.Copy()
	forgedInline2.Signature[10] ^= 0xff
	if disc := pm.admitDeferredTxBatch(context.Background(), pp, deferredTxBatch{blocks: []*nom.AccountBlock{forgedInline2}}); disc != nil {
		t.Fatalf("admitDeferredTxBatch(forgedInline2): %v", disc)
	}
	if got := beforeDeferred - rb.Snapshot().LookupTokens; got != int64(InvalidWitnessPenalty) {
		t.Fatalf("deferred forged inline v2 sig charged %d lookups, want %d", got, InvalidWitnessPenalty)
	}

	// Batched (8-block) forged inline Version == 2 block MUST charge the exact same 512 penalty per block!
	batchedForgedV2 := make([]*nom.AccountBlock, batchCount)
	for i := 0; i < batchCount; i++ {
		b := forgedInline.Copy()
		b.Height = uint64(10 + i)
		b.PreviousHash = m1.Hash
		b.Hash = b.ComputeHash()
		b.Signature[2] = byte(0x10 + i)
		batchedForgedV2[i] = b
	}
	// Note: Height > 1 without committed parent fails VerifyAccountBlock Step 6 (ErrABPreviousMissing) before signature;
	// use distinct fresh PQ addresses at Height=1 so all 8 blocks reach Step 4 signature() identically!
	for i := 0; i < batchCount; i++ {
		var sSeed [32]byte
		sSeed[0] = byte(0xa0 + i)
		sKP, sErr := crypto.NewMLDSA44PQKeyPair(sSeed[:])
		if sErr != nil {
			t.Fatal(sErr)
		}
		sAddr, _ := types.DerivePQAddressFromWire(sKP.PublicKeyWire())
		b := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			Height:               1,
			MomentumAcknowledged: m1.Identifier(),
			Address:              sAddr,
			ToAddress:            types.PlasmaContract,
			TokenStandard:        types.ZnnTokenStandard,
			PublicKey:            sKP.PublicKeyWire(),
			Signature:            append([]byte{crypto.AlgMLDSA44}, bytes.Repeat([]byte{byte(0x21 + i)}, crypto.MLDSA44SigSize)...),
		}
		b.Hash = b.ComputeHash()
		batchedForgedV2[i] = b
	}
	rbBatchedV2 := NewRequestBudget(BudgetConfig{
		LookupRatePerSec: 65536,
		LookupBurst:      16384,
		LookupMaxDebt:    16384,
		MaxPaceWait:      -1,
		Clock:            frozenClock{t: time.Unix(1_700_000_000, 0)},
	})
	var pidBatch p2p.NodeID
	pidBatch[0] = 0x85
	ppBatch := newProtocolPeerWithBudget(&stubPeer{id: pidBatch, addr: "198.51.100.85:35995"}, noopRW{}, rbBatchedV2)
	payloadBatchForgedV2, err := EncodeTxMsg(batchedForgedV2)
	if err != nil {
		t.Fatal(err)
	}
	beforeBatchedV2 := rbBatchedV2.Snapshot().LookupTokens
	if err := pm.handleMessage(context.Background(), ppBatch, p2p.Msg{
		Code:    TxMsg,
		Size:    uint32(len(payloadBatchForgedV2)),
		Payload: payloadBatchForgedV2,
	}); err != nil {
		t.Fatalf("handleMessage(batchedForgedV2): %v", err)
	}
	if got := beforeBatchedV2 - rbBatchedV2.Snapshot().LookupTokens; got != int64(batchCount*InvalidWitnessPenalty) {
		t.Fatalf("batched forged inline v2 sigs charged %d lookups, want %d", got, batchCount*InvalidWitnessPenalty)
	}

	// Unsupported Version == 3 blocks with invalid inline signatures MUST incur ZERO penalty
	// across direct 1-block, batched 8-block, AND deferred admission (ErrABVersionInvalid takes precedence)!
	unsupportedV3Batch := make([]*nom.AccountBlock, batchCount)
	for i := 0; i < batchCount; i++ {
		b := batchedForgedV2[i].Copy()
		b.Version = 3
		b.Hash = b.ComputeHash()
		unsupportedV3Batch[i] = b
	}
	if pvV3 := pm.preverifyGossipTxBatch(context.Background(), unsupportedV3Batch); pvV3 != nil {
		t.Fatalf("preverifyGossipTxBatch dispatched unsupported Version=3 blocks: %v", pvV3)
	}
	beforeV3 := rbBatchedV2.Snapshot().LookupTokens
	payloadV3Single, _ := EncodeTxMsg(unsupportedV3Batch[:1])
	if err := pm.handleMessage(context.Background(), ppBatch, p2p.Msg{Code: TxMsg, Size: uint32(len(payloadV3Single)), Payload: payloadV3Single}); err != nil {
		t.Fatalf("handleMessage(v3 single): %v", err)
	}
	payloadV3Batch, _ := EncodeTxMsg(unsupportedV3Batch)
	if err := pm.handleMessage(context.Background(), ppBatch, p2p.Msg{Code: TxMsg, Size: uint32(len(payloadV3Batch)), Payload: payloadV3Batch}); err != nil {
		t.Fatalf("handleMessage(v3 8-block batch): %v", err)
	}
	if disc := pm.admitDeferredTxBatch(context.Background(), ppBatch, deferredTxBatch{blocks: unsupportedV3Batch[:1]}); disc != nil {
		t.Fatalf("admitDeferredTxBatch(v3): %v", disc)
	}
	if got := beforeV3 - rbBatchedV2.Snapshot().LookupTokens; got != 0 {
		t.Fatalf("unsupported Version=3 blocks charged %d lookups across direct/batched/deferred, want 0", got)
	}

	// Key-omitted rotation-race signature mismatch MUST NOT charge InvalidWitnessPenalty!
	keyOmittedStale := keyOmittedBatch[0].Copy()
	keyOmittedStale.Signature = append([]byte(nil), keyOmittedBatch[1].Signature...) // signed by kps[1], not addrs[0]'s cached kps[0]!
	payloadStale, err := EncodeTxMsg([]*nom.AccountBlock{keyOmittedStale})
	if err != nil {
		t.Fatal(err)
	}
	beforeStale := rb.Snapshot().LookupTokens
	if err := pm.handleMessage(context.Background(), pp, p2p.Msg{
		Code:    TxMsg,
		Size:    uint32(len(payloadStale)),
		Payload: payloadStale,
	}); err != nil {
		t.Fatalf("handleMessage(keyOmittedStale): %v", err)
	}
	if got := beforeStale - rb.Snapshot().LookupTokens; got != 0 {
		t.Fatalf("key-omitted rotation-race block charged %d lookups, want 0", got)
	}

	// T3-03(d/e): Valid pre-sunset dual-signed 0x81 UpgradeHybridToPureMLDSA44 rejected at
	// post-sunset MUST NOT be penalized even if a rollback returns the live frontier to
	// pre-sunset before penalty classification runs, while a post-sunset forged zero-Ed
	// 0x81 upgrade returns true immediately via (sunsetKnown && sunsetAtVerify) without
	// repeating VerifyHybridMLDSAHalfBound!
	{
		var hEdSeed, hMLSeed [32]byte
		hEdSeed[0] = 0xe1
		hMLSeed[0] = 0xe2
		hybridKP, hErr := crypto.NewHybridEdMLDSA44KeyPair(hEdSeed[:], hMLSeed[:])
		if hErr != nil {
			t.Fatalf("NewHybridEdMLDSA44KeyPair: %v", hErr)
		}
		hybridAddr, hErr := types.DerivePQAddressFromWire(hybridKP.PublicKeyWire())
		if hErr != nil {
			t.Fatalf("DerivePQAddressFromWire: %v", hErr)
		}
		validDualUpgrade := &nom.AccountBlock{
			Version:              2,
			ChainIdentifier:      params.ChainIdentifier(),
			BlockType:            nom.BlockTypeUserSend,
			Height:               1,
			MomentumAcknowledged: types.HashHeight{Hash: m1.Hash, Height: 1},
			Address:              hybridAddr,
			ToAddress:            types.AuthRegistryContract,
			Data:                 append([]byte(nil), selManagerUpgradeHybridToPureMLDSA44[:]...),
			PublicKey:            hybridKP.PublicKeyWire(),
		}
		validDualUpgrade.Hash = validDualUpgrade.ComputeHash()
		dualSig, sErr := hybridKP.SignBound(crypto.DomainAccountBlockV2, validDualUpgrade.Hash[:])
		if sErr != nil {
			t.Fatalf("hybridKP.SignBound: %v", sErr)
		}
		validDualUpgrade.Signature = dualSig

		// Live pm is pre-sunset, yet if the rejecting verification attempt occurred at
		// sunsetAtVerify=true (and a rollback completed before classification), validDualUpgrade
		// MUST still classify as benign (false), whereas sunsetAtVerify=false classifies a
		// forged dual signature as stateless invalid (true) without re-running VerifyBound!
		if pm.isStatelessInvalidV2WitnessErrAt(validDualUpgrade, nil, vmerr.ErrABSignatureInvalid, true, true) {
			t.Fatal("valid dual-signed 0x81 upgrade rejected at post-sunset was falsely penalized after pre-sunset rollback")
		}
		forgedDualUpgrade := validDualUpgrade.Copy()
		forgedDualUpgrade.Signature = append([]byte(nil), validDualUpgrade.Signature...)
		forgedDualUpgrade.Signature[len(forgedDualUpgrade.Signature)-1] ^= 0xff
		if !pm.isStatelessInvalidV2WitnessErrAt(forgedDualUpgrade, nil, vmerr.ErrABSignatureInvalid, false, true) {
			t.Fatal("forged dual-signed 0x81 upgrade rejected pre-sunset failed to classify as stateless invalid")
		}
		if !pm.isStatelessInvalidV2WitnessErrAt(forgedDualUpgrade, nil, vmerr.ErrABSignatureInvalid, true, true) {
			t.Fatal("forged dual-signed 0x81 upgrade rejected post-sunset failed to classify as stateless invalid")
		}

		// Forged zero-Ed 0x81 upgrade rejected at post-sunset (sunsetAtVerify=true, sunsetKnown=true)
		// classifies as stateless invalid immediately without repeating VerifyHybridMLDSAHalfBound.
		forgedZeroEd := validDualUpgrade.Copy()
		halfSig, hSigErr := hybridKP.SignHybridMLDSAHalfBound(crypto.DomainAccountBlockV2, forgedZeroEd.Hash[:])
		if hSigErr != nil {
			t.Fatalf("SignHybridMLDSAHalfBound: %v", hSigErr)
		}
		validZeroEd := forgedZeroEd.Copy()
		validZeroEd.Signature = append([]byte(nil), halfSig...)
		if pm.isStatelessInvalidV2WitnessErrAt(validZeroEd, nil, vmerr.ErrABSignatureInvalid, false, true) {
			t.Fatal("valid zero-Ed 0x81 upgrade rejected pre-sunset was falsely penalized")
		}
		halfSig[len(halfSig)-1] ^= 0xff
		forgedZeroEd.Signature = halfSig
		if !pm.isStatelessInvalidV2WitnessErrAt(forgedZeroEd, nil, vmerr.ErrABSignatureInvalid, true, true) {
			t.Fatal("forged zero-Ed 0x81 upgrade rejected post-sunset failed to classify as stateless invalid")
		}
	}

	// 3. T3-04: Fetcher poisoned NewBlockMsg delivery falls back to honest announcer across:
	//    - mode 0: Notify before Enqueue
	//    - mode 1: Notify while queued at cap, slot freed BEFORE importOne rejection
	//    - mode 2: Notify while queued at cap, slot freed AFTER importOne rejection (deferredFallbacks!)
	for mode := 0; mode < 3; mode++ {
		tipH := types.Hash{0xd4, byte(mode + 1)}
		var malPeer, honestPeer p2p.NodeID
		malPeer[0] = 0xb1
		honestPeer[0] = 0xb2

		var (
			mu          sync.Mutex
			reqPeers    []p2p.NodeID
			droppedPeer p2p.NodeID
			importedOK  bool
		)
		reqCh := make(chan p2p.NodeID, 4)
		malRejectedCh := make(chan struct{}, 1)
		doneCh := make(chan struct{}, 1)

		var f *Fetcher
		f = NewFetcher(FetcherConfig{
			IsSynced:    func() bool { return true },
			CurrentHead: func() (types.Hash, uint64) { return m1.Hash, 1 },
			HasMomentum: func(h types.Hash) bool {
				mu.Lock()
				defer mu.Unlock()
				return importedOK && h == tipH
			},
			RequestBlocks: func(peerID p2p.NodeID, hashes []types.Hash) error {
				mu.Lock()
				reqPeers = append(reqPeers, peerID)
				mu.Unlock()
				if slices.Contains(hashes, tipH) {
					select {
					case reqCh <- peerID:
					default:
					}
				}
				return nil
			},
			ImportBlock: func(_ context.Context, origin p2p.NodeID, dm *nom.DetailedMomentum) error {
				if origin == malPeer {
					return &SideChainRejected{
						OriginPeer:   malPeer,
						MomentumHash: dm.Momentum.Hash,
						Height:       dm.Momentum.Height,
						Cause:        vmerr.UncommittedBodyError(errors.New("poisoned uncommitted account block signature")),
					}
				}
				mu.Lock()
				importedOK = true
				mu.Unlock()
				select {
				case doneCh <- struct{}{}:
				default:
				}
				return nil
			},
			DropPeer: func(peerID p2p.NodeID, _ p2p.DiscReason) {
				mu.Lock()
				droppedPeer = peerID
				mu.Unlock()
				f.UnregisterPeer(peerID)
				if peerID == malPeer {
					select {
					case malRejectedCh <- struct{}{}:
					default:
					}
				}
			},
		})

		tipDM := &nom.DetailedMomentum{
			Momentum: &nom.Momentum{
				Version:         1,
				ChainIdentifier: 1,
				PreviousHash:    m1.Hash,
				Height:          2,
				Hash:            tipH,
			},
		}
		var filler []types.Hash
		if mode == 0 {
			if n := f.Notify(honestPeer, []types.Hash{tipH}); n != 1 {
				t.Fatalf("Notify(before Enqueue) = %d, want 1", n)
			}
			// Drain initial fetch to honestPeer before malPeer races in with NewBlockMsg!
			<-reqCh
		}
		if ok, qErr := f.Enqueue(malPeer, tipDM); !ok || qErr != nil {
			t.Fatalf("Enqueue(malPeer) = (%v, %v), want (true, nil)", ok, qErr)
		}
		if mode >= 1 {
			// Fill honestPeer to FetcherMaxAnnouncesPerPeer first so room == 0 when it announces tipH!
			filler = make([]types.Hash, FetcherMaxAnnouncesPerPeer)
			for k := range filler {
				filler[k] = types.Hash{0xf0, byte(k >> 8), byte(k)}
			}
			if n := f.Notify(honestPeer, filler); n != FetcherMaxAnnouncesPerPeer {
				t.Fatalf("Notify(filler) = %d, want %d", n, FetcherMaxAnnouncesPerPeer)
			}
			// Even at announcement cap (room == 0) and behind an unqueued hash, tipH is recorded as a zero-charge queued fallback!
			if n := f.Notify(honestPeer, []types.Hash{types.Hash{0xee, 0x01}, tipH}); n != 0 {
				t.Fatalf("Notify(while queued at cap) = %d, want 0 (parked with 0 charge)", n)
			}
			if mode == 1 {
				// Free one slot BEFORE importOne runs.
				f.Filter(honestPeer, []*nom.DetailedMomentum{{Momentum: &nom.Momentum{Hash: filler[0]}}}, map[types.Hash]struct{}{filler[0]: {}})
			}
		}

		ctxF, cancelF := context.WithCancel(context.Background())
		f.Start(ctxF)

		if mode == 2 {
			// Wait until malPeer's poisoned delivery has been rejected AND finishImportWithFallback
			// has parked honestPeer in deferredFallbacks while honestPeer is still at 64/64 cap!
			select {
			case <-malRejectedCh:
			case <-time.After(3 * time.Second):
				cancelF()
				f.Stop()
				t.Fatal("timed out waiting for malPeer rejection in mode 2")
			}
			// Wait until queuedByHash is cleared by finishImportWithFallback, then free 1 slot on honestPeer!
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				f.mu.Lock()
				_, stillQueued := f.queuedByHash[tipH]
				f.mu.Unlock()
				if !stillQueued {
					break
				}
				time.Sleep(time.Millisecond)
			}
			f.Filter(honestPeer, []*nom.DetailedMomentum{{Momentum: &nom.Momentum{Hash: filler[0]}}}, map[types.Hash]struct{}{filler[0]: {}})
		}

		select {
		case p := <-reqCh:
			if p != honestPeer {
				cancelF()
				f.Stop()
				t.Fatalf("fallback RequestBlocks sent to %s, want honestPeer %s", p.ShortHex(), honestPeer.ShortHex())
			}
		case <-time.After(3 * time.Second):
			cancelF()
			f.Stop()
			t.Fatalf("timed out waiting for fallback RequestBlocks (mode=%d)", mode)
		}

		requested, _ := f.Filter(honestPeer, []*nom.DetailedMomentum{tipDM}, nil)
		if len(requested) != 1 {
			cancelF()
			f.Stop()
			t.Fatalf("Filter(honestPeer reply, mode=%d) matched %d blocks, want 1", mode, len(requested))
		}
		if ok, eErr := f.EnqueueRequested(honestPeer, requested[0]); !ok || eErr != nil {
			cancelF()
			f.Stop()
			t.Fatalf("EnqueueRequested(honestPeer, mode=%d) = (%v, %v), want (true, nil)", mode, ok, eErr)
		}

		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
			cancelF()
			f.Stop()
			t.Fatalf("timed out waiting for honestPeer tip import (mode=%d)", mode)
		}
		cancelF()
		f.Stop()

		mu.Lock()
		gotDrop := droppedPeer
		gotImp := importedOK
		mu.Unlock()
		if gotDrop != malPeer || !gotImp {
			t.Fatalf("fallback outcome (mode=%d): dropped=%s imported=%v", mode, gotDrop.ShortHex(), gotImp)
		}
	}

	// 3b. T3-04(b): Transport send failure at 4.8s (< 5s FetcherAnnounceFetchTimeout)
	//     releases announcement slots in finishSendLocked and MUST immediately promote
	//     deferredFallbacks before the next 5.2s expiry tick!
	{
		tipH := types.Hash{0xd4, 0x3b}
		var malPeer, honestPeer p2p.NodeID
		malPeer[0] = 0xb3
		honestPeer[0] = 0xb4

		mockClk := common.NewMockClock(time.Unix(1_700_000_000, 0))
		releaseMalImportCh := make(chan struct{})
		fillerSendEnteredCh := make(chan struct{}, 1)
		releaseFillerSendErrCh := make(chan struct{})
		tipReqCh := make(chan p2p.NodeID, 2)
		malRejectedCh := make(chan struct{}, 1)

		ctxF, cancelF := context.WithCancel(context.Background())
		var f *Fetcher
		f = NewFetcher(FetcherConfig{
			Clock:       mockClk,
			IsSynced:    func() bool { return true },
			CurrentHead: func() (types.Hash, uint64) { return m1.Hash, 1 },
			HasMomentum: func(types.Hash) bool { return false },
			RequestBlocks: func(peerID p2p.NodeID, hashes []types.Hash) error {
				if slices.Contains(hashes, tipH) {
					select {
					case tipReqCh <- peerID:
					default:
					}
					return nil
				}
				// Block the first filler batch send until after malPeer is rejected and clock is at +4.8s.
				select {
				case fillerSendEnteredCh <- struct{}{}:
					select {
					case <-releaseFillerSendErrCh:
					case <-ctxF.Done():
						return ctxF.Err()
					}
					return errors.New("transient transport send failure")
				default:
					return nil
				}
			},
			ImportBlock: func(impCtx context.Context, origin p2p.NodeID, dm *nom.DetailedMomentum) error {
				if origin == malPeer {
					select {
					case <-releaseMalImportCh:
					case <-impCtx.Done():
						return impCtx.Err()
					}
					return &SideChainRejected{
						OriginPeer:   malPeer,
						MomentumHash: dm.Momentum.Hash,
						Height:       dm.Momentum.Height,
						Cause:        vmerr.UncommittedBodyError(errors.New("poisoned body")),
					}
				}
				return nil
			},
			DropPeer: func(peerID p2p.NodeID, _ p2p.DiscReason) {
				f.UnregisterPeer(peerID)
				if peerID == malPeer {
					select {
					case malRejectedCh <- struct{}{}:
					default:
					}
				}
			},
		})

		f.Start(ctxF)
		defer func() {
			cancelF()
			f.Stop()
		}()

		tipDM := &nom.DetailedMomentum{
			Momentum: &nom.Momentum{
				Version:         1,
				ChainIdentifier: 1,
				PreviousHash:    m1.Hash,
				Height:          2,
				Hash:            tipH,
			},
		}
		if ok, qErr := f.Enqueue(malPeer, tipDM); !ok || qErr != nil {
			t.Fatalf("Enqueue(malPeer, 3b) = (%v, %v), want (true, nil)", ok, qErr)
		}
		filler := make([]types.Hash, FetcherMaxAnnouncesPerPeer)
		for k := range filler {
			filler[k] = types.Hash{0xf1, byte(k >> 8), byte(k)}
		}
		if n := f.Notify(honestPeer, filler); n != FetcherMaxAnnouncesPerPeer {
			t.Fatalf("Notify(filler, 3b) = %d, want %d", n, FetcherMaxAnnouncesPerPeer)
		}
		select {
		case <-fillerSendEnteredCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for filler RequestBlocks send to enter")
		}
		if n := f.Notify(honestPeer, []types.Hash{tipH}); n != 0 {
			t.Fatalf("Notify(tipH at cap, 3b) = %d, want 0", n)
		}

		// Reject malPeer while honestPeer is still at cap (filler batch in fetchSending) -> parks tipH in deferredFallbacks at t0.
		close(releaseMalImportCh)
		select {
		case <-malRejectedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for malPeer rejection in 3b")
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			f.mu.Lock()
			_, inDeferred := f.deferredFallbacks[tipH]
			f.mu.Unlock()
			if inDeferred {
				break
			}
			time.Sleep(time.Millisecond)
		}

		// Advance clock to t0 + 4.8s (< 5s timeout) and fail the filler transport send -> finishSendLocked MUST promote tipH immediately!
		mockClk.Advance(4800 * time.Millisecond)
		close(releaseFillerSendErrCh)

		select {
		case gotPeer := <-tipReqCh:
			if gotPeer != honestPeer {
				t.Fatalf("promoted deferred fallback sent to %s, want %s", gotPeer.ShortHex(), honestPeer.ShortHex())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("finishSendLocked failed to promote deferred fallback after transport send failure at 4.8s")
		}

		// Advancing past 5.2s and running pruneExpiredAnnounces must NOT discard an already-promoted active fetch!
		mockClk.Advance(400 * time.Millisecond)
		f.pruneExpiredAnnounces()
		f.mu.Lock()
		_, activeAfterTick := f.announces[tipH]
		f.mu.Unlock()
		if !activeAfterTick {
			t.Fatal("promoted fallback request was prematurely pruned at 5.2s tick")
		}
	}

	// 3c. T3-04(c): Downloader claim on a deferred-only hash (f.announces[tipH] == nil)
	//     cleans deferredFallbacks in Filter so freeing slots later NEVER re-requests tipH!
	{
		tipH := types.Hash{0xd4, 0x3c}
		var malPeer, honestPeer, syncPeer p2p.NodeID
		malPeer[0] = 0xb5
		honestPeer[0] = 0xb6
		syncPeer[0] = 0xb7

		var tipRequested atomic.Bool
		malRejectedCh := make(chan struct{}, 1)

		var f *Fetcher
		f = NewFetcher(FetcherConfig{
			IsSynced:    func() bool { return true },
			CurrentHead: func() (types.Hash, uint64) { return m1.Hash, 1 },
			HasMomentum: func(types.Hash) bool { return false },
			RequestBlocks: func(_ p2p.NodeID, hashes []types.Hash) error {
				if slices.Contains(hashes, tipH) {
					tipRequested.Store(true)
				}
				return nil
			},
			ImportBlock: func(_ context.Context, origin p2p.NodeID, dm *nom.DetailedMomentum) error {
				if origin == malPeer {
					return &SideChainRejected{
						OriginPeer:   malPeer,
						MomentumHash: dm.Momentum.Hash,
						Height:       dm.Momentum.Height,
						Cause:        vmerr.UncommittedBodyError(errors.New("poisoned body")),
					}
				}
				return nil
			},
			DropPeer: func(peerID p2p.NodeID, _ p2p.DiscReason) {
				f.UnregisterPeer(peerID)
				if peerID == malPeer {
					select {
					case malRejectedCh <- struct{}{}:
					default:
					}
				}
			},
		})

		tipDM := &nom.DetailedMomentum{
			Momentum: &nom.Momentum{
				Version:         1,
				ChainIdentifier: 1,
				PreviousHash:    m1.Hash,
				Height:          2,
				Hash:            tipH,
			},
		}
		if ok, qErr := f.Enqueue(malPeer, tipDM); !ok || qErr != nil {
			t.Fatalf("Enqueue(malPeer, 3c) = (%v, %v), want (true, nil)", ok, qErr)
		}
		filler := make([]types.Hash, FetcherMaxAnnouncesPerPeer)
		for k := range filler {
			filler[k] = types.Hash{0xf2, byte(k >> 8), byte(k)}
		}
		if n := f.Notify(honestPeer, filler); n != FetcherMaxAnnouncesPerPeer {
			t.Fatalf("Notify(filler, 3c) = %d, want %d", n, FetcherMaxAnnouncesPerPeer)
		}
		if n := f.Notify(honestPeer, []types.Hash{tipH}); n != 0 {
			t.Fatalf("Notify(tipH at cap, 3c) = %d, want 0", n)
		}

		ctxF, cancelF := context.WithCancel(context.Background())
		f.Start(ctxF)
		defer func() {
			cancelF()
			f.Stop()
		}()

		select {
		case <-malRejectedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for malPeer rejection in 3c")
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			f.mu.Lock()
			_, inDeferred := f.deferredFallbacks[tipH]
			_, inActive := f.announces[tipH]
			f.mu.Unlock()
			if inDeferred && !inActive {
				break
			}
			time.Sleep(time.Millisecond)
		}

		// Downloader claims tipH while tipH exists ONLY in deferredFallbacks (f.announces[tipH] == nil).
		reqOut, restOut := f.Filter(syncPeer, []*nom.DetailedMomentum{tipDM}, map[types.Hash]struct{}{tipH: {}})
		if len(reqOut) != 0 || len(restOut) != 0 {
			t.Fatalf("Filter(claimed deferred-only) returned req=%d rest=%d, want 0/0", len(reqOut), len(restOut))
		}
		f.mu.Lock()
		_, stillDeferred := f.deferredFallbacks[tipH]
		f.mu.Unlock()
		if stillDeferred {
			t.Fatal("Filter failed to remove downloader-claimed deferred-only hash from deferredFallbacks")
		}

		// Free honestPeer's filler slot: tipH must NOT be requested!
		f.Filter(honestPeer, []*nom.DetailedMomentum{{Momentum: &nom.Momentum{Hash: filler[0]}}}, map[types.Hash]struct{}{filler[0]: {}})
		f.pruneExpiredAnnounces()
		if tipRequested.Load() {
			t.Fatal("Fetcher requested downloader-claimed hash after slot release")
		}
	}

	// 3d. T3-04(d): finishImportWithFallback's releaseExpiredLocked sweep promotes an
	//     older deferred fallback (refilling honestPeer to cap so current tip2H stays
	//     capped with len(admitted)==0) and MUST call kickSends() so olderH is sent!
	{
		olderH := types.Hash{0xd4, 0x3d, 0x01}
		tip2H := types.Hash{0xd4, 0x3d, 0x02}
		var malPeer1, malPeer2, honestPeer p2p.NodeID
		malPeer1[0] = 0xb8
		malPeer2[0] = 0xb9
		honestPeer[0] = 0xba

		mockClk := common.NewMockClock(time.Unix(1_700_000_000, 0))
		releaseMal2Ch := make(chan struct{})
		mal1RejectedCh := make(chan struct{}, 1)
		mal2RejectedCh := make(chan struct{}, 1)
		olderReqCh := make(chan p2p.NodeID, 2)

		var f *Fetcher
		f = NewFetcher(FetcherConfig{
			Clock:       mockClk,
			IsSynced:    func() bool { return true },
			CurrentHead: func() (types.Hash, uint64) { return m1.Hash, 1 },
			HasMomentum: func(types.Hash) bool { return false },
			RequestBlocks: func(peerID p2p.NodeID, hashes []types.Hash) error {
				if slices.Contains(hashes, olderH) {
					select {
					case olderReqCh <- peerID:
					default:
					}
				}
				return nil
			},
			ImportBlock: func(impCtx context.Context, origin p2p.NodeID, dm *nom.DetailedMomentum) error {
				if origin == malPeer2 {
					select {
					case <-releaseMal2Ch:
					case <-impCtx.Done():
						return impCtx.Err()
					}
				}
				return &SideChainRejected{
					OriginPeer:   origin,
					MomentumHash: dm.Momentum.Hash,
					Height:       dm.Momentum.Height,
					Cause:        vmerr.UncommittedBodyError(errors.New("poisoned body")),
				}
			},
			DropPeer: func(peerID p2p.NodeID, _ p2p.DiscReason) {
				f.UnregisterPeer(peerID)
				if peerID == malPeer1 {
					select {
					case mal1RejectedCh <- struct{}{}:
					default:
					}
				} else if peerID == malPeer2 {
					select {
					case mal2RejectedCh <- struct{}{}:
					default:
					}
				}
			},
		})

		// Before Start, Notify drains sends synchronously inline so timestamps are exact!
		// Put 1 filler at t0 (will expire at t0+5.1s), then advance +2s and put remaining 255 fillers (stay fresh at t0+5.1s).
		expiringFiller := types.Hash{0xf3, 0x00, 0x00}
		if n := f.Notify(honestPeer, []types.Hash{expiringFiller}); n != 1 {
			t.Fatalf("Notify(expiringFiller, 3d) = %d, want 1", n)
		}
		mockClk.Advance(2 * time.Second)
		freshFillers := make([]types.Hash, FetcherMaxAnnouncesPerPeer-1)
		for k := range freshFillers {
			freshFillers[k] = types.Hash{0xf3, byte((k + 1) >> 8), byte(k + 1)}
		}
		if n := f.Notify(honestPeer, freshFillers); n != len(freshFillers) {
			t.Fatalf("Notify(freshFillers, 3d) = %d, want %d", n, len(freshFillers))
		}

		// Queue olderDM from malPeer1 + tip2DM from malPeer2 (blocked on releaseMal2Ch), and have honestPeer announce both while at cap BEFORE Start!
		olderDM := &nom.DetailedMomentum{Momentum: &nom.Momentum{Version: 1, ChainIdentifier: 1, PreviousHash: m1.Hash, Height: 2, Hash: olderH}}
		tip2DM := &nom.DetailedMomentum{Momentum: &nom.Momentum{Version: 1, ChainIdentifier: 1, PreviousHash: m1.Hash, Height: 2, Hash: tip2H}}
		if ok, err := f.Enqueue(malPeer1, olderDM); !ok || err != nil {
			t.Fatalf("Enqueue(olderDM, 3d) = (%v, %v)", ok, err)
		}
		if ok, err := f.Enqueue(malPeer2, tip2DM); !ok || err != nil {
			t.Fatalf("Enqueue(tip2DM, 3d) = (%v, %v)", ok, err)
		}
		if n := f.Notify(honestPeer, []types.Hash{olderH, tip2H}); n != 0 {
			t.Fatalf("Notify(olderH+tip2H at cap, 3d) = %d, want 0", n)
		}

		ctxF, cancelF := context.WithCancel(context.Background())
		f.Start(ctxF)
		defer func() {
			cancelF()
			f.Stop()
		}()

		// Wait for malPeer1 rejection to park olderH in deferredFallbacks at t0+2s!
		select {
		case <-mal1RejectedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for malPeer1 rejection in 3d")
		}
		hasOlder := false
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			f.mu.Lock()
			_, hasOlder = f.deferredFallbacks[olderH]
			f.mu.Unlock()
			if hasOlder {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if !hasOlder {
			t.Fatal("olderH was not parked in deferredFallbacks after malPeer1 rejection")
		}

		// Advance clock by +3.1s (total t0+5.1s): expiringFiller (t0) is expired, while freshFillers & olderH (t0+2s) are only 3.1s old!
		// Now release malPeer2 so finishImportWithFallback(tip2H) runs releaseExpiredLocked(honestPeer, now):
		//   - expires expiringFiller (64 -> 63)
		//   - promotes olderH onto honestPeer (63 -> 64, leaving tip2H capped with len(admitted)==0!)
		//   - MUST wake senders via kickSends() so olderH is requested immediately!
		mockClk.Advance(3100 * time.Millisecond)
		close(releaseMal2Ch)
		select {
		case <-mal2RejectedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for malPeer2 rejection in 3d")
		}

		select {
		case gotPeer := <-olderReqCh:
			if gotPeer != honestPeer {
				t.Fatalf("promoted olderH requested from %s, want %s", gotPeer.ShortHex(), honestPeer.ShortHex())
			}
		case <-time.After(800 * time.Millisecond):
			t.Fatal("finishImportWithFallback lost sender wakeup after releaseExpiredLocked promoted olderH")
		}
	}

	// 3e. T3-04(e): If honestPeer hits FetcherMaxAnnouncesPerPeer concurrently during
	//     Notify's unlocked Phase-2 HasMomentum lookup while a later candidate in the
	//     same batch concurrently enters queuedByHash, Phase 3 MUST continue (not break)
	//     so the later candidate's zero-charge queued fallback is preserved!
	{
		unguardedH := types.Hash{0xd4, 0x3e, 0x01}
		tipH := types.Hash{0xd4, 0x3e, 0x02}
		var malPeer, honestPeer p2p.NodeID
		malPeer[0] = 0xbb
		honestPeer[0] = 0xbc

		ctxF, cancelF := context.WithCancel(context.Background())
		inPhase2Ch := make(chan struct{}, 1)
		resumePhase2Ch := make(chan struct{})
		var hookOnce sync.Once
		tipReqCh := make(chan p2p.NodeID, 2)
		malRejectedCh := make(chan struct{}, 1)

		var f *Fetcher
		f = NewFetcher(FetcherConfig{
			IsSynced:    func() bool { return true },
			CurrentHead: func() (types.Hash, uint64) { return m1.Hash, 1 },
			HasMomentum: func(h types.Hash) bool {
				if h == unguardedH {
					hookOnce.Do(func() {
						inPhase2Ch <- struct{}{}
						select {
						case <-resumePhase2Ch:
						case <-ctxF.Done():
						}
					})
				}
				return false
			},
			RequestBlocks: func(peerID p2p.NodeID, hashes []types.Hash) error {
				if slices.Contains(hashes, tipH) {
					select {
					case tipReqCh <- peerID:
					default:
					}
				}
				return nil
			},
			ImportBlock: func(_ context.Context, origin p2p.NodeID, dm *nom.DetailedMomentum) error {
				if origin == malPeer {
					return &SideChainRejected{
						OriginPeer:   malPeer,
						MomentumHash: dm.Momentum.Hash,
						Height:       dm.Momentum.Height,
						Cause:        vmerr.UncommittedBodyError(errors.New("poisoned body")),
					}
				}
				return nil
			},
			DropPeer: func(peerID p2p.NodeID, _ p2p.DiscReason) {
				f.UnregisterPeer(peerID)
				if peerID == malPeer {
					select {
					case malRejectedCh <- struct{}{}:
					default:
					}
				}
			},
		})
		defer func() {
			cancelF()
			f.Stop()
		}()

		// Pre-fill 254/256 slots on honestPeer so Phase 1 admits BOTH [unguardedH, tipH] as candidates (room == 2).
		filler := make([]types.Hash, FetcherMaxAnnouncesPerPeer-2)
		for k := range filler {
			filler[k] = types.Hash{0xf4, byte(k >> 8), byte(k)}
		}
		if n := f.Notify(honestPeer, filler); n != len(filler) {
			t.Fatalf("Notify(filler, 3e) = %d, want %d", n, len(filler))
		}

		notifyDone := make(chan struct{})
		go func() {
			defer close(notifyDone)
			_ = f.Notify(honestPeer, []types.Hash{unguardedH, tipH})
		}()

		select {
		case <-inPhase2Ch:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Notify to enter Phase 2")
		}

		// Concurrently exhaust honestPeer's remaining 2 slots AND enqueue poisoned tipDM from malPeer!
		capTail := []types.Hash{{0xf5, 0x01}, {0xf5, 0x02}}
		if n := f.Notify(honestPeer, capTail); n != 2 {
			t.Fatalf("Notify(capTail, 3e) = %d, want 2", n)
		}
		tipDM := &nom.DetailedMomentum{Momentum: &nom.Momentum{Version: 1, ChainIdentifier: 1, PreviousHash: m1.Hash, Height: 2, Hash: tipH}}
		if ok, err := f.Enqueue(malPeer, tipDM); !ok || err != nil {
			t.Fatalf("Enqueue(tipDM, 3e) = (%v, %v)", ok, err)
		}
		close(resumePhase2Ch)

		select {
		case <-notifyDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Notify to complete in 3e")
		}

		f.mu.Lock()
		hasFallback := slices.Contains(f.queuedFallbacks[tipH], honestPeer)
		f.mu.Unlock()
		if !hasFallback {
			t.Fatal("Phase 3 dropped later queued fallback after peer hit cap during Phase 2")
		}

		// Start Fetcher: malPeer rejects -> tipH moves to deferredFallbacks -> freeing 1 slot promotes tipH!
		f.Start(ctxF)
		select {
		case <-malRejectedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for malPeer rejection in 3e")
		}
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			f.mu.Lock()
			_, inDeferred := f.deferredFallbacks[tipH]
			f.mu.Unlock()
			if inDeferred {
				break
			}
			time.Sleep(time.Millisecond)
		}
		f.Filter(honestPeer, []*nom.DetailedMomentum{{Momentum: &nom.Momentum{Hash: filler[0]}}}, map[types.Hash]struct{}{filler[0]: {}})

		select {
		case gotPeer := <-tipReqCh:
			if gotPeer != honestPeer {
				t.Fatalf("promoted 3e fallback requested from %s, want %s", gotPeer.ShortHex(), honestPeer.ShortHex())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for fallback fetch after concurrent Phase-2 cap exhaustion")
		}
	}

	// 3f. T3-04(f): Enqueuing a second poisoned NewBlockMsg MUST NOT revive an
	//     already-expired deferredFallback (>= 5.000s FetcherAnnounceFetchTimeout),
	//     while a live deferredFallback (4.999s) IS preserved!
	for _, elapsed := range []time.Duration{4999 * time.Millisecond, FetcherAnnounceFetchTimeout} {
		wantRevived := elapsed < FetcherAnnounceFetchTimeout
		tipH := types.Hash{0xd4, 0x3f, byte(elapsed / time.Millisecond)}
		var malPeer1, malPeer2, honestPeer p2p.NodeID
		malPeer1[0] = 0xbd
		malPeer2[0] = 0xbe
		honestPeer[0] = 0xbf

		mockClk := common.NewMockClock(time.Unix(1_700_000_000, 0))
		ctxF, cancelF := context.WithCancel(context.Background())
		var tipRequested atomic.Bool
		tipReqCh := make(chan p2p.NodeID, 2)
		mal1RejCh := make(chan struct{}, 1)
		mal2RejCh := make(chan struct{}, 1)

		var f *Fetcher
		f = NewFetcher(FetcherConfig{
			Clock:       mockClk,
			IsSynced:    func() bool { return true },
			CurrentHead: func() (types.Hash, uint64) { return m1.Hash, 1 },
			HasMomentum: func(types.Hash) bool { return false },
			RequestBlocks: func(peerID p2p.NodeID, hashes []types.Hash) error {
				if slices.Contains(hashes, tipH) {
					tipRequested.Store(true)
					select {
					case tipReqCh <- peerID:
					default:
					}
				}
				return nil
			},
			ImportBlock: func(_ context.Context, origin p2p.NodeID, dm *nom.DetailedMomentum) error {
				return &SideChainRejected{
					OriginPeer:   origin,
					MomentumHash: dm.Momentum.Hash,
					Height:       dm.Momentum.Height,
					Cause:        vmerr.UncommittedBodyError(errors.New("poisoned body")),
				}
			},
			DropPeer: func(peerID p2p.NodeID, _ p2p.DiscReason) {
				f.UnregisterPeer(peerID)
				if peerID == malPeer1 {
					select {
					case mal1RejCh <- struct{}{}:
					default:
					}
				} else if peerID == malPeer2 {
					select {
					case mal2RejCh <- struct{}{}:
					default:
					}
				}
			},
		})

		tipDM := &nom.DetailedMomentum{Momentum: &nom.Momentum{Version: 1, ChainIdentifier: 1, PreviousHash: m1.Hash, Height: 2, Hash: tipH}}
		filler := make([]types.Hash, FetcherMaxAnnouncesPerPeer)
		for k := range filler {
			filler[k] = types.Hash{0xf6, byte(k >> 8), byte(k)}
		}
		if n := f.Notify(honestPeer, filler); n != len(filler) {
			t.Fatalf("Notify(filler, 3f) = %d, want %d", n, len(filler))
		}
		if ok, err := f.Enqueue(malPeer1, tipDM); !ok || err != nil {
			t.Fatalf("Enqueue(malPeer1, 3f) = (%v, %v)", ok, err)
		}
		if n := f.Notify(honestPeer, []types.Hash{tipH}); n != 0 {
			t.Fatalf("Notify(tipH at cap, 3f) = %d, want 0", n)
		}

		f.Start(ctxF)
		select {
		case <-mal1RejCh:
		case <-time.After(3 * time.Second):
			cancelF()
			f.Stop()
			t.Fatal("timed out waiting for malPeer1 rejection in 3f")
		}
		hasDef := false
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			f.mu.Lock()
			_, hasDef = f.deferredFallbacks[tipH]
			f.mu.Unlock()
			if hasDef {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if !hasDef {
			cancelF()
			f.Stop()
			t.Fatal("tipH was not parked in deferredFallbacks in 3f")
		}

		// Advance clock by elapsed (4.999s vs 5.000s), then enqueue a second poisoned delivery from malPeer2
		// and free honestPeer's filler slots BEFORE malPeer2's finishImportWithFallback runs (or right after).
		mockClk.Advance(elapsed)
		if ok, err := f.Enqueue(malPeer2, tipDM); !ok || err != nil {
			cancelF()
			f.Stop()
			t.Fatalf("Enqueue(malPeer2, 3f) = (%v, %v)", ok, err)
		}
		select {
		case <-mal2RejCh:
		case <-time.After(3 * time.Second):
			cancelF()
			f.Stop()
			t.Fatal("timed out waiting for malPeer2 rejection in 3f")
		}
		// Wait for malPeer2's finishImportWithFallback to complete, then verify internal fallback state and release filler slots on honestPeer.
		stillQ := true
		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			f.mu.Lock()
			_, stillQ = f.queuedByHash[tipH]
			f.mu.Unlock()
			if !stillQ {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if stillQ {
			cancelF()
			f.Stop()
			t.Fatal("malPeer2 finishImportWithFallback did not clear queuedByHash[tipH] in 3f")
		}
		if !wantRevived {
			f.mu.Lock()
			qFB := len(f.queuedFallbacks[tipH])
			_, dFB := f.deferredFallbacks[tipH]
			_, actAnn := f.announces[tipH]
			f.mu.Unlock()
			if qFB != 0 || dFB || actAnn {
				cancelF()
				f.Stop()
				t.Fatalf("expired 5.000s fallback remained tracked after malPeer2 rejection (queuedFB=%d deferredFB=%v active=%v)", qFB, dFB, actAnn)
			}
		}
		for k := len(filler) - 1; k >= 0; k-- {
			f.Filter(honestPeer, []*nom.DetailedMomentum{{Momentum: &nom.Momentum{Hash: filler[k]}}}, map[types.Hash]struct{}{filler[k]: {}})
		}

		if wantRevived {
			select {
			case gotPeer := <-tipReqCh:
				if gotPeer != honestPeer {
					cancelF()
					f.Stop()
					t.Fatalf("revived 4.999s fallback requested from %s, want %s", gotPeer.ShortHex(), honestPeer.ShortHex())
				}
			case <-time.After(2 * time.Second):
				cancelF()
				f.Stop()
				t.Fatal("live 4.999s deferredFallback was not preserved across second Enqueue")
			}
		} else {
			// Inspect internal tracking and pending-send state under f.mu BEFORE stopping Fetcher
			// so any stale transfer or scheduled send is caught deterministically without racing cancelF()!
			f.pruneExpiredAnnounces()
			f.mu.Lock()
			qFB := len(f.queuedFallbacks[tipH])
			_, dFB := f.deferredFallbacks[tipH]
			_, actAnn := f.announces[tipH]
			pendingSends := f.sends[honestPeer] != nil || len(f.sendOrder) > 0
			f.mu.Unlock()
			cancelF()
			f.Stop()
			if tipRequested.Load() || qFB != 0 || dFB || actAnn || pendingSends {
				t.Fatalf("expired 5.000s deferredFallback was revived by second Enqueue (requested=%v queuedFB=%d deferredFB=%v active=%v pendingSends=%v)",
					tipRequested.Load(), qFB, dFB, actAnn, pendingSends)
			}
			continue
		}
		cancelF()
		f.Stop()
	}

	// 4. T3-04(a): Seal-enabled ProtocolManager rejects forged-signature or body-mismatched
	//    NewBlockMsg BEFORE marking Momentum.Hash in KnownBlocks or displacing Fetcher announces!
	pmSeal, err := NewProtocolManager(ManagerConfig{
		MomentumPool:           mp,
		NomStore:               vs,
		AccountPool:            ap,
		Supervisor:             sup,
		MomentumVM:             mvm,
		SealVerifier:           stubInternalSealVerifier{},
		Params:                 params,
		TxBroadcastFlushWindow: -1,
	})
	if err != nil {
		t.Fatalf("NewProtocolManager(sealEnabled): %v", err)
	}
	realTip := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    m1.Hash,
		Height:          2,
		TimestampUnix:   1_700_000_010,
		PublicKey:       freshKP.PublicKeyWire(),
	}
	realTip.Hash = realTip.ComputeHash()
	var honestAnnouncer p2p.NodeID
	honestAnnouncer[0] = 0xc1
	honestPP := NewProtocolPeer(&stubPeer{id: honestAnnouncer, addr: "198.51.100.193:35995"}, noopRW{}, nil)
	pmSeal.peerSetMu.Lock()
	pmSeal.peers[honestAnnouncer] = honestPP
	pmSeal.peerSetMu.Unlock()
	if n := pmSeal.fetcher.Notify(honestAnnouncer, []types.Hash{realTip.Hash}); n != 1 {
		t.Fatalf("pmSeal.fetcher.Notify = %d, want 1", n)
	}

	forgedTip := realTip.Copy()
	forgedTip.Signature = append([]byte{crypto.AlgMLDSA44}, bytes.Repeat([]byte{0x33}, crypto.MLDSA44SigSize)...)
	forgedNBPayload, err := EncodeNewBlockMsg(NewBlockData{Momentum: forgedTip})
	if err != nil {
		t.Fatal(err)
	}
	var badNBPeerID p2p.NodeID
	badNBPeerID[0] = 0xc2
	badNBPeer := NewProtocolPeer(&stubPeer{id: badNBPeerID, addr: "198.51.100.194:35995"}, noopRW{}, nil)
	discErr := pmSeal.handleMessage(context.Background(), badNBPeer, p2p.Msg{
		Code:    NewBlockMsg,
		Size:    uint32(len(forgedNBPayload)),
		Payload: forgedNBPayload,
	})
	if !errors.Is(discErr, p2p.DiscUselessPeer) {
		t.Fatalf("forged-seal NewBlockMsg err = %v, want DiscUselessPeer", discErr)
	}
	if badNBPeer.Queue().KnownBlocks().Has(realTip.Hash) {
		t.Fatal("forged-seal NewBlockMsg marked canonical Momentum.Hash in KnownBlocks")
	}
	if !pmSeal.reorg.Quarantine().IsQuarantined(badNBPeerID) {
		t.Fatal("forged-seal NewBlockMsg sender was not quarantined")
	}
	pmSeal.fetcher.mu.Lock()
	_, stillTracked := pmSeal.fetcher.announces[realTip.Hash]
	pmSeal.fetcher.mu.Unlock()
	if !stillTracked {
		t.Fatal("forged-seal NewBlockMsg displaced honest announcer from Fetcher.announces")
	}
}

type stubInternalSealVerifier struct{}

func (stubInternalSealVerifier) VerifySeal(*chain.MomentumStore, *nom.Momentum) error { return nil }
func (stubInternalSealVerifier) MaxReorgDepth(uint64, uint64) uint64                  { return 30 }
