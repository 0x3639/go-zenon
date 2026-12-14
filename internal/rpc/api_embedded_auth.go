package rpc

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/pow"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/contracts/auth_registry"
	"github.com/zenon-network/go-zenon/internal/vm/vmerr"
)

type rpcAuthInfo struct {
	Address                string           `json:"address"`
	HasRecord              bool             `json:"hasRecord"`
	ActiveAlgId            uint8            `json:"activeAlgId"`
	ActivePublicKey        NullableB64Bytes `json:"activePublicKey"`
	ActivePubKeyHash       string           `json:"activePubKeyHash"`
	PendingAlgId           uint8            `json:"pendingAlgId"`
	PendingPublicKey       NullableB64Bytes `json:"pendingPublicKey"`
	PendingEffectiveHeight uint64           `json:"pendingEffectiveHeight"`
	RotationNonce          uint64           `json:"rotationNonce"`
	CachedPublicKey        NullableB64Bytes `json:"cachedPublicKey"`
	PublicKeyCached        bool             `json:"publicKeyCached"`
	FrontierHeight         uint64           `json:"frontierHeight"`
	GenesisHash            string           `json:"genesisHash"`
	ChainIdentifier        uint64           `json:"chainIdentifier"`
}

type rpcExposureStatus struct {
	Address             string           `json:"address"`
	Status              string           `json:"status"`
	HasExposedPublicKey bool             `json:"hasExposedPublicKey"`
	ExpectedPublicKey   NullableB64Bytes `json:"expectedPublicKey"`
	FrontierHeight      uint64           `json:"frontierHeight"`
	GenesisHash         string           `json:"genesisHash"`
	ChainIdentifier     uint64           `json:"chainIdentifier"`
}

type rpcAuthSecurityInfo struct {
	ContractAddress                                  string `json:"contractAddress"`
	StateRootSporkActive                             bool   `json:"stateRootSporkActive"`
	PQAccountsSporkActive                            bool   `json:"pqAccountsSporkActive"`
	LegacyCryptoSunsetSporkActive                    bool   `json:"legacyCryptoSunsetSporkActive"`
	NextInclusionStateRootSporkActive                bool   `json:"nextInclusionStateRootSporkActive"`
	NextInclusionPQAccountsSporkActive               bool   `json:"nextInclusionPQAccountsSporkActive"`
	NextInclusionLegacyCryptoSunsetSporkActive       bool   `json:"nextInclusionLegacyCryptoSunsetSporkActive"`
	NextContractReceiveLegacyCryptoSunsetSporkActive bool   `json:"nextContractReceiveLegacyCryptoSunsetSporkActive"`
	FrontierHeight                                   uint64 `json:"frontierHeight"`
	GenesisHash                                      string `json:"genesisHash"`
	ChainIdentifier                                  uint64 `json:"chainIdentifier"`
}

func resolveChainContextMeta(b *Backend, ms *chain.MomentumStore) (frontierHeight uint64, genesisHash types.Hash, chainID uint64, err error) {
	chainID = b.params().ChainIdentifier()
	frontier, fErr := ms.FrontierHeaderChecked()
	if fErr != nil {
		return 0, types.ZeroHash, 0, fErr
	}
	if frontier != nil {
		frontierHeight = frontier.Height
		if frontier.ChainIdentifier != 0 {
			chainID = frontier.ChainIdentifier
		}
	}
	genesisHash, err = auth_registry.ResolveGenesisHashChecked(ms, b.params())
	if err != nil {
		return 0, types.ZeroHash, 0, err
	}
	return frontierHeight, genesisHash, chainID, nil
}

func registerEmbeddedAuthAPI(d *Dispatcher, b *Backend) {
	d.RegisterModule("embedded.auth")

	// 1. embedded.auth.getAuthInfo([address])
	d.RegisterMethod("embedded.auth.getAuthInfo", func(_ context.Context, raw json.RawMessage) (any, error) {
		params, err := decodeParams(raw, 1, 1)
		if err != nil {
			return nil, err
		}
		addr, err := decodeAddressArg(params, 0)
		if err != nil {
			return nil, err
		}
		ms, rel, err := requireMomentumStore(b)
		if err != nil {
			return nil, err
		}
		defer rel()

		frontierH, genHash, chainID, err := resolveChainContextMeta(b, ms)
		if err != nil {
			return nil, err
		}

		out := &rpcAuthInfo{
			Address:          addr.String(),
			ActivePubKeyHash: types.ZeroHash.String(),
			FrontierHeight:   frontierH,
			GenesisHash:      genHash.String(),
			ChainIdentifier:  chainID,
		}

		if cachedPK, ok, cErr := ms.GetAccountStore(addr).GetCachedPublicKey(); cErr != nil {
			return nil, cErr
		} else if ok && len(cachedPK) > 0 {
			out.CachedPublicKey = NullableB64Bytes(cachedPK)
			out.PublicKeyCached = true
		}
		if !out.PublicKeyCached && b != nil && b.AccountPool != nil {
			if frontAS, relAS := b.AccountPool.GetFrontierAccountStore(addr); frontAS != nil {
				cachedPK, ok, cErr := frontAS.GetCachedPublicKey()
				relAS()
				if cErr != nil {
					return nil, cErr
				}
				if ok && len(cachedPK) > 0 {
					out.CachedPublicKey = NullableB64Bytes(cachedPK)
					out.PublicKeyCached = true
				}
			}
		}

		// Evaluate active state as seen by the next inclusion height (frontierH + 1),
		// matching embedded.plasma.getRequiredPoWForAccountBlock so CLI PoP commands
		// submitted right after a rotation's ContractReceive bind the promoted active key.
		nextIncH := frontierH + 1
		if frontierH == 0 {
			nextIncH = 1
		}
		eff, exists, err := ms.EffectiveAuthRecordAt(addr, nextIncH)
		if err != nil {
			return nil, err
		}
		if exists {
			out.HasRecord = true
			if eff.HasActiveKey() {
				out.PublicKeyCached = true
			}
			out.ActiveAlgId = eff.ActiveAlgId
			out.ActivePublicKey = NullableB64Bytes(eff.ActivePublicKey)
			out.ActivePubKeyHash = eff.ActivePubKeyHash.String()
			out.PendingAlgId = eff.PendingAlgId
			out.PendingPublicKey = NullableB64Bytes(eff.PendingPublicKey)
			out.PendingEffectiveHeight = eff.PendingEffectiveHeight
			out.RotationNonce = eff.RotationNonce
		}

		return out, nil
	})

	// 2. embedded.auth.getExposureStatus([address])
	d.RegisterMethod("embedded.auth.getExposureStatus", func(_ context.Context, raw json.RawMessage) (any, error) {
		params, err := decodeParams(raw, 1, 1)
		if err != nil {
			return nil, err
		}
		addr, err := decodeAddressArg(params, 0)
		if err != nil {
			return nil, err
		}
		ms, rel, err := requireMomentumStore(b)
		if err != nil {
			return nil, err
		}
		defer rel()

		frontierH, genHash, chainID, err := resolveChainContextMeta(b, ms)
		if err != nil {
			return nil, err
		}

		out := &rpcExposureStatus{
			Address:         addr.String(),
			FrontierHeight:  frontierH,
			GenesisHash:     genHash.String(),
			ChainIdentifier: chainID,
		}
		if types.IsPQUserAddress(addr) {
			out.Status = "pq_native"
			return out, nil
		}
		if addr[0] != types.UserAddrByte {
			out.Status = "non_user"
			return out, nil
		}

		vctx, err := b.contractVmContext(ms, types.AuthRegistryContract)
		if err != nil {
			return nil, err
		}
		hasExp, pk, err := auth_registry.ResolveLegacyEd25519Exposure(ms, vctx, addr)
		if err != nil {
			if errors.Is(err, vmerr.ErrAuthUnknownExposure) {
				out.Status = "unknown"
				return out, nil
			}
			return nil, err
		}
		if hasExp == 1 {
			out.Status = "exposed"
			out.HasExposedPublicKey = true
			cp := make([]byte, len(pk))
			copy(cp, pk[:])
			out.ExpectedPublicKey = NullableB64Bytes(cp)
		} else {
			out.Status = "unexposed"
		}
		return out, nil
	})

	// 3. embedded.auth.getSecurityInfo([])
	d.RegisterMethod("embedded.auth.getSecurityInfo", func(_ context.Context, raw json.RawMessage) (any, error) {
		if _, err := decodeParams(raw, 0, 0); err != nil {
			return nil, err
		}
		ms, rel, err := requireMomentumStore(b)
		if err != nil {
			return nil, err
		}
		defer rel()

		frontierH, genHash, chainID, err := resolveChainContextMeta(b, ms)
		if err != nil {
			return nil, err
		}
		frontierMask, err := ms.SporkMaskAtHeight(frontierH, b.params())
		if err != nil {
			return nil, err
		}
		nextIncH := frontierH + 1
		if frontierH == 0 {
			nextIncH = 1
		}
		nextIncMask, err := ms.SporkMaskAtHeight(nextIncH, b.params())
		if err != nil {
			return nil, err
		}
		nextRecvMask, err := ms.SporkMaskAtHeight(nextIncH+1, b.params())
		if err != nil {
			return nil, err
		}

		return &rpcAuthSecurityInfo{
			ContractAddress:                                  types.AuthRegistryContract.String(),
			StateRootSporkActive:                             (frontierMask & uint64(pow.SporkBitStateRoot)) != 0,
			PQAccountsSporkActive:                            (frontierMask & uint64(pow.SporkBitPQAccounts)) != 0,
			LegacyCryptoSunsetSporkActive:                    (frontierMask & uint64(pow.SporkBitLegacyCryptoSunset)) != 0,
			NextInclusionStateRootSporkActive:                (nextIncMask & uint64(pow.SporkBitStateRoot)) != 0,
			NextInclusionPQAccountsSporkActive:               (nextIncMask & uint64(pow.SporkBitPQAccounts)) != 0,
			NextInclusionLegacyCryptoSunsetSporkActive:       (nextIncMask & uint64(pow.SporkBitLegacyCryptoSunset)) != 0,
			NextContractReceiveLegacyCryptoSunsetSporkActive: (nextRecvMask & uint64(pow.SporkBitLegacyCryptoSunset)) != 0,
			FrontierHeight:                                   frontierH,
			GenesisHash:                                      genHash.String(),
			ChainIdentifier:                                  chainID,
		}, nil
	})
}
