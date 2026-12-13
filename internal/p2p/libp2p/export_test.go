package libp2p

import (
	"context"

	"github.com/libp2p/go-libp2p/core/peer"
)

// DialAddrInfoForTest runs dialAddrInfo synchronously for external package tests
// (intended for rejected dials; admitted dials block inside lp.run()).
func DialAddrInfoForTest(ctx context.Context, s *Libp2pServer, raw string) error {
	ai, err := peer.AddrInfoFromString(raw)
	if err != nil {
		return err
	}
	return s.dialAddrInfo(ctx, *ai)
}

// SetBootstrapForTest sets s.bootstrapInfos under s.mu after Start so tests can
// stage an already-connected PQ peer before exercising bootstrap maintenance.
func SetBootstrapForTest(s *Libp2pServer, raws ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var self peer.ID
	if s.host != nil {
		self = s.host.ID()
	}
	s.bootstrapInfos = mergeAddrInfosByID(s.parsePeerAddrList(raws, self, "bootstrap-test"))
}

// MaintainPeersOnceForTest executes one outbound maintenance pass synchronously.
func MaintainPeersOnceForTest(ctx context.Context, s *Libp2pServer) {
	s.maintainPeersOnce(ctx)
}

// DialingPeerCountForTest returns the current number of active auto-dial claims.
func DialingPeerCountForTest(s *Libp2pServer) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.dialingPeers)
}
