package pillar

import (
	"crypto/mlkem"
	"crypto/sha3"
	"encoding/binary"
	"errors"
	"github.com/zenon-network/go-zenon/internal/chain"
	"github.com/zenon-network/go-zenon/internal/codec/abi"
	"github.com/zenon-network/go-zenon/internal/common"
	"github.com/zenon-network/go-zenon/internal/crypto"
	"github.com/zenon-network/go-zenon/internal/nom"
	"github.com/zenon-network/go-zenon/internal/types"
	"github.com/zenon-network/go-zenon/internal/vm/abi_common"
	"github.com/zenon-network/go-zenon/internal/vm/vmerr"
)

// -----------------------------------------------------------------------------
// Parameter Structs & Contract Registry (All 10 Methods)
// -----------------------------------------------------------------------------

// PillarParam holds decoded arguments for Register and UpdatePillar.
type PillarParam struct {
	Name                         string
	ProducerAddress              types.Address
	RewardAddress                types.Address
	GiveBlockRewardPercentage    uint8
	GiveDelegateRewardPercentage uint8
}

// LegacyRegisterParam holds decoded arguments for RegisterLegacy.
type LegacyRegisterParam struct {
	Name                         string
	ProducerAddress              types.Address
	RewardAddress                types.Address
	GiveBlockRewardPercentage    uint8
	GiveDelegateRewardPercentage uint8
	PublicKey                    string
	Signature                    string
}

// Contract is an immutable instance of PillarContract exposing the era's active methods.
type Contract struct {
	methods map[[4]byte]abi_common.EmbeddedMethod
}

// NewContract constructs an immutable pre-Spork-#9 PillarContract instance (all 10 classic methods).
func NewContract(params *common.ProtocolParams) *Contract {
	return NewContractForEra(params, false)
}

// NewContractForEra constructs an immutable PillarContract instance for the active
// spork era, unlocking SetMaxProtocolVersion, SetConsensusKeys, and TransferStakeAddress
// once SporkBitStateRoot (Spork #9) is active (D-0, D-2).
func NewContractForEra(params *common.ProtocolParams, stateRootActive bool) *Contract {
	p := abi_common.ResolveParams(params)
	list := []abi_common.EmbeddedMethod{
		&RegisterMethod{params: p},
		&RegisterLegacyMethod{params: p},
		&UpdatePillarMethod{params: p},
		&RevokeMethod{params: p},
		&DelegateMethod{params: p},
		&UndelegateMethod{},
		abi_common.DepositQsrMethod{},
		abi_common.WithdrawQsrMethod{},
		abi_common.CollectRewardMethod{},
		&UpdateMethod{params: p},
	}
	if stateRootActive {
		list = append(list,
			&SetMaxProtocolVersionMethod{params: p},
			&SetConsensusKeysMethod{params: p},
			&TransferStakeAddressMethod{params: p},
		)
	}
	methods := make(map[[4]byte]abi_common.EmbeddedMethod, len(list))
	for _, m := range list {
		methods[m.Selector()] = m
	}
	return &Contract{methods: methods}
}

func (*Contract) Address() types.Address {
	return types.PillarContract
}

func (c *Contract) GetMethod(selector [4]byte) (abi_common.EmbeddedMethod, bool) {
	m, ok := c.methods[selector]
	return m, ok
}

// -----------------------------------------------------------------------------
// Register (0x644de927)
// -----------------------------------------------------------------------------

type RegisterMethod struct {
	params *common.ProtocolParams
}

func (*RegisterMethod) Name() string      { return "Register" }
func (*RegisterMethod) Selector() [4]byte { return SelectorRegister }
func (*RegisterMethod) ABI() *abi.Method {
	m := ABI().Methods["Register"]
	return &m
}

func (m *RegisterMethod) validateSend(block *nom.AccountBlock, params *common.ProtocolParams, repack bool) (*PillarParam, error) {
	if block == nil {
		return nil, vmerr.ErrInvalidArguments
	}
	param := &PillarParam{}
	if err := ABI().UnpackMethod(param, "Register", block.Data); err != nil {
		return nil, vmerr.ErrUnpackError
	}
	if err := CheckPillarName(param.Name, params); err != nil {
		return nil, err
	}
	if err := CheckRewardPercentages(param.GiveBlockRewardPercentage, param.GiveDelegateRewardPercentage); err != nil {
		return nil, err
	}
	cfg := abi_common.ResolveParams(params).Config()
	if block.TokenStandard != types.ZnnTokenStandard || block.Amount != cfg.PillarRegisterZnnAmount {
		return nil, vmerr.ErrInvalidTokenOrAmount
	}
	if repack {
		packed, err := ABI().PackMethod(
			"Register",
			param.Name,
			param.ProducerAddress,
			param.RewardAddress,
			param.GiveBlockRewardPercentage,
			param.GiveDelegateRewardPercentage,
		)
		if err != nil {
			return nil, err
		}
		block.Data = packed
	}
	return param, nil
}

func (m *RegisterMethod) ValidateSendBlock(block *nom.AccountBlock) error {
	_, err := m.validateSend(block, m.params, true)
	return err
}

func (m *RegisterMethod) ReceiveBlock(ctx abi_common.VmContext, sendBlock *nom.AccountBlock) ([]*nom.AccountBlock, error) {
	params := m.params
	if ctx.Params() != nil {
		params = ctx.Params()
	}
	param, err := m.validateSend(sendBlock, params, false)
	if err != nil {
		return nil, err
	}
	frontier := ctx.FrontierMomentum()
	if frontier == nil {
		return nil, vmerr.ErrInvalidArguments
	}

	// Compute dynamic QSR cost BEFORE saving the new pillar (spec/06 §3.2 #1).
	qsrCost, err := GetPillarQsrCost(ctx, params)
	if err != nil {
		return nil, err
	}
	if _, err := GetPillarInfo(ctx, param.Name); err == nil {
		return nil, vmerr.ErrNotUnique
	} else if !errors.Is(err, vmerr.ErrDataNonExistent) {
		return nil, err
	}
	if prevName, exists, err := GetProducingPillarName(ctx, param.ProducerAddress); err != nil {
		return nil, err
	} else if exists && prevName != param.Name {
		return nil, vmerr.ErrNotUnique
	}
	stateRootActive, err := abi_common.IsSporkBitActiveAtInclusion(ctx, params, common.SporkBitStateRoot)
	if err != nil {
		return nil, err
	}
	if stateRootActive {
		if err := checkStakeAddressUniqueness(ctx, sendBlock.Address, param.ProducerAddress, param.Name); err != nil {
			return nil, err
		}
	}
	if err := abi_common.CheckAndConsumeQsr(ctx, sendBlock.Address, qsrCost); err != nil {
		return nil, err
	}

	info := &PillarInfo{
		Name:                         param.Name,
		BlockProducingAddress:        param.ProducerAddress,
		RewardWithdrawAddress:        param.RewardAddress,
		StakeAddress:                 sendBlock.Address,
		Amount:                       sendBlock.Amount,
		RegistrationTime:             int64(frontier.TimestampUnix),
		RevokeTime:                   0,
		GiveBlockRewardPercentage:    param.GiveBlockRewardPercentage,
		GiveDelegateRewardPercentage: param.GiveDelegateRewardPercentage,
		PillarType:                   PillarTypeNormal,
	}
	if err := SavePillarInfo(ctx, info); err != nil {
		return nil, err
	}
	if err := SaveProducingPillarName(ctx, param.ProducerAddress, param.Name); err != nil {
		return nil, err
	}
	if stateRootActive {
		if err := SaveStakePillarName(ctx, sendBlock.Address, param.Name); err != nil {
			return nil, err
		}
	}
	burnBlk := ctx.EmitContractSend(types.TokenContract, types.QsrTokenStandard, qsrCost, abi_common.PackTokenBurn())
	return []*nom.AccountBlock{burnBlk}, nil
}

// -----------------------------------------------------------------------------
// RegisterLegacy (0xe4588207)
// -----------------------------------------------------------------------------

type RegisterLegacyMethod struct {
	params *common.ProtocolParams
}

func (*RegisterLegacyMethod) Name() string      { return "RegisterLegacy" }
func (*RegisterLegacyMethod) Selector() [4]byte { return SelectorRegisterLegacy }
func (*RegisterLegacyMethod) ABI() *abi.Method {
	m := ABI().Methods["RegisterLegacy"]
	return &m
}

func (m *RegisterLegacyMethod) validateSend(block *nom.AccountBlock, params *common.ProtocolParams, repack bool) (*LegacyRegisterParam, types.Hash, error) {
	if block == nil {
		return nil, types.ZeroHash, vmerr.ErrInvalidArguments
	}
	param := &LegacyRegisterParam{}
	if err := ABI().UnpackMethod(param, "RegisterLegacy", block.Data); err != nil {
		return nil, types.ZeroHash, vmerr.ErrUnpackError
	}
	if err := CheckPillarName(param.Name, params); err != nil {
		return nil, types.ZeroHash, err
	}
	if err := CheckRewardPercentages(param.GiveBlockRewardPercentage, param.GiveDelegateRewardPercentage); err != nil {
		return nil, types.ZeroHash, err
	}
	keyIdHash, err := CheckSwapSignatureLegacyPillar(block.Address, param.PublicKey, param.Signature)
	if err != nil {
		return nil, types.ZeroHash, err
	}
	cfg := abi_common.ResolveParams(params).Config()
	if block.TokenStandard != types.ZnnTokenStandard || block.Amount != cfg.PillarRegisterZnnAmount {
		return nil, types.ZeroHash, vmerr.ErrInvalidTokenOrAmount
	}
	if repack {
		packed, err := ABI().PackMethod(
			"RegisterLegacy",
			param.Name,
			param.ProducerAddress,
			param.RewardAddress,
			param.GiveBlockRewardPercentage,
			param.GiveDelegateRewardPercentage,
			param.PublicKey,
			param.Signature,
		)
		if err != nil {
			return nil, types.ZeroHash, err
		}
		block.Data = packed
	}
	return param, keyIdHash, nil
}

func (m *RegisterLegacyMethod) ValidateSendBlock(block *nom.AccountBlock) error {
	_, _, err := m.validateSend(block, m.params, true)
	return err
}

func (m *RegisterLegacyMethod) ReceiveBlock(ctx abi_common.VmContext, sendBlock *nom.AccountBlock) ([]*nom.AccountBlock, error) {
	params := m.params
	if ctx.Params() != nil {
		params = ctx.Params()
	}
	sunsetActive, err := abi_common.IsLegacyCryptoSunsetAtInclusion(ctx, params)
	if err != nil {
		return nil, err
	}
	if sunsetActive {
		return nil, vmerr.ErrABLegacyCryptoDisabled
	}
	param, keyIdHash, err := m.validateSend(sendBlock, params, false)
	if err != nil {
		return nil, err
	}
	frontier := ctx.FrontierMomentum()
	if frontier == nil {
		return nil, vmerr.ErrInvalidArguments
	}

	legacyEntry, err := GetLegacyPillarEntry(ctx, keyIdHash)
	if err != nil {
		return nil, vmerr.InternalError(err)
	}
	if legacyEntry == nil || (abi_common.IsConsensusHardeningEnforced(ctx) && legacyEntry.PillarCount == 0) {
		return nil, vmerr.ErrNotEnoughSlots
	}

	if _, err := GetPillarInfo(ctx, param.Name); err == nil {
		return nil, vmerr.ErrNotUnique
	} else if !errors.Is(err, vmerr.ErrDataNonExistent) {
		return nil, vmerr.InternalError(err)
	}
	if prevName, exists, err := GetProducingPillarName(ctx, param.ProducerAddress); err != nil {
		return nil, vmerr.InternalError(err)
	} else if exists && prevName != param.Name {
		return nil, vmerr.ErrNotUnique
	}
	stateRootActive, err := abi_common.IsSporkBitActiveAtInclusion(ctx, params, common.SporkBitStateRoot)
	if err != nil {
		return nil, err
	}
	if stateRootActive {
		if err := checkStakeAddressUniqueness(ctx, sendBlock.Address, param.ProducerAddress, param.Name); err != nil {
			return nil, err
		}
	}

	flatQsrCost := abi_common.ResolveParams(params).Config().PillarRegisterQsrBaseAmount
	if err := abi_common.CheckAndConsumeQsr(ctx, sendBlock.Address, flatQsrCost); err != nil {
		return nil, err
	}
	if err := SaveLegacyPillarEntry(ctx, keyIdHash, legacyEntry.PillarCount-1); err != nil {
		return nil, vmerr.InternalError(err)
	}

	info := &PillarInfo{
		Name:                         param.Name,
		BlockProducingAddress:        param.ProducerAddress,
		RewardWithdrawAddress:        param.RewardAddress,
		StakeAddress:                 sendBlock.Address,
		Amount:                       sendBlock.Amount,
		RegistrationTime:             int64(frontier.TimestampUnix),
		RevokeTime:                   0,
		GiveBlockRewardPercentage:    param.GiveBlockRewardPercentage,
		GiveDelegateRewardPercentage: param.GiveDelegateRewardPercentage,
		PillarType:                   PillarTypeLegacy,
	}
	if err := SavePillarInfo(ctx, info); err != nil {
		return nil, vmerr.InternalError(err)
	}
	if err := SaveProducingPillarName(ctx, param.ProducerAddress, param.Name); err != nil {
		return nil, vmerr.InternalError(err)
	}
	if stateRootActive {
		if err := SaveStakePillarName(ctx, sendBlock.Address, param.Name); err != nil {
			return nil, err
		}
	}
	burnBlk := ctx.EmitContractSend(types.TokenContract, types.QsrTokenStandard, flatQsrCost, abi_common.PackTokenBurn())
	return []*nom.AccountBlock{burnBlk}, nil
}

// -----------------------------------------------------------------------------
// Revoke (0x95631306)
// -----------------------------------------------------------------------------

type RevokeMethod struct {
	params *common.ProtocolParams
}

func (*RevokeMethod) Name() string      { return "Revoke" }
func (*RevokeMethod) Selector() [4]byte { return SelectorRevoke }
func (*RevokeMethod) ABI() *abi.Method {
	m := ABI().Methods["Revoke"]
	return &m
}

func (m *RevokeMethod) validateSend(block *nom.AccountBlock, params *common.ProtocolParams, repack bool) (string, error) {
	if block == nil {
		return "", vmerr.ErrInvalidArguments
	}
	var name string
	if err := ABI().UnpackMethod(&name, "Revoke", block.Data); err != nil {
		return "", vmerr.ErrUnpackError
	}
	if err := CheckPillarName(name, params); err != nil {
		return "", err
	}
	if !block.Amount.IsZero() {
		return "", vmerr.ErrInvalidTokenOrAmount
	}
	if repack {
		packed, err := ABI().PackMethod("Revoke", name)
		if err != nil {
			return "", err
		}
		block.Data = packed
	}
	return name, nil
}

func (m *RevokeMethod) ValidateSendBlock(block *nom.AccountBlock) error {
	_, err := m.validateSend(block, m.params, true)
	return err
}

func (m *RevokeMethod) ReceiveBlock(ctx abi_common.VmContext, sendBlock *nom.AccountBlock) ([]*nom.AccountBlock, error) {
	params := m.params
	if ctx.Params() != nil {
		params = ctx.Params()
	}
	name, err := m.validateSend(sendBlock, params, false)
	if err != nil {
		return nil, err
	}
	frontier := ctx.FrontierMomentum()
	if frontier == nil {
		return nil, vmerr.ErrInvalidArguments
	}
	info, err := GetPillarInfo(ctx, name)
	if err != nil {
		return nil, err
	}
	if info.RevokeTime != 0 {
		return nil, vmerr.ErrNotActive
	}
	if info.StakeAddress != sendBlock.Address {
		return nil, vmerr.ErrPermissionDenied
	}
	now := int64(frontier.TimestampUnix)
	if !PillarCanRevoke(info.RegistrationTime, now, params) {
		return nil, vmerr.ErrRevokeNotDue
	}

	refundAmt := abi_common.ResolveParams(params).Config().PillarRegisterZnnAmount
	info.RevokeTime = now
	info.Amount = common.ZeroUint256()
	// Leaves [0x02] producingPillarName and [0x04] delegationInfo untouched (spec/06 §3.2 #3).
	if err := SavePillarInfo(ctx, info); err != nil {
		return nil, err
	}
	stateRootActive, err := abi_common.IsSporkBitActiveAtInclusion(ctx, params, common.SporkBitStateRoot)
	if err != nil {
		return nil, err
	}
	if stateRootActive {
		if err := syncStakePillarIndexAfterRelease(ctx, info.StakeAddress, info.Name); err != nil {
			return nil, err
		}
		if err := DeletePillarProtocolVersion(ctx, info.Name); err != nil {
			return nil, err
		}
		if err := DeletePillarConsensusKeys(ctx, info.Name); err != nil {
			return nil, err
		}
	}
	blk := ctx.EmitContractSend(info.StakeAddress, types.ZnnTokenStandard, refundAmt, nil)
	return []*nom.AccountBlock{blk}, nil
}

// -----------------------------------------------------------------------------
// UpdatePillar (0xde0ae34b)
// -----------------------------------------------------------------------------

type UpdatePillarMethod struct {
	params *common.ProtocolParams
}

func (*UpdatePillarMethod) Name() string      { return "UpdatePillar" }
func (*UpdatePillarMethod) Selector() [4]byte { return SelectorUpdatePillar }
func (*UpdatePillarMethod) ABI() *abi.Method {
	m := ABI().Methods["UpdatePillar"]
	return &m
}

func (m *UpdatePillarMethod) validateSend(block *nom.AccountBlock, params *common.ProtocolParams, repack bool) (*PillarParam, error) {
	if block == nil {
		return nil, vmerr.ErrInvalidArguments
	}
	param := &PillarParam{}
	if err := ABI().UnpackMethod(param, "UpdatePillar", block.Data); err != nil {
		return nil, vmerr.ErrUnpackError
	}
	if err := CheckPillarName(param.Name, params); err != nil {
		return nil, err
	}
	if err := CheckRewardPercentages(param.GiveBlockRewardPercentage, param.GiveDelegateRewardPercentage); err != nil {
		return nil, err
	}
	if !block.Amount.IsZero() {
		return nil, vmerr.ErrInvalidTokenOrAmount
	}
	if repack {
		packed, err := ABI().PackMethod(
			"UpdatePillar",
			param.Name,
			param.ProducerAddress,
			param.RewardAddress,
			param.GiveBlockRewardPercentage,
			param.GiveDelegateRewardPercentage,
		)
		if err != nil {
			return nil, err
		}
		block.Data = packed
	}
	return param, nil
}

func (m *UpdatePillarMethod) ValidateSendBlock(block *nom.AccountBlock) error {
	_, err := m.validateSend(block, m.params, true)
	return err
}

func (m *UpdatePillarMethod) ReceiveBlock(ctx abi_common.VmContext, sendBlock *nom.AccountBlock) ([]*nom.AccountBlock, error) {
	params := m.params
	if ctx.Params() != nil {
		params = ctx.Params()
	}
	param, err := m.validateSend(sendBlock, params, false)
	if err != nil {
		return nil, err
	}
	frontier := ctx.FrontierMomentum()
	if frontier == nil {
		return nil, vmerr.ErrInvalidArguments
	}

	info, err := GetPillarInfo(ctx, param.Name)
	if err != nil {
		return nil, err
	}
	if info.StakeAddress != sendBlock.Address {
		return nil, vmerr.ErrPermissionDenied
	}
	if info.RevokeTime != 0 {
		return nil, vmerr.ErrNotActive
	}

	if param.ProducerAddress != info.BlockProducingAddress {
		if prevName, exists, err := GetProducingPillarName(ctx, param.ProducerAddress); err != nil {
			return nil, err
		} else if exists && prevName != info.Name {
			return nil, vmerr.ErrNotUnique
		}
		stateRootActive, err := abi_common.IsSporkBitActiveAtInclusion(ctx, params, common.SporkBitStateRoot)
		if err != nil {
			return nil, err
		}
		if stateRootActive {
			active, err := ListActivePillars(ctx)
			if err != nil {
				return nil, err
			}
			for _, p := range active {
				if p.Name != info.Name && p.StakeAddress == param.ProducerAddress {
					return nil, vmerr.ErrNotUnique
				}
			}
			// Reset signaled MaxProtocolVersion and pre-registered consensus keys when
			// BlockProducingAddress rotates until the new producer attests (D-2).
			if err := DeletePillarProtocolVersion(ctx, info.Name); err != nil {
				return nil, err
			}
			if err := DeletePillarConsensusKeys(ctx, info.Name); err != nil {
				return nil, err
			}
		}
		// Keep old [0x02] entry intact and write new [0x02] entry (spec/06 §3.2 #4).
		if err := SaveProducingPillarName(ctx, param.ProducerAddress, info.Name); err != nil {
			return nil, err
		}
	}

	pctChanged := param.GiveBlockRewardPercentage != info.GiveBlockRewardPercentage ||
		param.GiveDelegateRewardPercentage != info.GiveDelegateRewardPercentage
	if pctChanged && ctx.IsSporkActive(abi_common.EpochRewardTermsSporkID(ctx, m.params)) {
		if err := recordUpdatedEpochTerms(ctx, info, param.GiveBlockRewardPercentage, param.GiveDelegateRewardPercentage); err != nil {
			return nil, err
		}
	}

	info.BlockProducingAddress = param.ProducerAddress
	info.RewardWithdrawAddress = param.RewardAddress
	info.GiveBlockRewardPercentage = param.GiveBlockRewardPercentage
	info.GiveDelegateRewardPercentage = param.GiveDelegateRewardPercentage
	if err := SavePillarInfo(ctx, info); err != nil {
		return nil, err
	}
	return nil, nil
}

// recordUpdatedEpochTerms implements EpochRewardTermsSpork unsettled-epoch
// protection (spec/06 §3.2 #4):
//   - If no [0x06] records exist for info.Name, writes old terms at EffectiveEpoch = 0.
//   - Otherwise prunes records strictly older than the governing record for lastEpoch + 1.
//   - Writes new terms at EffectiveEpoch = currentEpoch + 1.
func recordUpdatedEpochTerms(ctx abi_common.VmContext, info *PillarInfo, newGiveBlock, newGiveDelegate uint8) error {
	ticker, err := abi_common.EpochTickerFromContext(ctx)
	if err != nil {
		return err
	}
	frontier := ctx.FrontierMomentum()
	currentEpoch := ticker.ToEpochClamped(frontier.TimestampUnix)

	existing, err := ListPillarEpochTerms(ctx, info.Name)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		if err := SavePillarEpochTerms(ctx, &PillarEpochTerms{
			Name:                         info.Name,
			EffectiveEpoch:               0,
			GiveBlockRewardPercentage:    info.GiveBlockRewardPercentage,
			GiveDelegateRewardPercentage: info.GiveDelegateRewardPercentage,
		}); err != nil {
			return err
		}
	} else {
		lastEpoch, err := abi_common.GetLastEpochUpdate(ctx)
		if err != nil {
			return err
		}
		var nextUnsettled uint64
		if lastEpoch.LastEpoch >= 0 {
			nextUnsettled = uint64(lastEpoch.LastEpoch + 1)
		}
		if err := pruneEpochTermsBeforeGoverning(ctx, info.Name, existing, nextUnsettled); err != nil {
			return err
		}
	}

	return SavePillarEpochTerms(ctx, &PillarEpochTerms{
		Name:                         info.Name,
		EffectiveEpoch:               currentEpoch + 1,
		GiveBlockRewardPercentage:    newGiveBlock,
		GiveDelegateRewardPercentage: newGiveDelegate,
	})
}

// pruneEpochTermsBeforeGoverning deletes all records in sorted ascending existing
// whose EffectiveEpoch is strictly less than the governing record for targetEpoch
// (the record with the largest EffectiveEpoch <= targetEpoch).
func pruneEpochTermsBeforeGoverning(ctx abi_common.VmContext, name string, existing []*PillarEpochTerms, targetEpoch uint64) error {
	govIdx := -1
	for i, rec := range existing {
		if rec.EffectiveEpoch <= targetEpoch {
			govIdx = i
		} else {
			break
		}
	}
	if govIdx <= 0 {
		return nil
	}
	for i := 0; i < govIdx; i++ {
		if err := DeletePillarEpochTerms(ctx, name, existing[i].EffectiveEpoch); err != nil {
			return err
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Delegate (0x7c2d5d6e) & Undelegate (0x7e8952c8)
// -----------------------------------------------------------------------------

type DelegateMethod struct {
	params *common.ProtocolParams
}

func (*DelegateMethod) Name() string      { return "Delegate" }
func (*DelegateMethod) Selector() [4]byte { return SelectorDelegate }
func (*DelegateMethod) ABI() *abi.Method {
	m := ABI().Methods["Delegate"]
	return &m
}

func (m *DelegateMethod) validateSend(block *nom.AccountBlock, params *common.ProtocolParams, repack bool) (string, error) {
	if block == nil {
		return "", vmerr.ErrInvalidArguments
	}
	var name string
	if err := ABI().UnpackMethod(&name, "Delegate", block.Data); err != nil {
		return "", vmerr.ErrUnpackError
	}
	if err := CheckPillarName(name, params); err != nil {
		return "", err
	}
	if !block.Amount.IsZero() {
		return "", vmerr.ErrInvalidTokenOrAmount
	}
	if repack {
		packed, err := ABI().PackMethod("Delegate", name)
		if err != nil {
			return "", err
		}
		block.Data = packed
	}
	return name, nil
}

func (m *DelegateMethod) ValidateSendBlock(block *nom.AccountBlock) error {
	_, err := m.validateSend(block, m.params, true)
	return err
}

func (m *DelegateMethod) ReceiveBlock(ctx abi_common.VmContext, sendBlock *nom.AccountBlock) ([]*nom.AccountBlock, error) {
	params := m.params
	if ctx.Params() != nil {
		params = ctx.Params()
	}
	name, err := m.validateSend(sendBlock, params, false)
	if err != nil {
		return nil, err
	}
	info, err := GetPillarInfo(ctx, name)
	if err != nil {
		return nil, err
	}
	if info.RevokeTime != 0 {
		return nil, vmerr.ErrNotActive
	}
	if err := SaveDelegationInfo(ctx, sendBlock.Address, name); err != nil {
		return nil, err
	}
	return nil, nil
}

type UndelegateMethod struct{}

func (*UndelegateMethod) Name() string      { return "Undelegate" }
func (*UndelegateMethod) Selector() [4]byte { return SelectorUndelegate }
func (*UndelegateMethod) ABI() *abi.Method {
	m := ABI().Methods["Undelegate"]
	return &m
}

func (*UndelegateMethod) validateSend(block *nom.AccountBlock, repack bool) error {
	if block == nil {
		return vmerr.ErrInvalidArguments
	}
	if err := ABI().UnpackEmptyMethod("Undelegate", block.Data); err != nil {
		return vmerr.ErrUnpackError
	}
	if !block.Amount.IsZero() {
		return vmerr.ErrInvalidTokenOrAmount
	}
	if repack {
		b := SelectorUndelegate
		block.Data = b[:]
	}
	return nil
}

func (m *UndelegateMethod) ValidateSendBlock(block *nom.AccountBlock) error {
	return m.validateSend(block, true)
}

func (m *UndelegateMethod) ReceiveBlock(ctx abi_common.VmContext, sendBlock *nom.AccountBlock) ([]*nom.AccountBlock, error) {
	if err := m.validateSend(sendBlock, false); err != nil {
		return nil, err
	}
	if _, err := GetDelegationInfo(ctx, sendBlock.Address); err != nil {
		return nil, err
	}
	if err := DeleteDelegationInfo(ctx, sendBlock.Address); err != nil {
		return nil, err
	}
	return nil, nil
}

// -----------------------------------------------------------------------------
// Spork #9+ Governance & Stake De-duplication Methods (D-0, D-2)
// -----------------------------------------------------------------------------

// SetMaxProtocolVersionMethod implements Pillar.SetMaxProtocolVersion(uint16) (0xc807dc32).
// Authorized strictly by an active Pillar's current BlockProducingAddress (D-2).
type SetMaxProtocolVersionMethod struct {
	params *common.ProtocolParams
}

func (*SetMaxProtocolVersionMethod) Name() string      { return "SetMaxProtocolVersion" }
func (*SetMaxProtocolVersionMethod) Selector() [4]byte { return SelectorSetMaxProtocolVersion }
func (*SetMaxProtocolVersionMethod) ABI() *abi.Method {
	m := ABI().Methods["SetMaxProtocolVersion"]
	return &m
}

func (*SetMaxProtocolVersionMethod) validateSend(block *nom.AccountBlock, repack bool) (uint16, error) {
	if block == nil {
		return 0, vmerr.ErrInvalidArguments
	}
	var maxVer uint16
	if err := ABI().UnpackMethod(&maxVer, "SetMaxProtocolVersion", block.Data); err != nil {
		return 0, vmerr.ErrUnpackError
	}
	if !block.Amount.IsZero() {
		return 0, vmerr.ErrInvalidTokenOrAmount
	}
	if maxVer < common.ProtocolVersionPhase10 {
		return 0, vmerr.ErrForbiddenParam
	}
	if repack {
		packed, err := ABI().PackMethod("SetMaxProtocolVersion", maxVer)
		if err != nil {
			return 0, err
		}
		block.Data = packed
	}
	return maxVer, nil
}

func (m *SetMaxProtocolVersionMethod) ValidateSendBlock(block *nom.AccountBlock) error {
	_, err := m.validateSend(block, true)
	return err
}

func (m *SetMaxProtocolVersionMethod) ReceiveBlock(ctx abi_common.VmContext, sendBlock *nom.AccountBlock) ([]*nom.AccountBlock, error) {
	maxVer, err := m.validateSend(sendBlock, false)
	if err != nil {
		return nil, err
	}
	frontier := ctx.FrontierMomentum()
	if frontier == nil {
		return nil, vmerr.ErrInvalidArguments
	}
	name, exists, err := GetProducingPillarName(ctx, sendBlock.Address)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, vmerr.ErrPermissionDenied
	}
	info, err := GetPillarInfo(ctx, name)
	if err != nil {
		return nil, err
	}
	if info.BlockProducingAddress != sendBlock.Address {
		return nil, vmerr.ErrPermissionDenied
	}
	if !info.IsActive() {
		return nil, vmerr.ErrNotActive
	}

	ticker, err := abi_common.EpochTickerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	curEpoch := ticker.ToEpochClamped(frontier.TimestampUnix)

	params := m.params
	if ctx.Params() != nil {
		params = ctx.Params()
	}
	reqEpochs := abi_common.ResolveParams(params).HardForkReadinessEpochs()

	prev, hasPrev, err := GetPillarProtocolVersion(ctx, name)
	if err != nil {
		return nil, err
	}
	next := &PillarProtocolVersion{
		Name:         name,
		MaxVersion:   maxVer,
		UpdatedEpoch: curEpoch,
	}
	if hasPrev && prev != nil {
		switch {
		case maxVer == prev.MaxVersion:
			// Idempotent re-attestation keeps the earlier checkpoints intact.
			next.UpdatedEpoch = prev.UpdatedEpoch
			next.PrevVersion = prev.PrevVersion
			next.PrevUpdatedEpoch = prev.PrevUpdatedEpoch
			next.History = append([]ProtocolVersionCheckpoint(nil), prev.History...)
		case maxVer > prev.MaxVersion:
			// Reconstruct strictly increasing (Version, UpdatedEpoch) checkpoints,
			// drop any same-epoch (or synthetic >= curEpoch) entries strictly
			// dominated by (maxVer, curEpoch), and prune older already-matured
			// checkpoints strictly dominated by a higher already-matured checkpoint
			// (< curEpoch - reqEpochs), so BOTH previously earned readiness AND
			// intermediate-version attestation epochs remain exact (T2-02).
			pts := make([]ProtocolVersionCheckpoint, 0, len(prev.History)+3)
			pts = append(pts, prev.History...)
			if prev.PrevVersion > 0 {
				pts = append(pts, ProtocolVersionCheckpoint{
					Version:      prev.PrevVersion,
					UpdatedEpoch: prev.PrevUpdatedEpoch,
				})
			}
			if prev.MaxVersion > 0 {
				pts = append(pts, ProtocolVersionCheckpoint{
					Version:      prev.MaxVersion,
					UpdatedEpoch: prev.UpdatedEpoch,
				})
			}
			for len(pts) > 0 && pts[len(pts)-1].UpdatedEpoch >= curEpoch {
				pts = pts[:len(pts)-1]
			}
			pts = append(pts, ProtocolVersionCheckpoint{
				Version:      maxVer,
				UpdatedEpoch: curEpoch,
			})
			if reqEpochs > 0 && curEpoch > reqEpochs {
				cutoff := curEpoch - reqEpochs
				lastMatured := -1
				for i := range pts {
					if pts[i].UpdatedEpoch < cutoff {
						lastMatured = i
					} else {
						break
					}
				}
				if lastMatured > 0 {
					pts = pts[lastMatured:]
				}
			}
			top := pts[len(pts)-1]
			next.MaxVersion = top.Version
			next.UpdatedEpoch = top.UpdatedEpoch
			if len(pts) >= 2 {
				p := pts[len(pts)-2]
				next.PrevVersion = p.Version
				next.PrevUpdatedEpoch = p.UpdatedEpoch
			}
			if len(pts) >= 3 {
				next.History = append([]ProtocolVersionCheckpoint(nil), pts[:len(pts)-2]...)
			}
		default:
			// Version downgrade clears any higher prior readiness immediately.
			next.PrevVersion = 0
			next.PrevUpdatedEpoch = 0
			next.History = nil
		}
	}
	if err := SavePillarProtocolVersion(ctx, next); err != nil {
		return nil, err
	}
	return nil, nil
}

// SetConsensusKeysParam holds decoded arguments for Pillar.SetConsensusKeys.
type SetConsensusKeysParam struct {
	ConsensusAlgId         uint8
	ConsensusPubKey        []byte
	XmssDagRoot            []byte
	XmssQcRoot             []byte
	Mlkem768PubKey         []byte
	TransportMldsa44PubKey []byte
	PopSignature           []byte
}

// BuildConsensusKeysPopDigest computes the canonical 32-byte FIPS-202 SHA3-256
// Proof-of-Possession message digest for Pillar.SetConsensusKeys (D-2):
//
//	SHA3-256("zenon-pillar-keys:v1" || be_u64(chainId) || senderAddr[20] || [consensusAlgId] ||
//	         SHA3-256(consensusPubKey)[32] || SHA3-256(xmssDagRoot)[32] || SHA3-256(xmssQcRoot)[32] ||
//	         SHA3-256(mlkem768PubKey)[32] || SHA3-256(transportMldsa44PubKey)[32])
func BuildConsensusKeysPopDigest(
	chainID uint64,
	senderAddr types.Address,
	consensusAlgId uint8,
	consensusPubKey, xmssDagRoot, xmssQcRoot, mlkem768PubKey, transportMldsa44PubKey []byte,
) [32]byte {
	h := sha3.New256()
	_, _ = h.Write([]byte(DomainPillarConsensusKeysV1))
	var u64 [8]byte
	binary.BigEndian.PutUint64(u64[:], chainID)
	_, _ = h.Write(u64[:])
	_, _ = h.Write(senderAddr[:])
	_, _ = h.Write([]byte{consensusAlgId})
	for _, field := range [][]byte{
		consensusPubKey,
		xmssDagRoot,
		xmssQcRoot,
		mlkem768PubKey,
		transportMldsa44PubKey,
	} {
		sum := sha3.Sum256(field)
		_, _ = h.Write(sum[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// VerifyConsensusKeysPop validates all key sizes, FIPS 203/204 public-key structures,
// and the BoundSigningDigest PoP signature for Pillar.SetConsensusKeys.
func VerifyConsensusKeysPop(chainID uint64, senderAddr types.Address, p *SetConsensusKeysParam) error {
	if p == nil {
		return vmerr.ErrInvalidArguments
	}
	if !crypto.IsPurePQAlg(p.ConsensusAlgId) {
		return vmerr.ErrForbiddenParam
	}
	wantPubWire, ok := crypto.ExpectedWirePubKeySize(p.ConsensusAlgId)
	if !ok || len(p.ConsensusPubKey) != wantPubWire-1 {
		return vmerr.ErrForbiddenParam
	}
	if (len(p.XmssDagRoot) != 0 && len(p.XmssDagRoot) != 32) ||
		(len(p.XmssQcRoot) != 0 && len(p.XmssQcRoot) != 32) ||
		len(p.XmssDagRoot) != len(p.XmssQcRoot) {
		return vmerr.ErrForbiddenParam
	}
	if len(p.Mlkem768PubKey) != mlkem.EncapsulationKeySize768 {
		return vmerr.ErrForbiddenParam
	}
	if _, err := mlkem.NewEncapsulationKey768(p.Mlkem768PubKey); err != nil {
		return vmerr.ErrForbiddenParam
	}
	if len(p.TransportMldsa44PubKey) != crypto.MLDSA44PubKeySize {
		return vmerr.ErrForbiddenParam
	}
	if _, err := crypto.ParseMLDSA44PublicKey(p.TransportMldsa44PubKey); err != nil {
		return vmerr.ErrForbiddenParam
	}

	pubWire := make([]byte, wantPubWire)
	pubWire[0] = p.ConsensusAlgId
	copy(pubWire[1:], p.ConsensusPubKey)
	parsedKey, err := crypto.ParsePQPublicKey(pubWire)
	if err != nil {
		return vmerr.ErrForbiddenParam
	}
	wantSigWire, ok := crypto.ExpectedWireSigSize(p.ConsensusAlgId)
	if !ok || len(p.PopSignature) != wantSigWire || p.PopSignature[0] != p.ConsensusAlgId {
		return vmerr.ErrInvalidSignature
	}
	digest := BuildConsensusKeysPopDigest(
		chainID,
		senderAddr,
		p.ConsensusAlgId,
		p.ConsensusPubKey,
		p.XmssDagRoot,
		p.XmssQcRoot,
		p.Mlkem768PubKey,
		p.TransportMldsa44PubKey,
	)
	if !parsedKey.VerifyBound(DomainPillarConsensusKeysV1, digest[:], p.PopSignature) {
		return vmerr.ErrInvalidSignature
	}
	return nil
}

// SetConsensusKeysMethod implements Pillar.SetConsensusKeys(...) (0xebbcd586).
type SetConsensusKeysMethod struct {
	params *common.ProtocolParams
}

func (*SetConsensusKeysMethod) Name() string      { return "SetConsensusKeys" }
func (*SetConsensusKeysMethod) Selector() [4]byte { return SelectorSetConsensusKeys }
func (*SetConsensusKeysMethod) ABI() *abi.Method {
	m := ABI().Methods["SetConsensusKeys"]
	return &m
}

func (m *SetConsensusKeysMethod) resolveChainID(ctx abi_common.VmContext, block *nom.AccountBlock) uint64 {
	if block != nil && block.ChainIdentifier != 0 {
		return block.ChainIdentifier
	}
	if ctx != nil {
		if fm := ctx.FrontierMomentum(); fm != nil && fm.ChainIdentifier != 0 {
			return fm.ChainIdentifier
		}
		if p := ctx.Params(); p != nil && p.ChainIdentifier() != 0 {
			return p.ChainIdentifier()
		}
	}
	return abi_common.ResolveParams(m.params).ChainIdentifier()
}

func (m *SetConsensusKeysMethod) validateSend(ctx abi_common.VmContext, block *nom.AccountBlock, repack bool) (*SetConsensusKeysParam, error) {
	if block == nil {
		return nil, vmerr.ErrInvalidArguments
	}
	param := &SetConsensusKeysParam{}
	if err := ABI().UnpackMethod(param, "SetConsensusKeys", block.Data); err != nil {
		return nil, vmerr.ErrUnpackError
	}
	if !block.Amount.IsZero() {
		return nil, vmerr.ErrInvalidTokenOrAmount
	}
	if err := VerifyConsensusKeysPop(m.resolveChainID(ctx, block), block.Address, param); err != nil {
		return nil, err
	}
	if repack {
		packed, err := ABI().PackMethod(
			"SetConsensusKeys",
			param.ConsensusAlgId,
			param.ConsensusPubKey,
			param.XmssDagRoot,
			param.XmssQcRoot,
			param.Mlkem768PubKey,
			param.TransportMldsa44PubKey,
			param.PopSignature,
		)
		if err != nil {
			return nil, err
		}
		block.Data = packed
	}
	return param, nil
}

func (m *SetConsensusKeysMethod) ValidateSendBlock(block *nom.AccountBlock) error {
	_, err := m.validateSend(nil, block, true)
	return err
}

func (m *SetConsensusKeysMethod) ReceiveBlock(ctx abi_common.VmContext, sendBlock *nom.AccountBlock) ([]*nom.AccountBlock, error) {
	param, err := m.validateSend(ctx, sendBlock, false)
	if err != nil {
		return nil, err
	}
	name, exists, err := GetProducingPillarName(ctx, sendBlock.Address)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, vmerr.ErrPermissionDenied
	}
	info, err := GetPillarInfo(ctx, name)
	if err != nil {
		return nil, err
	}
	if info.BlockProducingAddress != sendBlock.Address {
		return nil, vmerr.ErrPermissionDenied
	}
	if !info.IsActive() {
		return nil, vmerr.ErrNotActive
	}
	ck := &PillarConsensusKeys{
		Name:                   name,
		ConsensusAlgId:         param.ConsensusAlgId,
		ConsensusPubKey:        append([]byte(nil), param.ConsensusPubKey...),
		XmssDagRoot:            append([]byte(nil), param.XmssDagRoot...),
		XmssQcRoot:             append([]byte(nil), param.XmssQcRoot...),
		Mlkem768PubKey:         append([]byte(nil), param.Mlkem768PubKey...),
		TransportMldsa44PubKey: append([]byte(nil), param.TransportMldsa44PubKey...),
	}
	if err := SavePillarConsensusKeys(ctx, ck); err != nil {
		return nil, err
	}
	return nil, nil
}

// TransferStakeAddressParam holds decoded arguments for Pillar.TransferStakeAddress.
type TransferStakeAddressParam struct {
	Name            string
	NewStakeAddress types.Address
}

// TransferStakeAddressMethod implements Pillar.TransferStakeAddress(string,address) (0x641e5945, D-0).
type TransferStakeAddressMethod struct {
	params *common.ProtocolParams
}

func (*TransferStakeAddressMethod) Name() string      { return "TransferStakeAddress" }
func (*TransferStakeAddressMethod) Selector() [4]byte { return SelectorTransferStakeAddress }
func (*TransferStakeAddressMethod) ABI() *abi.Method {
	m := ABI().Methods["TransferStakeAddress"]
	return &m
}

func (m *TransferStakeAddressMethod) validateSend(block *nom.AccountBlock, params *common.ProtocolParams, repack bool) (*TransferStakeAddressParam, error) {
	if block == nil {
		return nil, vmerr.ErrInvalidArguments
	}
	param := &TransferStakeAddressParam{}
	if err := ABI().UnpackMethod(param, "TransferStakeAddress", block.Data); err != nil {
		return nil, vmerr.ErrUnpackError
	}
	if err := CheckPillarName(param.Name, params); err != nil {
		return nil, err
	}
	if param.NewStakeAddress == types.ZeroAddress || !types.IsAllowedUserSenderClass(param.NewStakeAddress) {
		return nil, vmerr.ErrForbiddenParam
	}
	if !block.Amount.IsZero() {
		return nil, vmerr.ErrInvalidTokenOrAmount
	}
	if repack {
		packed, err := ABI().PackMethod("TransferStakeAddress", param.Name, param.NewStakeAddress)
		if err != nil {
			return nil, err
		}
		block.Data = packed
	}
	return param, nil
}

func (m *TransferStakeAddressMethod) ValidateSendBlock(block *nom.AccountBlock) error {
	_, err := m.validateSend(block, m.params, true)
	return err
}

func (m *TransferStakeAddressMethod) ReceiveBlock(ctx abi_common.VmContext, sendBlock *nom.AccountBlock) ([]*nom.AccountBlock, error) {
	params := m.params
	if ctx.Params() != nil {
		params = ctx.Params()
	}
	param, err := m.validateSend(sendBlock, params, false)
	if err != nil {
		return nil, err
	}
	incMask, err := abi_common.InclusionSporkMaskErr(ctx, params)
	if err != nil {
		return nil, vmerr.InternalError(err)
	}
	if param.NewStakeAddress[0] == types.PQUserAddrByte && (incMask&common.SporkBitPQAccounts) == 0 {
		return nil, vmerr.ErrABUnsupportedAddressClass
	}
	if (incMask & common.SporkBitLegacyCryptoSunset) != 0 {
		incMS := abi_common.EffectiveInclusionMomentumStore(ctx)
		if incMS == nil {
			return nil, vmerr.InternalError(chain.ErrNilStore)
		}
		rec, hasRec, rErr := incMS.EffectiveAuthRecordAt(param.NewStakeAddress, abi_common.EffectiveInclusionHeight(ctx))
		if rErr != nil {
			return nil, vmerr.InternalError(rErr)
		}
		if hasRec && rec.HasActiveKey() {
			if !crypto.IsPurePQAlg(rec.ActiveAlgId) {
				return nil, vmerr.ErrABLegacyCryptoDisabled
			}
		} else if param.NewStakeAddress[0] == types.UserAddrByte {
			return nil, vmerr.ErrABLegacyCryptoDisabled
		} else if cachedWire, hasCached, cErr := incMS.GetAccountStore(param.NewStakeAddress).GetCachedPublicKey(); cErr != nil {
			return nil, vmerr.InternalError(cErr)
		} else if hasCached && len(cachedWire) > 0 && !crypto.IsPurePQAlg(cachedWire[0]) {
			return nil, vmerr.ErrABLegacyCryptoDisabled
		}
	}

	info, err := GetPillarInfo(ctx, param.Name)
	if err != nil {
		return nil, err
	}
	if info.StakeAddress != sendBlock.Address {
		return nil, vmerr.ErrPermissionDenied
	}
	if info.RevokeTime != 0 {
		return nil, vmerr.ErrNotActive
	}
	if param.NewStakeAddress == info.StakeAddress {
		return nil, vmerr.ErrNotUnique
	}
	if err := checkStakeAddressUniqueness(ctx, param.NewStakeAddress, types.ZeroAddress, ""); err != nil {
		return nil, err
	}

	oldStake := info.StakeAddress
	info.StakeAddress = param.NewStakeAddress
	if err := SavePillarInfo(ctx, info); err != nil {
		return nil, err
	}
	if err := syncStakePillarIndexAfterRelease(ctx, oldStake, info.Name); err != nil {
		return nil, err
	}
	if err := SaveStakePillarName(ctx, param.NewStakeAddress, info.Name); err != nil {
		return nil, err
	}
	return nil, nil
}
