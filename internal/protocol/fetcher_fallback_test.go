package protocol

import (
	"errors"
	"slices"
	"testing"

	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/p2p"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/vmerr"
)

// Tests for asking another announcer after a peer served a bad body on request.
// The momentum hash does not commit to the v2 witnesses of the account blocks,
// so a bad body says nothing about the hash. As in fetcher_held_test.go the
// Fetcher is not started.

func rejectedBody(server p2p.NodeID) error {
	return &SideChainRejected{OriginPeer: server, Cause: vmerr.UncommittedBodyError(errors.New("bad witness"))}
}

// serve hands the Fetcher dm as server's answer to a request.
func (h *notifyHarness) serve(t *testing.T, server p2p.NodeID, dm *nom.DetailedMomentum) {
	t.Helper()
	requested, _ := h.f.Filter(server, []*nom.DetailedMomentum{dm}, nil)
	if len(requested) != 1 {
		t.Fatalf("Filter matched %d momentums, want 1", len(requested))
	}
	if ok, err := h.f.EnqueueRequested(server, requested[0]); !ok || err != nil {
		t.Fatalf("EnqueueRequested = (%v, %v)", ok, err)
	}
}

func TestFetcherAsksNextAnnouncerAfterBadBody(t *testing.T) {
	bad, honest, late := notifyTestPeer(1), notifyTestPeer(2), notifyTestPeer(3)
	h := newNotifyHarness(t)
	var dropped []p2p.NodeID
	h.f.cfg.DropPeer = func(p p2p.NodeID, _ p2p.DiscReason) {
		dropped = append(dropped, p)
		h.f.UnregisterPeer(p)
	}
	dm := heldTestMomentum(1)
	x := dm.Momentum.Hash
	if n := h.f.Notify(bad, []types.Hash{x}); n != 1 {
		t.Fatalf("Notify = %d, want 1", n)
	}
	h.f.Notify(honest, []types.Hash{x})
	h.serve(t, bad, dm)

	// While the copy is queued, further announcers join, but not its server.
	if n := h.f.Notify(late, []types.Hash{x}); n != 0 {
		t.Fatalf("Notify while queued = %d, want 0", n)
	}
	h.f.Notify(bad, []types.Hash{x})
	if h.tracked(x) || h.announcedBy(honest) != 0 || h.announcedBy(late) != 0 {
		t.Fatal("a fallback is charged before it is asked")
	}
	if got := h.f.queuedByHash[x].fallbacks; !slices.Equal(got, []p2p.NodeID{honest, late}) {
		t.Fatalf("%d fallbacks, want the two other announcers", len(got))
	}
	if got := h.requestedFrom(honest, 0); len(got) != 0 {
		t.Fatalf("%d requests while the copy is queued, want 0", len(got))
	}

	h.importNext(t, rejectedBody(bad))
	h.expectAnnouncers(t, x, honest, late)
	if !slices.Equal(dropped, []p2p.NodeID{bad}) {
		t.Fatalf("dropped %d peers, want the server only", len(dropped))
	}
	if got := h.requestedFrom(honest, 0); !slices.Equal(got, []types.Hash{x}) {
		t.Fatalf("requested %d hashes from the next announcer, want 1", len(got))
	}

	// The honest copy imports, which ends the fetch.
	h.serve(t, honest, dm)
	h.canonical[x] = true
	h.importNext(t, nil)
	if h.tracked(x) || h.announcedBy(honest) != 0 || h.announcedBy(late) != 0 {
		t.Fatal("the fetch goes on after the momentum was imported")
	}
	if got := h.requestedFrom(late, 0); len(got) != 0 {
		t.Fatalf("%d requests to an announcer that was not needed, want 0", len(got))
	}
}

// A verdict on the hash, or a failure that is nobody's fault, ends the fetch.
// Asking on would hold the rejection of the hash against honest announcers.
func TestFetcherAsksNobodyWhenTheHashIsRejected(t *testing.T) {
	server, other := notifyTestPeer(1), notifyTestPeer(2)
	header := &nom.Momentum{Version: 1, Height: 5, PreviousHash: notifyTestHash(9)}
	header.Hash = header.ComputeHash()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"rejected before", &SideChainRejected{OriginPeer: server, Cause: ErrBatchRejectedCandidate}},
		{"invalid header", &SideChainRejected{OriginPeer: server, Cause: vmerr.ErrMTimestampNotIncreasing}},
		{"local failure", errHeldImport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if rej, ok := IsSideChainRejected(tc.err); ok && tc.name == "invalid header" &&
				!shouldBlacklistMomentumHash(header, rej.Cause) {
				t.Fatal("the cause does not condemn the hash")
			}
			h := newNotifyHarness(t)
			dm := &nom.DetailedMomentum{Momentum: header}
			h.f.Notify(server, []types.Hash{header.Hash})
			h.f.Notify(other, []types.Hash{header.Hash})
			h.serve(t, server, dm)
			h.importNext(t, tc.err)
			if got := h.requestedFrom(other, 0); len(got) != 0 {
				t.Fatalf("%d requests to another announcer, want 0", len(got))
			}
			if h.tracked(header.Hash) || h.announcedBy(other) != 0 {
				t.Fatal("the hash is still tracked")
			}
		})
	}
}

// An unsolicited copy that fails while a requested one is still queued behind it
// must not get a fallback asked: the requested copy may be good.
func TestFetcherFallbackWaitsForTheRequestedCopy(t *testing.T) {
	server, other := notifyTestPeer(1), notifyTestPeer(2)
	h := newNotifyHarness(t)
	dm := heldTestMomentum(1)
	x := dm.Momentum.Hash
	h.f.Notify(server, []types.Hash{x})
	h.f.Notify(other, []types.Hash{x})
	h.enqueueUnsolicited(t, dm)
	h.serve(t, server, dm)

	h.importNext(t, errHeldImport)
	if got := h.requestedFrom(other, 0); len(got) != 0 {
		t.Fatalf("%d requests while the requested copy is queued, want 0", len(got))
	}
	h.importNext(t, rejectedBody(server))
	if got := h.requestedFrom(other, 0); !slices.Equal(got, []types.Hash{x}) {
		t.Fatalf("requested %d hashes after both copies failed, want 1", len(got))
	}
}

// A replaced announcer may answer late. The current one is then asked again,
// unless its own time was up.
func TestFetcherKeepsCurrentAnnouncerWhenAnotherServes(t *testing.T) {
	slow, current := notifyTestPeer(1), notifyTestPeer(2)
	for _, expired := range []bool{false, true} {
		h := newNotifyHarness(t)
		dm := heldTestMomentum(1)
		x := dm.Momentum.Hash
		h.f.Notify(slow, []types.Hash{x})
		h.f.Notify(current, []types.Hash{x})
		h.advance(FetcherAnnounceFetchTimeout)
		h.f.pruneExpiredAnnounces() // hands the fetch to current
		calls := h.requestCalls()
		if expired {
			h.advance(FetcherAnnounceFetchTimeout)
		}
		h.serve(t, slow, dm)
		h.importNext(t, rejectedBody(slow))
		want := 1
		if expired {
			want = 0
		}
		if got := h.requestCalls() - calls; got != want {
			t.Fatalf("expired=%v: %d further requests, want %d", expired, got, want)
		}
		if got := h.announcedBy(current); got != want {
			t.Fatalf("expired=%v: announcer is charged for %d hashes, want %d", expired, got, want)
		}
	}
}

// The Downloader may claim a momentum while a copy of it is queued.
func TestFetcherFallbackEndsWhenClaimed(t *testing.T) {
	server, other := notifyTestPeer(1), notifyTestPeer(2)
	h := newNotifyHarness(t)
	dm := heldTestMomentum(1)
	x := dm.Momentum.Hash
	h.f.Notify(server, []types.Hash{x})
	h.f.Notify(other, []types.Hash{x})
	h.serve(t, server, dm)
	h.f.Filter(notifyTestPeer(3), []*nom.DetailedMomentum{dm}, map[types.Hash]struct{}{x: {}})
	h.importNext(t, rejectedBody(server))
	if h.tracked(x) || h.announcedBy(other) != 0 || len(h.requestedFrom(other, 0)) != 0 {
		t.Fatal("the fetch goes on after the Downloader claimed the momentum")
	}
}

// Fallbacks are bounded, forget peers that leave and respect the allowance.
func TestFetcherFallbackBounds(t *testing.T) {
	h := newNotifyHarness(t)
	dm := heldTestMomentum(1)
	x := dm.Momentum.Hash
	server, full := notifyTestPeer(1), notifyTestPeer(2)
	h.f.Notify(server, []types.Hash{x})
	h.serve(t, server, dm)
	h.f.Notify(full, []types.Hash{x})
	for i := range FetcherMaxAnnouncersPerHash + 3 {
		h.f.Notify(notifyTestPeer(uint64(10+i)), []types.Hash{x})
	}
	if got := len(h.f.queuedByHash[x].fallbacks); got != FetcherMaxAnnouncersPerHash {
		t.Fatalf("%d fallbacks, want %d", got, FetcherMaxAnnouncersPerHash)
	}
	h.f.UnregisterPeer(notifyTestPeer(10))
	filler := make([]types.Hash, FetcherMaxAnnouncesPerPeer)
	for i := range filler {
		filler[i] = notifyTestHash(uint64(5000 + i))
	}
	h.f.Notify(full, filler)
	h.importNext(t, rejectedBody(server))
	h.expectAnnouncers(t, x, notifyTestPeer(11), notifyTestPeer(12), notifyTestPeer(13))
	if got := h.announcedBy(full); got != FetcherMaxAnnouncesPerPeer {
		t.Fatalf("a peer at its allowance is charged for %d hashes, want %d", got, FetcherMaxAnnouncesPerPeer)
	}
}
