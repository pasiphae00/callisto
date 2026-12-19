package actions

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/tx"
)

// TokenLookup resolves display metadata for a token contract, if known. Describe
// works without it (amounts fall back to base units), so a caller can describe
// first and refine once metadata arrives.
type TokenLookup func(common.Address) (Token, bool)

// describeABI is the set of calls Describe can decode. It is deliberately the
// calls this registry builds (plus approve, which the pipeline batches in).
var describeABI = mustABI(`[
  {"name":"transfer","type":"function","inputs":[{"name":"to","type":"address"},{"name":"amount","type":"uint256"}]},
  {"name":"approve","type":"function","inputs":[{"name":"spender","type":"address"},{"name":"amount","type":"uint256"}]},
  {"name":"borrow","type":"function","inputs":[{"name":"asset","type":"address"},{"name":"amount","type":"uint256"},{"name":"interestRateMode","type":"uint256"},{"name":"referralCode","type":"uint16"},{"name":"onBehalfOf","type":"address"}]}
]`)

// unlimited: an allowance over half the uint256 space is effectively infinite.
var unlimited = new(big.Int).Lsh(big.NewInt(1), 255)

// contractName returns Callisto's name for a contract it knows on chainID.
func contractName(chainID uint64, addr common.Address) (string, bool) {
	if pool, ok := aaveV3Pool[chainID]; ok && pool == addr {
		return "Aave v3 Pool", true
	}
	if chainID == 1 {
		switch addr {
		case wethMainnet:
			return "WETH", true
		case stethMainnet:
			return "Lido stETH", true
		case wstethMainnet:
			return "wstETH", true
		case lidoUnstMainnet:
			return "Lido Withdrawal Queue", true
		}
	}
	return "", false
}

// Describe renders one call as a single decoded line for a review — used to show
// what a stored or imported Safe proposal actually does, independently of its
// free-text description (which, for an imported proposal, the sender wrote).
//
// It never guesses: only an exact selector match whose arguments decode cleanly
// and consume all the calldata is described as that function. Anything else is
// shown as an opaque call with its selector and size. Recipient/spender addresses
// are printed in full, since they are what a reviewer must check.
func Describe(chainID uint64, c tx.Call, lookup TokenLookup) string {
	target := c.To.Hex()
	if name, ok := contractName(chainID, c.To); ok {
		target = name
	} else if lookup != nil {
		if t, ok := lookup(c.To); ok && t.Symbol != "" {
			target = t.Symbol + " (" + c.To.Hex() + ")"
		}
	}
	hasValue := c.Value != nil && c.Value.Sign() > 0
	value := ""
	if hasValue {
		value = " with " + assets.FormatUnits(c.Value, 18) + " native"
	}
	if len(c.Data) == 0 {
		if hasValue {
			return "Send " + assets.FormatUnits(c.Value, 18) + " native to " + c.To.Hex()
		}
		return "Empty call to " + c.To.Hex()
	}

	amount := func(token common.Address, v *big.Int) string {
		if lookup != nil {
			if t, ok := lookup(token); ok {
				return t.format(v)
			}
		}
		return v.String() + " base units"
	}
	if m, args, ok := decodeKnown(c.Data); ok {
		switch m.Name {
		case "transfer":
			return fmt.Sprintf("%s: transfer %s to %s%s", target, amount(c.To, args[1].(*big.Int)), args[0].(common.Address).Hex(), value)
		case "approve":
			amt := args[1].(*big.Int)
			shown := amount(c.To, amt)
			if amt.Cmp(unlimited) >= 0 {
				shown = "UNLIMITED"
			}
			return fmt.Sprintf("%s: approve %s to spend %s%s", target, args[0].(common.Address).Hex(), shown, value)
		case "borrow":
			if _, isPool := aaveV3Pool[chainID]; isPool && aaveV3Pool[chainID] == c.To {
				asset := args[0].(common.Address)
				rate := "variable"
				if args[2].(*big.Int).Cmp(big.NewInt(aaveVariableRate)) != 0 {
					rate = "rate mode " + args[2].(*big.Int).String()
				}
				return fmt.Sprintf("%s: borrow %s (%s, token %s) on behalf of %s%s",
					target, amount(asset, args[1].(*big.Int)), rate, asset.Hex(), args[4].(common.Address).Hex(), value)
			}
		}
	}
	return fmt.Sprintf("%s: unrecognized call 0x%x (%d bytes)%s", target, c.Data[:min(4, len(c.Data))], len(c.Data), value)
}

// Tokens returns the token contracts whose metadata would improve Describe's
// output for c (the token being moved/approved/borrowed), so a caller knows what
// to look up.
func Tokens(chainID uint64, c tx.Call) []common.Address {
	m, args, ok := decodeKnown(c.Data)
	if !ok {
		return nil
	}
	switch m.Name {
	case "transfer", "approve":
		return []common.Address{c.To}
	case "borrow":
		if aaveV3Pool[chainID] == c.To {
			return []common.Address{args[0].(common.Address)}
		}
	}
	return nil
}

// decodeKnown strictly decodes data as one of describeABI's methods: the selector
// must match and the arguments must account for every byte.
func decodeKnown(data []byte) (*abi.Method, []interface{}, bool) {
	if len(data) < 4 {
		return nil, nil, false
	}
	m, err := describeABI.MethodById(data[:4])
	if err != nil || len(data) != 4+32*len(m.Inputs) {
		return nil, nil, false
	}
	args, err := m.Inputs.Unpack(data[4:])
	if err != nil {
		return nil, nil, false
	}
	return m, args, true
}
