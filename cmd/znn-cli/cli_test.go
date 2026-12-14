package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/chain/cache"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/pillar"
	"github.com/zenon-network/go-zenon/internal/pow"
	"github.com/zenon-network/go-zenon/internal/rpc"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/types"
	pillarcontract "github.com/zenon-network/go-zenon/internal/vm/contracts/pillar"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/plasma"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/spork"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/token"
	"github.com/zenon-network/go-zenon/internal/vm/supervisor"
	"github.com/zenon-network/go-zenon/internal/wallet"
)

func cliContractKey(contract types.Address, sub []byte) []byte {
	k := make([]byte, 1+types.AddressSize+1+len(sub))
	k[0] = chain.PrefixMomentumAccountStore
	copy(k[1:], contract[:])
	k[1+types.AddressSize] = chain.PrefixAccountContractStorage
	copy(k[1+types.AddressSize+1:], sub)
	return k
}

// pqCLITestParams returns Alphanet params with the PQ sporks enabled, which Alphanet
// leaves off.
func pqCLITestParams(t *testing.T) *common.ProtocolParams {
	t.Helper()
	params, err := common.AlphanetParams().With(func(c *common.ProtocolParamsConfig) {
		c.Phase1ASporksEnabled = true
	})
	if err != nil {
		t.Fatalf("enable PQ sporks: %v", err)
	}
	return params
}

func TestZnnCLIWalletCreateAuthRotatePrecommitAndPillarCommands(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dir := t.TempDir()
	pqKeyfile := filepath.Join(dir, "pq-operator.key")
	bipKeyfile := filepath.Join(dir, "pillar-stake.key")

	// 1. wallet create --pq-seed --alg mldsa44
	var out, errBuf bytes.Buffer
	if rc := run(ctx, []string{"wallet", "create", "--keyfile", pqKeyfile, "--password", "pw1", "--alg", "mldsa44", "--pq-seed"}, &out, &errBuf); rc != 0 {
		t.Fatalf("wallet create pq-seed rc=%d stderr=%s", rc, errBuf.String())
	}
	var created struct {
		BaseAddress string `json:"baseAddress"`
		Version     int    `json:"version"`
		SeedMode    string `json:"seedMode"`
	}
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal create output: %v", err)
	}
	pqAddr, err := types.ParseAddress(created.BaseAddress)
	if err != nil || !types.IsPQUserAddress(pqAddr) || created.Version != wallet.KeyFileVersionV2 || created.SeedMode != wallet.SeedModePQ256 {
		t.Fatalf("unexpected created wallet: %+v (err=%v)", created, err)
	}

	// 2. wallet create classical BIP-39 keyfile + wallet address
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{"wallet", "create", "--keyfile", bipKeyfile, "--password", "pw2", "--alg", "ed25519"}, &out, &errBuf); rc != 0 {
		t.Fatalf("wallet create bip39 rc=%d stderr=%s", rc, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{"wallet", "address", "--keyfile", bipKeyfile, "--password", "pw2"}, &out, &errBuf); rc != 0 {
		t.Fatalf("wallet address rc=%d stderr=%s", rc, errBuf.String())
	}
	stakeAddr, err := types.ParseAddress(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatalf("ParseAddress stakeAddr: %v", err)
	}

	// Stand up a live HTTP JSON-RPC Server with StateRootSpork + PQAccountsSpork active.
	params := pqCLITestParams(t)
	genTs := uint64(params.Config().GenesisTimestampSec)
	nomStore, err := storage.NewVersionedStore(storage.NewMemEngine(), storage.DefaultVersionedOptions())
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

	p := storage.NewPatch()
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
	p.Put(cliContractKey(types.TokenContract, zk[:]), znnRaw)
	p.Put(cliContractKey(types.TokenContract, qk[:]), qsrRaw)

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
		spRaw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(spID), "spork", "spork", true, uint64(0))
		sk := spork.SporkInfoKey(spID)
		p.Put(cliContractKey(types.SporkContract, sk[:]), spRaw)
	}

	// Fund stakeAddr, pqAddr, and hybridAddr (from bipKeyfile) with ZNN + fused plasma, and register Pillar1 owned by stakeAddr!
	bipKS, err := openKeyStoreFile(bipKeyfile, "pw2")
	if err != nil {
		t.Fatalf("openKeyStoreFile bipKeyfile: %v", err)
	}
	hybridKP0, err := bipKS.DeriveHybridForIndex(0)
	if err != nil {
		t.Fatalf("DeriveHybridForIndex: %v", err)
	}
	hybridAddr := hybridKP0.Address
	hybridKP0.Zeroize()
	bipKS.Zeroize()

	for _, addr := range []types.Address{stakeAddr, pqAddr, hybridAddr} {
		balKey := make([]byte, 1+types.AddressSize+1+types.ZTSSize)
		balKey[0] = chain.PrefixMomentumAccountStore
		copy(balKey[1:], addr[:])
		balKey[1+types.AddressSize] = chain.PrefixAccountBalance
		copy(balKey[1+types.AddressSize+1:], types.ZnnTokenStandard[:])
		b32 := common.FromUint64(1_000_000).ToBytes32()
		p.Put(balKey, b32[:])

		mirror := make([]byte, 1+types.AddressSize)
		mirror[0] = chain.PrefixMomentumZnnBalance
		copy(mirror[1:], addr[:])
		p.Put(mirror, b32[:])

		fusedRaw, _ := plasma.ABI().PackVariable("fusedAmount", common.FromUint64(5_000_000_000_000))
		fak := plasma.FusedAmountKey(addr)
		p.Put(cliContractKey(types.PlasmaContract, fak[:]), fusedRaw)
	}

	piRaw, _ := pillarcontract.ABI().PackVariable("pillarInfo",
		"Pillar1", stakeAddr, stakeAddr, stakeAddr,
		common.FromUint64(15_000*100_000_000), int64(genTs), int64(0),
		uint8(0), uint8(100), uint8(1),
	)
	pik := pillarcontract.PillarInfoKey("Pillar1")
	p.Put(cliContractKey(types.PillarContract, pik[:]), piRaw)
	snRaw, _ := pillarcontract.ABI().PackVariable("stakePillarName", "Pillar1")
	snk := pillarcontract.StakePillarNameKey(stakeAddr)
	p.Put(cliContractKey(types.PillarContract, snk[:]), snRaw)
	pnRaw, _ := pillarcontract.ABI().PackVariable("producingPillarName", "Pillar1")
	pnk := pillarcontract.ProducingPillarNameKey(stakeAddr)
	p.Put(cliContractKey(types.PillarContract, pnk[:]), pnRaw)

	prodKS, _ := wallet.NewRandomKeyStore()
	defer prodKS.Zeroize()
	prodKP, _ := prodKS.DeriveForIndexPath(0)
	defer prodKP.Zeroize()

	genMom := &nom.Momentum{
		Version:         1,
		ChainIdentifier: params.ChainIdentifier(),
		Height:          1,
		TimestampUnix:   genTs,
		ChangesHash:     p.PatchHash(),
		PublicKey:       prodKP.PublicKeyV1(),
	}
	genMom.Hash = genMom.ComputeHash()
	sig1, _ := prodKP.SignV1(genMom.Hash[:])
	genMom.Signature = sig1
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: genMom},
		Changes:  p,
	}); err != nil {
		t.Fatalf("commit genesis: %v", err)
	}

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
		PublicKey:       prodKP.PublicKeyV1(),
	}
	mom2.Hash = mom2.ComputeHash()
	sig2, _ := prodKP.SignV1(mom2.Hash[:])
	mom2.Signature = sig2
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
	rpcCfg := rpc.DefaultConfig()
	rpcCfg.EnableWS = false
	rpcCfg.HTTPPort = 0
	rpcSrv := rpc.NewServer(rpcCfg, rpc.Backend{
		MomentumPool: mp,
		AccountPool:  ap,
		ChainCache:   cc,
		Supervisor:   sup,
		Params:       params,
		Clock:        common.NewMockClock(time.Unix(int64(genTs)+30, 0)),
	})
	if err := rpcSrv.Start(ctx); err != nil {
		t.Fatalf("rpcSrv.Start: %v", err)
	}
	defer func() { _ = rpcSrv.Stop() }()
	rpcURL := "http://" + rpcSrv.HTTPServer().Addr()

	// 3. auth info via znn-cli
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{"auth", "info", "--url", rpcURL, "--address", stakeAddr.String()}, &out, &errBuf); rc != 0 {
		t.Fatalf("auth info rc=%d stderr=%s", rc, errBuf.String())
	}

	// 4. pillar set-max-version via znn-cli (using pqKeyfile!)
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{"pillar", "set-max-version", "--url", rpcURL, "--keyfile", bipKeyfile, "--password", "pw2", "--version", "2"}, &out, &errBuf); rc != 0 {
		t.Fatalf("pillar set-max-version rc=%d stderr=%s", rc, errBuf.String())
	}
	if _, err := types.ParseHash(strings.TrimSpace(out.String())); err != nil {
		t.Fatalf("invalid tx hash from pillar set-max-version: %q", out.String())
	}

	// 5. pillar set-consensus-keys via znn-cli: must reject missing --transport-pq-key / --mlkem-seed-out, then succeed!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"pillar", "set-consensus-keys",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
	}, &out, &errBuf); rc == 0 {
		t.Fatalf("expected set-consensus-keys without --transport-pq-key to fail")
	}

	transportKeyFile := filepath.Join(dir, "network-pq-private-key")
	mlkemSeedFile := filepath.Join(dir, "mlkem768.seed")
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"pillar", "set-consensus-keys",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
		"--consensus-keyfile", pqKeyfile,
		"--consensus-password", "pw1",
		"--consensus-alg", "mldsa44",
		"--transport-pq-key", transportKeyFile,
		"--mlkem-seed-out", mlkemSeedFile,
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("pillar set-consensus-keys rc=%d stderr=%s", rc, errBuf.String())
	}

	// 6. pillar transfer-stake via znn-cli (transferring Pillar1 stake ownership to 0x02 pqAddr!)
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"pillar", "transfer-stake",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
		"--name", "Pillar1",
		"--new-stake-address", pqAddr.String(),
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("pillar transfer-stake rc=%d stderr=%s", rc, errBuf.String())
	}

	// 7. auth rotate via znn-cli (rotating pqAddr in-place from index 0 to index 1!)
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "rotate",
		"--url", rpcURL,
		"--keyfile", pqKeyfile,
		"--password", "pw1",
		"--new-alg", "mldsa44",
		"--new-index", "1",
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("auth rotate rc=%d stderr=%s", rc, errBuf.String())
	}

	// 8. auth precommit via znn-cli (precommitting unrevealed 0x02 PQ index 2 from stakeAddr; rejects 0x00 target!)
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "precommit",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
		"--target", stakeAddr.String(),
		"--new-keyfile", pqKeyfile,
		"--new-password", "pw1",
		"--new-alg", "mldsa44",
		"--new-index", "2",
	}, &out, &errBuf); rc == 0 {
		t.Fatalf("expected auth precommit with 0x00 --target to fail")
	}
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "precommit",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
		"--new-keyfile", pqKeyfile,
		"--new-password", "pw1",
		"--new-alg", "mldsa44",
		"--new-index", "2",
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("auth precommit rc=%d stderr=%s", rc, errBuf.String())
	}

	// 9. auth upgrade-hybrid on native 0x81 hybridAddr (!HasRecord -> prevActivePubKeyHash == ZeroHash, M-2)
	//    and execute all queued CLI UserSend blocks through MomentumVM to verify full ReceiveBlock success!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "upgrade-hybrid",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
		"--index", "0",
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("auth upgrade-hybrid rc=%d stderr=%s", rc, errBuf.String())
	}

	// Seal Momentum 3 (confirming every CLI UserSend) + Momentum 4 (auto-generating and confirming every ContractReceive)!
	mvm := supervisor.NewMomentumVM(sup)
	ar, err := pillar.NewAutoReceiver(pillar.AutoReceiverConfig{
		MomentumPool: mp,
		AccountPool:  ap,
		Supervisor:   sup,
	})
	if err != nil {
		t.Fatalf("NewAutoReceiver: %v", err)
	}
	cs := pillar.NewContentSelector(pillar.ContentSelectorConfig{
		MomentumPool: mp,
		AccountPool:  ap,
		MomentumVM:   mvm,
		Params:       params,
	})
	var confirmedReceives int
	for step, slotTs := range []uint64{genTs + 20, genTs + 30} {
		if _, gErr := ar.GenerateRoundRobin(ctx, 32); gErr != nil {
			t.Fatalf("GenerateRoundRobin(step=%d): %v", step, gErr)
		}
		built, bErr := cs.SelectAndBuildMomentum(ctx, pillar.BuildRequest{
			ProducerKey:   prodKP,
			SlotStartTime: time.Unix(int64(slotTs), 0),
			NowUnix:       slotTs,
		})
		if bErr != nil {
			t.Fatalf("SelectAndBuildMomentum(step=%d): %v", step, bErr)
		}
		for _, ab := range built.Tx.Detailed.AccountBlocks {
			if ab.BlockType == nom.BlockTypeContractReceive {
				confirmedReceives++
				okStatus := []byte{0, 0, 0, 0, 0, 0, 0, 1}
				if !bytes.Equal(ab.Data, okStatus) {
					t.Fatalf("CLI ContractReceive for %s failed with VM status %x", ab.Address, ab.Data)
				}
			}
		}
		if err := mp.AddMomentumTransaction(built.Tx); err != nil {
			t.Fatalf("commit momentum step=%d: %v", step, err)
		}
	}
	if confirmedReceives != 6 {
		t.Fatalf("confirmedReceives = %d, want 6 (3 PillarContract + 3 AuthRegistryContract)", confirmedReceives)
	}

	// Verify hybridAddr now has pure ML-DSA-44 (0x01) active in AuthRegistry after ReceiveBlock!
	msAfter, relAfter := mp.GetFrontierMomentumStore()
	effHybrid, hasHybridRec, err := msAfter.EffectiveAuthRecordAt(hybridAddr, 5)
	relAfter()
	if err != nil || !hasHybridRec || effHybrid.ActiveAlgId != crypto.AlgMLDSA44 {
		t.Fatalf("post-upgrade-hybrid EffectiveAuthRecordAt(5) = (has=%v alg=0x%02x err=%v), want ML-DSA-44",
			hasHybridRec, effHybrid.ActiveAlgId, err)
	}

	// 10. Verify --mlkem-seed-out refuses to overwrite an existing seed file (R2-L5),
	//     CLI pinned sender state rejects mid-flight frontier advancement (R2-L6),
	//     and auth upgrade-hybrid sent in the VERY NEXT momentum after RotateKey->0x81's
	//     ContractReceive succeeds with VM status 1 via getAuthInfo EffectiveAt(frontierH+1) (R2-L2)!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"pillar", "set-consensus-keys",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
		"--consensus-keyfile", pqKeyfile,
		"--consensus-password", "pw1",
		"--consensus-alg", "mldsa44",
		"--transport-pq-key", transportKeyFile,
		"--mlkem-seed-out", mlkemSeedFile, // already exists from step 5!
	}, &out, &errBuf); rc == 0 {
		t.Fatalf("expected set-consensus-keys to refuse overwriting existing --mlkem-seed-out")
	}

	// Pinned sender frontier check (R2-L6): wrong pinned height MUST fail closed before publishing.
	bipKS2, err := openKeyStoreFile(bipKeyfile, "pw2")
	if err != nil {
		t.Fatalf("openKeyStoreFile: %v", err)
	}
	defer bipKS2.Zeroize()
	stakeSigner, err := resolveSignerFromKeyStore(bipKS2, "ed25519", 0, "")
	if err != nil {
		t.Fatalf("resolveSignerFromKeyStore: %v", err)
	}
	validCalldata, _ := pillarcontract.ABI().PackMethod("SetMaxProtocolVersion", uint16(2))
	if _, err := buildSignAndPublishUserSendPinned(
		ctx,
		newRPCClient(rpcURL),
		stakeSigner,
		types.PillarContract,
		validCalldata,
		nil,
		false,
		false,
		&pinnedSenderState{height: 999, prevHash: types.ZeroHash},
	); err == nil || !strings.Contains(err.Error(), "frontier advanced during proof generation") {
		t.Fatalf("expected buildSignAndPublishUserSendPinned frontier-advanced error, got %v", err)
	}

	// Rotate classical stakeAddr -> 0x81 hybrid (index 0 in bipKeyfile), commit send + ContractReceive,
	// and IMMEDIATELY run `auth upgrade-hybrid --address <stakeAddr>` in the very next momentum (R2-L2)!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "rotate",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
		"--new-alg", "hybrid",
		"--new-index", "0",
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("auth rotate stakeAddr->hybrid rc=%d stderr=%s", rc, errBuf.String())
	}
	for step, slotTs := range []uint64{genTs + 40, genTs + 50} {
		if _, gErr := ar.GenerateRoundRobin(ctx, 32); gErr != nil {
			t.Fatalf("GenerateRoundRobin(rot step=%d): %v", step, gErr)
		}
		built, bErr := cs.SelectAndBuildMomentum(ctx, pillar.BuildRequest{
			ProducerKey:   prodKP,
			SlotStartTime: time.Unix(int64(slotTs), 0),
			NowUnix:       slotTs,
		})
		if bErr != nil {
			t.Fatalf("SelectAndBuildMomentum(rot step=%d): %v", step, bErr)
		}
		if err := mp.AddMomentumTransaction(built.Tx); err != nil {
			t.Fatalf("commit momentum rot step=%d: %v", step, err)
		}
	}
	// Right now frontierH == H_receive, and stakeAddr's 0x81 key has PendingEffectiveHeight == frontierH + 1!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "upgrade-hybrid",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
		"--index", "0",
		"--address", stakeAddr.String(),
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("immediate post-receive auth upgrade-hybrid rc=%d stderr=%s", rc, errBuf.String())
	}
	for step, slotTs := range []uint64{genTs + 60, genTs + 70} {
		if _, gErr := ar.GenerateRoundRobin(ctx, 32); gErr != nil {
			t.Fatalf("GenerateRoundRobin(upg step=%d): %v", step, gErr)
		}
		built, bErr := cs.SelectAndBuildMomentum(ctx, pillar.BuildRequest{
			ProducerKey:   prodKP,
			SlotStartTime: time.Unix(int64(slotTs), 0),
			NowUnix:       slotTs,
		})
		if bErr != nil {
			t.Fatalf("SelectAndBuildMomentum(upg step=%d): %v", step, bErr)
		}
		for _, ab := range built.Tx.Detailed.AccountBlocks {
			if ab.BlockType == nom.BlockTypeContractReceive && !bytes.Equal(ab.Data, []byte{0, 0, 0, 0, 0, 0, 0, 1}) {
				t.Fatalf("immediate upgrade-hybrid ContractReceive failed with VM status %x", ab.Data)
			}
		}
		if err := mp.AddMomentumTransaction(built.Tx); err != nil {
			t.Fatalf("commit momentum upg step=%d: %v", step, err)
		}
	}
	msFinal, relFinal := mp.GetFrontierMomentumStore()
	defer relFinal()
	effStake, hasStakeRec, err := msFinal.EffectiveAuthRecordAt(stakeAddr, 10)
	if err != nil || !hasStakeRec || effStake.ActiveAlgId != crypto.AlgMLDSA44 {
		t.Fatalf("stakeAddr post-upgrade-hybrid EffectiveAuthRecordAt = (has=%v alg=0x%02x err=%v), want ML-DSA-44",
			hasStakeRec, effStake.ActiveAlgId, err)
	}
}

func TestZnnCLIDynamicPlasmaCongestionPricingAndEquiXWitnessPlasma(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	dir := t.TempDir()
	congestedKF := filepath.Join(dir, "congested-pq.key")
	partialPowKF := filepath.Join(dir, "partial-pow-pq.key")
	zeroPowKF := filepath.Join(dir, "zero-pow-pq.key")

	createPQWallet := func(path, pw, alg string) types.Address {
		var out, errBuf bytes.Buffer
		if rc := run(ctx, []string{"wallet", "create", "--keyfile", path, "--password", pw, "--alg", alg, "--pq-seed"}, &out, &errBuf); rc != 0 {
			t.Fatalf("wallet create %s rc=%d stderr=%s", path, rc, errBuf.String())
		}
		var meta struct {
			BaseAddress string `json:"baseAddress"`
		}
		if err := json.Unmarshal(out.Bytes(), &meta); err != nil {
			t.Fatalf("unmarshal create output: %v", err)
		}
		addr, err := types.ParseAddress(meta.BaseAddress)
		if err != nil {
			t.Fatalf("ParseAddress: %v", err)
		}
		return addr
	}

	congestedAddr := createPQWallet(congestedKF, "pw-cong", "mldsa44")
	partialPowAddr := createPQWallet(partialPowKF, "pw-part", "mldsa44")
	// Classical 0x00 wallet for Case 3 pure zero-fusion v2 Equi-X user-send (~21.3k basePlasma -> fast even under -race!).
	{
		var out, errBuf bytes.Buffer
		if rc := run(ctx, []string{"wallet", "create", "--keyfile", zeroPowKF, "--password", "pw-zero", "--alg", "ed25519"}, &out, &errBuf); rc != 0 {
			t.Fatalf("wallet create zeroPowKF rc=%d stderr=%s", rc, errBuf.String())
		}
	}
	zeroPowKS, err := openKeyStoreFile(zeroPowKF, "pw-zero")
	if err != nil {
		t.Fatalf("openKeyStoreFile(zeroPowKF): %v", err)
	}
	defer zeroPowKS.Zeroize()
	zeroPowSigner, err := resolveSignerFromKeyStore(zeroPowKS, "ed25519", 0, "")
	if err != nil {
		t.Fatalf("resolveSignerFromKeyStore(zeroPowKF): %v", err)
	}
	zeroPowAddr := zeroPowSigner.SignerAddress()

	params := pqCLITestParams(t)
	genTs := uint64(params.Config().GenesisTimestampSec)
	nomStore, err := storage.NewVersionedStore(storage.NewMemEngine(), storage.DefaultVersionedOptions())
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

	p := storage.NewPatch()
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
	p.Put(cliContractKey(types.TokenContract, zk[:]), znnRaw)
	p.Put(cliContractKey(types.TokenContract, qk[:]), qsrRaw)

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
		spRaw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(spID), "spork", "spork", true, uint64(0))
		sk := spork.SporkInfoKey(spID)
		p.Put(cliContractKey(types.SporkContract, sk[:]), spRaw)
	}

	// Fund ZNN balances; configure fused QSR per test case:
	//   - congestedAddr: 500 QSR (~1,050,000 plasma) -> fully fused even at 2.5x NextFusionPrice!
	//   - partialPowAddr: 141 QSR (296,100 plasma) -> just 455 plasma BELOW 2.5x reqFused (296,555) for
	//     pillar set-max-version, triggering mixed fusion + Equi-X v2 PoW fallback (~30ms) where missing
	//     +272 EquiX witness plasma or NextWorkPrice scaling would cause the node to reject the tx!
	//   - zeroPowAddr: 0 QSR -> pure zero-fusion (FusedPlasma==0) v2 Equi-X PoW fallback under congestion!
	for _, spec := range []struct {
		addr     types.Address
		fusedQSR uint64
	}{
		{congestedAddr, 500 * 100_000_000},
		{partialPowAddr, 141 * 100_000_000},
		{zeroPowAddr, 0},
	} {
		balKey := make([]byte, 1+types.AddressSize+1+types.ZTSSize)
		balKey[0] = chain.PrefixMomentumAccountStore
		copy(balKey[1:], spec.addr[:])
		balKey[1+types.AddressSize] = chain.PrefixAccountBalance
		copy(balKey[1+types.AddressSize+1:], types.ZnnTokenStandard[:])
		b32 := common.FromUint64(1_000_000).ToBytes32()
		p.Put(balKey, b32[:])

		if spec.fusedQSR > 0 {
			fusedRaw, _ := plasma.ABI().PackVariable("fusedAmount", common.FromUint64(spec.fusedQSR))
			fak := plasma.FusedAmountKey(spec.addr)
			p.Put(cliContractKey(types.PlasmaContract, fak[:]), fusedRaw)
		}
	}

	prodKS, _ := wallet.NewRandomKeyStore()
	defer prodKS.Zeroize()
	prodKP, _ := prodKS.DeriveForIndexPath(0)
	defer prodKP.Zeroize()

	genMom := &nom.Momentum{
		Version:         1,
		ChainIdentifier: params.ChainIdentifier(),
		Height:          1,
		TimestampUnix:   genTs,
		ChangesHash:     p.PatchHash(),
		PublicKey:       prodKP.PublicKeyV1(),
	}
	genMom.Hash = genMom.ComputeHash()
	sig1, _ := prodKP.SignV1(genMom.Hash[:])
	genMom.Signature = sig1
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: genMom},
		Changes:  p,
	}); err != nil {
		t.Fatalf("commit genesis: %v", err)
	}

	// Commit Momentum 2 with CONGESTED Dynamic Plasma prices:
	//   NextFusionPrice = 2500 (2.5x)
	//   NextWorkPrice   = 1200 (1.2x)
	const (
		congFusionPrice uint64 = 2_500
		congWorkPrice   uint64 = 1_200
	)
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
		NextFusionPrice: congFusionPrice,
		NextWorkPrice:   congWorkPrice,
		StateRoot:       stateRoot,
		PublicKey:       prodKP.PublicKeyV1(),
	}
	mom2.Hash = mom2.ComputeHash()
	sig2, _ := prodKP.SignV1(mom2.Hash[:])
	mom2.Signature = sig2
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed:  &nom.DetailedMomentum{Momentum: mom2},
		Changes:   emptyPatch2,
		StagedSMT: stagedSMT,
	}); err != nil {
		t.Fatalf("commit congested momentum 2: %v", err)
	}

	sup := supervisor.NewSupervisor(supervisor.SupervisorConfig{
		Params:     params,
		Registry:   supervisor.NewFullRegistry(params),
		ChainCache: cc,
	})
	rpcCfg := rpc.DefaultConfig()
	rpcCfg.EnableWS = false
	rpcCfg.HTTPPort = 0
	rpcSrv := rpc.NewServer(rpcCfg, rpc.Backend{
		MomentumPool: mp,
		AccountPool:  ap,
		ChainCache:   cc,
		Supervisor:   sup,
		Params:       params,
		Clock:        common.NewMockClock(time.Unix(int64(genTs)+30, 0)),
	})
	if err := rpcSrv.Start(ctx); err != nil {
		t.Fatalf("rpcSrv.Start: %v", err)
	}
	defer func() { _ = rpcSrv.Stop() }()
	rpcURL := "http://" + rpcSrv.HTTPServer().Addr()

	findQueuedBlock := func(addr types.Address, hash types.Hash) *nom.AccountBlock {
		for _, blk := range ap.GetUncommittedAccountBlocksByAddress(addr) {
			if blk.Hash == hash {
				return blk
			}
		}
		return nil
	}

	// Case 1: Fully-fused AccountBlock v2 under 2.5x Dynamic Plasma congestion.
	// Before the RequiredFusedPlasma fix, znn-cli set FusedPlasma = basePlasma and failed with "block price is too small"!
	var out, errBuf bytes.Buffer
	if rc := run(ctx, []string{
		"auth", "rotate",
		"--url", rpcURL,
		"--keyfile", congestedKF,
		"--password", "pw-cong",
		"--new-alg", "mldsa44",
		"--new-index", "1",
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("Case 1 congested auth rotate failed rc=%d stderr=%s", rc, errBuf.String())
	}
	congTxHash, err := types.ParseHash(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatalf("parse Case 1 tx hash %q: %v", out.String(), err)
	}
	congBlk := findQueuedBlock(congestedAddr, congTxHash)
	if congBlk == nil {
		t.Fatalf("Case 1 block %s not found in AccountPool", congTxHash)
	}
	wantFused := (congBlk.BasePlasma*congFusionPrice + pow.MinResourcePrice - 1) / pow.MinResourcePrice
	if congBlk.Version != 2 || congBlk.Difficulty != 0 || len(congBlk.EquiXSolution) != 0 {
		t.Fatalf("Case 1 unexpected block PoW fields: v=%d diff=%d eqLen=%d", congBlk.Version, congBlk.Difficulty, len(congBlk.EquiXSolution))
	}
	if congBlk.FusedPlasma != wantFused || congBlk.FusedPlasma <= congBlk.BasePlasma {
		t.Fatalf("Case 1 FusedPlasma = %d, want congested %d (base=%d)", congBlk.FusedPlasma, wantFused, congBlk.BasePlasma)
	}

	// Case 2: Mixed partial-fusion + Two-Stage Equi-X PoW fallback under 2.5x Fusion / 1.5x Work congestion.
	// Verifies BOTH +272 EquiXSolution witness plasma AND NextWorkPrice scaling!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"pillar", "set-max-version",
		"--url", rpcURL,
		"--keyfile", partialPowKF,
		"--password", "pw-part",
		"--version", "2",
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("Case 2 partial-fusion Equi-X pillar set-max-version failed rc=%d stderr=%s", rc, errBuf.String())
	}
	partTxHash, err := types.ParseHash(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatalf("parse Case 2 tx hash %q: %v", out.String(), err)
	}
	partBlk := findQueuedBlock(partialPowAddr, partTxHash)
	if partBlk == nil {
		t.Fatalf("Case 2 block %s not found in AccountPool", partTxHash)
	}
	if partBlk.Version != 2 || partBlk.Difficulty == 0 || len(partBlk.EquiXSolution) != pow.EquiXSolutionSize {
		t.Fatalf("Case 2 expected v2 Equi-X PoW block, got v=%d diff=%d eqLen=%d", partBlk.Version, partBlk.Difficulty, len(partBlk.EquiXSolution))
	}
	if !pow.CheckAccountBlockPoW(partBlk, false) {
		t.Fatal("Case 2 mined Equi-X solution failed CheckAccountBlockPoW")
	}
	// Verify +272 Equi-X witness plasma was included in BasePlasma!
	msCheck, relCheck := mp.GetFrontierMomentumStore()
	sporkMask := msCheck.SporkMask()
	relCheck()
	noEqBlk := partBlk.Copy()
	noEqBlk.Difficulty = 0
	noEqBlk.EquiXSolution = nil
	baseWithoutEq, err := pow.GetBasePlasmaForAccountBlock(noEqBlk, sporkMask)
	if err != nil {
		t.Fatalf("GetBasePlasmaForAccountBlock(noEq): %v", err)
	}
	const equixWitnessDelta = uint64(pow.EquiXSolutionSize) * pow.ABWitnessBytePlasma
	if partBlk.BasePlasma != baseWithoutEq+equixWitnessDelta {
		t.Fatalf("Case 2 BasePlasma = %d, want %d (+%d Equi-X witness plasma)", partBlk.BasePlasma, baseWithoutEq+equixWitnessDelta, equixWitnessDelta)
	}
	baseCovered := (partBlk.FusedPlasma * pow.MinResourcePrice) / congFusionPrice
	wantRemBase := partBlk.BasePlasma - baseCovered
	wantWorkPlasma := (wantRemBase*congWorkPrice + pow.MinResourcePrice - 1) / pow.MinResourcePrice
	wantDiff := wantWorkPlasma * pow.PoWDifficultyPerPlasma
	if partBlk.Difficulty < wantDiff {
		t.Fatalf("Case 2 Difficulty = %d, want >= %d (remBase=%d workPrice=%d)", partBlk.Difficulty, wantDiff, wantRemBase, congWorkPrice)
	}

	// Case 3: Pure zero-fusion AccountBlock v2 Two-Stage Equi-X PoW fallback (FusedPlasma == 0)!
	// Uses a plain v2 UserSend (Data == nil, basePlasma = 21,306). Runs unconditionally in normal tests (~2s);
	// skipped under -race where the 585-solution HashX inner loop is ~30x slower (Case 2 already tests
	// Equi-X mining & NextWorkPrice scaling under -race).
	if !cliRaceEnabled {
		zeroTxHash, err := buildSignAndPublishUserSend(ctx, newRPCClient(rpcURL), zeroPowSigner, congestedAddr, nil, nil, true, false)
		if err != nil {
			t.Fatalf("Case 3 zero-fusion Equi-X v2 UserSend failed: %v", err)
		}
		zeroBlk := findQueuedBlock(zeroPowAddr, zeroTxHash)
		if zeroBlk == nil {
			t.Fatalf("Case 3 block %s not found in AccountPool", zeroTxHash)
		}
		if zeroBlk.Version != 2 || zeroBlk.FusedPlasma != 0 || zeroBlk.Difficulty == 0 || len(zeroBlk.EquiXSolution) != pow.EquiXSolutionSize {
			t.Fatalf("Case 3 unexpected zero-fusion v2 block: v=%d fused=%d diff=%d eqLen=%d",
				zeroBlk.Version, zeroBlk.FusedPlasma, zeroBlk.Difficulty, len(zeroBlk.EquiXSolution))
		}
		if !pow.CheckAccountBlockPoW(zeroBlk, false) {
			t.Fatal("Case 3 zero-fusion mined Equi-X solution failed CheckAccountBlockPoW")
		}
		wantZeroWork := (zeroBlk.BasePlasma*congWorkPrice + pow.MinResourcePrice - 1) / pow.MinResourcePrice
		if zeroBlk.Difficulty < wantZeroWork*pow.PoWDifficultyPerPlasma {
			t.Fatalf("Case 3 Difficulty = %d, want >= %d", zeroBlk.Difficulty, wantZeroWork*pow.PoWDifficultyPerPlasma)
		}
	}
}

func TestTier4CLIPreflightGuardsAndSunsetBoundaryUpgradeHybrid(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dir := t.TempDir()
	pqKeyfile := filepath.Join(dir, "pq.key")
	bipKeyfile := filepath.Join(dir, "bip.key")

	var out, errBuf bytes.Buffer
	if rc := run(ctx, []string{"wallet", "create", "--keyfile", pqKeyfile, "--password", "pw1", "--alg", "mldsa44", "--pq-seed"}, &out, &errBuf); rc != 0 {
		t.Fatalf("wallet create pq rc=%d stderr=%s", rc, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{"wallet", "create", "--keyfile", bipKeyfile, "--password", "pw2", "--alg", "ed25519"}, &out, &errBuf); rc != 0 {
		t.Fatalf("wallet create bip rc=%d stderr=%s", rc, errBuf.String())
	}

	pqKS, err := openKeyStoreFile(pqKeyfile, "pw1")
	if err != nil {
		t.Fatalf("openKeyStoreFile(pq): %v", err)
	}
	defer pqKS.Zeroize()
	pqKP0, err := pqKS.DerivePQForIndex(crypto.AlgMLDSA44, 0)
	if err != nil {
		t.Fatalf("DerivePQForIndex(0): %v", err)
	}
	defer pqKP0.Zeroize()
	pqKP1, err := pqKS.DerivePQForIndex(crypto.AlgMLDSA44, 1)
	if err != nil {
		t.Fatalf("DerivePQForIndex(1): %v", err)
	}
	defer pqKP1.Zeroize()

	bipKS, err := openKeyStoreFile(bipKeyfile, "pw2")
	if err != nil {
		t.Fatalf("openKeyStoreFile(bip): %v", err)
	}
	defer bipKS.Zeroize()
	legKP0, err := bipKS.DeriveForIndexPath(0)
	if err != nil {
		t.Fatalf("DeriveForIndexPath(0): %v", err)
	}
	defer legKP0.Zeroize()
	hybridKP0, err := bipKS.DeriveHybridForIndex(0)
	if err != nil {
		t.Fatalf("DeriveHybridForIndex(0): %v", err)
	}
	defer hybridKP0.Zeroize()

	params := pqCLITestParams(t)
	genTs := uint64(params.Config().GenesisTimestampSec)
	nomStore, err := storage.NewVersionedStore(storage.NewMemEngine(), storage.DefaultVersionedOptions())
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

	p := storage.NewPatch()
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
	p.Put(cliContractKey(types.TokenContract, zk[:]), znnRaw)
	p.Put(cliContractKey(types.TokenContract, qk[:]), qsrRaw)

	// Activate StateRootSpork & PQAccountsSpork at EH=0, and LegacyCryptoSunsetSpork at EH=4
	// so height 2 tests the EH_sunset - 2 ContractReceive boundary and height 3 tests the EH_sunset - 1 UserSend boundary!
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
		spRaw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(spID), "spork", "spork", true, uint64(0))
		sk := spork.SporkInfoKey(spID)
		p.Put(cliContractKey(types.SporkContract, sk[:]), spRaw)
	}
	sunsetRaw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(types.LegacyCryptoSunsetSpork), "sunset", "sunset", true, uint64(4))
	sunsetKey := spork.SporkInfoKey(types.LegacyCryptoSunsetSpork)
	p.Put(cliContractKey(types.SporkContract, sunsetKey[:]), sunsetRaw)

	for _, addr := range []types.Address{pqKP0.Address, pqKP1.Address, legKP0.Address, hybridKP0.Address} {
		balKey := make([]byte, 1+types.AddressSize+1+types.ZTSSize)
		balKey[0] = chain.PrefixMomentumAccountStore
		copy(balKey[1:], addr[:])
		balKey[1+types.AddressSize] = chain.PrefixAccountBalance
		copy(balKey[1+types.AddressSize+1:], types.ZnnTokenStandard[:])
		b32 := common.FromUint64(1_000_000).ToBytes32()
		p.Put(balKey, b32[:])

		fusedRaw, _ := plasma.ABI().PackVariable("fusedAmount", common.FromUint64(5_000_000_000_000))
		fak := plasma.FusedAmountKey(addr)
		p.Put(cliContractKey(types.PlasmaContract, fak[:]), fusedRaw)
	}

	// Seed an active PQ AuthRecord on legKP0.Address and pqKP1.Address so rescue-pokos and precommit
	// preflight guards fail fast before any STARK proving or transaction publishing!
	activeRec := chain.AuthRecord{
		ActiveAlgId:      crypto.AlgMLDSA44,
		ActivePublicKey:  pqKP1.PublicKeyWire()[1:],
		ActivePubKeyHash: crypto.SHA3256(pqKP1.PublicKeyWire()),
		RotationNonce:    1,
	}
	encActive, err := chain.EncodeAuthRecord(activeRec)
	if err != nil {
		t.Fatalf("EncodeAuthRecord: %v", err)
	}
	for _, target := range []types.Address{legKP0.Address, pqKP1.Address} {
		rk := chain.AuthRecordStorageKey(target)
		p.Put(cliContractKey(types.AuthRegistryContract, rk[:]), encActive)
	}

	prodKS, _ := wallet.NewRandomKeyStore()
	defer prodKS.Zeroize()
	prodKP, _ := prodKS.DeriveForIndexPath(0)
	defer prodKP.Zeroize()

	genMom := &nom.Momentum{
		Version:         1,
		ChainIdentifier: params.ChainIdentifier(),
		Height:          1,
		TimestampUnix:   genTs,
		ChangesHash:     p.PatchHash(),
		PublicKey:       prodKP.PublicKeyV1(),
	}
	genMom.Hash = genMom.ComputeHash()
	sig1, _ := prodKP.SignV1(genMom.Hash[:])
	genMom.Signature = sig1
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: genMom},
		Changes:  p,
	}); err != nil {
		t.Fatalf("commit genesis: %v", err)
	}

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
		Height:          2, // EH_sunset(3) - 1!
		TimestampUnix:   genTs + 10,
		ChangesHash:     types.ZeroHash,
		NextFusionPrice: pow.MinResourcePrice,
		NextWorkPrice:   pow.MinResourcePrice,
		StateRoot:       stateRoot,
		PublicKey:       prodKP.PublicKeyV1(),
	}
	mom2.Hash = mom2.ComputeHash()
	sig2, _ := prodKP.SignV1(mom2.Hash[:])
	mom2.Signature = sig2
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed:  &nom.DetailedMomentum{Momentum: mom2},
		Changes:   emptyPatch2,
		StagedSMT: stagedSMT,
	}); err != nil {
		t.Fatalf("commit momentum 2: %v", err)
	}

	sup := supervisor.NewSupervisor(supervisor.SupervisorConfig{
		Params:     params,
		Registry:   supervisor.NewFullRegistry(params),
		ChainCache: cc,
	})
	rpcCfg := rpc.DefaultConfig()
	rpcCfg.EnableWS = false
	rpcCfg.HTTPPort = 0
	rpcSrv := rpc.NewServer(rpcCfg, rpc.Backend{
		MomentumPool: mp,
		AccountPool:  ap,
		ChainCache:   cc,
		Supervisor:   sup,
		Params:       params,
		Clock:        common.NewMockClock(time.Unix(int64(genTs)+30, 0)),
	})
	if err := rpcSrv.Start(ctx); err != nil {
		t.Fatalf("rpcSrv.Start: %v", err)
	}
	defer func() { _ = rpcSrv.Stop() }()
	rpcURL := "http://" + rpcSrv.HTTPServer().Addr()

	// 1. T4-11: auth precommit MUST reject sender == target (same PQ keyfile & default index 0)!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "precommit",
		"--url", rpcURL,
		"--keyfile", pqKeyfile,
		"--password", "pw1",
	}, &out, &errBuf); rc == 0 || !strings.Contains(errBuf.String(), "cannot equal unrevealed target") {
		t.Fatalf("expected auth precommit sender==target rejection, rc=%d stderr=%q", rc, errBuf.String())
	}

	// 2. T4-11: auth precommit MUST preflight-reject a 0x02 target that already has an active AuthRecord!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "precommit",
		"--url", rpcURL,
		"--keyfile", pqKeyfile,
		"--password", "pw1",
		"--index", "0",
		"--new-index", "1",
	}, &out, &errBuf); rc == 0 || !strings.Contains(errBuf.String(), "already has a revealed or active public key") {
		t.Fatalf("expected auth precommit active-target rejection, rc=%d stderr=%q", rc, errBuf.String())
	}
	if len(ap.GetUncommittedAccountBlocksByAddress(pqKP0.Address)) != 0 {
		t.Fatal("preflight-rejected auth precommit must not publish any sender transaction")
	}

	// 3. T4-06: auth rescue-pokos MUST preflight-reject an already-rotated 0x00 target BEFORE STARK proving!
	startRescue := time.Now()
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "rescue-pokos",
		"--url", rpcURL,
		"--sender-keyfile", pqKeyfile,
		"--sender-password", "pw1",
		"--legacy-keyfile", bipKeyfile,
		"--legacy-password", "pw2",
		"--new-alg", "mldsa44",
		"--new-index", "2",
	}, &out, &errBuf); rc == 0 || !strings.Contains(errBuf.String(), "already has an active PQ key") {
		t.Fatalf("expected auth rescue-pokos fast preflight rejection, rc=%d stderr=%q", rc, errBuf.String())
	}
	if elapsed := time.Since(startRescue); elapsed > 3*time.Second {
		t.Fatalf("auth rescue-pokos preflight took %v, expected immediate fast-fail without STARK proving", elapsed)
	}

	// 4. T4-07 (Finding 1): At frontierH == 2 (EH_sunset(4) - 2, where nextInclusionLegacyCryptoSunsetSporkActive == false
	//    but nextContractReceiveLegacyCryptoSunsetSporkActive == true because ContractReceive lands at H >= 4):
	//    BOTH `auth rotate --new-alg hybrid` AND `auth precommit --new-alg hybrid` MUST be rejected before publishing!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "rotate",
		"--url", rpcURL,
		"--keyfile", pqKeyfile,
		"--password", "pw1",
		"--new-keyfile", bipKeyfile,
		"--new-password", "pw2",
		"--new-alg", "hybrid",
		"--new-index", "1",
	}, &out, &errBuf); rc == 0 || !strings.Contains(errBuf.String(), "0x81 hybrid destination algorithm is disabled") {
		t.Fatalf("expected auth rotate --new-alg hybrid rejection at EH_sunset-2, rc=%d stderr=%q", rc, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "precommit",
		"--url", rpcURL,
		"--keyfile", pqKeyfile,
		"--password", "pw1",
		"--new-keyfile", bipKeyfile,
		"--new-password", "pw2",
		"--new-alg", "hybrid",
		"--new-index", "2",
	}, &out, &errBuf); rc == 0 || !strings.Contains(errBuf.String(), "0x81 hybrid destination algorithm is disabled") {
		t.Fatalf("expected auth precommit --new-alg hybrid rejection at EH_sunset-2, rc=%d stderr=%q", rc, errBuf.String())
	}
	if len(ap.GetUncommittedAccountBlocksByAddress(pqKP0.Address)) != 0 {
		t.Fatal("EH_sunset-2 rejected hybrid rotate/precommit must not publish any sender transaction")
	}

	// Advance chain to Momentum 3 (frontierH == 3 == EH_sunset(4) - 1!) so nextInclusionLegacyCryptoSunsetSporkActive == true!
	view2 := nomStore.AcquireView()
	emptyPatch3 := storage.NewPatch()
	stagedSMT3, stateRoot3, err := mp.StateTree().StageFromLogicalReaderAndPatch(view2, emptyPatch3)
	view2.Release()
	if err != nil {
		t.Fatalf("StageFromLogicalReaderAndPatch(3): %v", err)
	}
	mom3 := &nom.Momentum{
		Version:         3,
		ChainIdentifier: params.ChainIdentifier(),
		PreviousHash:    mom2.Hash,
		Height:          3, // EH_sunset(4) - 1!
		TimestampUnix:   genTs + 15,
		ChangesHash:     types.ZeroHash,
		NextFusionPrice: pow.MinResourcePrice,
		NextWorkPrice:   pow.MinResourcePrice,
		StateRoot:       stateRoot3,
		PublicKey:       prodKP.PublicKeyV1(),
	}
	mom3.Hash = mom3.ComputeHash()
	sig3, _ := prodKP.SignV1(mom3.Hash[:])
	mom3.Signature = sig3
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed:  &nom.DetailedMomentum{Momentum: mom3},
		Changes:   emptyPatch3,
		StagedSMT: stagedSMT3,
	}); err != nil {
		t.Fatalf("commit momentum 3: %v", err)
	}

	// 5. T4-06: At frontierH == 3 (EH_sunset - 1), auth rescue-pokos with a sunset-disabled classical Ed25519
	//    or 0x81 hybrid --sender-keyfile MUST fail fast before STARK proving (even on an unrotated legacy target index 5)!
	for _, badSenderAlg := range []string{"ed25519", "hybrid"} {
		t0 := time.Now()
		out.Reset()
		errBuf.Reset()
		if rc := run(ctx, []string{
			"auth", "rescue-pokos",
			"--url", rpcURL,
			"--sender-keyfile", bipKeyfile,
			"--sender-password", "pw2",
			"--sender-alg", badSenderAlg,
			"--legacy-keyfile", bipKeyfile,
			"--legacy-password", "pw2",
			"--legacy-index", "5",
			"--new-keyfile", pqKeyfile,
			"--new-password", "pw1",
			"--new-alg", "mldsa44",
			"--new-index", "3",
		}, &out, &errBuf); rc == 0 || !strings.Contains(errBuf.String(), "rescue sender is disabled at next inclusion height") {
			t.Fatalf("expected auth rescue-pokos %s sender rejection at EH_sunset-1, rc=%d stderr=%q", badSenderAlg, rc, errBuf.String())
		}
		if elapsed := time.Since(t0); elapsed > 3*time.Second {
			t.Fatalf("auth rescue-pokos %s sender preflight took %v, expected immediate fast-fail", badSenderAlg, elapsed)
		}
	}

	// 6. T4-07: At frontierH == 3 (EH_sunset - 1), auth upgrade-hybrid MUST automatically use post-sunset zero-Ed
	//    stripping (SignHybridMLDSAHalfBound) and confirm cleanly at Momentum 4 (H_inc == EH_sunset) + Momentum 5 (ContractReceive)!
	out.Reset()
	errBuf.Reset()
	if rc := run(ctx, []string{
		"auth", "upgrade-hybrid",
		"--url", rpcURL,
		"--keyfile", bipKeyfile,
		"--password", "pw2",
		"--index", "0",
	}, &out, &errBuf); rc != 0 {
		t.Fatalf("auth upgrade-hybrid at EH_sunset-1 failed rc=%d stderr=%s", rc, errBuf.String())
	}
	upgTxHash, err := types.ParseHash(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatalf("parse upgrade-hybrid tx hash: %v", err)
	}
	queued := ap.GetUncommittedAccountBlocksByAddress(hybridKP0.Address)
	if len(queued) != 1 || queued[0].Hash != upgTxHash {
		t.Fatalf("expected 1 queued upgrade-hybrid block %s, got %d", upgTxHash, len(queued))
	}
	// Confirm the zero-Ed signature prefix [0x81][64 zero bytes] was used at EH_sunset - 1!
	if len(queued[0].Signature) != crypto.WireHybridSigSize || queued[0].Signature[0] != crypto.AlgHybridEdMLDSA44 {
		t.Fatalf("unexpected upgrade-hybrid signature len=%d alg=0x%02x", len(queued[0].Signature), queued[0].Signature[0])
	}
	var zeroEd [64]byte
	if !bytes.Equal(queued[0].Signature[1:65], zeroEd[:]) {
		t.Fatal("upgrade-hybrid at EH_sunset-1 failed to strip Ed25519 signature half to 64 zero bytes")
	}

	// Seal Momentum 3 (at H == EH_sunset == 3) and Momentum 4 (ContractReceive) and verify VM status == 1!
	mvm := supervisor.NewMomentumVM(sup)
	ar, err := pillar.NewAutoReceiver(pillar.AutoReceiverConfig{
		MomentumPool: mp,
		AccountPool:  ap,
		Supervisor:   sup,
	})
	if err != nil {
		t.Fatalf("NewAutoReceiver: %v", err)
	}
	cs := pillar.NewContentSelector(pillar.ContentSelectorConfig{
		MomentumPool: mp,
		AccountPool:  ap,
		MomentumVM:   mvm,
		Params:       params,
	})
	var confirmedReceives int
	for step, slotTs := range []uint64{genTs + 20, genTs + 30} {
		if _, gErr := ar.GenerateRoundRobin(ctx, 16); gErr != nil {
			t.Fatalf("GenerateRoundRobin(step=%d): %v", step, gErr)
		}
		built, bErr := cs.SelectAndBuildMomentum(ctx, pillar.BuildRequest{
			ProducerSigner: pqKP0,
			SlotStartTime:  time.Unix(int64(slotTs), 0),
			NowUnix:        slotTs,
		})
		if bErr != nil {
			t.Fatalf("SelectAndBuildMomentum(step=%d): %v", step, bErr)
		}
		for _, ab := range built.Tx.Detailed.AccountBlocks {
			if ab.BlockType == nom.BlockTypeContractReceive {
				confirmedReceives++
				if !bytes.Equal(ab.Data, []byte{0, 0, 0, 0, 0, 0, 0, 1}) {
					t.Fatalf("EH_sunset-1 upgrade-hybrid ContractReceive failed with VM status %x", ab.Data)
				}
			}
		}
		if err := mp.AddMomentumTransaction(built.Tx); err != nil {
			t.Fatalf("commit momentum step=%d: %v", step, err)
		}
	}
	if confirmedReceives != 1 {
		t.Fatalf("confirmedReceives = %d, want 1", confirmedReceives)
	}
	msFinal, relFinal := mp.GetFrontierMomentumStore()
	defer relFinal()
	effHybrid, hasRec, err := msFinal.EffectiveAuthRecordAt(hybridKP0.Address, 6)
	if err != nil || !hasRec || effHybrid.ActiveAlgId != crypto.AlgMLDSA44 {
		t.Fatalf("post-sunset boundary upgrade-hybrid EffectiveAuthRecordAt = (has=%v alg=0x%02x err=%v), want ML-DSA-44",
			hasRec, effHybrid.ActiveAlgId, err)
	}

	// 7. T4-07 (P1 mid-flight frontier advancement & sync mismatch races):
	//    When sunset is enforced at height 5 and the frontier advances from height 2 -> 3 either:
	//      (a) before buildSignAndPublishUserSendPinned's refreshed getSecurityInfo,
	//      (b) during embedded.plasma.getRequiredPoWForAccountBlock (after initial sync, before publication), or
	//      (c) when securityInfo and frontierMomentum return mismatched heights across all sync retries,
	//    BOTH `auth rotate --new-alg hybrid` AND `auth precommit --new-alg hybrid` MUST abort without publishing!
	for _, mode := range []string{"advance_on_refresh", "advance_on_quote", "sync_mismatch"} {
		for _, subcmd := range []string{"rotate", "precommit"} {
			raceStore, rErr := storage.NewVersionedStore(storage.NewMemEngine(), storage.DefaultVersionedOptions())
			if rErr != nil {
				t.Fatalf("NewVersionedStore(race %s/%s): %v", mode, subcmd, rErr)
			}
			raceCC, rErr := cache.NewChainCache(storage.NewMemEngine())
			if rErr != nil {
				t.Fatalf("NewChainCache(race %s/%s): %v", mode, subcmd, rErr)
			}
			raceAP := chain.NewAccountPool(raceStore)
			raceMP, rErr := chain.NewMomentumPool(chain.MomentumPoolConfig{
				NomStore:    raceStore,
				ChainCache:  raceCC,
				AccountPool: raceAP,
				Params:      params,
			})
			if rErr != nil {
				t.Fatalf("NewMomentumPool(race %s/%s): %v", mode, subcmd, rErr)
			}
			rp := storage.NewPatch()
			rp.Put(cliContractKey(types.TokenContract, zk[:]), znnRaw)
			rp.Put(cliContractKey(types.TokenContract, qk[:]), qsrRaw)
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
				spRaw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(spID), "sp", "sp", true, uint64(0))
				sk := spork.SporkInfoKey(spID)
				rp.Put(cliContractKey(types.SporkContract, sk[:]), spRaw)
			}
			sunset5Raw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(types.LegacyCryptoSunsetSpork), "sunset", "sunset", true, uint64(5))
			rp.Put(cliContractKey(types.SporkContract, sunsetKey[:]), sunset5Raw)
			{
				balKey := make([]byte, 1+types.AddressSize+1+types.ZTSSize)
				balKey[0] = chain.PrefixMomentumAccountStore
				copy(balKey[1:], pqKP0.Address[:])
				balKey[1+types.AddressSize] = chain.PrefixAccountBalance
				copy(balKey[1+types.AddressSize+1:], types.ZnnTokenStandard[:])
				b32 := common.FromUint64(1_000_000).ToBytes32()
				rp.Put(balKey, b32[:])
				fusedRaw, _ := plasma.ABI().PackVariable("fusedAmount", common.FromUint64(5_000_000_000_000))
				fak := plasma.FusedAmountKey(pqKP0.Address)
				rp.Put(cliContractKey(types.PlasmaContract, fak[:]), fusedRaw)
			}
			rg1 := &nom.Momentum{
				Version:         1,
				ChainIdentifier: params.ChainIdentifier(),
				Height:          1,
				TimestampUnix:   genTs,
				ChangesHash:     rp.PatchHash(),
				PublicKey:       prodKP.PublicKeyV1(),
			}
			rg1.Hash = rg1.ComputeHash()
			rs1, _ := prodKP.SignV1(rg1.Hash[:])
			rg1.Signature = rs1
			if err := raceMP.AddMomentumTransaction(&chain.MomentumTransaction{
				Detailed: &nom.DetailedMomentum{Momentum: rg1},
				Changes:  rp,
			}); err != nil {
				t.Fatalf("raceMP genesis: %v", err)
			}
			rv1 := raceStore.AcquireView()
			re2 := storage.NewPatch()
			rsmt2, rroot2, _ := raceMP.StateTree().StageFromLogicalReaderAndPatch(rv1, re2)
			rv1.Release()
			rm2 := &nom.Momentum{
				Version:         3,
				ChainIdentifier: params.ChainIdentifier(),
				PreviousHash:    rg1.Hash,
				Height:          2, // Initial frontierH == 2 (nextRecv == 4 < EH_Sunset 5)!
				TimestampUnix:   genTs + 10,
				ChangesHash:     types.ZeroHash,
				NextFusionPrice: pow.MinResourcePrice,
				NextWorkPrice:   pow.MinResourcePrice,
				StateRoot:       rroot2,
				PublicKey:       prodKP.PublicKeyV1(),
			}
			rm2.Hash = rm2.ComputeHash()
			rs2, _ := prodKP.SignV1(rm2.Hash[:])
			rm2.Signature = rs2
			if err := raceMP.AddMomentumTransaction(&chain.MomentumTransaction{
				Detailed:  &nom.DetailedMomentum{Momentum: rm2},
				Changes:   re2,
				StagedSMT: rsmt2,
			}); err != nil {
				t.Fatalf("raceMP mom2: %v", err)
			}
			raceSup := supervisor.NewSupervisor(supervisor.SupervisorConfig{
				Params:     params,
				Registry:   supervisor.NewFullRegistry(params),
				ChainCache: raceCC,
			})
			raceBackendCfg := rpc.DefaultConfig()
			raceBackendCfg.EnableWS = false
			raceBackendCfg.HTTPPort = 0
			raceBackendSrv := rpc.NewServer(raceBackendCfg, rpc.Backend{
				MomentumPool: raceMP,
				AccountPool:  raceAP,
				ChainCache:   raceCC,
				Supervisor:   raceSup,
				Params:       params,
				Clock:        common.NewMockClock(time.Unix(int64(genTs)+30, 0)),
			})
			if err := raceBackendSrv.Start(ctx); err != nil {
				t.Fatalf("raceBackendSrv.Start: %v", err)
			}
			backendURL := "http://" + raceBackendSrv.HTTPServer().Addr()

			advanceToHeight3 := func() {
				rv2 := raceStore.AcquireView()
				if rv2.Height >= 3 {
					rv2.Release()
					return
				}
				re3 := storage.NewPatch()
				rsmt3, rroot3, _ := raceMP.StateTree().StageFromLogicalReaderAndPatch(rv2, re3)
				rv2.Release()
				rm3 := &nom.Momentum{
					Version:         3,
					ChainIdentifier: params.ChainIdentifier(),
					PreviousHash:    rm2.Hash,
					Height:          3, // Now nextRecv == 5 == EH_Sunset!
					TimestampUnix:   genTs + 20,
					ChangesHash:     types.ZeroHash,
					NextFusionPrice: pow.MinResourcePrice,
					NextWorkPrice:   pow.MinResourcePrice,
					StateRoot:       rroot3,
					PublicKey:       prodKP.PublicKeyV1(),
				}
				rm3.Hash = rm3.ComputeHash()
				rs3, _ := prodKP.SignV1(rm3.Hash[:])
				rm3.Signature = rs3
				_ = raceMP.AddMomentumTransaction(&chain.MomentumTransaction{
					Detailed:  &nom.DetailedMomentum{Momentum: rm3},
					Changes:   re3,
					StagedSMT: rsmt3,
				})
			}

			var secCalls atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch mode {
				case "advance_on_refresh":
					if bytes.Contains(body, []byte(`"embedded.auth.getSecurityInfo"`)) && secCalls.Add(1) == 2 {
						advanceToHeight3()
					}
				case "advance_on_quote":
					if bytes.Contains(body, []byte(`"embedded.plasma.getRequiredPoWForAccountBlock"`)) {
						advanceToHeight3()
					}
				case "sync_mismatch":
					if bytes.Contains(body, []byte(`"ledger.getFrontierMomentum"`)) {
						advanceToHeight3()
					}
				}
				fwdReq, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, backendURL, bytes.NewReader(body))
				fwdReq.Header.Set("Content-Type", "application/json")
				resp, err := http.DefaultClient.Do(fwdReq)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
					return
				}
				defer resp.Body.Close()
				respBody, _ := io.ReadAll(resp.Body)
				if mode == "sync_mismatch" && bytes.Contains(body, []byte(`"embedded.auth.getSecurityInfo"`)) && secCalls.Add(1) >= 2 {
					// Force stale frontierHeight=2 in securityInfo while frontierMomentum reports height=3 across all retries!
					respBody = bytes.ReplaceAll(respBody, []byte(`"frontierHeight":3`), []byte(`"frontierHeight":2`))
					respBody = bytes.ReplaceAll(respBody, []byte(`"nextContractReceiveLegacyCryptoSunsetSporkActive":true`), []byte(`"nextContractReceiveLegacyCryptoSunsetSporkActive":false`))
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(resp.StatusCode)
				_, _ = w.Write(respBody)
			}))

			out.Reset()
			errBuf.Reset()
			rc := run(ctx, []string{
				"auth", subcmd,
				"--url", proxy.URL,
				"--keyfile", pqKeyfile,
				"--password", "pw1",
				"--new-keyfile", bipKeyfile,
				"--new-password", "pw2",
				"--new-alg", "hybrid",
				"--new-index", "3",
			}, &out, &errBuf)
			proxy.Close()
			_ = raceBackendSrv.Stop()
			_ = raceMP.Close()
			_ = raceCC.Close()
			_ = raceStore.Close()

			wantSubstr := "0x81 hybrid destination algorithm is disabled"
			if mode == "sync_mismatch" {
				wantSubstr = "node frontier height unstable"
			}
			if rc == 0 || !strings.Contains(errBuf.String(), wantSubstr) {
				t.Fatalf("expected mode=%s to reject auth %s --new-alg hybrid with %q, rc=%d stderr=%q",
					mode, subcmd, wantSubstr, rc, errBuf.String())
			}
			if len(raceAP.GetUncommittedAccountBlocksByAddress(pqKP0.Address)) != 0 {
				t.Fatalf("mode=%s rejected auth %s must not publish any sender transaction", mode, subcmd)
			}
		}
	}

	// 8. T4-07 (P2 rollback across sunset boundary during auth upgrade-hybrid):
	//    With sunset enforced at height 4 and initial frontier at height 3 (nextInclusionSunsetActive == true),
	//    roll back the chain from height 3 -> 2 immediately after the first getSecurityInfo response.
	//    Both subsequent refreshes inside buildSignAndPublishUserSendPinned report sunset inactive at height 2,
	//    so auth upgrade-hybrid MUST switch postSunsetHybridStrip back to false, sign a full 0x81 signature
	//    (non-zero Ed25519 half), and be accepted by the node!
	{
		rbStore, rErr := storage.NewVersionedStore(storage.NewMemEngine(), storage.DefaultVersionedOptions())
		if rErr != nil {
			t.Fatalf("NewVersionedStore(rb): %v", rErr)
		}
		rbCC, rErr := cache.NewChainCache(storage.NewMemEngine())
		if rErr != nil {
			t.Fatalf("NewChainCache(rb): %v", rErr)
		}
		rbAP := chain.NewAccountPool(rbStore)
		rbMP, rErr := chain.NewMomentumPool(chain.MomentumPoolConfig{
			NomStore:    rbStore,
			ChainCache:  rbCC,
			AccountPool: rbAP,
			Params:      params,
		})
		if rErr != nil {
			t.Fatalf("NewMomentumPool(rb): %v", rErr)
		}
		defer func() {
			_ = rbMP.Close()
			_ = rbCC.Close()
			_ = rbStore.Close()
		}()

		rp := storage.NewPatch()
		rp.Put(cliContractKey(types.TokenContract, zk[:]), znnRaw)
		rp.Put(cliContractKey(types.TokenContract, qk[:]), qsrRaw)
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
			spRaw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(spID), "sp", "sp", true, uint64(0))
			sk := spork.SporkInfoKey(spID)
			rp.Put(cliContractKey(types.SporkContract, sk[:]), spRaw)
		}
		sunset4Raw, _ := spork.ABI().PackVariable("sporkInfo", types.Hash(types.LegacyCryptoSunsetSpork), "sunset", "sunset", true, uint64(4))
		rp.Put(cliContractKey(types.SporkContract, sunsetKey[:]), sunset4Raw)
		{
			balKey := make([]byte, 1+types.AddressSize+1+types.ZTSSize)
			balKey[0] = chain.PrefixMomentumAccountStore
			copy(balKey[1:], hybridKP0.Address[:])
			balKey[1+types.AddressSize] = chain.PrefixAccountBalance
			copy(balKey[1+types.AddressSize+1:], types.ZnnTokenStandard[:])
			b32 := common.FromUint64(1_000_000).ToBytes32()
			rp.Put(balKey, b32[:])
			fusedRaw, _ := plasma.ABI().PackVariable("fusedAmount", common.FromUint64(5_000_000_000_000))
			fak := plasma.FusedAmountKey(hybridKP0.Address)
			rp.Put(cliContractKey(types.PlasmaContract, fak[:]), fusedRaw)
		}
		rg1 := &nom.Momentum{
			Version:         1,
			ChainIdentifier: params.ChainIdentifier(),
			Height:          1,
			TimestampUnix:   genTs,
			ChangesHash:     rp.PatchHash(),
			PublicKey:       prodKP.PublicKeyV1(),
		}
		rg1.Hash = rg1.ComputeHash()
		rs1, _ := prodKP.SignV1(rg1.Hash[:])
		rg1.Signature = rs1
		if err := rbMP.AddMomentumTransaction(&chain.MomentumTransaction{
			Detailed: &nom.DetailedMomentum{Momentum: rg1},
			Changes:  rp,
		}); err != nil {
			t.Fatalf("rbMP genesis: %v", err)
		}
		rv1 := rbStore.AcquireView()
		re2 := storage.NewPatch()
		rsmt2, rroot2, _ := rbMP.StateTree().StageFromLogicalReaderAndPatch(rv1, re2)
		rv1.Release()
		rm2 := &nom.Momentum{
			Version:         3,
			ChainIdentifier: params.ChainIdentifier(),
			PreviousHash:    rg1.Hash,
			Height:          2,
			TimestampUnix:   genTs + 10,
			ChangesHash:     types.ZeroHash,
			NextFusionPrice: pow.MinResourcePrice,
			NextWorkPrice:   pow.MinResourcePrice,
			StateRoot:       rroot2,
			PublicKey:       prodKP.PublicKeyV1(),
		}
		rm2.Hash = rm2.ComputeHash()
		rs2, _ := prodKP.SignV1(rm2.Hash[:])
		rm2.Signature = rs2
		if err := rbMP.AddMomentumTransaction(&chain.MomentumTransaction{
			Detailed:  &nom.DetailedMomentum{Momentum: rm2},
			Changes:   re2,
			StagedSMT: rsmt2,
		}); err != nil {
			t.Fatalf("rbMP mom2: %v", err)
		}
		rv2 := rbStore.AcquireView()
		re3 := storage.NewPatch()
		rsmt3, rroot3, _ := rbMP.StateTree().StageFromLogicalReaderAndPatch(rv2, re3)
		rv2.Release()
		rm3 := &nom.Momentum{
			Version:         3,
			ChainIdentifier: params.ChainIdentifier(),
			PreviousHash:    rm2.Hash,
			Height:          3, // EH_Sunset(4) - 1!
			TimestampUnix:   genTs + 20,
			ChangesHash:     types.ZeroHash,
			NextFusionPrice: pow.MinResourcePrice,
			NextWorkPrice:   pow.MinResourcePrice,
			StateRoot:       rroot3,
			PublicKey:       prodKP.PublicKeyV1(),
		}
		rm3.Hash = rm3.ComputeHash()
		rs3, _ := prodKP.SignV1(rm3.Hash[:])
		rm3.Signature = rs3
		if err := rbMP.AddMomentumTransaction(&chain.MomentumTransaction{
			Detailed:  &nom.DetailedMomentum{Momentum: rm3},
			Changes:   re3,
			StagedSMT: rsmt3,
		}); err != nil {
			t.Fatalf("rbMP mom3: %v", err)
		}

		rbSup := supervisor.NewSupervisor(supervisor.SupervisorConfig{
			Params:     params,
			Registry:   supervisor.NewFullRegistry(params),
			ChainCache: rbCC,
		})
		rbCfg := rpc.DefaultConfig()
		rbCfg.EnableWS = false
		rbCfg.HTTPPort = 0
		rbSrv := rpc.NewServer(rbCfg, rpc.Backend{
			MomentumPool: rbMP,
			AccountPool:  rbAP,
			ChainCache:   rbCC,
			Supervisor:   rbSup,
			Params:       params,
			Clock:        common.NewMockClock(time.Unix(int64(genTs)+30, 0)),
		})
		if err := rbSrv.Start(ctx); err != nil {
			t.Fatalf("rbSrv.Start: %v", err)
		}
		defer func() { _ = rbSrv.Stop() }()
		rbBackendURL := "http://" + rbSrv.HTTPServer().Addr()

		var rbSecCalls atomic.Int32
		rbProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			fwdReq, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, rbBackendURL, bytes.NewReader(body))
			fwdReq.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(fwdReq)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			respBody, _ := io.ReadAll(resp.Body)
			// Roll back from height 3 -> 2 immediately AFTER the first getSecurityInfo response!
			if bytes.Contains(body, []byte(`"embedded.auth.getSecurityInfo"`)) && rbSecCalls.Add(1) == 1 {
				if err := rbMP.RollbackTo(rm2.Height); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(respBody)
		}))
		defer rbProxy.Close()

		out.Reset()
		errBuf.Reset()
		if rc := run(ctx, []string{
			"auth", "upgrade-hybrid",
			"--url", rbProxy.URL,
			"--keyfile", bipKeyfile,
			"--password", "pw2",
			"--index", "0",
		}, &out, &errBuf); rc != 0 {
			t.Fatalf("auth upgrade-hybrid after 3->2 rollback failed rc=%d stderr=%s", rc, errBuf.String())
		}
		rbQueued := rbAP.GetUncommittedAccountBlocksByAddress(hybridKP0.Address)
		if len(rbQueued) != 1 || bytes.Equal(rbQueued[0].Signature[1:65], zeroEd[:]) {
			t.Fatal("expected non-stripped full 0x81 signature after rollback to pre-sunset height 2")
		}
	}
}
