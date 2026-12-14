package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/genesis"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/p2p/switcher"
	"github.com/zenon-network/go-zenon/internal/pillar"
	"github.com/zenon-network/go-zenon/internal/pow"
	"github.com/zenon-network/go-zenon/internal/rpc"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/storage/pebble"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/abi_common"
	"github.com/zenon-network/go-zenon/internal/wallet"
)

// -----------------------------------------------------------------------------
// 1. Config Overlay, Platform Default DataPath, ~ Expansion & Secret Redaction
// -----------------------------------------------------------------------------

func TestConfigOverlayAndSecretRedaction(t *testing.T) {
	// Verify platform DataPath rules (spec/08 §4.1).
	homeFn := func() (string, error) { return "/home/alice", nil }
	envFn := func(k string) string {
		if k == "LOCALAPPDATA" {
			return `C:\Users\alice\AppData\Local`
		}
		return ""
	}
	if got := defaultDataPathForOS("darwin", homeFn, envFn); got != filepath.Join("/home/alice", "Library", "znn") {
		t.Fatalf("darwin default path = %q", got)
	}
	if got := defaultDataPathForOS("linux", homeFn, envFn); got != filepath.Join("/home/alice", ".znn") {
		t.Fatalf("linux default path = %q", got)
	}
	if got := defaultDataPathForOS("windows", homeFn, envFn); !strings.HasSuffix(got, "znn") || !strings.Contains(got, "AppData") {
		t.Fatalf("windows default path = %q", got)
	}

	// Verify case-insensitive overlay, ~ expansion, PeerstoreDir="", and Password redaction.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	secret := "super-secret-pillar-password-999"
	rawJSON := fmt.Sprintf(`{
		"datapath": %q,
		"walletpath": "~/custom-wallet",
		"genesisfile": "~/custom-genesis.json",
		"name": "my-pillar",
		"loglevel": "DEBUG",
		"producer": {
			"address": "z1qqjnwjjpnue8xmmpanz6csze6tcmtzzdtfsww7",
			"index": 2,
			"keyfilepath": "~/keys/pillar.json",
			"password": %q
		},
		"rpc": {
			"enablehttp": false,
			"httpport": 45997
		},
		"net": {
			"p2pbackend": "libp2p",
			"peerstoredir": ""
		}
	}`, dir, secret)
	if err := os.WriteFile(cfgPath, []byte(rawJSON), 0o600); err != nil {
		t.Fatalf("WriteFile config.json: %v", err)
	}

	cfg, err := LoadConfig(cfgPath, "")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Name != "my-pillar" || cfg.LogLevel != "DEBUG" {
		t.Fatalf("unexpected name/loglevel: %q / %q", cfg.Name, cfg.LogLevel)
	}
	if cfg.RPC.EnableHTTP {
		t.Fatalf("expected EnableHTTP=false from overlay")
	}
	if !cfg.RPC.EnableWS || cfg.RPC.HTTPPort != 45997 || cfg.RPC.WSPort != 35998 {
		t.Fatalf("overlay clobbered unspecified RPC defaults: %+v", cfg.RPC)
	}
	if cfg.Net.P2PBackend != "libp2p" || cfg.EffectivePeerstoreDir() != "" {
		t.Fatalf("unexpected net config: backend=%q peerstore=%q", cfg.Net.P2PBackend, cfg.EffectivePeerstoreDir())
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		if !strings.HasPrefix(cfg.WalletPath, home) || !strings.HasPrefix(cfg.GenesisFile, home) || !strings.HasPrefix(cfg.Producer.KeyFilePath, home) {
			t.Fatalf("~ expansion failed: wallet=%q genesis=%q key=%q", cfg.WalletPath, cfg.GenesisFile, cfg.Producer.KeyFilePath)
		}
	}

	// Secret redaction checks: raw secret MUST NEVER appear in String(), GoString(), %v, %#v, or Redacted().
	formatted := []string{
		cfg.String(),
		cfg.GoString(),
		fmt.Sprintf("%v", cfg),
		fmt.Sprintf("%#v", cfg),
		cfg.Producer.String(),
		cfg.Producer.GoString(),
		fmt.Sprintf("%v", cfg.Producer),
	}
	for i, s := range formatted {
		if strings.Contains(s, secret) {
			t.Fatalf("formatted[%d] leaked raw password: %s", i, s)
		}
		if !strings.Contains(s, RedactedSecret) {
			t.Fatalf("formatted[%d] missing %q redaction marker: %s", i, RedactedSecret, s)
		}
	}
	// Actual cfg.Producer.Password remains usable for keyfile decryption.
	if cfg.Producer.Password != secret {
		t.Fatalf("cfg.Producer.Password was unexpectedly mutated")
	}
}

// -----------------------------------------------------------------------------
// 2. Singleton DataPath .lock flock + Clean Restart Without GenesisFile
// -----------------------------------------------------------------------------

func TestDataDirFlockPreventsDoubleStartAndReopensCleanly(t *testing.T) {
	dir := t.TempDir()
	p1 := NewDeterministicKeyPair(0x01)
	sporkKP := NewDeterministicKeyPair(0x55)

	genCfg, err := BuildTestGenesis(321, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}

	emptyPS := ""
	cfg := DefaultConfig()
	cfg.DataPath = dir
	cfg.WalletPath = filepath.Join(dir, "wallet")
	cfg.LogLevel = "error"
	cfg.RPC.EnableHTTP = false
	cfg.RPC.EnableWS = false
	cfg.Net.PeerstoreDir = &emptyPS

	// A .lock left behind by an unclean exit is not held by anyone and MUST NOT
	// block the start (LUP-161): only a live flock/LockFileEx holder excludes.
	// The lock_other.go fallback fails closed on a leftover .lock instead.
	if staleLockReuseSupported {
		if err := os.WriteFile(filepath.Join(dir, LockFilename), []byte("stale"), 0o600); err != nil {
			t.Fatalf("pre-create stale .lock: %v", err)
		}
	}

	n1, err := New(cfg, Options{
		GenesisConfig:       genCfg,
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New n1: %v", err)
	}
	if err := n1.Start(context.Background()); err != nil {
		t.Fatalf("Start n1: %v", err)
	}
	genHash := n1.GenesisHash()

	// Starting a second node against the SAME DataPath MUST fail with ErrDataDirLocked!
	n2, err := New(cfg, Options{
		GenesisConfig:       genCfg,
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New n2: %v", err)
	}
	if err := n2.Start(context.Background()); !errors.Is(err, ErrDataDirLocked) {
		_ = n2.Stop()
		_ = n1.Stop()
		t.Fatalf("expected ErrDataDirLocked on concurrent DataPath start, got %v", err)
	}

	// Idempotent Stop releases the flock cleanly.
	if err := n1.Stop(); err != nil {
		t.Fatalf("Stop n1 (1st): %v", err)
	}
	if err := n1.Stop(); err != nil {
		t.Fatalf("Stop n1 (2nd idempotent): %v", err)
	}

	// Now a fresh node can reopen the SAME DataPath WITHOUT passing GenesisConfig!
	n3, err := New(cfg, Options{
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New n3: %v", err)
	}
	if err := n3.Start(context.Background()); err != nil {
		t.Fatalf("reopen existing DataPath failed: %v", err)
	}
	defer func() { _ = n3.Stop() }()

	if n3.GenesisHash() != genHash || n3.MomentumPool().Height() != 1 {
		t.Fatalf("reopened genesis mismatch: hash=%s want=%s h=%d", n3.GenesisHash(), genHash, n3.MomentumPool().Height())
	}
}

// -----------------------------------------------------------------------------
// 3. Minimal RFC 6455 Test WebSocket Client (pure stdlib)
// -----------------------------------------------------------------------------

type testWSClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialTestWS(t *testing.T, addr string) *testWSClient {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial WS %s: %v", addr, err)
	}
	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	req := fmt.Sprintf(
		"GET / HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n",
		addr, key,
	)
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		t.Fatalf("WS upgrade write: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		_ = conn.Close()
		t.Fatalf("WS upgrade failed: status=%q err=%v", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = conn.Close()
			t.Fatalf("WS upgrade header read: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	return &testWSClient{conn: conn, br: br}
}

func (c *testWSClient) writeText(payload []byte) error {
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	var hdr []byte
	hdr = append(hdr, 0x81) // FIN + text frame
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n < 65536:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		hdr = append(hdr, 0x80|127)
		hdr = append(hdr, b[:]...)
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := c.conn.Write(append(hdr, masked...)); err != nil {
		return err
	}
	return nil
}

func (c *testWSClient) readText(timeout time.Duration) ([]byte, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		opcode := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		plen := uint64(hdr[1] & 0x7f)
		switch plen {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			plen = binary.BigEndian.Uint64(b[:])
		}
		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
				return nil, err
			}
		}
		data := make([]byte, plen)
		if _, err := io.ReadFull(c.br, data); err != nil {
			return nil, err
		}
		if masked {
			for i := range data {
				data[i] ^= maskKey[i%4]
			}
		}
		if opcode == 0x9 { // ping -> ignore or pong
			continue
		}
		return data, nil
	}
}

func (c *testWSClient) close() {
	_ = c.conn.Close()
}

// -----------------------------------------------------------------------------
// 4. Multi-Node 3-Pillar + Observer Integration Test:
//    Production, P2P Propagation, HTTP + WS Subscriptions, & Live Spork Cutovers
// -----------------------------------------------------------------------------

func TestMultiNode_ThreePillarsAndObserver_P2P_RPC_WS_AndLiveSporkActivations(t *testing.T) {
	// Capture baseline goroutines before launching 4 full nodes.
	runtime.GC()
	baselineGoroutines := runtime.NumGoroutine()

	const (
		chainID   uint64 = 777
		genesisTs int64  = 1_700_000_000
	)

	// Fast SporkEnforcementDelay=2 so all 4 sporks activate and enforce live within a few slots.
	pCfg := common.AlphanetParams().Config()
	pCfg.ChainIdentifier = chainID
	pCfg.GenesisTimestampSec = genesisTs
	pCfg.SporkEnforcementDelay = 2

	p1Key := NewDeterministicKeyPair(0x11)
	p2Key := NewDeterministicKeyPair(0x22)
	p3Key := NewDeterministicKeyPair(0x33)
	sporkKey := NewDeterministicKeyPair(0x44)
	userKey := NewDeterministicKeyPair(0x55)
	recipientKey := NewDeterministicKeyPair(0x66)
	pCfg.SporkAddress = sporkKey.Address

	params, err := common.NewProtocolParams(pCfg)
	if err != nil {
		t.Fatalf("NewProtocolParams: %v", err)
	}

	pillarsKeys := []*wallet.KeyPair{p1Key, p2Key, p3Key}
	genCfg, err := BuildTestGenesis(chainID, genesisTs, pillarsKeys, sporkKey, []*wallet.KeyPair{userKey}, params)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}

	// Shared deterministic MockClock anchored at genesisTs + 10s (first production slot).
	clk := common.NewMockClock(time.Unix(genesisTs+10, 0).UTC())
	ctx := context.Background()

	// Start 3 Pillars + 1 Observer, all in P2PBackend="auto" (starting on Legacy DevP2P).
	pillarNodes := make([]*MockNode, 3)
	pillarByAddr := make(map[types.Address]*MockNode, 3)
	for i, kp := range pillarsKeys {
		n, err := NewMockNode(ctx, MockNodeOptions{
			Name:              fmt.Sprintf("pillar-%d", i+1),
			DataPath:          filepath.Join(t.TempDir(), fmt.Sprintf("p%d", i+1)),
			GenesisConfig:     genCfg,
			Params:            params,
			ProducerKey:       kp,
			Clock:             clk,
			P2PBackend:        switcher.ModeAuto,
			EnableRPC:         i == 0, // enable RPC on pillar-1 as well as observer
			SporkPollInterval: 30 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("start pillar-%d: %v", i+1, err)
		}
		pillarNodes[i] = n
		pillarByAddr[kp.Address] = n
	}

	observer, err := NewMockNode(ctx, MockNodeOptions{
		Name:              "observer",
		DataPath:          filepath.Join(t.TempDir(), "observer"),
		GenesisConfig:     genCfg,
		Params:            params,
		ProducerKey:       nil, // non-producing observer!
		Clock:             clk,
		P2PBackend:        switcher.ModeAuto,
		EnableRPC:         true,
		SporkPollInterval: 30 * time.Millisecond,
	})
	if err != nil {
		for _, p := range pillarNodes {
			_ = p.Stop()
		}
		t.Fatalf("start observer: %v", err)
	}

	allNodes := []*MockNode{pillarNodes[0], pillarNodes[1], pillarNodes[2], observer}
	stopped := false
	stopAll := func() {
		if stopped {
			return
		}
		stopped = true
		for _, n := range allNodes {
			if err := n.Stop(); err != nil {
				t.Errorf("Stop %s: %v", n.Config().Name, err)
			}
		}
	}
	defer stopAll()

	// Confirm all 4 nodes start on Legacy DevP2P backend before Libp2pSpork activates.
	for _, n := range allNodes {
		if got := n.P2P().ActiveBackend(); got != switcher.ModeLegacy {
			t.Fatalf("%s initial backend = %q, want %q", n.Config().Name, got, switcher.ModeLegacy)
		}
	}

	// Helper to mesh all 4 nodes via current active P2P transport (Legacy enode or libp2p multiaddr).
	connectMesh := func(wantMinPeers int) {
		t.Helper()
		for i := 0; i < len(allNodes); i++ {
			for j := i + 1; j < len(allNodes); j++ {
				target := allNodes[j].SelfDialAddr()
				if target == "" {
					t.Fatalf("%s has empty SelfDialAddr()", allNodes[j].Config().Name)
				}
				_ = allNodes[i].P2P().AddPeer(target)
			}
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			ok := true
			for _, n := range allNodes {
				if n.P2P().PeerCount() < wantMinPeers {
					ok = false
					break
				}
			}
			if ok {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		for _, n := range allNodes {
			t.Logf("peer count %s (%s): %d", n.Config().Name, n.P2P().ActiveBackend(), n.P2P().PeerCount())
		}
		t.Fatalf("timed out waiting for %d-peer mesh convergence", wantMinPeers)
	}

	// Wait for all 4 nodes to converge to targetHeight with identical frontier Hash
	// and idle Downloaders (ReadyToProduce == true) so back-to-back slot production
	// does not race with a transient sync session started on NewBlockMsg arrival.
	waitHeight := func(targetHeight uint64) types.Hash {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			allAtTarget := true
			var refHash types.Hash
			for i, n := range allNodes {
				h := n.MomentumPool().Height()
				if h < targetHeight {
					allAtTarget = false
					break
				}
				hash := n.MomentumPool().Hash()
				if i == 0 {
					refHash = hash
				} else if hash != refHash {
					allAtTarget = false
					break
				}
				if !n.ProtocolManager().ReadyToProduce() {
					allAtTarget = false
					break
				}
			}
			if allAtTarget && refHash != types.ZeroHash {
				return refHash
			}
			time.Sleep(20 * time.Millisecond)
		}
		for _, n := range allNodes {
			t.Logf("node %s: h=%d hash=%s ready=%v syncInfo=%+v",
				n.Config().Name, n.MomentumPool().Height(), n.MomentumPool().Hash(),
				n.ProtocolManager().ReadyToProduce(), n.ProtocolManager().SyncInfo())
		}
		t.Fatalf("timed out waiting for all 4 nodes to converge at height %d", targetHeight)
		return types.ZeroHash
	}

	// Produce the next on-grid 10-second slot on whichever Pillar is elected by LegacyDposV1.
	nextSlotUnix := uint64(genesisTs + 10)
	produceNext := func() *MockNode {
		t.Helper()
		clk.SetUnix(int64(nextSlotUnix))
		electedAddr, err := pillarNodes[0].ResolveSlotProducer(nextSlotUnix)
		if err != nil {
			t.Fatalf("ResolveSlotProducer(%d): %v", nextSlotUnix, err)
		}
		producer, ok := pillarByAddr[electedAddr]
		if !ok {
			t.Fatalf("elected producer %s is not one of our 3 pillars", electedAddr)
		}
		var (
			res *pillar.ProduceResult
		)
		deadline := time.Now().Add(10 * time.Second)
		for {
			if producer.ProtocolManager().ReadyToProduce() {
				res, err = producer.ProduceSlotAt(ctx, nextSlotUnix)
				if !errors.Is(err, pillar.ErrNotReadyToProduce) {
					break
				}
			}
			if !time.Now().Before(deadline) {
				if err == nil {
					err = pillar.ErrNotReadyToProduce
				}
				t.Fatalf("ProduceSlotAt(%s, ts=%d): %v (syncInfo=%+v)",
					producer.Config().Name, nextSlotUnix, err, producer.ProtocolManager().SyncInfo())
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("ProduceSlotAt(%s, ts=%d): %v", producer.Config().Name, nextSlotUnix, err)
		}
		if !res.Broadcasted {
			t.Fatalf("expected momentum h=%d to be broadcast", res.Detailed.Momentum.Height)
		}
		nextSlotUnix += 10
		waitHeight(res.Detailed.Momentum.Height)
		return producer
	}

	// Connect Legacy DevP2P mesh (3 peers per node in full K4 mesh).
	connectMesh(3)

	// Subscribe to ledger.subscribe(["momentums"]) over real RFC 6455 WebSocket on observer!
	ws := dialTestWS(t, observer.WSAddr())
	defer ws.close()

	subReq := `{"jsonrpc":"2.0","id":10,"method":"ledger.subscribe","params":["momentums"]}`
	if err := ws.writeText([]byte(subReq)); err != nil {
		t.Fatalf("WS write subscribe: %v", err)
	}
	subRespRaw, err := ws.readText(5 * time.Second)
	if err != nil {
		t.Fatalf("WS read subscribe response: %v", err)
	}
	var subResp struct {
		Result string `json:"result"`
	}
	if err := json.Unmarshal(subRespRaw, &subResp); err != nil || !strings.HasPrefix(subResp.Result, "0x") {
		t.Fatalf("unexpected WS subscribe response: %s", string(subRespRaw))
	}

	// Produce height 2 via elected Pillar -> propagates over Legacy RLPx to all 4 nodes ->
	// observer pushes momentum event over WS!
	produceNext()

	wsEventRaw, err := ws.readText(5 * time.Second)
	if err != nil {
		t.Fatalf("WS read momentum push notification: %v", err)
	}
	var wsPush struct {
		Method string `json:"method"`
		Params struct {
			Subscription string `json:"subscription"`
			Result       []struct {
				Hash   string `json:"hash"`
				Height uint64 `json:"height"`
			} `json:"result"`
		} `json:"params"`
	}
	if err := json.Unmarshal(wsEventRaw, &wsPush); err != nil {
		t.Fatalf("decode WS push %q: %v", string(wsEventRaw), err)
	}
	if wsPush.Method != "ledger.subscription" || wsPush.Params.Subscription != subResp.Result ||
		len(wsPush.Params.Result) != 1 || wsPush.Params.Result[0].Height != 2 ||
		wsPush.Params.Result[0].Hash != observer.MomentumPool().Hash().String() {
		t.Fatalf("unexpected WS momentum push: %s", string(wsEventRaw))
	}

	// Verify HTTP JSON-RPC endpoints on observer (rpc.modules, stats.networkInfo, embedded.pillar.getAll).
	modRaw, err := observer.HTTPCall("rpc.modules", []any{})
	if err != nil {
		t.Fatalf("rpc.modules: %v", err)
	}
	var modules map[string]string
	if err := json.Unmarshal(modRaw, &modules); err != nil || len(modules) != 16 {
		t.Fatalf("expected 16 RPC namespaces, got %d (%s)", len(modules), string(modRaw))
	}
	netRaw, err := observer.HTTPCall("stats.networkInfo", []any{})
	if err != nil {
		t.Fatalf("stats.networkInfo: %v", err)
	}
	var netInfo struct {
		NumPeers int `json:"numPeers"`
	}
	if err := json.Unmarshal(netRaw, &netInfo); err != nil || netInfo.NumPeers < 3 {
		t.Fatalf("observer stats.networkInfo numPeers=%d, want >= 3", netInfo.NumPeers)
	}

	// Submit a real signed user ZNN transfer via HTTP ledger.publishRawTransaction on observer!
	transferAmt := common.FromUint64(123_456_789)
	sendBlk, err := observer.BuildSignedUserSend(userKey, recipientKey.Address, types.ZnnTokenStandard, transferAmt, nil, pow.AccountBlockBasePlasma)
	if err != nil {
		t.Fatalf("BuildSignedUserSend: %v", err)
	}
	if _, err := observer.HTTPCall("ledger.publishRawTransaction", []any{sendBlk}); err != nil {
		t.Fatalf("HTTP ledger.publishRawTransaction: %v", err)
	}
	// Wait briefly for TxMsg gossip to reach the pillars, then produce height 3.
	time.Sleep(150 * time.Millisecond)
	produceNext()

	// Verify the send block confirmed on ALL 4 nodes!
	for _, n := range allNodes {
		ms, rel := n.MomentumPool().GetFrontierMomentumStore()
		confirmed, err := ms.GetAccountBlockByHash(sendBlk.Hash)
		rel()
		if err != nil || confirmed == nil || confirmed.Hash != sendBlk.Hash {
			t.Fatalf("%s missing confirmed user send %s (err=%v)", n.Config().Name, sendBlk.Hash, err)
		}
	}

	// -------------------------------------------------------------------------
	// Live Spork Activation: DynamicPlasmaSpork, EmbeddedRefundSpork,
	// EpochRewardTermsSpork, and Libp2pSpork!
	// -------------------------------------------------------------------------
	sporksToActivate := []types.SporkId{
		types.DynamicPlasmaSpork,
		types.EmbeddedRefundSpork,
		types.EpochRewardTermsSpork,
		types.Libp2pSpork,
	}
	for _, sporkID := range sporksToActivate {
		actBlk, err := observer.BuildActivateSporkSend(sporkKey, sporkID, pow.EmbeddedSimplePlasma)
		if err != nil {
			t.Fatalf("BuildActivateSporkSend(%s): %v", sporkID, err)
		}
		if _, err := observer.HTTPCall("ledger.publishRawTransaction", []any{actBlk}); err != nil {
			t.Fatalf("publish ActivateSpork(%s): %v", sporkID, err)
		}
	}
	// Allow TxMsg gossip to reach all pillars.
	time.Sleep(200 * time.Millisecond)

	// Produce momentums to activate and enforce all 4 sporks:
	//   - Height 4 confirms the 4 ActivateSpork user sends (populating SporkContract FIFO mailbox),
	//   - Height 5 auto-receives all 4 SporkContract ContractReceives (setting EnforcementHeight = 4 + 2 = 6),
	//   - Height 6 reaches EnforcementHeight = 6 so ALL 4 sporks enforce simultaneously on all 4 nodes!
	for step := 0; step < 3; step++ {
		produceNext()
	}

	// Assert ALL 4 sporks are now active and enforced on ALL 4 nodes at height 6!
	for _, n := range allNodes {
		ms, rel := n.MomentumPool().GetFrontierMomentumStore()
		frontier, fErr := ms.Frontier()
		for _, sid := range sporksToActivate {
			if !ms.IsSporkActive(sid) {
				rel()
				t.Fatalf("%s: spork %s not active at height %d", n.Config().Name, sid, frontier.Height)
			}
		}
		rel()
		if fErr != nil || frontier == nil {
			t.Fatalf("%s: Frontier err=%v", n.Config().Name, fErr)
		}
	}

	// Wait for live Libp2pSpork cutover: SwitcherServer on ALL 4 nodes MUST automatically
	// transition from "legacy" -> "libp2p"!
	cutoverDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(cutoverDeadline) {
		allLibp2p := true
		for _, n := range allNodes {
			if n.P2P().ActiveBackend() != switcher.ModeLibp2p {
				allLibp2p = false
				break
			}
		}
		if allLibp2p {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	for _, n := range allNodes {
		if got := n.P2P().ActiveBackend(); got != switcher.ModeLibp2p {
			t.Fatalf("%s failed to cut over to libp2p after Libp2pSpork: active=%q", n.Config().Name, got)
		}
	}

	// Re-mesh over Modern libp2p (/znn/eth/1 + Noise XX + Yamux) and produce 2 post-DP
	// v2 momentums (Heights 7 & 8), verifying propagation across all 4 nodes with 0 divergence!
	connectMesh(3)
	produceNext()
	produceNext()

	for _, n := range allNodes {
		frontier, fErr := n.MomentumPool().Frontier()
		if fErr != nil || frontier == nil {
			t.Fatalf("%s: Frontier err=%v", n.Config().Name, fErr)
		}
		if frontier.Version != 2 || frontier.NextFusionPrice < pow.MinResourcePrice || frontier.NextWorkPrice < pow.MinResourcePrice {
			t.Fatalf("%s: post-DP momentum must be v2 with valid prices, got ver=%d pF=%d pW=%d",
				n.Config().Name, frontier.Version, frontier.NextFusionPrice, frontier.NextWorkPrice)
		}
	}

	// Verify final state hash equality across all 4 nodes and HTTP ledger.getFrontierMomentum.
	finalH := observer.MomentumPool().Height()
	finalHash := observer.MomentumPool().Hash()
	for _, n := range allNodes {
		if n.MomentumPool().Height() != finalH || n.MomentumPool().Hash() != finalHash {
			t.Fatalf("consensus divergence on %s: (%d, %s) != (%d, %s)",
				n.Config().Name, n.MomentumPool().Height(), n.MomentumPool().Hash(), finalH, finalHash)
		}
	}
	frontRaw, err := observer.HTTPCall("ledger.getFrontierMomentum", []any{})
	if err != nil {
		t.Fatalf("HTTP ledger.getFrontierMomentum: %v", err)
	}
	var frontResp struct {
		Version uint64 `json:"version"`
		Height  uint64 `json:"height"`
		Hash    string `json:"hash"`
	}
	if err := json.Unmarshal(frontRaw, &frontResp); err != nil {
		t.Fatalf("unmarshal frontier RPC: %v", err)
	}
	if frontResp.Version != 2 || frontResp.Height != finalH || frontResp.Hash != finalHash.String() {
		t.Fatalf("RPC frontier mismatch: %+v vs (%d, %s)", frontResp, finalH, finalHash)
	}

	// Close WS client and stop all 4 nodes cleanly; verify zero leaked goroutines/snapshots.
	ws.close()
	stopAll()

	// Allow runtime / Pebble / libp2p background workers a short drain window.
	drainDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(drainDeadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baselineGoroutines+12 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	finalG := runtime.NumGoroutine()
	if finalG > baselineGoroutines+16 {
		t.Fatalf("goroutine leak after stopping 4 full nodes: baseline=%d afterStop=%d", baselineGoroutines, finalG)
	}
}

// -----------------------------------------------------------------------------
// 4. Concurrent HTTP + WS RPC Traffic vs Node.Stop() (Deadlock Regression Test)
// -----------------------------------------------------------------------------

func TestNodeStopDoesNotDeadlockWithConcurrentHTTPRPCAndWS(t *testing.T) {
	ctx := context.Background()
	p1 := NewDeterministicKeyPair(0x51)
	sporkKP := NewDeterministicKeyPair(0x52)
	genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}
	pCfg := common.AlphanetParams().Config()
	pCfg.ChainIdentifier = 777
	pCfg.GenesisTimestampSec = 1_700_000_000
	pCfg.SporkAddress = sporkKP.Address
	pCfg.SporkEnforcementDelay = 2
	params, err := common.NewProtocolParams(pCfg)
	if err != nil {
		t.Fatalf("NewProtocolParams: %v", err)
	}

	m, err := NewMockNode(ctx, MockNodeOptions{
		Name:          "rpc-stop-node",
		DataPath:      t.TempDir(),
		GenesisConfig: genCfg,
		Params:        params,
		ProducerKey:   p1,
		EnableRPC:     true,
		P2PBackend:    switcher.ModeAuto,
	})
	if err != nil {
		t.Fatalf("NewMockNode: %v", err)
	}

	httpURL := "http://" + m.HTTPAddr()
	wsAddr := m.WSAddr()

	stopTraffic := make(chan struct{})
	var httpOK atomic.Int64
	var wsOK atomic.Int64
	var wg sync.WaitGroup

	// Hammer HTTP stats.networkInfo and stats.syncInfo concurrently.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			method := "stats.networkInfo"
			if worker%2 == 1 {
				method = "stats.syncInfo"
			}
			for {
				select {
				case <-stopTraffic:
					return
				default:
					if _, err := callHTTPURL(httpURL, method, []any{}); err == nil {
						httpOK.Add(1)
					}
				}
			}
		}(i)
	}

	// Hammer live RFC 6455 WebSocket connections with stats.networkInfo & stats.syncInfo.
	for i := 0; i < 2; i++ {
		ws := dialTestWS(t, wsAddr)
		wg.Add(1)
		go func(worker int, conn *testWSClient) {
			defer wg.Done()
			defer conn.close()
			req := []byte(`{"jsonrpc":"2.0","id":1,"method":"stats.networkInfo","params":[]}`)
			if worker%2 == 1 {
				req = []byte(`{"jsonrpc":"2.0","id":2,"method":"stats.syncInfo","params":[]}`)
			}
			for {
				select {
				case <-stopTraffic:
					return
				default:
					if err := conn.writeText(req); err != nil {
						return
					}
					if _, err := conn.readText(1 * time.Second); err != nil {
						return
					}
					wsOK.Add(1)
				}
			}
		}(i, ws)
	}

	// Concurrently read Node accessors while Stop() runs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopTraffic:
				return
			default:
				_ = m.MomentumPool()
				_ = m.P2P()
				_ = m.RPC()
				_ = m.HTTPAddr()
				_ = m.WSAddr()
				_ = m.SelfDialAddr()
			}
		}
	}()

	// Ensure active HTTP + WS traffic is genuinely in flight before invoking Stop().
	warmupDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(warmupDeadline) {
		if httpOK.Load() >= 10 && wsOK.Load() >= 10 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if httpOK.Load() == 0 || wsOK.Load() == 0 {
		close(stopTraffic)
		wg.Wait()
		_ = m.Stop()
		t.Fatalf("expected active HTTP/WS RPC traffic before Stop: httpOK=%d wsOK=%d", httpOK.Load(), wsOK.Load())
	}

	// Stop() MUST NOT deadlock with in-flight WS handlers or stall 5s on HTTP shutdown.
	startStop := time.Now()
	stopDone := make(chan error, 1)
	go func() {
		stopDone <- m.Stop()
	}()

	select {
	case err := <-stopDone:
		if err != nil {
			close(stopTraffic)
			wg.Wait()
			t.Fatalf("Node.Stop() returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(stopTraffic)
		t.Fatalf("Node.Stop() deadlocked/timed out under concurrent HTTP+WS RPC load")
	}
	elapsed := time.Since(startStop)

	close(stopTraffic)
	wg.Wait()

	if elapsed >= 2*time.Second {
		t.Fatalf("Node.Stop() stalled for %v under concurrent HTTP+WS load (want < 2s)", elapsed)
	}

	// Verify live subsystem accessors return nil after Stop().
	if m.RPC() != nil || m.P2P() != nil || m.ProtocolManager() != nil ||
		m.MomentumPool() != nil || m.AccountPool() != nil || m.Consensus() != nil ||
		m.Supervisor() != nil || m.MomentumVM() != nil || m.NomStore() != nil ||
		m.ChainCache() != nil || m.PillarWorker() != nil {
		t.Fatalf("expected all live subsystem accessors to be nil after Stop()")
	}
}

func callHTTPURL(url, method string, params any) (json.RawMessage, error) {
	reqBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 1 * time.Second}
	resp, err := client.Post(url, "application/json", strings.NewReader(string(reqBody)))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	if env.Error != nil {
		return nil, fmt.Errorf("rpc error %d: %s", env.Error.Code, env.Error.Message)
	}
	return env.Result, nil
}

// -----------------------------------------------------------------------------
// 5. Genesis Reopen Mismatch, Explicit GenesisFile, 0700 DataPath, PeerIP & Fail-Stop
// -----------------------------------------------------------------------------

func TestReopenGenesisMismatchAndExplicitGenesisFile(t *testing.T) {
	baseDir := t.TempDir()
	dataDir := filepath.Join(baseDir, "znn-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	p1 := NewDeterministicKeyPair(0x31)
	sporkKP := NewDeterministicKeyPair(0x32)
	genCfg, err := BuildTestGenesis(321, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}
	rawGen, err := MarshalGenesisJSON(genCfg)
	if err != nil {
		t.Fatalf("MarshalGenesisJSON: %v", err)
	}
	genPath := filepath.Join(dataDir, "genesis.json")
	if err := os.WriteFile(genPath, rawGen, 0o600); err != nil {
		t.Fatalf("WriteFile genesis.json: %v", err)
	}

	cfg := DefaultConfig()
	cfg.DataPath = dataDir
	cfg.WalletPath = filepath.Join(dataDir, "wallet")
	cfg.GenesisFile = genPath
	cfg.LogLevel = "error"
	cfg.RPC.EnableHTTP = false
	cfg.RPC.EnableWS = false
	// Leave cfg.Net.PeerstoreDir == nil (default) to verify separate libp2p-peerstore DB creation.

	if cfg.RPC.HTTPCors != nil || cfg.RPC.WSOrigins != nil {
		t.Fatalf("DefaultConfig HTTPCors/WSOrigins = (%v, %v), want (nil, nil)", cfg.RPC.HTTPCors, cfg.RPC.WSOrigins)
	}

	n1, err := New(cfg, Options{
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New n1: %v", err)
	}
	if err := n1.Start(context.Background()); err != nil {
		t.Fatalf("Start n1 (explicit GenesisFile): %v", err)
	}
	if runtime.GOOS != "windows" {
		if fi, statErr := os.Stat(dataDir); statErr != nil || fi.Mode().Perm() != 0o700 {
			_ = n1.Stop()
			t.Fatalf("DataPath mode = %v (err=%v), want 0700", fi.Mode().Perm(), statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(dataDir, "network", "libp2p-peerstore")); statErr != nil {
		_ = n1.Stop()
		t.Fatalf("expected <DataPath>/network/libp2p-peerstore directory to exist: %v", statErr)
	}
	if err := n1.Stop(); err != nil {
		t.Fatalf("Stop n1: %v", err)
	}

	// Reopening with a mismatched GenesisConfig MUST fail closed with ErrGenesisMismatch!
	wrongGen, err := BuildTestGenesis(999, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis wrongGen: %v", err)
	}
	emptyPS := ""
	cfg.GenesisFile = ""
	cfg.Net.PeerstoreDir = &emptyPS
	nBad, err := New(cfg, Options{
		GenesisConfig:       wrongGen,
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New nBad: %v", err)
	}
	if startErr := nBad.Start(context.Background()); !errors.Is(startErr, ErrGenesisMismatch) {
		_ = nBad.Stop()
		t.Fatalf("expected ErrGenesisMismatch on mismatched reopen, got %v", startErr)
	}

	// Reopening with the matching GenesisConfig succeeds cleanly.
	nGood, err := New(cfg, Options{
		GenesisConfig:       genCfg,
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New nGood: %v", err)
	}
	if err := nGood.Start(context.Background()); err != nil {
		t.Fatalf("Start nGood with matching GenesisConfig: %v", err)
	}
	_ = nGood.Stop()
}

func TestExtractPeerIPAndFatalErrorPropagation(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"203.0.113.5:35995", "203.0.113.5"},
		{"[::1]:35995", "::1"},
		{"/ip4/203.0.113.5/tcp/35995/p2p/12D3KooWExample", "203.0.113.5"},
		{"/ip6/::1/tcp/35995", "::1"},
		{"/dns4/pillar.example.org/tcp/35995/p2p/12D3KooWExample", "pillar.example.org"},
	}
	for _, tc := range cases {
		if got := extractPeerIP(tc.in); got != tc.want {
			t.Fatalf("extractPeerIP(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if !IsFatalStateError(fmt.Errorf("wrap: %w", chain.ErrCanonicalStateUncertain)) {
		t.Fatalf("expected ErrCanonicalStateUncertain to be fatal")
	}
	if !IsFatalStateError(fmt.Errorf("wrap: %w", chain.ErrUnknownActiveSpork)) {
		t.Fatalf("expected ErrUnknownActiveSpork to be fatal")
	}

	n, err := New(DefaultConfig(), Options{DisableP2P: true, LogWriter: io.Discard})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	select {
	case <-n.FatalDone():
		t.Fatalf("FatalDone closed prematurely")
	default:
	}
	n.recordFatalError(chain.ErrUnknownActiveSpork)
	select {
	case <-n.FatalDone():
	default:
		t.Fatalf("expected FatalDone closed after recordFatalError")
	}
	if !errors.Is(n.FatalError(), chain.ErrUnknownActiveSpork) {
		t.Fatalf("FatalError = %v, want ErrUnknownActiveSpork", n.FatalError())
	}
}

// -----------------------------------------------------------------------------
// 6. P7-14, P7-16, P7-17 Regression Tests
// -----------------------------------------------------------------------------

func TestFreshNodeDefaultsToEmbeddedAlphanetGenesis(t *testing.T) {
	dataDir := t.TempDir()

	// Place a decoy custom genesis.json inside DataPath while leaving BOTH
	// Options.GenesisConfig == nil and Config.GenesisFile == "".
	// Node MUST ignore <DataPath>/genesis.json and boot embedded Alphanet genesis (P7-14).
	p1 := NewDeterministicKeyPair(0x71)
	sporkKP := NewDeterministicKeyPair(0x72)
	decoyCfg, err := BuildTestGenesis(321, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis decoy: %v", err)
	}
	decoyRaw, err := MarshalGenesisJSON(decoyCfg)
	if err != nil {
		t.Fatalf("MarshalGenesisJSON decoy: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "genesis.json"), decoyRaw, 0o600); err != nil {
		t.Fatalf("WriteFile decoy genesis.json: %v", err)
	}

	emptyPS := ""
	cfg := DefaultConfig()
	cfg.DataPath = dataDir
	cfg.WalletPath = filepath.Join(dataDir, "wallet")
	cfg.GenesisFile = ""
	cfg.LogLevel = "error"
	cfg.RPC.EnableHTTP = false
	cfg.RPC.EnableWS = false
	cfg.Net.PeerstoreDir = &emptyPS

	n1, err := New(cfg, Options{
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New n1: %v", err)
	}
	if err := n1.Start(context.Background()); err != nil {
		t.Fatalf("Start fresh node with embedded Alphanet fallback: %v", err)
	}
	wantAlphanetHash := types.Hash(common.AlphanetParams().Config().AlphanetGenesisHash)
	if n1.GenesisHash() != wantAlphanetHash {
		_ = n1.Stop()
		t.Fatalf("GenesisHash = %s, want canonical Alphanet %s (did it auto-load decoy genesis.json?)",
			n1.GenesisHash(), wantAlphanetHash)
	}
	if n1.Params().ChainIdentifier() != 1 || n1.MomentumPool().Height() != 1 {
		_ = n1.Stop()
		t.Fatalf("unexpected Alphanet boot state: chainID=%d height=%d",
			n1.Params().ChainIdentifier(), n1.MomentumPool().Height())
	}
	if err := n1.Stop(); err != nil {
		t.Fatalf("Stop n1: %v", err)
	}

	// Reopening persisted Alphanet DataPath without GenesisConfig/GenesisFile also succeeds cleanly.
	n2, err := New(cfg, Options{
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New n2: %v", err)
	}
	if err := n2.Start(context.Background()); err != nil {
		t.Fatalf("Start reopen Alphanet: %v", err)
	}
	defer func() { _ = n2.Stop() }()
	if n2.GenesisHash() != wantAlphanetHash {
		t.Fatalf("reopened GenesisHash = %s, want %s", n2.GenesisHash(), wantAlphanetHash)
	}
}

func TestPebbleAndCacheSizing(t *testing.T) {
	// 1. Verify exact P7-16 defaults: 160 MiB SharedCache, 32 MiB HotCache,
	//    nom (32 MiB / 3 / 1024) and aux (4 MiB / 2 / 128; total FDs 1536 < 2048).
	def := resolvePebbleSizing(DefaultConfig(), Options{}, nil, nil)
	if def.sharedCacheBytes != 160<<20 {
		t.Fatalf("default SharedCacheBytes = %d, want %d (160 MiB)", def.sharedCacheBytes, int64(160<<20))
	}
	if def.hotCacheBytes != 32<<20 {
		t.Fatalf("default HotCacheBytes = %d, want %d (32 MiB)", def.hotCacheBytes, int64(32<<20))
	}
	if def.nomCfg.MemTableSize != 32<<20 || def.nomCfg.MemTableStopWritesThreshold != 3 || def.nomCfg.MaxOpenFiles != 1024 {
		t.Fatalf("unexpected nom DB sizing: memtable=%d stopWrites=%d maxOpenFiles=%d",
			def.nomCfg.MemTableSize, def.nomCfg.MemTableStopWritesThreshold, def.nomCfg.MaxOpenFiles)
	}
	if def.auxCfg.MemTableSize != 4<<20 || def.auxCfg.MemTableStopWritesThreshold != 2 || def.auxCfg.MaxOpenFiles != 128 {
		t.Fatalf("unexpected aux DB sizing: memtable=%d stopWrites=%d maxOpenFiles=%d",
			def.auxCfg.MemTableSize, def.auxCfg.MemTableStopWritesThreshold, def.auxCfg.MaxOpenFiles)
	}
	if totalFDs := def.nomCfg.MaxOpenFiles + 4*def.auxCfg.MaxOpenFiles; totalFDs != 1536 || totalFDs >= pebble.DefaultMaxOpenFiles {
		t.Fatalf("total MaxOpenFiles = %d, want 1536 (< %d)", totalFDs, pebble.DefaultMaxOpenFiles)
	}

	// 2. Verify config.json SharedCacheBytes / HotCacheBytes overlay and HotCache capping.
	cfg := DefaultConfig()
	if err := OverlayConfigJSON(cfg, []byte(`{"sharedcachebytes": 16777216, "hotcachebytes": 67108864}`)); err != nil {
		t.Fatalf("OverlayConfigJSON cache sizing: %v", err)
	}
	if cfg.SharedCacheBytes != 16<<20 || cfg.HotCacheBytes != 64<<20 {
		t.Fatalf("overlay cache bytes = (%d, %d), want (%d, %d)", cfg.SharedCacheBytes, cfg.HotCacheBytes, 16<<20, 64<<20)
	}
	fromCfg := resolvePebbleSizing(cfg, Options{}, nil, nil)
	if fromCfg.sharedCacheBytes != 16<<20 || fromCfg.hotCacheBytes != 16<<20 {
		t.Fatalf("HotCache must clamp to SharedCacheBytes: got (%d, %d), want (16MiB, 16MiB)",
			fromCfg.sharedCacheBytes, fromCfg.hotCacheBytes)
	}

	// Negative cache sizes MUST be rejected by Validate().
	badCfg := DefaultConfig()
	if err := OverlayConfigJSON(badCfg, []byte(`{"SharedCacheBytes": -1}`)); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for negative SharedCacheBytes, got %v", err)
	}

	// 3. Verify Options.SharedCacheBytes and Options.PebbleMemTableBytes overrides:
	//    larger PebbleMemTableBytes applies ONLY to nom (aux stays 4 MiB);
	//    smaller PebbleMemTableBytes clamps aux as well.
	bigOverride := resolvePebbleSizing(DefaultConfig(), Options{
		SharedCacheBytes:    80 << 20,
		HotCacheBytes:       24 << 20,
		PebbleMemTableBytes: 64 << 20,
	}, nil, nil)
	if bigOverride.sharedCacheBytes != 80<<20 || bigOverride.hotCacheBytes != 24<<20 {
		t.Fatalf("bigOverride caches = (%d, %d), want (80MiB, 24MiB)", bigOverride.sharedCacheBytes, bigOverride.hotCacheBytes)
	}
	if bigOverride.nomCfg.MemTableSize != 64<<20 || bigOverride.auxCfg.MemTableSize != 4<<20 {
		t.Fatalf("bigOverride memtables = (nom=%d, aux=%d), want (64MiB, 4MiB)",
			bigOverride.nomCfg.MemTableSize, bigOverride.auxCfg.MemTableSize)
	}

	smallOverride := resolvePebbleSizing(DefaultConfig(), Options{
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
	}, nil, nil)
	if smallOverride.sharedCacheBytes != 4<<20 || smallOverride.hotCacheBytes != 4<<20 {
		t.Fatalf("smallOverride caches = (%d, %d), want (4MiB, 4MiB)", smallOverride.sharedCacheBytes, smallOverride.hotCacheBytes)
	}
	if smallOverride.nomCfg.MemTableSize != 2<<20 || smallOverride.auxCfg.MemTableSize != 2<<20 {
		t.Fatalf("smallOverride memtables = (nom=%d, aux=%d), want (2MiB, 2MiB)",
			smallOverride.nomCfg.MemTableSize, smallOverride.auxCfg.MemTableSize)
	}
}

func TestStartupFailsClosedOnUnimplementedGenesisSpork(t *testing.T) {
	p1 := NewDeterministicKeyPair(0x81)
	sporkKP := NewDeterministicKeyPair(0x82)
	unknownID := types.Hash{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04}

	makeGen := func(sporkID types.Hash, activated bool, enfHeight uint64) *genesis.GenesisConfig {
		t.Helper()
		genCfg, err := BuildTestGenesis(321, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis: %v", err)
		}
		replaced := false
		for _, sp := range genCfg.SporkConfig.Sporks {
			if sp.Id == sporkID {
				sp.Activated = activated
				sp.EnforcementHeight = enfHeight
				replaced = true
				break
			}
		}
		if !replaced {
			genCfg.SporkConfig.Sporks = append(genCfg.SporkConfig.Sporks, &genesis.SporkGenesisInfo{
				Id:                sporkID,
				Name:              "unknown-spork",
				Description:       "unimplemented genesis spork",
				Activated:         activated,
				EnforcementHeight: enfHeight,
			})
		}
		return genCfg
	}

	baseNodeCfg := func(dir string) *Config {
		emptyPS := ""
		cfg := DefaultConfig()
		cfg.DataPath = dir
		cfg.WalletPath = filepath.Join(dir, "wallet")
		cfg.LogLevel = "error"
		cfg.RPC.EnableHTTP = false
		cfg.RPC.EnableWS = false
		cfg.Net.PeerstoreDir = &emptyPS
		return cfg
	}

	// 1 & 2. Fresh genesis init with unimplemented spork pre-activated at height 0 or 1 MUST fail closed
	// with error containing "detected unimplemented spork(s)" and IsFatalStateError == false (znnd exit 1).
	for _, enfHeight := range []uint64{0, 1} {
		t.Run(fmt.Sprintf("fresh_genesis_eh_%d", enfHeight), func(t *testing.T) {
			dir := t.TempDir()
			genCfg := makeGen(unknownID, true, enfHeight)
			n, err := New(baseNodeCfg(dir), Options{
				GenesisConfig:       genCfg,
				SharedCacheBytes:    4 << 20,
				PebbleMemTableBytes: 2 << 20,
				DisableP2P:          true,
				DisableDiscovery:    true,
				DisableAutoSlotLoop: true,
				LogWriter:           io.Discard,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			err = n.Start(context.Background())
			if err == nil {
				_ = n.Stop()
				t.Fatalf("expected startup failure for unimplemented genesis spork at EH=%d", enfHeight)
			}
			if !strings.Contains(err.Error(), "detected unimplemented spork(s)") {
				t.Fatalf("error %q missing 'detected unimplemented spork(s)'", err.Error())
			}
			if IsFatalStateError(err) {
				t.Fatalf("genesis startup error must exit 1 (not IsFatalStateError exit 2): %v", err)
			}
		})
	}

	// 3. Existing-DB reopen at height == 1 (without GenesisConfig or GenesisFile) MUST ALSO fail closed!
	for _, enfHeight := range []uint64{0, 1} {
		t.Run(fmt.Sprintf("reopen_existing_db_height_1_eh_%d", enfHeight), func(t *testing.T) {
			dir := t.TempDir()
			genCfg := makeGen(unknownID, true, enfHeight)
			genRes, err := genesis.BuildGenesis(genCfg)
			if err != nil {
				t.Fatalf("BuildGenesis: %v", err)
			}

			// Seed height-1 genesis directly into <dir>/nom as if created externally.
			sc := pebble.NewSharedCache(4 << 20)
			pCfg := pebble.DefaultConfig(sc)
			pCfg.MemTableSize = 2 << 20
			nomDB, err := pebble.Open(filepath.Join(dir, "nom"), pCfg)
			if err != nil {
				sc.Unref()
				t.Fatalf("pebble.Open nom: %v", err)
			}
			vOpts := storage.DefaultVersionedOptions()
			vOpts.FullDelete = true
			vOpts.StoreForwardPatches = true
			vs, err := storage.NewVersionedStore(nomDB.AsKVEngine(), vOpts)
			if err != nil {
				_ = nomDB.Close()
				sc.Unref()
				t.Fatalf("NewVersionedStore: %v", err)
			}
			if err := vs.Add(1, genRes.GenesisHash, genRes.MomentumPatch); err != nil {
				_ = vs.Close()
				_ = nomDB.Close()
				sc.Unref()
				t.Fatalf("vs.Add(1): %v", err)
			}
			if err := genesis.BindGenesisSporkAddress(vs, genesis.EffectiveSporkAddress(genCfg)); err != nil {
				_ = vs.Close()
				_ = nomDB.Close()
				sc.Unref()
				t.Fatalf("BindGenesisSporkAddress: %v", err)
			}
			_ = vs.Close()
			_ = nomDB.Close()
			sc.Unref()

			// Reopen with NO GenesisConfig and NO GenesisFile.
			n, err := New(baseNodeCfg(dir), Options{
				SharedCacheBytes:    4 << 20,
				PebbleMemTableBytes: 2 << 20,
				DisableP2P:          true,
				DisableDiscovery:    true,
				DisableAutoSlotLoop: true,
				LogWriter:           io.Discard,
			})
			if err != nil {
				t.Fatalf("New reopen: %v", err)
			}
			err = n.Start(context.Background())
			if err == nil {
				_ = n.Stop()
				t.Fatalf("expected reopen failure at height 1 for unimplemented genesis spork at EH=%d", enfHeight)
			}
			if !strings.Contains(err.Error(), "detected unimplemented spork(s)") {
				t.Fatalf("reopen error %q missing 'detected unimplemented spork(s)'", err.Error())
			}
			if IsFatalStateError(err) {
				t.Fatalf("reopen genesis startup error must exit 1 (not IsFatalStateError exit 2): %v", err)
			}
		})
	}

	// 4. Control cases: inactive unimplemented spork AND implemented pre-activated spork MUST boot cleanly!
	for _, tc := range []struct {
		name      string
		id        types.Hash
		activated bool
		enfHeight uint64
	}{
		{"inactive_unimplemented_allowed", unknownID, false, 0},
		{"implemented_preactivated_eh0_allowed", types.DynamicPlasmaSpork, true, 0},
		{"implemented_preactivated_eh1_allowed", types.AcceleratorSpork, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			n, err := New(baseNodeCfg(dir), Options{
				GenesisConfig:       makeGen(tc.id, tc.activated, tc.enfHeight),
				SharedCacheBytes:    4 << 20,
				PebbleMemTableBytes: 2 << 20,
				DisableP2P:          true,
				DisableDiscovery:    true,
				DisableAutoSlotLoop: true,
				LogWriter:           io.Discard,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := n.Start(context.Background()); err != nil {
				t.Fatalf("Start control %s failed: %v", tc.name, err)
			}
			_ = n.Stop()
		})
	}
}

func TestConfigPreservesExplicitEmptyHTTPVirtualHosts(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, DefaultConfigFilename)
	raw := `{"RPC":{"HTTPVirtualHosts":[],"HTTPCors":[],"WSOrigins":[]}}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(cfgPath, dir)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.RPC.HTTPVirtualHosts == nil || len(cfg.RPC.HTTPVirtualHosts) != 0 {
		t.Fatalf("LoadConfig HTTPVirtualHosts = %#v, want non-nil empty []string{}", cfg.RPC.HTTPVirtualHosts)
	}
	cloned := cfg.Clone()
	if cloned.RPC.HTTPVirtualHosts == nil || len(cloned.RPC.HTTPVirtualHosts) != 0 {
		t.Fatalf("Clone HTTPVirtualHosts = %#v, want non-nil empty []string{}", cloned.RPC.HTTPVirtualHosts)
	}
	srvCfg := cloned.RPC.ToServerConfig()
	if srvCfg.HTTPVirtualHosts == nil || len(srvCfg.HTTPVirtualHosts) != 0 {
		t.Fatalf("ToServerConfig HTTPVirtualHosts = %#v, want non-nil empty []string{}", srvCfg.HTTPVirtualHosts)
	}
}

// TestConfigMaxConcurrentWSRequestsPlumbing verifies the LUP-205 config
// plumbing: RPC.MaxConcurrentWSRequests defaults to 256, a positive
// config.json value (any key casing) reaches rpc.Config, and a missing or
// non-positive value falls back to the default.
func TestConfigMaxConcurrentWSRequestsPlumbing(t *testing.T) {
	if rpc.DefaultMaxConcurrentWSRequests != 256 {
		t.Fatalf("rpc.DefaultMaxConcurrentWSRequests = %d, want 256", rpc.DefaultMaxConcurrentWSRequests)
	}
	def := DefaultConfig()
	if def.RPC.MaxConcurrentWSRequests != rpc.DefaultMaxConcurrentWSRequests {
		t.Fatalf("DefaultConfig().RPC.MaxConcurrentWSRequests = %d, want %d",
			def.RPC.MaxConcurrentWSRequests, rpc.DefaultMaxConcurrentWSRequests)
	}
	if got := def.RPC.ToServerConfig().MaxConcurrentWSRequests; got != rpc.DefaultMaxConcurrentWSRequests {
		t.Fatalf("DefaultConfig().RPC.ToServerConfig().MaxConcurrentWSRequests = %d, want %d",
			got, rpc.DefaultMaxConcurrentWSRequests)
	}

	for _, tc := range []struct {
		raw  string
		want int
	}{
		{`{"RPC":{"MaxConcurrentWSRequests":128}}`, 128},
		{`{"rpc":{"maxconcurrentwsrequests":512}}`, 512},
		{`{"RPC":{"MaxConcurrentWSRequests":0}}`, rpc.DefaultMaxConcurrentWSRequests},
		{`{"RPC":{"MaxConcurrentWSRequests":-5}}`, rpc.DefaultMaxConcurrentWSRequests},
		{`{"RPC":{"EnableWS":true}}`, rpc.DefaultMaxConcurrentWSRequests},
	} {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, DefaultConfigFilename)
		if err := os.WriteFile(cfgPath, []byte(tc.raw), 0o600); err != nil {
			t.Fatalf("write config %s: %v", tc.raw, err)
		}
		cfg, err := LoadConfig(cfgPath, dir)
		if err != nil {
			t.Fatalf("LoadConfig(%s): %v", tc.raw, err)
		}
		if got := cfg.Clone().RPC.ToServerConfig().MaxConcurrentWSRequests; got != tc.want {
			t.Fatalf("config %s -> rpc.Config.MaxConcurrentWSRequests = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

// lockedLogBuffer is a concurrency-safe io.Writer for a node's LogWriter.
type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestNodeRPCLogsRecoveredHandlerPanics verifies the node hands its logger to
// the RPC server: a panicking RPC handler is answered with -32000 "method
// handler crashed" and reported in the node log with its method and stack.
func TestNodeRPCLogsRecoveredHandlerPanics(t *testing.T) {
	dir := t.TempDir()
	genCfg, err := BuildTestGenesis(321, 1_700_000_000,
		[]*wallet.KeyPair{NewDeterministicKeyPair(0x01)}, NewDeterministicKeyPair(0x55), nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}
	emptyPS := ""
	cfg := DefaultConfig()
	cfg.DataPath = dir
	cfg.WalletPath = filepath.Join(dir, "wallet")
	cfg.LogLevel = "error"
	cfg.RPC.EnableHTTP = false
	cfg.RPC.EnableWS = false
	cfg.Net.PeerstoreDir = &emptyPS

	var logs lockedLogBuffer
	n, err := New(cfg, Options{
		GenesisConfig:       genCfg,
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
		LogWriter:           &logs,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := n.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = n.Stop() }()

	disp := n.RPC().Dispatcher()
	disp.RegisterMethod("test.panic", func(context.Context, json.RawMessage) (any, error) {
		panic("handler panic")
	})
	raw, hasResp := disp.HandlePayload(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"test.panic"}`))
	if want := `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"method handler crashed"}}`; !hasResp || string(raw) != want {
		t.Fatalf("panic reply = (%s, %v), want %s", raw, hasResp, want)
	}
	// Error records are flushed before the logging call returns.
	out := logs.String()
	for _, want := range []string{`level=error`, `msg="RPC method crashed"`, `method=test.panic`, `panic="handler panic"`, `stack="goroutine `, `TestNodeRPCLogsRecoveredHandlerPanics`} {
		if !strings.Contains(out, want) {
			t.Fatalf("node log misses %q after a handler panic:\n%s", want, out)
		}
	}
}

func TestConfigValidateAcceptsTraceLogLevel(t *testing.T) {
	for _, rawLevel := range []string{"trace", "TRACE", "Trace", " trace "} {
		cfg := DefaultConfig()
		cfg.LogLevel = rawLevel
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Config.Validate() rejected LogLevel %q: %v", rawLevel, err)
		}
		lvl, err := parseNodeLogLevel(rawLevel)
		if err != nil {
			t.Fatalf("parseNodeLogLevel(%q): %v", rawLevel, err)
		}
		if lvl != common.LevelDebug {
			t.Fatalf("parseNodeLogLevel(%q) = %v, want %v", rawLevel, lvl, common.LevelDebug)
		}
	}

	// Verify OverlayConfigJSON and full Node Start/Stop succeed with LogLevel: "trace".
	dir := t.TempDir()
	cfg := DefaultConfig()
	raw := fmt.Sprintf(`{
		"DataPath": %q,
		"LogLevel": "trace",
		"RPC": {"EnableHTTP": false, "EnableWS": false},
		"Net": {"PeerstoreDir": ""}
	}`, dir)
	if err := OverlayConfigJSON(cfg, []byte(raw)); err != nil {
		t.Fatalf("OverlayConfigJSON(trace): %v", err)
	}
	if cfg.LogLevel != "trace" {
		t.Fatalf("LogLevel = %q, want trace", cfg.LogLevel)
	}

	p1 := NewDeterministicKeyPair(0x61)
	sporkKP := NewDeterministicKeyPair(0x62)
	genCfg, err := BuildTestGenesis(701, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}
	n, err := New(cfg, Options{
		GenesisConfig:       genCfg,
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New(trace): %v", err)
	}
	if err := n.Start(context.Background()); err != nil {
		t.Fatalf("Start(trace): %v", err)
	}
	if err := n.Stop(); err != nil {
		t.Fatalf("Stop(trace): %v", err)
	}

	// P7-39: Unknown LogLevel names gracefully default to LevelInfo instead of failing startup.
	for _, unknown := range []string{"verbose", "nonsense"} {
		lvl, err := parseNodeLogLevel(unknown)
		if err != nil {
			t.Fatalf("parseNodeLogLevel(%q): %v", unknown, err)
		}
		if lvl != common.LevelInfo {
			t.Fatalf("parseNodeLogLevel(%q) = %v, want %v", unknown, lvl, common.LevelInfo)
		}
		cfgUnknown := DefaultConfig()
		cfgUnknown.LogLevel = unknown
		if err := cfgUnknown.Validate(); err != nil {
			t.Fatalf("Validate(%q) = %v, want nil (graceful info default)", unknown, err)
		}
	}
}

func TestNodeStopDrainsActiveHTTPRequestsBeforeClosingStorage(t *testing.T) {
	dir := t.TempDir()
	p1 := NewDeterministicKeyPair(0x71)
	sporkKP := NewDeterministicKeyPair(0x72)
	genCfg, err := BuildTestGenesis(702, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}

	emptyPS := ""
	cfg := DefaultConfig()
	cfg.DataPath = dir
	cfg.WalletPath = filepath.Join(dir, "wallet")
	cfg.LogLevel = "error"
	cfg.RPC.EnableHTTP = true
	cfg.RPC.HTTPHost = "127.0.0.1"
	cfg.RPC.HTTPPort = 0
	cfg.RPC.EnableWS = false
	cfg.Net.PeerstoreDir = &emptyPS

	n, err := New(cfg, Options{
		GenesisConfig:       genCfg,
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	if err := n.Start(runCtx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	httpURL := "http://" + n.HTTPAddr()

	// Hammer HTTP JSON-RPC concurrently across workers while triggering Stop().
	// Stop() MUST stop RPC and drain all active handlers strictly BEFORE closing
	// nomStore / Pebble DBs (zero panics, zero leaked snapshots; P7-24).
	stopHammer := make(chan struct{})
	var succeeded atomic.Int64
	var wg sync.WaitGroup
	payloads := []string{
		`{"jsonrpc":"2.0","id":1,"method":"ledger.getFrontierMomentum","params":[]}`,
		`{"jsonrpc":"2.0","id":2,"method":"ledger.getDetailedMomentumsByHeight","params":[1,1]}`,
		`{"jsonrpc":"2.0","id":3,"method":"stats.syncInfo","params":[]}`,
		`{"jsonrpc":"2.0","id":4,"method":"stats.networkInfo","params":[]}`,
	}
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cli := &http.Client{Timeout: 2 * time.Second}
			for i := 0; ; i++ {
				select {
				case <-stopHammer:
					return
				default:
				}
				body := payloads[(idx+i)%len(payloads)]
				resp, reqErr := cli.Post(httpURL, "application/json", strings.NewReader(body))
				if reqErr != nil {
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					succeeded.Add(1)
				}
			}
		}(w)
	}

	deadline := time.Now().Add(2 * time.Second)
	for succeeded.Load() < 10 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if succeeded.Load() == 0 {
		close(stopHammer)
		wg.Wait()
		_ = n.Stop()
		t.Fatalf("expected at least one successful HTTP RPC call before shutdown")
	}

	cancelRun()
	stopErr := n.Stop()
	close(stopHammer)
	wg.Wait()
	if stopErr != nil {
		t.Fatalf("Node.Stop() under active HTTP RPC load returned error: %v", stopErr)
	}
	if n.RPC() != nil || n.NomStore() != nil || n.MomentumPool() != nil {
		t.Fatalf("expected all subsystems cleared after Stop()")
	}
}

type commitTrackingEngine struct {
	storage.KVEngine
	mu              sync.Mutex
	commits         [][]string
	failAfterSpork  bool
	sporkCommitted  bool
	getErrOnMetaKey error
}

func (e *commitTrackingEngine) Get(key []byte) ([]byte, io.Closer, error) {
	e.mu.Lock()
	errInject := e.getErrOnMetaKey
	e.mu.Unlock()
	if errInject != nil && bytes.Contains(key, []byte(genesis.GenesisSporkAddressMetaKey)) {
		return nil, io.NopCloser(bytes.NewReader(nil)), errInject
	}
	return e.KVEngine.Get(key)
}

func (e *commitTrackingEngine) NewBatch() storage.KVBatch {
	return &commitTrackingBatch{
		KVBatch: e.KVEngine.NewBatch(),
		eng:     e,
	}
}

type commitTrackingBatch struct {
	storage.KVBatch
	eng  *commitTrackingEngine
	keys []string
}

func (b *commitTrackingBatch) Set(key, value []byte) error {
	b.keys = append(b.keys, string(key))
	return b.KVBatch.Set(key, value)
}

func (b *commitTrackingBatch) Commit(syncWrite bool) error {
	b.eng.mu.Lock()
	hasSpork := false
	hasHeightCommit := false
	for _, k := range b.keys {
		if strings.Contains(k, genesis.GenesisSporkAddressMetaKey) {
			hasSpork = true
		}
		if len(k) > 0 && k[0] == storage.PrefixFrontier {
			hasHeightCommit = true
		}
	}
	if b.eng.failAfterSpork && b.eng.sporkCommitted && hasHeightCommit {
		b.eng.mu.Unlock()
		return errors.New("injected crash before height-1 commit")
	}
	b.eng.mu.Unlock()

	if err := b.KVBatch.Commit(syncWrite); err != nil {
		return err
	}

	b.eng.mu.Lock()
	b.eng.commits = append(b.eng.commits, append([]string(nil), b.keys...))
	if hasSpork {
		b.eng.sporkCommitted = true
	}
	b.eng.mu.Unlock()
	return nil
}

func TestInitGenesisBindsSporkAddressBeforeHeightOneCommit(t *testing.T) {
	p1 := NewDeterministicKeyPair(0x71)
	sporkKP := NewDeterministicKeyPair(0x72)
	otherSporkKP := NewDeterministicKeyPair(0x73)

	genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}

	t.Run("spork_metadata_committed_before_height_1", func(t *testing.T) {
		eng := &commitTrackingEngine{KVEngine: storage.NewMemEngine()}
		defer eng.Close()
		vs, err := storage.NewVersionedStore(eng, storage.DefaultVersionedOptions())
		if err != nil {
			t.Fatalf("NewVersionedStore: %v", err)
		}
		defer vs.Close()

		n := &Node{cfg: DefaultConfig(), nomStore: vs}
		params, err := n.resolveParams(genCfg)
		if err != nil {
			t.Fatalf("resolveParams: %v", err)
		}
		if err := n.initGenesisIfNeeded(genCfg, params); err != nil {
			t.Fatalf("initGenesisIfNeeded: %v", err)
		}

		sporkIdx, heightIdx := -1, -1
		for i, batchKeys := range eng.commits {
			for _, k := range batchKeys {
				if strings.Contains(k, genesis.GenesisSporkAddressMetaKey) && sporkIdx == -1 {
					sporkIdx = i
				}
				if len(k) > 0 && k[0] == storage.PrefixFrontier && heightIdx == -1 {
					heightIdx = i
				}
			}
		}
		if sporkIdx == -1 || heightIdx == -1 {
			t.Fatalf("expected both spork metadata and height-1 commits, got sporkIdx=%d heightIdx=%d", sporkIdx, heightIdx)
		}
		if sporkIdx >= heightIdx {
			t.Fatalf("genesis-spork-address committed at batch %d, height-1 at batch %d; want spork strictly before height-1", sporkIdx, heightIdx)
		}
	})

	t.Run("crash_after_spork_bind_before_height_1_recovers_safely", func(t *testing.T) {
		eng := &commitTrackingEngine{KVEngine: storage.NewMemEngine(), failAfterSpork: true}
		defer eng.Close()
		vs, err := storage.NewVersionedStore(eng, storage.DefaultVersionedOptions())
		if err != nil {
			t.Fatalf("NewVersionedStore: %v", err)
		}
		defer vs.Close()

		n := &Node{cfg: DefaultConfig(), nomStore: vs}
		params, err := n.resolveParams(genCfg)
		if err != nil {
			t.Fatalf("resolveParams: %v", err)
		}
		if err := n.initGenesisIfNeeded(genCfg, params); err == nil {
			t.Fatalf("expected injected height-1 commit error")
		}
		if vs.Height() != 0 {
			t.Fatalf("Height() = %d after failed height-1 commit, want 0", vs.Height())
		}
		_ = vs.Close()

		// Reopen a fresh VersionedStore over the same engine (simulating a true restart).
		eng.mu.Lock()
		eng.failAfterSpork = false
		eng.mu.Unlock()
		vsReopen, err := storage.NewVersionedStore(eng, storage.DefaultVersionedOptions())
		if err != nil {
			t.Fatalf("reopen NewVersionedStore: %v", err)
		}
		defer vsReopen.Close()
		nReopen := &Node{cfg: DefaultConfig(), nomStore: vsReopen}

		// Retrying with a different spork address fails closed with ErrSporkAddressMismatch.
		wrongSporkGen, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, otherSporkKP, nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis wrongSporkGen: %v", err)
		}
		wrongParams, err := nReopen.resolveParams(wrongSporkGen)
		if err != nil {
			t.Fatalf("resolveParams wrongSporkGen: %v", err)
		}
		if err := nReopen.initGenesisIfNeeded(wrongSporkGen, wrongParams); !errors.Is(err, genesis.ErrSporkAddressMismatch) {
			t.Fatalf("retry with different spork err = %v, want ErrSporkAddressMismatch", err)
		}

		// Retrying with the original genesis succeeds idempotently.
		if err := nReopen.initGenesisIfNeeded(genCfg, params); err != nil {
			t.Fatalf("idempotent retry initGenesisIfNeeded: %v", err)
		}
		if vsReopen.Height() != 1 {
			t.Fatalf("Height() = %d after recovery, want 1", vsReopen.Height())
		}
	})
}

func TestNodeReopenFailsClosedOnMissingOrMalformedSporkMetadata(t *testing.T) {
	baseNodeCfg := func(dir string) *Config {
		emptyPS := ""
		cfg := DefaultConfig()
		cfg.DataPath = dir
		cfg.WalletPath = filepath.Join(dir, "wallet")
		cfg.LogLevel = "error"
		cfg.RPC.EnableHTTP = false
		cfg.RPC.EnableWS = false
		cfg.Net.PeerstoreDir = &emptyPS
		return cfg
	}

	p1 := NewDeterministicKeyPair(0x74)
	sporkKP := NewDeterministicKeyPair(0x75)

	seedHeightOne := func(t *testing.T, dir string, genCfg *genesis.GenesisConfig, sporkMeta []byte, writeMeta bool) {
		t.Helper()
		genRes, err := genesis.BuildGenesis(genCfg)
		if err != nil {
			t.Fatalf("BuildGenesis: %v", err)
		}
		sc := pebble.NewSharedCache(4 << 20)
		defer sc.Unref()
		pCfg := pebble.DefaultConfig(sc)
		pCfg.MemTableSize = 2 << 20
		nomDB, err := pebble.Open(filepath.Join(dir, "nom"), pCfg)
		if err != nil {
			t.Fatalf("pebble.Open nom: %v", err)
		}
		defer nomDB.Close()
		vOpts := storage.DefaultVersionedOptions()
		vOpts.FullDelete = true
		vOpts.StoreForwardPatches = true
		vs, err := storage.NewVersionedStore(nomDB.AsKVEngine(), vOpts)
		if err != nil {
			t.Fatalf("NewVersionedStore: %v", err)
		}
		defer vs.Close()
		if err := vs.Add(1, genRes.GenesisHash, genRes.MomentumPatch); err != nil {
			t.Fatalf("vs.Add(1): %v", err)
		}
		if writeMeta {
			if err := vs.PutMetadata([]byte(genesis.GenesisSporkAddressMetaKey), sporkMeta); err != nil {
				t.Fatalf("PutMetadata: %v", err)
			}
		}
	}

	for _, chainID := range []uint64{777, common.AlphanetParams().ChainIdentifier()} {
		t.Run(fmt.Sprintf("missing_metadata_chain_%d", chainID), func(t *testing.T) {
			dir := t.TempDir()
			genCfg, err := BuildTestGenesis(chainID, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
			if err != nil {
				t.Fatalf("BuildTestGenesis: %v", err)
			}
			seedHeightOne(t, dir, genCfg, nil, false)

			n, err := New(baseNodeCfg(dir), Options{
				SharedCacheBytes:    4 << 20,
				PebbleMemTableBytes: 2 << 20,
				DisableP2P:          true,
				DisableDiscovery:    true,
				DisableAutoSlotLoop: true,
				LogWriter:           io.Discard,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			err = n.Start(context.Background())
			if !errors.Is(err, ErrMissingGenesisSporkAddress) {
				if err == nil {
					_ = n.Stop()
				}
				t.Fatalf("reopen without spork metadata err = %v, want ErrMissingGenesisSporkAddress", err)
			}
			if IsFatalStateError(err) {
				t.Fatalf("missing spork metadata error should not be IsFatalStateError: %v", err)
			}
		})
	}

	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"empty", []byte{}},
		{"short_19", bytes.Repeat([]byte{0xab}, types.AddressSize-1)},
		{"long_21", bytes.Repeat([]byte{0xab}, types.AddressSize+1)},
	} {
		t.Run("malformed_metadata_"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
			if err != nil {
				t.Fatalf("BuildTestGenesis: %v", err)
			}
			seedHeightOne(t, dir, genCfg, tc.raw, true)

			n, err := New(baseNodeCfg(dir), Options{
				SharedCacheBytes:    4 << 20,
				PebbleMemTableBytes: 2 << 20,
				DisableP2P:          true,
				DisableDiscovery:    true,
				DisableAutoSlotLoop: true,
				LogWriter:           io.Discard,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			err = n.Start(context.Background())
			if !errors.Is(err, ErrMissingGenesisSporkAddress) {
				if err == nil {
					_ = n.Stop()
				}
				t.Fatalf("reopen with malformed (%s) spork metadata err = %v, want ErrMissingGenesisSporkAddress", tc.name, err)
			}
		})
	}

	t.Run("storage_error_reading_spork_metadata_fails_closed", func(t *testing.T) {
		genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis: %v", err)
		}
		genRes, err := genesis.BuildGenesis(genCfg)
		if err != nil {
			t.Fatalf("BuildGenesis: %v", err)
		}
		eng := &commitTrackingEngine{KVEngine: storage.NewMemEngine()}
		defer eng.Close()
		vs, err := storage.NewVersionedStore(eng, storage.DefaultVersionedOptions())
		if err != nil {
			t.Fatalf("NewVersionedStore: %v", err)
		}
		defer vs.Close()
		if err := vs.Add(1, genRes.GenesisHash, genRes.MomentumPatch); err != nil {
			t.Fatalf("vs.Add(1): %v", err)
		}
		ioErr := errors.New("simulated metadata read I/O failure")
		eng.mu.Lock()
		eng.getErrOnMetaKey = ioErr
		eng.mu.Unlock()

		n := &Node{cfg: DefaultConfig(), nomStore: vs}
		if _, err := n.resolveParams(nil); !errors.Is(err, ioErr) {
			t.Fatalf("resolveParams on GetMetadata error = %v, want %v", err, ioErr)
		}
	})

	t.Run("explicit_genesis_verifies_hash_before_binding_missing_spork", func(t *testing.T) {
		dir := t.TempDir()
		genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis: %v", err)
		}
		wrongGen, err := BuildTestGenesis(888, 1_700_000_000, []*wallet.KeyPair{p1}, NewDeterministicKeyPair(0x76), nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis wrongGen: %v", err)
		}
		seedHeightOne(t, dir, genCfg, nil, false)

		// Wrong genesis must fail with ErrGenesisMismatch without writing spork metadata.
		nBad, err := New(baseNodeCfg(dir), Options{
			GenesisConfig:       wrongGen,
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New nBad: %v", err)
		}
		if err := nBad.Start(context.Background()); !errors.Is(err, ErrGenesisMismatch) {
			if err == nil {
				_ = nBad.Stop()
			}
			t.Fatalf("wrong genesis start err = %v, want ErrGenesisMismatch", err)
		}

		// Reopening without GenesisConfig must STILL fail closed because wrongGen did not write metadata.
		nStillMissing, err := New(baseNodeCfg(dir), Options{
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New nStillMissing: %v", err)
		}
		if err := nStillMissing.Start(context.Background()); !errors.Is(err, ErrMissingGenesisSporkAddress) {
			if err == nil {
				_ = nStillMissing.Stop()
			}
			t.Fatalf("reopen after failed wrongGen err = %v, want ErrMissingGenesisSporkAddress", err)
		}

		// Supplying the matching GenesisConfig re-binds spork metadata cleanly.
		nRecover, err := New(baseNodeCfg(dir), Options{
			GenesisConfig:       genCfg,
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New nRecover: %v", err)
		}
		if err := nRecover.Start(context.Background()); err != nil {
			t.Fatalf("Start nRecover: %v", err)
		}
		if err := nRecover.Stop(); err != nil {
			t.Fatalf("Stop nRecover: %v", err)
		}

		// Now reopening without GenesisConfig succeeds with the bound spork address.
		nReopen, err := New(baseNodeCfg(dir), Options{
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New nReopen: %v", err)
		}
		if err := nReopen.Start(context.Background()); err != nil {
			t.Fatalf("Start nReopen: %v", err)
		}
		defer nReopen.Stop()
		if got := abi_common.ResolveSporkAddress(nReopen.Params()); got != sporkKP.Address {
			t.Fatalf("reopened ResolveSporkAddress = %s, want %s", got, sporkKP.Address)
		}
	})
}

func TestNodePreservesExplicitZeroAddressSporkBinding(t *testing.T) {
	baseNodeCfg := func(dir string) *Config {
		emptyPS := ""
		cfg := DefaultConfig()
		cfg.DataPath = dir
		cfg.WalletPath = filepath.Join(dir, "wallet")
		cfg.LogLevel = "error"
		cfg.RPC.EnableHTTP = false
		cfg.RPC.EnableWS = false
		cfg.Net.PeerstoreDir = &emptyPS
		return cfg
	}

	dir := t.TempDir()
	p1 := NewDeterministicKeyPair(0x78)
	sporkKP := NewDeterministicKeyPair(0x79)
	genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}
	zero := types.ZeroAddress
	genCfg.SporkAddress = &zero

	// Fresh start with explicit ZeroAddress spork binding must stay bound to ZeroAddress.
	n1, err := New(baseNodeCfg(dir), Options{
		GenesisConfig:       genCfg,
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New n1: %v", err)
	}
	if err := n1.Start(context.Background()); err != nil {
		t.Fatalf("Start n1: %v", err)
	}
	if !n1.Params().HasBoundSporkAddress() {
		_ = n1.Stop()
		t.Fatalf("fresh Start: HasBoundSporkAddress() = false, want true")
	}
	if got := abi_common.ResolveSporkAddress(n1.Params()); got != types.ZeroAddress {
		_ = n1.Stop()
		t.Fatalf("fresh Start: ResolveSporkAddress = %s, want %s", got, types.ZeroAddress)
	}
	if err := n1.Stop(); err != nil {
		t.Fatalf("Stop n1: %v", err)
	}

	// Reopening without GenesisConfig/GenesisFile must preserve the bound ZeroAddress.
	n2, err := New(baseNodeCfg(dir), Options{
		SharedCacheBytes:    4 << 20,
		PebbleMemTableBytes: 2 << 20,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
		LogWriter:           io.Discard,
	})
	if err != nil {
		t.Fatalf("New n2: %v", err)
	}
	if err := n2.Start(context.Background()); err != nil {
		t.Fatalf("Start n2: %v", err)
	}
	defer n2.Stop()
	if !n2.Params().HasBoundSporkAddress() {
		t.Fatalf("reopen: HasBoundSporkAddress() = false, want true")
	}
	if got := abi_common.ResolveSporkAddress(n2.Params()); got != types.ZeroAddress {
		t.Fatalf("reopen: ResolveSporkAddress = %s, want %s", got, types.ZeroAddress)
	}
}

func TestNodeRejectsNegativeGenesisTimestampSec(t *testing.T) {
	baseNodeCfg := func(dir string) *Config {
		emptyPS := ""
		cfg := DefaultConfig()
		cfg.DataPath = dir
		cfg.WalletPath = filepath.Join(dir, "wallet")
		cfg.LogLevel = "error"
		cfg.RPC.EnableHTTP = false
		cfg.RPC.EnableWS = false
		cfg.Net.PeerstoreDir = &emptyPS
		return cfg
	}

	p1 := NewDeterministicKeyPair(0x61)
	sporkKP := NewDeterministicKeyPair(0x62)

	t.Run("fresh_genesis_negative_timestamp", func(t *testing.T) {
		dir := t.TempDir()
		genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis: %v", err)
		}
		genCfg.GenesisTimestampSec = -60

		n, err := New(baseNodeCfg(dir), Options{
			GenesisConfig:       genCfg,
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		err = n.Start(context.Background())
		if !errors.Is(err, common.ErrInvalidProtocolParams) {
			if err == nil {
				_ = n.Stop()
			}
			t.Fatalf("Start with negative GenesisTimestampSec err = %v, want ErrInvalidProtocolParams", err)
		}
	})

	t.Run("fresh_genesis_negative_timestamp_with_explicit_params", func(t *testing.T) {
		dir := t.TempDir()
		genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis: %v", err)
		}
		genCfg.GenesisTimestampSec = -1
		params := common.AlphanetParams().WithGenesis(1_700_000_000, sporkKP.Address)

		n, err := New(baseNodeCfg(dir), Options{
			GenesisConfig:       genCfg,
			Params:              params,
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		err = n.Start(context.Background())
		if !errors.Is(err, common.ErrInvalidProtocolParams) {
			if err == nil {
				_ = n.Stop()
			}
			t.Fatalf("Start with negative GenesisTimestampSec and explicit Params err = %v, want ErrInvalidProtocolParams", err)
		}
	})

	t.Run("reopen_persisted_wrapped_negative_timestamp", func(t *testing.T) {
		dir := t.TempDir()
		genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis: %v", err)
		}
		genCfg.GenesisTimestampSec = -60
		genRes, err := genesis.BuildGenesis(genCfg)
		if err != nil {
			t.Fatalf("BuildGenesis: %v", err)
		}

		// Seed height-1 genesis directly as if written before negative timestamps were rejected.
		sc := pebble.NewSharedCache(4 << 20)
		pCfg := pebble.DefaultConfig(sc)
		pCfg.MemTableSize = 2 << 20
		nomDB, err := pebble.Open(filepath.Join(dir, "nom"), pCfg)
		if err != nil {
			sc.Unref()
			t.Fatalf("pebble.Open nom: %v", err)
		}
		vOpts := storage.DefaultVersionedOptions()
		vOpts.FullDelete = true
		vOpts.StoreForwardPatches = true
		vs, err := storage.NewVersionedStore(nomDB.AsKVEngine(), vOpts)
		if err != nil {
			_ = nomDB.Close()
			sc.Unref()
			t.Fatalf("NewVersionedStore: %v", err)
		}
		if err := vs.Add(1, genRes.GenesisHash, genRes.MomentumPatch); err != nil {
			_ = vs.Close()
			_ = nomDB.Close()
			sc.Unref()
			t.Fatalf("vs.Add(1): %v", err)
		}
		if err := genesis.BindGenesisSporkAddress(vs, genesis.EffectiveSporkAddress(genCfg)); err != nil {
			_ = vs.Close()
			_ = nomDB.Close()
			sc.Unref()
			t.Fatalf("BindGenesisSporkAddress: %v", err)
		}
		_ = vs.Close()
		_ = nomDB.Close()
		sc.Unref()

		n, err := New(baseNodeCfg(dir), Options{
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New reopen: %v", err)
		}
		err = n.Start(context.Background())
		if !errors.Is(err, common.ErrInvalidProtocolParams) {
			if err == nil {
				_ = n.Stop()
			}
			t.Fatalf("reopen persisted wrapped negative timestamp err = %v, want ErrInvalidProtocolParams", err)
		}
	})

	t.Run("explicit_params_with_negative_genesis_timestamp_rejected", func(t *testing.T) {
		dir := t.TempDir()
		genCfg, err := BuildTestGenesis(777, 1_700_000_000, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis: %v", err)
		}
		badParams := common.AlphanetParams().WithGenesis(-60, sporkKP.Address)
		n, err := New(baseNodeCfg(dir), Options{
			GenesisConfig:       genCfg,
			Params:              badParams,
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		err = n.Start(context.Background())
		if !errors.Is(err, common.ErrInvalidProtocolParams) {
			if err == nil {
				_ = n.Stop()
			}
			t.Fatalf("Start with negative Options.Params GenesisTimestampSec err = %v, want ErrInvalidProtocolParams", err)
		}
	})

	t.Run("reopen_persisted_max_int64_timestamp_accepted", func(t *testing.T) {
		dir := t.TempDir()
		genCfg, err := BuildTestGenesis(777, math.MaxInt64, []*wallet.KeyPair{p1}, sporkKP, nil, nil)
		if err != nil {
			t.Fatalf("BuildTestGenesis: %v", err)
		}
		n1, err := New(baseNodeCfg(dir), Options{
			GenesisConfig:       genCfg,
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New n1: %v", err)
		}
		if err := n1.Start(context.Background()); err != nil {
			t.Fatalf("Start n1 (MaxInt64): %v", err)
		}
		if err := n1.Stop(); err != nil {
			t.Fatalf("Stop n1: %v", err)
		}

		n2, err := New(baseNodeCfg(dir), Options{
			SharedCacheBytes:    4 << 20,
			PebbleMemTableBytes: 2 << 20,
			DisableP2P:          true,
			DisableDiscovery:    true,
			DisableAutoSlotLoop: true,
			LogWriter:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New n2: %v", err)
		}
		if err := n2.Start(context.Background()); err != nil {
			t.Fatalf("Start n2 reopen (MaxInt64): %v", err)
		}
		defer n2.Stop()
		if got := n2.Params().GenesisTimestampSec(); got != math.MaxInt64 {
			t.Fatalf("reopened GenesisTimestampSec = %d, want math.MaxInt64", got)
		}
	})
}

func TestNodePQSeedersAndProducerAlgIDAndClassicalAuthGuard(t *testing.T) {
	t.Parallel()

	def := DefaultConfig()
	if len(def.Net.PQSeeders) != 0 {
		t.Fatalf("DefaultConfig().Net.PQSeeders = %v, want empty until Mainnet operators publish authenticated PQ multiaddrs (R2-M1)", def.Net.PQSeeders)
	}

	dir := t.TempDir()
	pillarKP := NewDeterministicKeyPair(71)
	sporkKP := NewDeterministicKeyPair(72)
	genCfg, err := BuildTestGenesis(77, 1700000000, []*wallet.KeyPair{pillarKP}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}

	// 1. A BIP-39 v2 KeyFile with DefaultAlgID=ML-DSA-44 MUST select AlgEd25519 both when
	//    explicit "AlgId": 0 is passed AND when AlgId is omitted on an unrotated 0x00 address (LOW-4, R2-L4, R2-L6).
	bipKS, err := wallet.NewRandomKeyStore()
	if err != nil {
		t.Fatalf("NewRandomKeyStore: %v", err)
	}
	defer bipKS.Zeroize()
	edKP0, err := bipKS.DeriveForIndexPath(0)
	if err != nil {
		t.Fatalf("DeriveForIndexPath(0): %v", err)
	}
	defer edKP0.Zeroize()
	bipV2KF, err := bipKS.EncryptV2("prod-pw", crypto.AlgMLDSA44)
	if err != nil {
		t.Fatalf("EncryptV2: %v", err)
	}
	bipV2Path := filepath.Join(dir, "bip-v2.key")
	if err := bipV2KF.Write(bipV2Path); err != nil {
		t.Fatalf("bipV2KF.Write: %v", err)
	}

	algZero := uint8(crypto.AlgEd25519)
	emptyPeerstore := ""
	cfg1 := DefaultConfig()
	cfg1.DataPath = filepath.Join(dir, "node1")
	cfg1.WalletPath = filepath.Join(cfg1.DataPath, "wallet")
	cfg1.RPC.EnableHTTP = true
	cfg1.RPC.EnableWS = false
	cfg1.RPC.HTTPHost = "127.0.0.1"
	cfg1.RPC.HTTPPort = 0
	cfg1.Net.ListenHost = "127.0.0.1"
	cfg1.Net.ListenPort = 0
	cfg1.Net.P2PBackend = switcher.ModeLibp2p
	cfg1.Net.Seeders = nil
	cfg1.Net.PQSeeders = nil
	cfg1.Net.PeerstoreDir = &emptyPeerstore
	cfg1.Producer = &ProducerConfig{
		Address:     edKP0.Address.String(),
		Index:       0,
		AlgID:       &algZero,
		KeyFilePath: bipV2Path,
		Password:    "prod-pw",
	}
	n1, err := New(cfg1, Options{
		GenesisConfig:    genCfg,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("New(n1): %v", err)
	}
	if err := n1.Start(context.Background()); err != nil {
		t.Fatalf("n1.Start with explicit AlgId=0 on v2 keyfile: %v", err)
	}
	if n1.producerSigner == nil || n1.producerSigner.AlgID() != crypto.AlgEd25519 {
		_ = n1.Stop()
		t.Fatalf("n1.producerSigner AlgID = 0x%02x, want AlgEd25519 (0x00)", n1.producerSigner.AlgID())
	}
	// Verify stats.networkInfo exposes Self.PQPublicKey and Self.PQMultiaddr so operators can discover their PQ multiaddr (R2-M1).
	resp, err := http.Post("http://"+n1.HTTPAddr(), "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"stats.networkInfo","params":[]}`))
	if err != nil {
		_ = n1.Stop()
		t.Fatalf("stats.networkInfo POST: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var netEnv struct {
		Result rpc.NetworkInfoResponse `json:"result"`
	}
	if err := json.Unmarshal(bodyBytes, &netEnv); err != nil {
		_ = n1.Stop()
		t.Fatalf("unmarshal stats.networkInfo: %v", err)
	}
	if netEnv.Result.Self.PQPublicKey == "" || !strings.Contains(netEnv.Result.Self.PQMultiaddr, "/p2p/") {
		_ = n1.Stop()
		t.Fatalf("stats.networkInfo missing PQ identity fields: %+v", netEnv.Result.Self)
	}
	_ = n1.Stop()

	// 1b. Omitted AlgId (nil) on a PQ-default BIP-39 v2 keyfile for an unrotated 0x00 address MUST also use AlgEd25519 (R2-L4).
	cfg1b := cfg1.Clone()
	cfg1b.DataPath = filepath.Join(dir, "node1b")
	cfg1b.WalletPath = filepath.Join(cfg1b.DataPath, "wallet")
	cfg1b.RPC.EnableHTTP = false
	cfg1b.Producer.AlgID = nil
	n1b, err := New(cfg1b, Options{GenesisConfig: genCfg, DisableP2P: true, DisableDiscovery: true})
	if err != nil {
		t.Fatalf("New(n1b): %v", err)
	}
	if err := n1b.Start(context.Background()); err != nil {
		t.Fatalf("n1b.Start: %v", err)
	}
	if n1b.producerSigner == nil || n1b.producerSigner.AlgID() != crypto.AlgEd25519 {
		_ = n1b.Stop()
		t.Fatalf("n1b.producerSigner AlgID = 0x%02x, want AlgEd25519 on unrotated 0x00 address", n1b.producerSigner.AlgID())
	}
	_ = n1b.Stop()

	// 2. An unrelated standalone PQ keyfile without explicit AlgId MUST fail closed when bound to an unrotated 0x00 Producer.Address,
	//    while an explicit AlgId opt-in allows a catching-up rotated Pillar node to boot before H_rotation (R2-L4).
	pqOnlyKS, err := wallet.NewRandomPQSeedKeyStore(crypto.AlgMLDSA44)
	if err != nil {
		t.Fatalf("NewRandomPQSeedKeyStore: %v", err)
	}
	defer pqOnlyKS.Zeroize()
	pqOnlyKF, err := pqOnlyKS.Encrypt("pq-pw")
	if err != nil {
		t.Fatalf("pqOnlyKS.Encrypt: %v", err)
	}
	pqOnlyPath := filepath.Join(dir, "pq-only.key")
	if err := pqOnlyKF.Write(pqOnlyPath); err != nil {
		t.Fatalf("pqOnlyKF.Write: %v", err)
	}

	cfg2 := cfg1.Clone()
	cfg2.DataPath = filepath.Join(dir, "node2")
	cfg2.WalletPath = filepath.Join(cfg2.DataPath, "wallet")
	cfg2.RPC.EnableHTTP = false
	cfg2.Producer = &ProducerConfig{
		Address:     pillarKP.Address.String(),
		Index:       0,
		KeyFilePath: pqOnlyPath,
		Password:    "pq-pw",
	}
	n2, err := New(cfg2, Options{
		GenesisConfig:    genCfg,
		DisableP2P:       true,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("New(n2): %v", err)
	}
	if err := n2.Start(context.Background()); err == nil {
		_ = n2.Stop()
		t.Fatalf("expected unauthorized standalone PQ keyfile without explicit AlgId for 0x00 Producer.Address to fail closed")
	}

	algMLDSA := uint8(crypto.AlgMLDSA44)
	cfg3 := cfg2.Clone()
	cfg3.DataPath = filepath.Join(dir, "node3")
	cfg3.WalletPath = filepath.Join(cfg3.DataPath, "wallet")
	cfg3.Producer.AlgID = &algMLDSA
	n3, err := New(cfg3, Options{
		GenesisConfig:    genCfg,
		DisableP2P:       true,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("New(n3): %v", err)
	}
	if err := n3.Start(context.Background()); err != nil {
		t.Fatalf("n3.Start catching-up rotated Pillar with explicit AlgId=1: %v", err)
	}
	if n3.producerSigner == nil || n3.producerSigner.AlgID() != crypto.AlgMLDSA44 || n3.producerSigner.SignerAddress() != pillarKP.Address {
		_ = n3.Stop()
		t.Fatalf("unexpected catching-up rotated Pillar signer: %+v", n3.producerSigner)
	}
	_ = n3.Stop()
}

func TestTier4NodeSunsetAnchorTransportAndNonZeroIndexProducerRotation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	pillarKS, err := wallet.NewRandomKeyStore()
	if err != nil {
		t.Fatalf("NewRandomKeyStore: %v", err)
	}
	defer pillarKS.Zeroize()
	pillarKP0, err := pillarKS.DeriveForIndexPath(0)
	if err != nil {
		t.Fatalf("DeriveForIndexPath(0): %v", err)
	}
	defer pillarKP0.Zeroize()
	rotatedPQ2, err := pillarKS.DerivePQForIndex(crypto.AlgMLDSA44, 2)
	if err != nil {
		t.Fatalf("DerivePQForIndex(2): %v", err)
	}
	defer rotatedPQ2.Zeroize()

	pillarV2KF, err := pillarKS.EncryptV2("pillar-pw", crypto.AlgMLDSA44)
	if err != nil {
		t.Fatalf("EncryptV2: %v", err)
	}
	pillarKFPath := filepath.Join(dir, "pillar-v2.key")
	if err := pillarV2KF.Write(pillarKFPath); err != nil {
		t.Fatalf("pillarV2KF.Write: %v", err)
	}

	sporkKP := NewDeterministicKeyPair(79)
	genCfg, err := BuildTestGenesis(78, 1700000000, []*wallet.KeyPair{pillarKP0}, sporkKP, nil, nil)
	if err != nil {
		t.Fatalf("BuildTestGenesis: %v", err)
	}

	// 1. T4-04: Custom Libp2pSporkID / LegacyCryptoSunsetSporkID + SunsetAnchorCheckpoint.Enabled == true
	//    at height 1 MUST boot directly into pure-PQ /znn/tls-pq/1.0.0 libp2p and bind selfNodeID to pqNetKey.NodeID()!
	customParams, err := common.AlphanetParams().With(func(c *common.ProtocolParamsConfig) {
		c.ChainIdentifier = 78
		c.GenesisTimestampSec = 1700000000
		c.Phase1ASporksEnabled = true
		c.Libp2pSporkID = [32]byte{0xa1, 0xb2, 0xc3}
		c.ImplementedSporks[4].ID = c.Libp2pSporkID
		c.LegacyCryptoSunsetSporkID = [32]byte{0xd4, 0xe5, 0xf6}
		c.Phase1ASporks[2].ID = c.LegacyCryptoSunsetSporkID
		c.SunsetAnchor = common.SunsetAnchorCheckpoint{
			Enabled:       true,
			Height:        100,
			MomentumHash:  [32]byte{0x11},
			StateRoot:     [32]byte{0x22},
			CommitteeHash: [32]byte{0x33},
		}
	})
	if err != nil {
		t.Fatalf("customParams: %v", err)
	}

	emptyPeerstore := ""
	cfgSunset := DefaultConfig()
	cfgSunset.DataPath = filepath.Join(dir, "sunset-anchor-node")
	cfgSunset.WalletPath = filepath.Join(cfgSunset.DataPath, "wallet")
	cfgSunset.RPC.EnableHTTP = true
	cfgSunset.RPC.EnableWS = false
	cfgSunset.RPC.HTTPHost = "127.0.0.1"
	cfgSunset.RPC.HTTPPort = 0
	cfgSunset.Net.ListenHost = "127.0.0.1"
	cfgSunset.Net.ListenPort = 0
	cfgSunset.Net.P2PBackend = switcher.ModeAuto
	cfgSunset.Net.UsePQIdentity = false
	cfgSunset.Net.Seeders = nil
	cfgSunset.Net.PQSeeders = nil
	cfgSunset.Net.PeerstoreDir = &emptyPeerstore

	nSunset, err := New(cfgSunset, Options{
		GenesisConfig:    genCfg,
		Params:           customParams,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("New(nSunset): %v", err)
	}
	if err := nSunset.Start(context.Background()); err != nil {
		t.Fatalf("nSunset.Start: %v", err)
	}
	nSunset.stateMu.RLock()
	gotSelfID := nSunset.selfNodeID
	wantPQID := nSunset.pqNetKey.NodeID()
	p2pSrv := nSunset.p2pServer
	nSunset.stateMu.RUnlock()
	if p2pSrv == nil || p2pSrv.ActiveBackend() != switcher.ModeLibp2p {
		_ = nSunset.Stop()
		t.Fatalf("SunsetAnchor node active backend = %v, want %q", p2pSrv, switcher.ModeLibp2p)
	}
	if gotSelfID != wantPQID {
		_ = nSunset.Stop()
		t.Fatalf("SunsetAnchor node selfNodeID = %s, want PQ NodeID %s", gotSelfID.Hex(), wantPQID.Hex())
	}
	if !strings.Contains(nSunset.SelfPQDialAddr(), "/p2p/") {
		_ = nSunset.Stop()
		t.Fatalf("SunsetAnchor node SelfPQDialAddr = %q, want /p2p/ multiaddr", nSunset.SelfPQDialAddr())
	}
	resp, err := http.Post("http://"+nSunset.HTTPAddr(), "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"stats.networkInfo","params":[]}`))
	if err != nil {
		_ = nSunset.Stop()
		t.Fatalf("stats.networkInfo POST: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var netEnv struct {
		Result rpc.NetworkInfoResponse `json:"result"`
	}
	if err := json.Unmarshal(bodyBytes, &netEnv); err != nil {
		_ = nSunset.Stop()
		t.Fatalf("unmarshal stats.networkInfo: %v", err)
	}
	if netEnv.Result.Self.PublicKey != wantPQID.Hex() || netEnv.Result.Self.PQPublicKey != wantPQID.Hex() {
		_ = nSunset.Stop()
		t.Fatalf("SunsetAnchor stats.networkInfo Self = %+v, want PublicKey & PQPublicKey == %s", netEnv.Result.Self, wantPQID.Hex())
	}
	_ = nSunset.Stop()

	// Also verify DisableP2P fallback sets selfNodeID = pqNetKey.NodeID() when SunsetAnchor is enabled.
	cfgSunsetNoP2P := cfgSunset.Clone()
	cfgSunsetNoP2P.DataPath = filepath.Join(dir, "sunset-nop2p-node")
	cfgSunsetNoP2P.WalletPath = filepath.Join(cfgSunsetNoP2P.DataPath, "wallet")
	cfgSunsetNoP2P.RPC.EnableHTTP = false
	nNoP2P, err := New(cfgSunsetNoP2P, Options{
		GenesisConfig:    genCfg,
		Params:           customParams,
		DisableP2P:       true,
		DisableDiscovery: true,
	})
	if err != nil {
		t.Fatalf("New(nNoP2P): %v", err)
	}
	if err := nNoP2P.Start(context.Background()); err != nil {
		t.Fatalf("nNoP2P.Start: %v", err)
	}
	nNoP2P.stateMu.RLock()
	noP2PSelf := nNoP2P.selfNodeID
	noP2PPQ := nNoP2P.pqNetKey.NodeID()
	nNoP2P.stateMu.RUnlock()
	_ = nNoP2P.Stop()
	if noP2PSelf != noP2PPQ {
		t.Fatalf("DisableP2P SunsetAnchor selfNodeID = %s, want %s", noP2PSelf.Hex(), noP2PPQ.Hex())
	}

	// 2. T4-05: Non-pc.Index PQ rotation discovery across BOTH live SyncProducerSignerFromChain
	//    AND cold daemon restart (initProducerKey) when classical 0x00 Pillar rotates to PQ index 2!
	rotRec := chain.AuthRecord{
		ActiveAlgId:      crypto.AlgMLDSA44,
		ActivePublicKey:  rotatedPQ2.PublicKeyWire()[1:],
		ActivePubKeyHash: crypto.SHA3256(rotatedPQ2.PublicKeyWire()),
		RotationNonce:    1,
	}
	encRotRec, err := chain.EncodeAuthRecord(rotRec)
	if err != nil {
		t.Fatalf("EncodeAuthRecord: %v", err)
	}

	// 2a. Live hot-swap via SyncProducerSignerFromChain: boot unrotated at Ed25519 index 0,
	//     commit Momentum 2 writing the index-2 ML-DSA-44 AuthRecord to Pebble, and verify hot-swap!
	cfgRotLive := DefaultConfig()
	cfgRotLive.DataPath = filepath.Join(dir, "rot-live-node")
	cfgRotLive.WalletPath = filepath.Join(cfgRotLive.DataPath, "wallet")
	cfgRotLive.RPC.EnableHTTP = false
	cfgRotLive.RPC.EnableWS = false
	cfgRotLive.Net.PeerstoreDir = &emptyPeerstore
	cfgRotLive.Producer = &ProducerConfig{
		Address:     pillarKP0.Address.String(),
		Index:       0,
		KeyFilePath: pillarKFPath,
		Password:    "pillar-pw",
	}
	nLive, err := New(cfgRotLive, Options{
		GenesisConfig:       genCfg,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
	})
	if err != nil {
		t.Fatalf("New(nLive): %v", err)
	}
	if err := nLive.Start(context.Background()); err != nil {
		t.Fatalf("nLive.Start: %v", err)
	}
	if nLive.producerSigner.AlgID() != crypto.AlgEd25519 {
		_ = nLive.Stop()
		t.Fatalf("initial nLive signer alg = 0x%02x, want Ed25519", nLive.producerSigner.AlgID())
	}

	mp := nLive.momentumPool
	ms1, rel1 := mp.GetFrontierMomentumStore()
	m1, err := ms1.FrontierHeader()
	rel1()
	if err != nil || m1 == nil {
		_ = nLive.Stop()
		t.Fatalf("FrontierHeader: %v", err)
	}
	recStorageKey := chain.AuthRecordStorageKey(pillarKP0.Address)
	fullKey := make([]byte, 1+types.AddressSize+1+len(recStorageKey))
	fullKey[0] = chain.PrefixMomentumAccountStore
	copy(fullKey[1:], types.AuthRegistryContract[:])
	fullKey[1+types.AddressSize] = chain.PrefixAccountContractStorage
	copy(fullKey[1+types.AddressSize+1:], recStorageKey[:])

	patch2 := storage.NewPatch()
	patch2.Put(fullKey, encRotRec)
	m2 := &nom.Momentum{
		Version:         1,
		ChainIdentifier: m1.ChainIdentifier,
		PreviousHash:    m1.Hash,
		Height:          2,
		TimestampUnix:   m1.TimestampUnix + 10,
		ChangesHash:     patch2.PatchHash(),
		PublicKey:       pillarKP0.PublicKeyV1(),
	}
	m2.Hash = m2.ComputeHash()
	sig2, _ := pillarKP0.SignV1(m2.Hash[:])
	m2.Signature = sig2
	if err := mp.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: m2},
		Changes:  patch2,
	}); err != nil {
		_ = nLive.Stop()
		t.Fatalf("commit momentum 2 with index-2 AuthRecord: %v", err)
	}

	if err := nLive.SyncProducerSignerFromChain(); err != nil {
		_ = nLive.Stop()
		t.Fatalf("SyncProducerSignerFromChain: %v", err)
	}
	nLive.stateMu.RLock()
	swapped := nLive.producerSigner
	nLive.stateMu.RUnlock()
	if swapped == nil ||
		swapped.AlgID() != crypto.AlgMLDSA44 ||
		swapped.SignerAddress() != pillarKP0.Address ||
		!bytes.Equal(swapped.PublicKeyWire(), rotatedPQ2.PublicKeyWire()) {
		_ = nLive.Stop()
		t.Fatalf("live SyncProducerSignerFromChain failed to hot-swap to index-2 ML-DSA-44 key: %+v", swapped)
	}
	if err := nLive.Stop(); err != nil {
		t.Fatalf("nLive.Stop: %v", err)
	}

	// 2b. Cold daemon restart on the same persisted Pebble DataPath with Producer.Index = 0 and AlgID = nil:
	//     initProducerKey MUST discover the index-2 ML-DSA-44 key matching the on-chain AuthRecord!
	nCold, err := New(cfgRotLive.Clone(), Options{
		GenesisConfig:       genCfg,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
	})
	if err != nil {
		t.Fatalf("New(nCold): %v", err)
	}
	if err := nCold.Start(context.Background()); err != nil {
		t.Fatalf("nCold.Start on persisted rotated DataPath: %v", err)
	}
	defer func() { _ = nCold.Stop() }()
	if nCold.producerSigner == nil ||
		nCold.producerSigner.AlgID() != crypto.AlgMLDSA44 ||
		nCold.producerSigner.SignerAddress() != pillarKP0.Address ||
		!bytes.Equal(nCold.producerSigner.PublicKeyWire(), rotatedPQ2.PublicKeyWire()) {
		t.Fatalf("cold-start rotated producerSigner mismatch: alg=0x%02x addr=%s",
			nCold.producerSigner.AlgID(), nCold.producerSigner.SignerAddress())
	}
	if err := nCold.Stop(); err != nil {
		t.Fatalf("nCold.Stop: %v", err)
	}

	// 2c. Standalone 256-bit PQ seed keyfile (DefaultAlgID == ML-DSA-44 0x01, len(Entropy) == 0)
	//     with an active FN-DSA-512 (0x02) key at index 2 for classical 0x00 pillarKP0.Address
	//     and omitted Producer.AlgID (nil): BOTH live SyncProducerSignerFromChain AND cold daemon
	//     restart MUST resolve effAlg = 0x02 from the on-chain AuthRecord!
	standalonePQKS, err := wallet.NewRandomPQSeedKeyStore(crypto.AlgMLDSA44)
	if err != nil {
		t.Fatalf("NewRandomPQSeedKeyStore(standalone): %v", err)
	}
	defer standalonePQKS.Zeroize()
	standaloneFN2, err := standalonePQKS.DerivePQForIndex(crypto.AlgFNDSA512, 2)
	if err != nil {
		t.Fatalf("DerivePQForIndex(FN-DSA-512, 2): %v", err)
	}
	defer standaloneFN2.Zeroize()
	standaloneKF, err := standalonePQKS.Encrypt("standalone-pw")
	if err != nil {
		t.Fatalf("standalonePQKS.Encrypt: %v", err)
	}
	standaloneKFPath := filepath.Join(dir, "standalone-pq.key")
	if err := standaloneKF.Write(standaloneKFPath); err != nil {
		t.Fatalf("standaloneKF.Write: %v", err)
	}

	// Boot a temporary node on a fresh DataPath using pillarKFPath to commit Momentum 2 writing the FN-DSA-512 index-2 AuthRecord.
	cfgStandalone := cfgRotLive.Clone()
	cfgStandalone.DataPath = filepath.Join(dir, "rot-standalone-node")
	cfgStandalone.WalletPath = filepath.Join(cfgStandalone.DataPath, "wallet")
	nSeedFN, err := New(cfgStandalone, Options{
		GenesisConfig:       genCfg,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
	})
	if err != nil {
		t.Fatalf("New(nSeedFN): %v", err)
	}
	if err := nSeedFN.Start(context.Background()); err != nil {
		t.Fatalf("nSeedFN.Start: %v", err)
	}
	fnRec := chain.AuthRecord{
		ActiveAlgId:      crypto.AlgFNDSA512,
		ActivePublicKey:  standaloneFN2.PublicKeyWire()[1:],
		ActivePubKeyHash: crypto.SHA3256(standaloneFN2.PublicKeyWire()),
		RotationNonce:    1,
	}
	encFNRec, err := chain.EncodeAuthRecord(fnRec)
	if err != nil {
		_ = nSeedFN.Stop()
		t.Fatalf("EncodeAuthRecord(fnRec): %v", err)
	}
	fnPatch2 := storage.NewPatch()
	fnPatch2.Put(fullKey, encFNRec)
	fnM2 := &nom.Momentum{
		Version:         1,
		ChainIdentifier: m1.ChainIdentifier,
		PreviousHash:    m1.Hash,
		Height:          2,
		TimestampUnix:   m1.TimestampUnix + 10,
		ChangesHash:     fnPatch2.PatchHash(),
		PublicKey:       pillarKP0.PublicKeyV1(),
	}
	fnM2.Hash = fnM2.ComputeHash()
	fnSig2, _ := pillarKP0.SignV1(fnM2.Hash[:])
	fnM2.Signature = fnSig2
	if err := nSeedFN.momentumPool.AddMomentumTransaction(&chain.MomentumTransaction{
		Detailed: &nom.DetailedMomentum{Momentum: fnM2},
		Changes:  fnPatch2,
	}); err != nil {
		_ = nSeedFN.Stop()
		t.Fatalf("commit FN-DSA-512 index-2 AuthRecord momentum: %v", err)
	}
	if err := nSeedFN.Stop(); err != nil {
		t.Fatalf("nSeedFN.Stop: %v", err)
	}

	// Now cold-start with the standalone ML-DSA-44-default PQ keyfile, Index = 0, AlgID = nil!
	cfgStandalone.Producer = &ProducerConfig{
		Address:     pillarKP0.Address.String(),
		Index:       0,
		AlgID:       nil,
		KeyFilePath: standaloneKFPath,
		Password:    "standalone-pw",
	}
	nStandaloneCold, err := New(cfgStandalone, Options{
		GenesisConfig:       genCfg,
		DisableP2P:          true,
		DisableDiscovery:    true,
		DisableAutoSlotLoop: true,
	})
	if err != nil {
		t.Fatalf("New(nStandaloneCold): %v", err)
	}
	if err := nStandaloneCold.Start(context.Background()); err != nil {
		t.Fatalf("nStandaloneCold.Start with FN-DSA-512 index-2 on ML-DSA-44-default standalone keyfile: %v", err)
	}
	defer func() { _ = nStandaloneCold.Stop() }()
	if nStandaloneCold.producerSigner == nil ||
		nStandaloneCold.producerSigner.AlgID() != crypto.AlgFNDSA512 ||
		nStandaloneCold.producerSigner.SignerAddress() != pillarKP0.Address ||
		!bytes.Equal(nStandaloneCold.producerSigner.PublicKeyWire(), standaloneFN2.PublicKeyWire()) {
		t.Fatalf("standalone PQ cold-start producerSigner mismatch: alg=0x%02x addr=%s",
			nStandaloneCold.producerSigner.AlgID(), nStandaloneCold.producerSigner.SignerAddress())
	}
	if err := nStandaloneCold.Stop(); err != nil {
		t.Fatalf("nStandaloneCold.Stop: %v", err)
	}

	// 2d. T4-05 storage error propagation in initProducerKey:
	//     Neither a FrontierHeader read failure nor a corrupt/unreadable AuthRecord in AuthRegistryContract
	//     may silently select a stale ML-DSA key or fall back to Ed25519!
	faultProdNode := func(mutatePatch func(h2Patch *storage.Patch), failMode string) {
		faultEng := &nodeTier4FaultEngine{inner: storage.NewMemEngine()}
		vs, vErr := storage.NewVersionedStore(faultEng, storage.DefaultVersionedOptions())
		if vErr != nil {
			t.Fatalf("NewVersionedStore: %v", vErr)
		}
		mpFault, mErr := chain.NewMomentumPool(chain.MomentumPoolConfig{
			NomStore: vs,
			Params:   common.AlphanetParams(),
		})
		if mErr != nil {
			_ = vs.Close()
			t.Fatalf("NewMomentumPool: %v", mErr)
		}
		defer func() {
			_ = mpFault.Close()
			_ = vs.Close()
		}()
		p1 := storage.NewPatch()
		// Seed initial ML-DSA-44 index-0 AuthRecord at height 1.
		pq0, _ := pillarKS.DerivePQForIndex(crypto.AlgMLDSA44, 0)
		defer pq0.Zeroize()
		initRec, _ := chain.EncodeAuthRecord(chain.AuthRecord{
			ActiveAlgId:      crypto.AlgMLDSA44,
			ActivePublicKey:  pq0.PublicKeyWire()[1:],
			ActivePubKeyHash: crypto.SHA3256(pq0.PublicKeyWire()),
			RotationNonce:    1,
		})
		p1.Put(fullKey, initRec)
		gm1 := &nom.Momentum{
			Version:         1,
			ChainIdentifier: 1,
			Height:          1,
			TimestampUnix:   1700000000,
			ChangesHash:     p1.PatchHash(),
			PublicKey:       pillarKP0.PublicKeyV1(),
		}
		gm1.Hash = gm1.ComputeHash()
		gs1, _ := pillarKP0.SignV1(gm1.Hash[:])
		gm1.Signature = gs1
		if err := mpFault.AddMomentumTransaction(&chain.MomentumTransaction{
			Detailed: &nom.DetailedMomentum{Momentum: gm1},
			Changes:  p1,
		}); err != nil {
			t.Fatalf("add gm1: %v", err)
		}

		p2 := storage.NewPatch()
		mutatePatch(p2)
		gm2 := &nom.Momentum{
			Version:         1,
			ChainIdentifier: 1,
			PreviousHash:    gm1.Hash,
			Height:          2,
			TimestampUnix:   1700000010,
			ChangesHash:     p2.PatchHash(),
			PublicKey:       pillarKP0.PublicKeyV1(),
		}
		gm2.Hash = gm2.ComputeHash()
		gs2, _ := pillarKP0.SignV1(gm2.Hash[:])
		gm2.Signature = gs2
		if err := mpFault.AddMomentumTransaction(&chain.MomentumTransaction{
			Detailed: &nom.DetailedMomentum{Momentum: gm2},
			Changes:  p2,
		}); err != nil {
			t.Fatalf("add gm2: %v", err)
		}
		switch failMode {
		case "io_err":
			var h2Key [9]byte
			h2Key[0] = chain.PrefixEntryByHeight
			binary.BigEndian.PutUint64(h2Key[1:9], 2)
			suf := h2Key[:]
			faultEng.failSuffix.Store(&suf)
			defer faultEng.failSuffix.Store(nil)
		case "not_found":
			var h2Key [9]byte
			h2Key[0] = chain.PrefixEntryByHeight
			binary.BigEndian.PutUint64(h2Key[1:9], 2)
			suf := h2Key[:]
			faultEng.failNotFoundSuffix.Store(&suf)
			defer faultEng.failNotFoundSuffix.Store(nil)
		}

		probeCfg := cfgRotLive.Clone()
		probeNode := &Node{
			cfg:          probeCfg,
			momentumPool: mpFault,
			walletMgr:    wallet.NewManager(t.TempDir()),
		}
		if err := probeNode.initProducerKey(); err == nil {
			t.Fatalf("expected initProducerKey to fail closed (failMode=%q), but succeeded with signer alg=0x%02x",
				failMode, probeNode.producerSigner.AlgID())
		}
	}

	seedPendingRot := func(p2 *storage.Patch) {
		pendRec, _ := chain.EncodeAuthRecord(chain.AuthRecord{
			ActiveAlgId:            crypto.AlgMLDSA44,
			ActivePublicKey:        rotatedPQ2.PublicKeyWire()[1:],
			ActivePubKeyHash:       crypto.SHA3256(rotatedPQ2.PublicKeyWire()),
			PendingAlgId:           crypto.AlgMLDSA44,
			PendingPublicKey:       rotatedPQ2.PublicKeyWire()[1:],
			PendingEffectiveHeight: 3,
			RotationNonce:          2,
		})
		p2.Put(fullKey, pendRec)
	}
	// Case A1: FrontierHeader I/O failure at height 2 when pending rotation promotes index-2 key at height 3!
	faultProdNode(seedPendingRot, "io_err")
	// Case A2: Missing FrontierHeader (storage.ErrNotFound) at height 2!
	faultProdNode(seedPendingRot, "not_found")
	// Case B: Corrupt/unreadable AuthRecord bytes in AuthRegistryContract storage!
	faultProdNode(func(p2 *storage.Patch) {
		p2.Put(fullKey, []byte{0xde, 0xad})
	}, "none")
}

type nodeTier4FaultEngine struct {
	inner              storage.KVEngine
	failSuffix         atomic.Pointer[[]byte]
	failNotFoundSuffix atomic.Pointer[[]byte]
}

type nodeTier4FaultSnapshot struct {
	inner storage.KVSnapshot
	eng   *nodeTier4FaultEngine
}

func (e *nodeTier4FaultEngine) shouldFail(key []byte) bool {
	suf := e.failSuffix.Load()
	return suf != nil && len(*suf) > 0 && bytes.HasSuffix(key, *suf)
}

func (e *nodeTier4FaultEngine) shouldFailNotFound(key []byte) bool {
	suf := e.failNotFoundSuffix.Load()
	return suf != nil && len(*suf) > 0 && bytes.HasSuffix(key, *suf)
}

func (e *nodeTier4FaultEngine) Get(key []byte) ([]byte, io.Closer, error) {
	if e.shouldFail(key) {
		return nil, nil, errors.New("injected node tier4 kv read failure")
	}
	if e.shouldFailNotFound(key) {
		return nil, nil, storage.ErrNotFound
	}
	return e.inner.Get(key)
}

func (e *nodeTier4FaultEngine) NewIter(l, u []byte) (storage.KVIterator, error) {
	return e.inner.NewIter(l, u)
}

func (e *nodeTier4FaultEngine) NewSnapshot() storage.KVSnapshot {
	return &nodeTier4FaultSnapshot{inner: e.inner.NewSnapshot(), eng: e}
}

func (e *nodeTier4FaultEngine) NewBatch() storage.KVBatch       { return e.inner.NewBatch() }
func (e *nodeTier4FaultEngine) Compact(start, end []byte) error { return e.inner.Compact(start, end) }
func (e *nodeTier4FaultEngine) Flush() error                    { return e.inner.Flush() }
func (e *nodeTier4FaultEngine) Close() error                    { return e.inner.Close() }
func (s *nodeTier4FaultSnapshot) Close() error                  { return s.inner.Close() }
func (s *nodeTier4FaultSnapshot) NewIter(l, u []byte) (storage.KVIterator, error) {
	return s.inner.NewIter(l, u)
}
func (s *nodeTier4FaultSnapshot) Get(key []byte) ([]byte, io.Closer, error) {
	if s.eng.shouldFail(key) {
		return nil, nil, errors.New("injected node tier4 snapshot read failure")
	}
	if s.eng.shouldFailNotFound(key) {
		return nil, nil, storage.ErrNotFound
	}
	return s.inner.Get(key)
}
