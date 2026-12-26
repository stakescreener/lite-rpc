package exec

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
)

// StateOverride is the state override set of eth_call and eth_estimateGas:
// account fields the caller wants replaced for one simulated call. It is
// applied to the call's own StateDB, which is discarded afterwards, so the
// verified cache never sees it. Everything that is not overridden is still
// read from verified state.
type StateOverride map[common.Address]AccountOverride

// AccountOverride replaces fields of one account. State replaces the whole
// storage, StateDiff only the given slots; they exclude each other.
type AccountOverride struct {
	Nonce     *hexutil.Uint64             `json:"nonce"`
	Code      *hexutil.Bytes              `json:"code"`
	Balance   *hexutil.Big                `json:"balance"`
	State     map[common.Hash]common.Hash `json:"state"`
	StateDiff map[common.Hash]common.Hash `json:"stateDiff"`

	// MovePrecompileTo is decoded only to be refused instead of ignored.
	MovePrecompileTo *common.Address `json:"movePrecompileToAddress"`
}

// Validate reports override sets that cannot be applied.
func (o StateOverride) Validate() error {
	for addr, acc := range o {
		if acc.State != nil && acc.StateDiff != nil {
			return fmt.Errorf("account %s has both 'state' and 'stateDiff'", addr.Hex())
		}
		if acc.MovePrecompileTo != nil {
			return fmt.Errorf("account %s: movePrecompileToAddress is not supported by the lite node", addr.Hex())
		}
	}
	return nil
}

// apply writes the overrides to sdb as if a previous transaction had made
// them. Reads this needs (accounts, original slot values) go through the
// verified reader and are recorded as misses like any other.
func (o StateOverride) apply(sdb *state.StateDB) {
	if len(o) == 0 {
		return
	}
	for addr, acc := range o {
		// The storage replacement recreates the account, so it goes first.
		if acc.State != nil {
			sdb.SetStorage(addr, acc.State)
		}
		for slot, value := range acc.StateDiff {
			sdb.SetState(addr, slot, value)
		}
		if acc.Nonce != nil {
			sdb.SetNonce(addr, uint64(*acc.Nonce), tracing.NonceChangeUnspecified)
		}
		if acc.Code != nil {
			sdb.SetCode(addr, *acc.Code)
		}
		if acc.Balance != nil {
			// hexutil.Big holds at most 256 bits, so this cannot overflow.
			balance, _ := uint256.FromBig((*big.Int)(acc.Balance))
			sdb.SetBalance(addr, balance, tracing.BalanceChangeUnspecified)
		}
	}
	sdb.Finalise(false)
}

// withoutOverridden returns the active precompiles minus the overridden
// addresses: an overridden precompile behaves like an ordinary account.
func (o StateOverride) withoutOverridden(active vm.PrecompiledContracts) vm.PrecompiledContracts {
	for addr := range o {
		delete(active, addr)
	}
	return active
}
