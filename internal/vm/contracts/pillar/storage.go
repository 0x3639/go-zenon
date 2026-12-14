// Package pillar implements the PillarContract embedded contract
// (z1qxemdeddedxpyllarxxxxxxxxxxxxxxxsy3fmg) per spec/06 §3.
package pillar

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/codec/abi"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/storage"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/abi_common"
	"github.com/zenon-network/go-zenon/internal/vm/vmerr"
)

// PillarType enumerates Pillar registration types (spec/06 §3.1).
const (
	PillarTypeLegacy uint8 = 1
	PillarTypeNormal uint8 = 2
)

// PillarContract storage key prefixes inside [0x04] (spec/06 §3.1).
// CRITICAL ENDIANNESS RULE (spec/06 §3.1, spec/10 §3 #6):
//   - 0x05 pillarEpochHistory uses LITTLE-ENDIAN uint64 epoch + raw unhashed name.
//   - 0x06 pillarEpochTerms   uses BIG-ENDIAN    uint64 effectiveEpoch + SHA3_256(name).
const (
	PrefixPillarInfo                   byte = 0x01 // [0x01] || SHA3_256(name)[32] (33B)
	PrefixProducingPillarName          byte = 0x02 // [0x02] || producingAddr[20] (21B, never deleted)
	PrefixLegacyPillarEntry            byte = 0x03 // [0x03] || keyIdHash[32] (33B, deleted when 0)
	PrefixDelegationInfo               byte = 0x04 // [0x04] || backerAddr[20] (21B, deleted on Undelegate)
	PrefixPillarEpochHistory           byte = 0x05 // [0x05] || le_u64(epoch) || raw_bytes(name)
	PrefixPillarEpochTerms             byte = 0x06 // [0x06] || SHA3_256(name)[32] || be_u64(effectiveEpoch) (41B)
	PrefixStakePillarName              byte = 0x07 // [0x07] || stakeAddr[20] (21B, Spork #9+ D-0 uniqueness)
	PrefixPillarProtocolVersion        byte = 0x08 // [0x08] || SHA3_256(name)[32] (33B, Spork #9+ D-2 readiness)
	PrefixPillarConsensusKeys          byte = 0x09 // [0x09] || SHA3_256(name)[32] (33B, Spork #9+ D-2 Phase 1B keys)
	PrefixPillarProtocolVersionHistory byte = 0x0a // [0x0a] || SHA3_256(name)[32] (33B, Spork #9+ multi-step readiness history)

	// DomainPillarConsensusKeysV1 is the BoundSigningDigest & PoP domain context for SetConsensusKeys (D-2).
	DomainPillarConsensusKeysV1 = "zenon-pillar-keys:v1"
)

// Canonical 4-byte FIPS-202 SHA3-256 method selectors for PillarContract (spec/06 §3.1, ZNN-IMP-PQ-V1 D-0/D-2).
var (
	SelectorRegister              = [4]byte{0x64, 0x4d, 0xe9, 0x27} // Register(string,address,address,uint8,uint8)
	SelectorRegisterLegacy        = [4]byte{0xe4, 0x58, 0x82, 0x07} // RegisterLegacy(string,address,address,uint8,uint8,string,string)
	SelectorUpdatePillar          = [4]byte{0xde, 0x0a, 0xe3, 0x4b} // UpdatePillar(string,address,address,uint8,uint8)
	SelectorRevoke                = [4]byte{0x95, 0x63, 0x13, 0x06} // Revoke(string)
	SelectorDelegate              = [4]byte{0x7c, 0x2d, 0x5d, 0x6e} // Delegate(string)
	SelectorUndelegate            = [4]byte{0x7e, 0x89, 0x52, 0xc8} // Undelegate()
	SelectorDepositQsr            = abi_common.SelectorDepositQsr   // 0xd49577f4
	SelectorWithdrawQsr           = abi_common.SelectorWithdrawQsr  // 0xb3d658fd
	SelectorCollectReward         = abi_common.SelectorCollectReward
	SelectorUpdate                = abi_common.SelectorUpdate
	SelectorSetMaxProtocolVersion = [4]byte{0xc8, 0x07, 0xdc, 0x32} // SetMaxProtocolVersion(uint16) (Spork #9+)
	SelectorSetConsensusKeys      = [4]byte{0xeb, 0xbc, 0xd5, 0x86} // SetConsensusKeys(uint8,bytes,bytes,bytes,bytes,bytes,bytes) (Spork #9+)
	SelectorTransferStakeAddress  = [4]byte{0x64, 0x1e, 0x59, 0x45} // TransferStakeAddress(string,address) (Spork #9+)
)

const (
	swapSigHeader       = "Zenon secp256k1 signature:" // 26 bytes = 0x1a
	legacyPillarMsgPref = "ZNN swap retrieve legacy pillar "
)

var pillarNameRegex = regexp.MustCompile(`^([a-zA-Z0-9]+[-._]?)*[a-zA-Z0-9]$`)

const pillarABISchemaJSON = `[
	{"type":"function","name":"Register","inputs":[
		{"name":"name","type":"string"},
		{"name":"producerAddress","type":"address"},
		{"name":"rewardAddress","type":"address"},
		{"name":"giveBlockRewardPercentage","type":"uint8"},
		{"name":"giveDelegateRewardPercentage","type":"uint8"}
	]},
	{"type":"function","name":"RegisterLegacy","inputs":[
		{"name":"name","type":"string"},
		{"name":"producerAddress","type":"address"},
		{"name":"rewardAddress","type":"address"},
		{"name":"giveBlockRewardPercentage","type":"uint8"},
		{"name":"giveDelegateRewardPercentage","type":"uint8"},
		{"name":"publicKey","type":"string"},
		{"name":"signature","type":"string"}
	]},
	{"type":"function","name":"UpdatePillar","inputs":[
		{"name":"name","type":"string"},
		{"name":"producerAddress","type":"address"},
		{"name":"rewardAddress","type":"address"},
		{"name":"giveBlockRewardPercentage","type":"uint8"},
		{"name":"giveDelegateRewardPercentage","type":"uint8"}
	]},
	{"type":"function","name":"Revoke","inputs":[
		{"name":"name","type":"string"}
	]},
	{"type":"function","name":"Delegate","inputs":[
		{"name":"name","type":"string"}
	]},
	{"type":"function","name":"Undelegate","inputs":[]},
	{"type":"function","name":"DepositQsr","inputs":[]},
	{"type":"function","name":"WithdrawQsr","inputs":[]},
	{"type":"function","name":"CollectReward","inputs":[]},
	{"type":"function","name":"Update","inputs":[]},
	{"type":"function","name":"SetMaxProtocolVersion","inputs":[
		{"name":"maxVersion","type":"uint16"}
	]},
	{"type":"function","name":"SetConsensusKeys","inputs":[
		{"name":"consensusAlgId","type":"uint8"},
		{"name":"consensusPubKey","type":"bytes"},
		{"name":"xmssDagRoot","type":"bytes"},
		{"name":"xmssQcRoot","type":"bytes"},
		{"name":"mlkem768PubKey","type":"bytes"},
		{"name":"transportMldsa44PubKey","type":"bytes"},
		{"name":"popSignature","type":"bytes"}
	]},
	{"type":"function","name":"TransferStakeAddress","inputs":[
		{"name":"name","type":"string"},
		{"name":"newStakeAddress","type":"address"}
	]},
	{"type":"variable","name":"pillarInfo","inputs":[
		{"name":"name","type":"string"},
		{"name":"blockProducingAddress","type":"address"},
		{"name":"rewardWithdrawAddress","type":"address"},
		{"name":"stakeAddress","type":"address"},
		{"name":"amount","type":"uint256"},
		{"name":"registrationTime","type":"int64"},
		{"name":"revokeTime","type":"int64"},
		{"name":"giveBlockRewardPercentage","type":"uint8"},
		{"name":"giveDelegateRewardPercentage","type":"uint8"},
		{"name":"pillarType","type":"uint8"}
	]},
	{"type":"variable","name":"producingPillarName","inputs":[
		{"name":"name","type":"string"}
	]},
	{"type":"variable","name":"LegacyPillarEntry","inputs":[
		{"name":"pillarCount","type":"uint8"}
	]},
	{"type":"variable","name":"delegationInfo","inputs":[
		{"name":"name","type":"string"}
	]},
	{"type":"variable","name":"pillarEpochHistory","inputs":[
		{"name":"giveBlockRewardPercentage","type":"uint8"},
		{"name":"giveDelegateRewardPercentage","type":"uint8"},
		{"name":"producedBlockNum","type":"int32"},
		{"name":"expectedBlockNum","type":"int32"},
		{"name":"weight","type":"uint256"}
	]},
	{"type":"variable","name":"pillarEpochTerms","inputs":[
		{"name":"giveBlockRewardPercentage","type":"uint8"},
		{"name":"giveDelegateRewardPercentage","type":"uint8"}
	]},
	{"type":"variable","name":"stakePillarName","inputs":[
		{"name":"name","type":"string"}
	]},
	{"type":"variable","name":"pillarProtocolVersion","inputs":[
		{"name":"maxVersion","type":"uint16"},
		{"name":"updatedEpoch","type":"uint64"},
		{"name":"prevVersion","type":"uint16"},
		{"name":"prevUpdatedEpoch","type":"uint64"}
	]},
	{"type":"variable","name":"pillarProtocolVersionHistory","inputs":[
		{"name":"versions","type":"uint16[]"},
		{"name":"updatedEpochs","type":"uint64[]"}
	]},
	{"type":"variable","name":"pillarConsensusKeys","inputs":[
		{"name":"consensusAlgId","type":"uint8"},
		{"name":"consensusPubKey","type":"bytes"},
		{"name":"xmssDagRoot","type":"bytes"},
		{"name":"xmssQcRoot","type":"bytes"},
		{"name":"mlkem768PubKey","type":"bytes"},
		{"name":"transportMldsa44PubKey","type":"bytes"}
	]}
]`

var pillarABIOnce = sync.OnceValue(func() abi.ABI {
	parsed, err := abi.ParseJSON([]byte(pillarABISchemaJSON))
	if err != nil {
		panic(fmt.Sprintf("pillar: invalid static ABI schema: %v", err))
	}
	return parsed
})

// ABI returns the immutable parsed ABI for PillarContract.
func ABI() abi.ABI {
	return pillarABIOnce()
}

// -----------------------------------------------------------------------------
// Storage Key Builders (spec/06 §3.1)
// -----------------------------------------------------------------------------

// PillarInfoKey builds [0x01] || SHA3_256(name)[32] (33 bytes).
func PillarInfoKey(name string) [1 + types.HashSize]byte {
	var k [1 + types.HashSize]byte
	k[0] = PrefixPillarInfo
	h := crypto.SHA3256([]byte(name))
	copy(k[1:], h[:])
	return k
}

// ProducingPillarNameKey builds [0x02] || producingAddr[20] (21 bytes).
func ProducingPillarNameKey(producingAddr types.Address) [1 + types.AddressSize]byte {
	var k [1 + types.AddressSize]byte
	k[0] = PrefixProducingPillarName
	copy(k[1:], producingAddr[:])
	return k
}

// LegacyPillarEntryKey builds [0x03] || keyIdHash[32] (33 bytes).
func LegacyPillarEntryKey(keyIdHash types.Hash) [1 + types.HashSize]byte {
	var k [1 + types.HashSize]byte
	k[0] = PrefixLegacyPillarEntry
	copy(k[1:], keyIdHash[:])
	return k
}

// DelegationInfoKey builds [0x04] || backerAddr[20] (21 bytes).
func DelegationInfoKey(backer types.Address) [1 + types.AddressSize]byte {
	var k [1 + types.AddressSize]byte
	k[0] = PrefixDelegationInfo
	copy(k[1:], backer[:])
	return k
}

// PillarEpochHistoryKey builds [0x05] || le_u64(epoch) || raw_bytes(name).
// CRITICAL CONSENSUS RULE (spec/06 §3.1): epoch is LITTLE-ENDIAN uint64 and
// name is appended as raw unhashed bytes.
func PillarEpochHistoryKey(epoch uint64, name string) []byte {
	k := make([]byte, 1+8+len(name))
	k[0] = PrefixPillarEpochHistory
	binary.LittleEndian.PutUint64(k[1:9], epoch)
	copy(k[9:], name)
	return k
}

// PillarEpochTermsPrefix builds [0x06] || SHA3_256(name)[32] (33 bytes).
func PillarEpochTermsPrefix(name string) [1 + types.HashSize]byte {
	var k [1 + types.HashSize]byte
	k[0] = PrefixPillarEpochTerms
	h := crypto.SHA3256([]byte(name))
	copy(k[1:], h[:])
	return k
}

// PillarEpochTermsKey builds [0x06] || SHA3_256(name)[32] || be_u64(effectiveEpoch) (41 bytes).
// CRITICAL CONSENSUS RULE (spec/06 §3.1): effectiveEpoch is BIG-ENDIAN uint64
// and name is hashed with SHA3-256.
func PillarEpochTermsKey(name string, effectiveEpoch uint64) [1 + types.HashSize + 8]byte {
	var k [1 + types.HashSize + 8]byte
	k[0] = PrefixPillarEpochTerms
	h := crypto.SHA3256([]byte(name))
	copy(k[1:1+types.HashSize], h[:])
	binary.BigEndian.PutUint64(k[1+types.HashSize:], effectiveEpoch)
	return k
}

// StakePillarNameKey builds [0x07] || stakeAddr[20] (21 bytes, Spork #9+ D-0).
func StakePillarNameKey(stakeAddr types.Address) [1 + types.AddressSize]byte {
	var k [1 + types.AddressSize]byte
	k[0] = PrefixStakePillarName
	copy(k[1:], stakeAddr[:])
	return k
}

// PillarProtocolVersionKey builds [0x08] || SHA3_256(name)[32] (33 bytes, Spork #9+ D-2).
func PillarProtocolVersionKey(name string) [1 + types.HashSize]byte {
	var k [1 + types.HashSize]byte
	k[0] = PrefixPillarProtocolVersion
	h := crypto.SHA3256([]byte(name))
	copy(k[1:], h[:])
	return k
}

// PillarConsensusKeysKey builds [0x09] || SHA3_256(name)[32] (33 bytes, Spork #9+ D-2).
func PillarConsensusKeysKey(name string) [1 + types.HashSize]byte {
	var k [1 + types.HashSize]byte
	k[0] = PrefixPillarConsensusKeys
	h := crypto.SHA3256([]byte(name))
	copy(k[1:], h[:])
	return k
}

// PillarProtocolVersionHistoryKey builds [0x0a] || SHA3_256(name)[32] (33 bytes, Spork #9+ T2-02).
func PillarProtocolVersionHistoryKey(name string) [1 + types.HashSize]byte {
	var k [1 + types.HashSize]byte
	k[0] = PrefixPillarProtocolVersionHistory
	h := crypto.SHA3256([]byte(name))
	copy(k[1:], h[:])
	return k
}

// -----------------------------------------------------------------------------
// Typed Storage Records & CRUD Helpers (spec/06 §3.1)
// -----------------------------------------------------------------------------

// PillarInfo represents [0x01] || SHA3_256(name) -> pillarInfo(...).
type PillarInfo struct {
	Name                         string
	BlockProducingAddress        types.Address
	RewardWithdrawAddress        types.Address
	StakeAddress                 types.Address
	Amount                       common.Uint256
	RegistrationTime             int64
	RevokeTime                   int64
	GiveBlockRewardPercentage    uint8
	GiveDelegateRewardPercentage uint8
	PillarType                   uint8
}

// IsActive reports whether the pillar is currently active (RevokeTime == 0).
func (p *PillarInfo) IsActive() bool {
	return p != nil && p.RevokeTime == 0
}

// LegacyPillarEntry represents [0x03] || keyIdHash -> LegacyPillarEntry(uint8 pillarCount).
type LegacyPillarEntry struct {
	KeyIdHash   types.Hash
	PillarCount uint8
}

// PillarEpochHistory represents [0x05] || le_u64(epoch) || raw_bytes(name) ->
// pillarEpochHistory(uint8,uint8,int32,int32,uint256).
type PillarEpochHistory struct {
	Name                         string
	Epoch                        uint64
	GiveBlockRewardPercentage    uint8
	GiveDelegateRewardPercentage uint8
	ProducedBlockNum             int32
	ExpectedBlockNum             int32
	Weight                       common.Uint256
}

// PillarEpochTerms represents [0x06] || SHA3_256(name) || be_u64(effectiveEpoch) ->
// pillarEpochTerms(uint8,uint8) (EpochRewardTermsSpork).
type PillarEpochTerms struct {
	Name                         string
	EffectiveEpoch               uint64
	GiveBlockRewardPercentage    uint8
	GiveDelegateRewardPercentage uint8
}

// ProtocolVersionCheckpoint records one monotonic (Version, UpdatedEpoch)
// attestation older than PrevVersion when >= 3 non-dominated checkpoints are active.
type ProtocolVersionCheckpoint struct {
	Version      uint16
	UpdatedEpoch uint64
}

type pillarProtocolVersionHistoryRaw struct {
	Versions      []uint16
	UpdatedEpochs []uint64
}

// PillarProtocolVersion represents [0x08] || SHA3_256(name) ->
// pillarProtocolVersion(uint16 maxVersion, uint64 updatedEpoch, uint16 prevVersion, uint64 prevUpdatedEpoch),
// optionally accompanied by [0x0a] || SHA3_256(name) -> pillarProtocolVersionHistory
// whenever >= 3 strictly increasing (version, epoch) checkpoints remain active (T2-02).
type PillarProtocolVersion struct {
	Name             string
	MaxVersion       uint16
	UpdatedEpoch     uint64
	PrevVersion      uint16
	PrevUpdatedEpoch uint64
	History          []ProtocolVersionCheckpoint
}

// IsReadyForVersion reports whether this Pillar has continuously advertised a
// protocol version >= reqVer across at least reqEpochs FULL completed epochs prior
// to curEpoch (including multi-step monotonic upgrades, D-2 / T2-02). Because an
// attestation lands partway through UpdatedEpoch, reqEpochs full completed epochs
// [curEpoch-reqEpochs .. curEpoch-1] require curEpoch > reqEpochs and
// checkpoint.UpdatedEpoch < curEpoch-reqEpochs.
func (pv *PillarProtocolVersion) IsReadyForVersion(reqVer uint16, curEpoch, reqEpochs uint64) bool {
	if pv == nil || reqVer == 0 || pv.MaxVersion < reqVer {
		return false
	}
	if reqEpochs == 0 {
		return true
	}
	if curEpoch <= reqEpochs {
		return false
	}
	cutoff := curEpoch - reqEpochs
	if pv.UpdatedEpoch < cutoff {
		return true
	}
	if pv.PrevVersion >= reqVer && pv.PrevUpdatedEpoch < cutoff {
		return true
	}
	for i := len(pv.History) - 1; i >= 0; i-- {
		h := pv.History[i]
		if h.Version < reqVer {
			break
		}
		if h.UpdatedEpoch < cutoff {
			return true
		}
	}
	return false
}

// PillarConsensusKeys represents [0x09] || SHA3_256(name) ->
// pillarConsensusKeys(uint8,bytes,bytes,bytes,bytes,bytes) (D-2 Phase 1B shadow mesh pre-registration).
type PillarConsensusKeys struct {
	Name                   string
	ConsensusAlgId         uint8
	ConsensusPubKey        []byte
	XmssDagRoot            []byte
	XmssQcRoot             []byte
	Mlkem768PubKey         []byte
	TransportMldsa44PubKey []byte
}

func wrapPillarInternalErr(err error) error {
	if err == nil {
		return nil
	}
	return vmerr.InternalError(err)
}

func getRaw(ctx abi_common.VmContext, key []byte) ([]byte, bool, error) {
	raw, err := ctx.GetStorage(key)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, vmerr.InternalError(err)
	}
	if raw == nil {
		return nil, false, nil
	}
	return raw, true, nil
}

// GetPillarInfo loads [0x01] || SHA3_256(name), returning vmerr.ErrDataNonExistent if absent.
func GetPillarInfo(ctx abi_common.VmContext, name string) (*PillarInfo, error) {
	k := PillarInfoKey(name)
	raw, ok, err := getRaw(ctx, k[:])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, vmerr.ErrDataNonExistent
	}
	info := &PillarInfo{}
	if err := ABI().UnpackExactVariable(info, "pillarInfo", raw); err != nil {
		return nil, vmerr.InternalError(err)
	}
	return info, nil
}

// GetPillarInfoFromStore loads [0x01] || SHA3_256(name) from a PillarContract
// AccountStore, returning vmerr.ErrDataNonExistent if absent.
func GetPillarInfoFromStore(pillarAS *chain.AccountStore, name string) (*PillarInfo, error) {
	if pillarAS == nil {
		return nil, vmerr.ErrDataNonExistent
	}
	k := PillarInfoKey(name)
	raw, ok, err := pillarAS.GetStorage(k[:])
	if err != nil {
		return nil, vmerr.InternalError(err)
	}
	if !ok {
		return nil, vmerr.ErrDataNonExistent
	}
	info := &PillarInfo{}
	if err := ABI().UnpackExactVariable(info, "pillarInfo", raw); err != nil {
		return nil, vmerr.InternalError(err)
	}
	return info, nil
}

func listActivePillars(newIter func(prefix []byte) (storage.KVIterator, error)) ([]*PillarInfo, error) {
	it, err := newIter([]byte{PrefixPillarInfo})
	if err != nil {
		return nil, vmerr.InternalError(err)
	}
	var active []*PillarInfo
	for ok := it.First(); ok; ok = it.Next() {
		if len(it.Key()) != 1+types.HashSize {
			continue
		}
		info := &PillarInfo{}
		if decErr := ABI().UnpackExactVariable(info, "pillarInfo", it.Value()); decErr != nil {
			_ = it.Close()
			return nil, vmerr.InternalError(decErr)
		}
		if info.IsActive() {
			active = append(active, info)
		}
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, vmerr.InternalError(iterErr)
	}
	if closeErr != nil {
		return nil, vmerr.InternalError(closeErr)
	}
	return active, nil
}

// ListActivePillars scans [0x01] || SHA3_256(name) in ctx in ascending KV key
// order and returns all active (RevokeTime == 0) pillars.
func ListActivePillars(ctx abi_common.VmContext) ([]*PillarInfo, error) {
	if ctx == nil {
		return nil, vmerr.InternalError(errors.New("pillar: nil vm context"))
	}
	return listActivePillars(ctx.NewStorageIter)
}

// ListActivePillarsFromStore scans [0x01] || SHA3_256(name) from a PillarContract
// AccountStore in ascending KV key order and returns all active (RevokeTime == 0)
// pillars, matching go-zenon definition.GetPillarsList iteration order.
func ListActivePillarsFromStore(pillarAS *chain.AccountStore) ([]*PillarInfo, error) {
	if pillarAS == nil {
		return nil, nil
	}
	return listActivePillars(pillarAS.NewStorageIter)
}

// SavePillarInfo encodes and writes [0x01] || SHA3_256(info.Name).
func SavePillarInfo(ctx abi_common.VmContext, info *PillarInfo) error {
	packed, err := ABI().PackVariable(
		"pillarInfo",
		info.Name,
		info.BlockProducingAddress,
		info.RewardWithdrawAddress,
		info.StakeAddress,
		info.Amount,
		info.RegistrationTime,
		info.RevokeTime,
		info.GiveBlockRewardPercentage,
		info.GiveDelegateRewardPercentage,
		info.PillarType,
	)
	if err != nil {
		return vmerr.InternalError(err)
	}
	k := PillarInfoKey(info.Name)
	return wrapPillarInternalErr(ctx.SetStorage(k[:], packed))
}

// GetProducingPillarName loads [0x02] || producingAddr, returning ("", false, nil) if absent.
func GetProducingPillarName(ctx abi_common.VmContext, producingAddr types.Address) (string, bool, error) {
	k := ProducingPillarNameKey(producingAddr)
	raw, ok, err := getRaw(ctx, k[:])
	if err != nil || !ok {
		return "", false, err
	}
	var name string
	if err := ABI().UnpackExactVariable(&name, "producingPillarName", raw); err != nil {
		return "", false, vmerr.InternalError(err)
	}
	return name, true, nil
}

// SaveProducingPillarName writes [0x02] || producingAddr -> producingPillarName(name).
func SaveProducingPillarName(ctx abi_common.VmContext, producingAddr types.Address, name string) error {
	packed, err := ABI().PackVariable("producingPillarName", name)
	if err != nil {
		return vmerr.InternalError(err)
	}
	k := ProducingPillarNameKey(producingAddr)
	return wrapPillarInternalErr(ctx.SetStorage(k[:], packed))
}

// GetLegacyPillarEntry loads [0x03] || keyIdHash, returning (nil, nil) if absent.
func GetLegacyPillarEntry(ctx abi_common.VmContext, keyIdHash types.Hash) (*LegacyPillarEntry, error) {
	k := LegacyPillarEntryKey(keyIdHash)
	raw, ok, err := getRaw(ctx, k[:])
	if err != nil || !ok {
		return nil, err
	}
	entry := &LegacyPillarEntry{KeyIdHash: keyIdHash}
	if err := ABI().UnpackExactVariable(entry, "LegacyPillarEntry", raw); err != nil {
		return nil, vmerr.InternalError(err)
	}
	return entry, nil
}

// SaveLegacyPillarEntry writes [0x03] || keyIdHash, deleting the key when pillarCount == 0.
func SaveLegacyPillarEntry(ctx abi_common.VmContext, keyIdHash types.Hash, pillarCount uint8) error {
	k := LegacyPillarEntryKey(keyIdHash)
	if pillarCount == 0 {
		return wrapPillarInternalErr(ctx.DeleteStorage(k[:]))
	}
	packed, err := ABI().PackVariable("LegacyPillarEntry", pillarCount)
	if err != nil {
		return vmerr.InternalError(err)
	}
	return wrapPillarInternalErr(ctx.SetStorage(k[:], packed))
}

// GetDelegationInfo loads [0x04] || backer, returning vmerr.ErrDataNonExistent if absent.
func GetDelegationInfo(ctx abi_common.VmContext, backer types.Address) (string, error) {
	k := DelegationInfoKey(backer)
	raw, ok, err := getRaw(ctx, k[:])
	if err != nil {
		return "", err
	}
	if !ok {
		return "", vmerr.ErrDataNonExistent
	}
	var name string
	if err := ABI().UnpackExactVariable(&name, "delegationInfo", raw); err != nil {
		return "", vmerr.InternalError(err)
	}
	return name, nil
}

// SaveDelegationInfo writes [0x04] || backer -> delegationInfo(name).
func SaveDelegationInfo(ctx abi_common.VmContext, backer types.Address, name string) error {
	packed, err := ABI().PackVariable("delegationInfo", name)
	if err != nil {
		return vmerr.InternalError(err)
	}
	k := DelegationInfoKey(backer)
	return wrapPillarInternalErr(ctx.SetStorage(k[:], packed))
}

// DeleteDelegationInfo deletes [0x04] || backer.
func DeleteDelegationInfo(ctx abi_common.VmContext, backer types.Address) error {
	k := DelegationInfoKey(backer)
	return wrapPillarInternalErr(ctx.DeleteStorage(k[:]))
}

// GetPillarEpochHistory loads [0x05] || le_u64(epoch) || raw_bytes(name).
func GetPillarEpochHistory(ctx abi_common.VmContext, epoch uint64, name string) (*PillarEpochHistory, error) {
	k := PillarEpochHistoryKey(epoch, name)
	raw, ok, err := getRaw(ctx, k)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, vmerr.ErrDataNonExistent
	}
	h := &PillarEpochHistory{Name: name, Epoch: epoch}
	if err := ABI().UnpackExactVariable(h, "pillarEpochHistory", raw); err != nil {
		return nil, vmerr.InternalError(err)
	}
	return h, nil
}

// SavePillarEpochHistory writes [0x05] || le_u64(h.Epoch) || raw_bytes(h.Name).
func SavePillarEpochHistory(ctx abi_common.VmContext, h *PillarEpochHistory) error {
	packed, err := ABI().PackVariable(
		"pillarEpochHistory",
		h.GiveBlockRewardPercentage,
		h.GiveDelegateRewardPercentage,
		h.ProducedBlockNum,
		h.ExpectedBlockNum,
		h.Weight,
	)
	if err != nil {
		return vmerr.InternalError(err)
	}
	return wrapPillarInternalErr(ctx.SetStorage(PillarEpochHistoryKey(h.Epoch, h.Name), packed))
}

// ListPillarEpochTerms returns all [0x06] || SHA3_256(name) || be_u64(eff) records
// for name in strictly ascending EffectiveEpoch order.
func ListPillarEpochTerms(ctx abi_common.VmContext, name string) ([]*PillarEpochTerms, error) {
	pref := PillarEpochTermsPrefix(name)
	it, err := ctx.NewStorageIter(pref[:])
	if err != nil {
		return nil, vmerr.InternalError(err)
	}
	var out []*PillarEpochTerms
	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key()
		if len(k) != 1+types.HashSize+8 {
			continue
		}
		eff := binary.BigEndian.Uint64(k[1+types.HashSize:])
		rec := &PillarEpochTerms{Name: name, EffectiveEpoch: eff}
		if decErr := ABI().UnpackExactVariable(rec, "pillarEpochTerms", it.Value()); decErr != nil {
			_ = it.Close()
			return nil, vmerr.InternalError(decErr)
		}
		out = append(out, rec)
	}
	iterErr := it.Error()
	closeErr := it.Close()
	if iterErr != nil {
		return nil, vmerr.InternalError(iterErr)
	}
	if closeErr != nil {
		return nil, vmerr.InternalError(closeErr)
	}
	return out, nil
}

// SavePillarEpochTerms writes [0x06] || SHA3_256(t.Name) || be_u64(t.EffectiveEpoch).
func SavePillarEpochTerms(ctx abi_common.VmContext, t *PillarEpochTerms) error {
	packed, err := ABI().PackVariable(
		"pillarEpochTerms",
		t.GiveBlockRewardPercentage,
		t.GiveDelegateRewardPercentage,
	)
	if err != nil {
		return vmerr.InternalError(err)
	}
	k := PillarEpochTermsKey(t.Name, t.EffectiveEpoch)
	return wrapPillarInternalErr(ctx.SetStorage(k[:], packed))
}

// DeletePillarEpochTerms deletes [0x06] || SHA3_256(name) || be_u64(effectiveEpoch).
func DeletePillarEpochTerms(ctx abi_common.VmContext, name string, effectiveEpoch uint64) error {
	k := PillarEpochTermsKey(name, effectiveEpoch)
	return wrapPillarInternalErr(ctx.DeleteStorage(k[:]))
}

// GetStakePillarName loads [0x07] || stakeAddr, returning ("", false, nil) if absent.
func GetStakePillarName(ctx abi_common.VmContext, stakeAddr types.Address) (string, bool, error) {
	k := StakePillarNameKey(stakeAddr)
	raw, ok, err := getRaw(ctx, k[:])
	if err != nil || !ok {
		return "", false, err
	}
	var name string
	if err := ABI().UnpackExactVariable(&name, "stakePillarName", raw); err != nil {
		return "", false, vmerr.InternalError(err)
	}
	return name, true, nil
}

// SaveStakePillarName writes [0x07] || stakeAddr -> stakePillarName(name).
func SaveStakePillarName(ctx abi_common.VmContext, stakeAddr types.Address, name string) error {
	packed, err := ABI().PackVariable("stakePillarName", name)
	if err != nil {
		return vmerr.InternalError(err)
	}
	k := StakePillarNameKey(stakeAddr)
	return wrapPillarInternalErr(ctx.SetStorage(k[:], packed))
}

// DeleteStakePillarName deletes [0x07] || stakeAddr when present (no-op if absent).
func DeleteStakePillarName(ctx abi_common.VmContext, stakeAddr types.Address) error {
	k := StakePillarNameKey(stakeAddr)
	_, ok, err := getRaw(ctx, k[:])
	if err != nil || !ok {
		return err
	}
	return wrapPillarInternalErr(ctx.DeleteStorage(k[:]))
}

func decodeAndValidatePillarProtocolVersion(
	name string,
	raw []byte,
	histRaw []byte,
	hasHist bool,
	reqEpochs uint64,
) (*PillarProtocolVersion, error) {
	pv := &PillarProtocolVersion{Name: name}
	if err := ABI().UnpackExactVariable(pv, "pillarProtocolVersion", raw); err != nil {
		return nil, vmerr.InternalError(err)
	}
	if pv.MaxVersion == 0 {
		return nil, vmerr.InternalError(errors.New("pillar: zero maxVersion in stored protocol version"))
	}
	if pv.PrevVersion == 0 {
		if pv.PrevUpdatedEpoch != 0 || hasHist {
			return nil, vmerr.InternalError(errors.New("pillar: unexpected prevUpdatedEpoch or history when prevVersion is zero"))
		}
		return pv, nil
	}
	if pv.PrevVersion >= pv.MaxVersion || pv.PrevUpdatedEpoch >= pv.UpdatedEpoch {
		return nil, vmerr.InternalError(errors.New("pillar: non-monotonic prevVersion/maxVersion in stored protocol version"))
	}
	if !hasHist {
		return pv, nil
	}

	var hr pillarProtocolVersionHistoryRaw
	if err := ABI().UnpackExactVariable(&hr, "pillarProtocolVersionHistory", histRaw); err != nil {
		return nil, vmerr.InternalError(err)
	}
	if uint64(len(hr.Versions)) == 0 ||
		len(hr.Versions) != len(hr.UpdatedEpochs) ||
		uint64(len(hr.Versions)) > reqEpochs {
		return nil, vmerr.InternalError(errors.New("pillar: invalid or overlong stored protocol version history"))
	}
	out := make([]ProtocolVersionCheckpoint, len(hr.Versions))
	for i := range hr.Versions {
		v := hr.Versions[i]
		e := hr.UpdatedEpochs[i]
		if v == 0 {
			return nil, vmerr.InternalError(errors.New("pillar: zero protocol version in history"))
		}
		if i > 0 && (v <= out[i-1].Version || e <= out[i-1].UpdatedEpoch) {
			return nil, vmerr.InternalError(errors.New("pillar: non-monotonic protocol version history"))
		}
		out[i] = ProtocolVersionCheckpoint{Version: v, UpdatedEpoch: e}
	}
	last := out[len(out)-1]
	if last.Version >= pv.PrevVersion || last.UpdatedEpoch >= pv.PrevUpdatedEpoch {
		return nil, vmerr.InternalError(errors.New("pillar: protocol version history out of order with prevVersion"))
	}
	if reqEpochs > 0 && pv.UpdatedEpoch > reqEpochs {
		cutoff := pv.UpdatedEpoch - reqEpochs
		matured := 0
		for _, h := range out {
			if h.UpdatedEpoch < cutoff {
				matured++
			}
		}
		if pv.PrevUpdatedEpoch < cutoff {
			matured++
		}
		if matured > 1 {
			return nil, vmerr.InternalError(errors.New("pillar: unpruned matured checkpoints in protocol version history"))
		}
	}
	pv.History = out
	return pv, nil
}

// GetPillarProtocolVersion loads [0x08] || SHA3_256(name) (and optional [0x0a] history),
// returning (nil, false, nil) if absent.
func GetPillarProtocolVersion(ctx abi_common.VmContext, name string) (*PillarProtocolVersion, bool, error) {
	k := PillarProtocolVersionKey(name)
	raw, ok, err := getRaw(ctx, k[:])
	if err != nil {
		return nil, false, err
	}
	hk := PillarProtocolVersionHistoryKey(name)
	histRaw, hasHist, histErr := getRaw(ctx, hk[:])
	if histErr != nil {
		return nil, false, histErr
	}
	if !ok {
		if hasHist {
			return nil, false, vmerr.InternalError(errors.New("pillar: orphaned protocol version history record"))
		}
		return nil, false, nil
	}
	var params *common.ProtocolParams
	if ctx != nil {
		params = ctx.Params()
	}
	reqEpochs := abi_common.ResolveParams(params).HardForkReadinessEpochs()
	pv, dErr := decodeAndValidatePillarProtocolVersion(name, raw, histRaw, hasHist, reqEpochs)
	if dErr != nil {
		return nil, false, dErr
	}
	return pv, true, nil
}

// GetPillarProtocolVersionFromStore loads [0x08] || SHA3_256(name) (and optional [0x0a] history)
// from a MomentumStore using AlphanetParams readiness bounds.
func GetPillarProtocolVersionFromStore(ms *chain.MomentumStore, name string) (*PillarProtocolVersion, bool, error) {
	return GetPillarProtocolVersionFromStoreWithParams(ms, name, nil)
}

// GetPillarProtocolVersionFromStoreWithParams loads [0x08] || SHA3_256(name) (and optional [0x0a] history)
// from a MomentumStore and validates its checkpoint sequence and configured readiness bound against params.
func GetPillarProtocolVersionFromStoreWithParams(
	ms *chain.MomentumStore,
	name string,
	params *common.ProtocolParams,
) (*PillarProtocolVersion, bool, error) {
	if ms == nil {
		return nil, false, nil
	}
	pillarAS := ms.GetAccountStore(types.PillarContract)
	k := PillarProtocolVersionKey(name)
	raw, ok, err := pillarAS.GetStorage(k[:])
	if err != nil {
		return nil, false, vmerr.InternalError(err)
	}
	hk := PillarProtocolVersionHistoryKey(name)
	histRaw, hasHist, histErr := pillarAS.GetStorage(hk[:])
	if histErr != nil {
		return nil, false, vmerr.InternalError(histErr)
	}
	if !ok {
		if hasHist {
			return nil, false, vmerr.InternalError(errors.New("pillar: orphaned protocol version history record"))
		}
		return nil, false, nil
	}
	reqEpochs := abi_common.ResolveParams(params).HardForkReadinessEpochs()
	pv, dErr := decodeAndValidatePillarProtocolVersion(name, raw, histRaw, hasHist, reqEpochs)
	if dErr != nil {
		return nil, false, dErr
	}
	return pv, true, nil
}

// SavePillarProtocolVersion writes [0x08] || SHA3_256(pv.Name) (and updates or clears [0x0a] history).
func SavePillarProtocolVersion(ctx abi_common.VmContext, pv *PillarProtocolVersion) error {
	packed, err := ABI().PackVariable(
		"pillarProtocolVersion",
		pv.MaxVersion,
		pv.UpdatedEpoch,
		pv.PrevVersion,
		pv.PrevUpdatedEpoch,
	)
	if err != nil {
		return vmerr.InternalError(err)
	}
	k := PillarProtocolVersionKey(pv.Name)
	if err := wrapPillarInternalErr(ctx.SetStorage(k[:], packed)); err != nil {
		return err
	}
	hk := PillarProtocolVersionHistoryKey(pv.Name)
	if len(pv.History) == 0 {
		_, hasHist, err := getRaw(ctx, hk[:])
		if err != nil {
			return err
		}
		if hasHist {
			return wrapPillarInternalErr(ctx.DeleteStorage(hk[:]))
		}
		return nil
	}
	vers := make([]uint16, len(pv.History))
	epochs := make([]uint64, len(pv.History))
	for i, h := range pv.History {
		vers[i] = h.Version
		epochs[i] = h.UpdatedEpoch
	}
	packedHist, err := ABI().PackVariable("pillarProtocolVersionHistory", vers, epochs)
	if err != nil {
		return vmerr.InternalError(err)
	}
	return wrapPillarInternalErr(ctx.SetStorage(hk[:], packedHist))
}

// DeletePillarProtocolVersion deletes [0x08] || SHA3_256(name) and [0x0a] || SHA3_256(name) when present.
func DeletePillarProtocolVersion(ctx abi_common.VmContext, name string) error {
	k := PillarProtocolVersionKey(name)
	_, ok, err := getRaw(ctx, k[:])
	if err != nil {
		return err
	}
	if ok {
		if err := wrapPillarInternalErr(ctx.DeleteStorage(k[:])); err != nil {
			return err
		}
	}
	hk := PillarProtocolVersionHistoryKey(name)
	_, hasHist, err := getRaw(ctx, hk[:])
	if err != nil {
		return err
	}
	if hasHist {
		if err := wrapPillarInternalErr(ctx.DeleteStorage(hk[:])); err != nil {
			return err
		}
	}
	return nil
}

// GetPillarConsensusKeys loads [0x09] || SHA3_256(name), returning (nil, false, nil) if absent.
func GetPillarConsensusKeys(ctx abi_common.VmContext, name string) (*PillarConsensusKeys, bool, error) {
	k := PillarConsensusKeysKey(name)
	raw, ok, err := getRaw(ctx, k[:])
	if err != nil || !ok {
		return nil, false, err
	}
	ck := &PillarConsensusKeys{Name: name}
	if err := ABI().UnpackExactVariable(ck, "pillarConsensusKeys", raw); err != nil {
		return nil, false, vmerr.InternalError(err)
	}
	return ck, true, nil
}

// GetPillarConsensusKeysFromStore loads [0x09] || SHA3_256(name) from a MomentumStore.
func GetPillarConsensusKeysFromStore(ms *chain.MomentumStore, name string) (*PillarConsensusKeys, bool, error) {
	if ms == nil {
		return nil, false, nil
	}
	k := PillarConsensusKeysKey(name)
	raw, ok, err := ms.GetAccountStore(types.PillarContract).GetStorage(k[:])
	if err != nil {
		return nil, false, vmerr.InternalError(err)
	}
	if !ok {
		return nil, false, nil
	}
	ck := &PillarConsensusKeys{Name: name}
	if err := ABI().UnpackExactVariable(ck, "pillarConsensusKeys", raw); err != nil {
		return nil, false, vmerr.InternalError(err)
	}
	return ck, true, nil
}

// SavePillarConsensusKeys writes [0x09] || SHA3_256(ck.Name).
func SavePillarConsensusKeys(ctx abi_common.VmContext, ck *PillarConsensusKeys) error {
	packed, err := ABI().PackVariable(
		"pillarConsensusKeys",
		ck.ConsensusAlgId,
		ck.ConsensusPubKey,
		ck.XmssDagRoot,
		ck.XmssQcRoot,
		ck.Mlkem768PubKey,
		ck.TransportMldsa44PubKey,
	)
	if err != nil {
		return vmerr.InternalError(err)
	}
	k := PillarConsensusKeysKey(ck.Name)
	return wrapPillarInternalErr(ctx.SetStorage(k[:], packed))
}

// DeletePillarConsensusKeys deletes [0x09] || SHA3_256(name) when present.
func DeletePillarConsensusKeys(ctx abi_common.VmContext, name string) error {
	k := PillarConsensusKeysKey(name)
	_, ok, err := getRaw(ctx, k[:])
	if err != nil || !ok {
		return err
	}
	return wrapPillarInternalErr(ctx.DeleteStorage(k[:]))
}

// listActivePillarsByName returns the active pillars sorted ascending by Name,
// for callers whose stored result depends on the order (ListActivePillars itself
// yields ascending SHA3_256(name) KV key order).
func listActivePillarsByName(ctx abi_common.VmContext) ([]*PillarInfo, error) {
	active, err := ListActivePillars(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(active, func(a, b *PillarInfo) int { return strings.Compare(a.Name, b.Name) })
	return active, nil
}

// checkStakeAddressUniqueness enforces D-0 (1 StakeAddress = at most 1 active Pillar,
// and no cross-Pillar collision between StakeAddress and BlockProducingAddress) across
// both post-Spork-#9 [0x07] entries and pre-Spork-#9 active [0x01] PillarInfo records.
func checkStakeAddressUniqueness(
	ctx abi_common.VmContext,
	stakeAddr types.Address,
	producerAddr types.Address,
	excludeName string,
) error {
	if mappedName, ok, err := GetStakePillarName(ctx, stakeAddr); err != nil {
		return err
	} else if ok && mappedName != excludeName {
		if existing, gErr := GetPillarInfo(ctx, mappedName); gErr == nil && existing.IsActive() && existing.StakeAddress == stakeAddr {
			return vmerr.ErrNotUnique
		}
	}
	active, err := ListActivePillars(ctx)
	if err != nil {
		return err
	}
	for _, p := range active {
		if p.Name == excludeName {
			continue
		}
		if p.StakeAddress == stakeAddr || p.BlockProducingAddress == stakeAddr {
			return vmerr.ErrNotUnique
		}
		if producerAddr != types.ZeroAddress && p.StakeAddress == producerAddr {
			return vmerr.ErrNotUnique
		}
	}
	return nil
}

// syncStakePillarIndexAfterRelease updates or clears [0x07] || oldStake after a
// Pillar is revoked or transferred off oldStake (handling legacy pre-Spork-#9
// multi-Pillar owners deterministically by pointing [0x07] to the lexicographically
// first remaining active Pillar on oldStake, or deleting [0x07] when zero remain).
func syncStakePillarIndexAfterRelease(ctx abi_common.VmContext, oldStake types.Address, releasedName string) error {
	active, err := listActivePillarsByName(ctx)
	if err != nil {
		return err
	}
	for _, p := range active {
		if p.Name != releasedName && p.StakeAddress == oldStake {
			return SaveStakePillarName(ctx, oldStake, p.Name)
		}
	}
	return DeleteStakePillarName(ctx, oldStake)
}

// -----------------------------------------------------------------------------
// Validation, Cost, Revoke Window & Legacy Swap Signature Helpers (spec/06 §3.2)
// -----------------------------------------------------------------------------

// CheckPillarName validates 1 <= len(name) <= 40 and pillarNameRegex (spec/06 §3.2).
func CheckPillarName(name string, params *common.ProtocolParams) error {
	maxLen := abi_common.ResolveParams(params).Config().PillarNameMaxLength
	if len(name) == 0 || len(name) > maxLen || !pillarNameRegex.MatchString(name) {
		return vmerr.ErrInvalidName
	}
	return nil
}

// CheckRewardPercentages validates giveBlock <= 100 && giveDelegate <= 100.
func CheckRewardPercentages(giveBlock, giveDelegate uint8) error {
	if giveBlock > 100 || giveDelegate > 100 {
		return vmerr.ErrForbiddenParam
	}
	return nil
}

// GetPillarQsrCost computes the dynamic QSR registration cost BEFORE saving a
// new normal pillar: 150,000*10^8 + N_active_normal * 10,000*10^8 (spec/06 §3.2).
func GetPillarQsrCost(ctx abi_common.VmContext, params *common.ProtocolParams) (common.Uint256, error) {
	cfg := abi_common.ResolveParams(params).Config()
	active, err := ListActivePillars(ctx)
	if err != nil {
		return common.ZeroUint256(), vmerr.InternalError(err)
	}
	var activeNormal uint64
	for _, info := range active {
		if info.PillarType == PillarTypeNormal {
			activeNormal++
		}
	}

	stepTotal, ov1 := cfg.PillarRegisterQsrStepAmount.Mul(common.FromUint64(activeNormal))
	total, ov2 := cfg.PillarRegisterQsrBaseAmount.Add(stepTotal)
	if ov1 || ov2 {
		return common.ZeroUint256(), errors.New("pillar: qsr cost overflow")
	}
	return total, nil
}

// PillarCanRevoke reports whether nowUnix falls in the 7-day revoke window at
// the end of a 90-day cycle: ((now - regTime) % 7,776,000) >= 7,171,200 (spec/06 §3.2).
func PillarCanRevoke(registrationTime, nowUnix int64, params *common.ProtocolParams) bool {
	if nowUnix < registrationTime {
		return false
	}
	cfg := abi_common.ResolveParams(params).Config()
	elapsed := nowUnix - registrationTime
	return (elapsed % cfg.PillarEpochLockTimeSec) >= cfg.PillarRevokeThresholdSec
}

// CheckSwapSignatureLegacyPillar verifies a RegisterLegacy (type 2) Bitcoin-style
// recoverable secp256k1 signature (accepting high-S) and returns keyIdHash =
// SHA256(RIPEMD160(SHA256(CompressPubkey33(pubKeyBytes)))) (spec/06 §3.2, spec/07 §2).
func CheckSwapSignatureLegacyPillar(sender types.Address, pubKeyStr, sigStr string) (types.Hash, error) {
	pubKeyBytes, err := base64.StdEncoding.DecodeString(pubKeyStr)
	if err != nil || len(pubKeyBytes) != 65 {
		return types.ZeroHash, vmerr.ErrInvalidB64Decode
	}
	sigBytes, err := base64.StdEncoding.DecodeString(sigStr)
	if err != nil {
		return types.ZeroHash, vmerr.ErrInvalidB64Decode
	}
	if len(sigBytes) != 65 {
		return types.ZeroHash, vmerr.ErrInvalidSignature
	}
	if sigBytes[0] < 31 || sigBytes[0] > 34 {
		return types.ZeroHash, vmerr.ErrInvalidSignature
	}

	body := legacyPillarMsgPref + pubKeyStr + " " + sender.String()
	preimage := make([]byte, 0, 1+len(swapSigHeader)+1+len(body))
	preimage = append(preimage, byte(len(swapSigHeader))) // 0x1a
	preimage = append(preimage, swapSigHeader...)
	preimage = append(preimage, uint8(len(body)&0xff))
	preimage = append(preimage, body...)

	h1 := sha256.Sum256(preimage)
	digest := sha256.Sum256(h1[:])

	var recSig [65]byte
	copy(recSig[0:64], sigBytes[1:65])
	recSig[64] = sigBytes[0] - 31

	recovered, err := crypto.RecoverPubkey(digest[:], recSig[:])
	if err != nil || !bytes.Equal(recovered[:], pubKeyBytes) {
		return types.ZeroHash, vmerr.ErrInvalidSignature
	}

	comp33, err := crypto.CompressPubkey(pubKeyBytes)
	if err != nil {
		return types.ZeroHash, vmerr.ErrInvalidSignature
	}
	h160 := crypto.Hash160(comp33[:])
	return types.Hash(sha256.Sum256(h160[:])), nil
}
