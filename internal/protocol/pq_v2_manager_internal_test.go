package protocol

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/p2p"
	"github.com/zenon-network/go-zenon/internal/protocol/pipeline"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/supervisor"
	"github.com/zenon-network/go-zenon/internal/vm/verifier"
	"github.com/zenon-network/go-zenon/internal/vm/vmerr"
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
func (p *stubPeer) Legacy() bool       { return false }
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
		MomentumPool:           mp,
		NomStore:               vs,
		AccountPool:            ap,
		Supervisor:             sup,
		MomentumVM:             mvm,
		Params:                 common.AlphanetParams(),
		TxBroadcastFlushWindow: -1,
		SealVerifier:           nopSealVerifier{},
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

func TestTier3_GossipPreverifyWithView_StatelessV2Penalty_AndForgedNewBlockDropped(t *testing.T) {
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
		MomentumPool:           mp,
		NomStore:               vs,
		AccountPool:            ap,
		Supervisor:             sup,
		MomentumVM:             mvm,
		Params:                 params,
		TxBroadcastFlushWindow: -1,
		SealVerifier:           nopSealVerifier{},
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

	// 3. T3-04: the fallback to another announcer after a bad body is covered by
	//    fetcher_fallback_test.go.

	// 4. T3-04(a): ProtocolManager drops forged-signature or body-mismatched NewBlockMsg
	//    BEFORE marking Momentum.Hash in KnownBlocks or displacing Fetcher announces. The
	//    sender may be an honest relay that forwards before validating, so it is kept.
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
	if discErr != nil {
		t.Fatalf("forged-seal NewBlockMsg err = %v, want nil", discErr)
	}
	if n := pmSeal.fetcher.QueuedLen(); n != 0 {
		t.Fatalf("forged-seal NewBlockMsg was queued for import (%d queued)", n)
	}
	if badNBPeer.Queue().KnownBlocks().Has(realTip.Hash) {
		t.Fatal("forged-seal NewBlockMsg marked canonical Momentum.Hash in KnownBlocks")
	}
	if pmSeal.reorg.Quarantine().IsQuarantined(badNBPeerID) {
		t.Fatal("forged-seal NewBlockMsg relay was quarantined")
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
