// Package actions is the curated registry of transaction "actions" Callisto can
// prepare for a Safe (e.g. "wrap 10 ETH", "borrow 1000 USDC from Aave and send it
// to X"). Each action targets known contracts/functions on supported chains with a
// deterministic calldata builder and a human-readable review. An action is one
// call, or a short fixed sequence of calls that the Safe pipeline batches into a
// single atomic MultiSend.
//
// This is the trust boundary for advanced preparation: a front end may only
// *select* an action from this registry and supply parameters — it never emits raw
// calldata. Callisto builds and decodes the calls here, so only pre-vetted
// contracts and functions are ever executable, and a wrong selection yields a
// review the user can reject rather than a silent bad call. It doubles as the
// "address book" DESIGN.md calls for.
package actions

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/rpc"
	"github.com/pasiphae00/callisto/internal/tx"
)

// FieldKind is the type of an action input, so the UI can validate/format it.
type FieldKind int

const (
	// FieldAmount18 is an 18-decimal token amount (ETH, WETH, stETH, wstETH),
	// entered in human units in the UI and parsed to base units.
	FieldAmount18 FieldKind = iota
	// FieldUint256 is a plain integer (no decimals), e.g. a withdrawal request id.
	FieldUint256
	// FieldToken is an ERC-20 contract address. The front end reads its symbol and
	// decimals on-chain and supplies them as a Token.
	FieldToken
	// FieldTokenAmount is an amount of the token named by Field.Of (the Key of a
	// FieldToken field), entered in human units and parsed with that token's decimals.
	FieldTokenAmount
	// FieldAddress is an account address (the front end may resolve ENS).
	FieldAddress
)

// Field describes one action input.
type Field struct {
	Key   string
	Label string
	Kind  FieldKind
	Hint  string
	// Of names the FieldToken field a FieldTokenAmount is denominated in.
	Of string
}

// Token is an ERC-20 chosen as an action input, with the metadata needed to parse
// and display its amounts. Symbol and Decimals come from the chain, not the user.
type Token struct {
	Address  common.Address
	Symbol   string
	Decimals uint8
}

// label is the token's display name: its symbol, or the address if it has none.
func (t Token) label() string {
	if t.Symbol != "" {
		return t.Symbol
	}
	return t.Address.Hex()
}

// format renders a base-unit amount of the token in human units with its symbol.
func (t Token) format(v *big.Int) string {
	return assets.FormatUnits(v, t.Decimals) + " " + t.label()
}

// Inputs carries parsed field values plus the acting account (owner/recipient for
// actions that need it). Amounts are already in base units; Uints are plain integers.
type Inputs struct {
	Amounts map[string]*big.Int
	Uints   map[string]*big.Int
	Tokens  map[string]Token
	Addrs   map[string]common.Address
	Account common.Address
}

func (in Inputs) token(key string) (Token, error) {
	t, ok := in.Tokens[key]
	if !ok || t.Address == (common.Address{}) {
		return Token{}, fmt.Errorf("enter a token address")
	}
	return t, nil
}

func (in Inputs) addr(key string) (common.Address, error) {
	a, ok := in.Addrs[key]
	if !ok || a == (common.Address{}) {
		return common.Address{}, fmt.Errorf("enter a valid address")
	}
	return a, nil
}

func (in Inputs) amount(key string) (*big.Int, error) {
	v := in.Amounts[key]
	if v == nil || v.Sign() <= 0 {
		return nil, fmt.Errorf("enter a positive amount")
	}
	return v, nil
}

func (in Inputs) uint(key string) (*big.Int, error) {
	v := in.Uints[key]
	if v == nil || v.Sign() < 0 {
		return nil, fmt.Errorf("enter a valid value")
	}
	return v, nil
}

// ReviewRow is one decoded line for the pre-sign review (contract, function, params).
type ReviewRow struct{ Key, Value string }

// Approval is an ERC-20 allowance an action needs before it can run: Spender must be
// allowed to move at least Amount of Token from the acting account. The pipeline
// checks the live allowance and, if short, prepends an approve — for an EOA a
// preceding transaction, for a Safe batched with the action in one MultiSend proposal
// — so the user never has to approve separately.
type Approval struct {
	Token   common.Address
	Spender common.Address
	Amount  *big.Int
	// Symbol and Decimals describe Token so a review can show Amount in human
	// units. Optional: with no Symbol the amount is shown in base units.
	Symbol   string
	Decimals uint8
}

// AmountText renders the approved amount for a review: human units with the
// symbol when the token's metadata is known, otherwise explicit base units.
func (a Approval) AmountText() string {
	if a.Symbol == "" {
		return a.Amount.String() + " base units"
	}
	return assets.FormatUnits(a.Amount, a.Decimals) + " " + a.Symbol
}

// Step is one further call in a multi-step action, with its own decoded review.
type Step struct {
	Call   tx.Call
	Review []ReviewRow
}

// Prepared is an action's output: the concrete call(s) plus a human-readable review.
type Prepared struct {
	Call    tx.Call
	Summary string // one line, e.g. "Wrap 10 ETH -> WETH"
	Review  []ReviewRow
	// Then holds the calls that follow Call, in order, for a multi-step action. The
	// pipeline executes Call and Then atomically in one MultiSend: all or nothing.
	// Amounts are fixed at preparation — a later step cannot consume an earlier
	// step's *output*, only a quantity known up front.
	Then []Step
	// Approvals the action needs before its call will succeed (handled by the pipeline).
	Approvals []Approval
	// Note, when set, is a caveat shown prominently in the review (e.g. that a
	// withdrawal is claimed later).
	Note string
}

// Calls returns every call the action makes, in execution order.
func (p Prepared) Calls() []tx.Call {
	out := []tx.Call{p.Call}
	for _, s := range p.Then {
		out = append(out, s.Call)
	}
	return out
}

// Action is one curated action: a single call, or a fixed sequence of them.
type Action struct {
	ID          string
	Name        string
	Description string
	Fields      []Field
	// contracts maps chainID -> target contract address (also gates availability).
	contracts map[uint64]common.Address
	build     func(a Action, chainID uint64, in Inputs) (Prepared, error)
	// precheck, when set, reads live chain state before the review is shown: it
	// returns an error for a request that cannot succeed (so the user is told why,
	// in words, instead of meeting a bare revert) and extra context rows for the
	// review. It is advisory — the review's simulation remains the real check.
	precheck func(ctx context.Context, client rpc.Client, a Action, chainID uint64, in Inputs) ([]ReviewRow, error)
}

// Precheck runs the action's live pre-flight, if it has one.
func (a Action) Precheck(ctx context.Context, client rpc.Client, chainID uint64, in Inputs) ([]ReviewRow, error) {
	if a.precheck == nil {
		return nil, nil
	}
	return a.precheck(ctx, client, a, chainID, in)
}

// AvailableOn reports whether the action has a configured contract on chainID.
func (a Action) AvailableOn(chainID uint64) bool {
	_, ok := a.contracts[chainID]
	return ok
}

// Build produces the call + review for chainID and inputs.
func (a Action) Build(chainID uint64, in Inputs) (Prepared, error) {
	if !a.AvailableOn(chainID) {
		return Prepared{}, fmt.Errorf("%s is not available on chain %d", a.Name, chainID)
	}
	return a.build(a, chainID, in)
}

// All returns the actions available on chainID, in registry order.
func All(chainID uint64) []Action {
	var out []Action
	for _, a := range registry {
		if a.AvailableOn(chainID) {
			out = append(out, a)
		}
	}
	return out
}

// ByID returns the action with the given id.
func ByID(id string) (Action, bool) {
	for _, a := range registry {
		if a.ID == id {
			return a, true
		}
	}
	return Action{}, false
}

func amountField(label, hint string) Field {
	return Field{Key: "amount", Label: label, Kind: FieldAmount18, Hint: hint}
}

func mustABI(s string) abi.ABI {
	a, err := abi.JSON(strings.NewReader(s))
	if err != nil {
		panic("actions: bad ABI: " + err.Error())
	}
	return a
}

var (
	wethDepositABI  = mustABI(`[{"name":"deposit","type":"function","stateMutability":"payable","inputs":[],"outputs":[]}]`)
	wethWithdrawABI = mustABI(`[{"name":"withdraw","type":"function","stateMutability":"nonpayable","inputs":[{"name":"wad","type":"uint256"}],"outputs":[]}]`)
	lidoSubmitABI   = mustABI(`[{"name":"submit","type":"function","stateMutability":"payable","inputs":[{"name":"_referral","type":"address"}],"outputs":[{"name":"","type":"uint256"}]}]`)
	wstethWrapABI   = mustABI(`[{"name":"wrap","type":"function","stateMutability":"nonpayable","inputs":[{"name":"_stETHAmount","type":"uint256"}],"outputs":[{"name":"","type":"uint256"}]}]`)
	wstethUnwrapABI = mustABI(`[{"name":"unwrap","type":"function","stateMutability":"nonpayable","inputs":[{"name":"_wstETHAmount","type":"uint256"}],"outputs":[{"name":"","type":"uint256"}]}]`)
	lidoWithdrawABI = mustABI(`[{"name":"requestWithdrawals","type":"function","stateMutability":"nonpayable","inputs":[{"name":"_amounts","type":"uint256[]"},{"name":"_owner","type":"address"}],"outputs":[{"name":"","type":"uint256[]"}]}]`)
	lidoClaimABI    = mustABI(`[{"name":"claimWithdrawal","type":"function","stateMutability":"nonpayable","inputs":[{"name":"_requestId","type":"uint256"}],"outputs":[]}]`)
)

// Canonical mainnet contract addresses (verified). Add chains by adding vetted
// entries (code review), never by trusting an external source at runtime.
var (
	wethMainnet     = common.HexToAddress("0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2")
	stethMainnet    = common.HexToAddress("0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84")
	wstethMainnet   = common.HexToAddress("0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0")
	lidoUnstMainnet = common.HexToAddress("0x889edC2eDab5f40e902b864aD4d7AdE8E412F9B1") // Withdrawal Queue
)

// eth18 formats an 18-decimal base-unit amount for display.
func eth18(v *big.Int) string { return assets.FormatUnits(v, 18) }

// registry lists every action, in display order. Protocol files (aave.go) append
// theirs from init.
var registry = []Action{
	{
		ID:          "weth.wrap",
		Name:        "Wrap ETH (ETH -> WETH)",
		Description: "ETH in, WETH out, 1:1.",
		Fields:      []Field{amountField("Amount (ETH)", "ETH to wrap")},
		contracts:   map[uint64]common.Address{1: wethMainnet},
		build: func(a Action, chainID uint64, in Inputs) (Prepared, error) {
			amt, err := in.amount("amount")
			if err != nil {
				return Prepared{}, err
			}
			to := a.contracts[chainID]
			data, err := wethDepositABI.Pack("deposit")
			if err != nil {
				return Prepared{}, err
			}
			return Prepared{
				Call:    tx.Call{To: to, Value: amt, Data: data},
				Summary: fmt.Sprintf("Wrap %s ETH -> WETH", eth18(amt)),
				Review: []ReviewRow{
					{"Action", "Wrap ETH to WETH"},
					{"Contract", "WETH · " + to.Hex()},
					{"Function", "deposit()"},
					{"Value", eth18(amt) + " ETH"},
				},
			}, nil
		},
	},
	{
		ID:          "weth.unwrap",
		Name:        "Unwrap WETH (WETH -> ETH)",
		Description: "WETH in, ETH out, 1:1.",
		Fields:      []Field{amountField("Amount (WETH)", "WETH to unwrap")},
		contracts:   map[uint64]common.Address{1: wethMainnet},
		build: func(a Action, chainID uint64, in Inputs) (Prepared, error) {
			amt, err := in.amount("amount")
			if err != nil {
				return Prepared{}, err
			}
			to := a.contracts[chainID]
			data, err := wethWithdrawABI.Pack("withdraw", amt)
			if err != nil {
				return Prepared{}, err
			}
			return Prepared{
				Call:    tx.Call{To: to, Value: big.NewInt(0), Data: data},
				Summary: fmt.Sprintf("Unwrap %s WETH -> ETH", eth18(amt)),
				Review: []ReviewRow{
					{"Action", "Unwrap WETH to ETH"},
					{"Contract", "WETH · " + to.Hex()},
					{"Function", "withdraw(uint256)"},
					{"Amount", eth18(amt) + " WETH"},
				},
			}, nil
		},
	},
	{
		ID:          "lido.deposit",
		Name:        "Deposit ETH to Lido (ETH -> stETH)",
		Description: "Stake ETH with Lido for stETH, 1:1.",
		Fields:      []Field{amountField("Amount (ETH)", "ETH to deposit")},
		contracts:   map[uint64]common.Address{1: stethMainnet},
		build: func(a Action, chainID uint64, in Inputs) (Prepared, error) {
			amt, err := in.amount("amount")
			if err != nil {
				return Prepared{}, err
			}
			to := a.contracts[chainID]
			data, err := lidoSubmitABI.Pack("submit", common.Address{})
			if err != nil {
				return Prepared{}, err
			}
			return Prepared{
				Call:    tx.Call{To: to, Value: amt, Data: data},
				Summary: fmt.Sprintf("Deposit %s ETH to Lido -> stETH", eth18(amt)),
				Review: []ReviewRow{
					{"Action", "Deposit ETH to Lido"},
					{"Contract", "Lido (stETH) · " + to.Hex()},
					{"Function", "submit(address referral)"},
					{"Referral", "none (0x0)"},
					{"Value", eth18(amt) + " ETH"},
				},
			}, nil
		},
	},
	{
		ID:          "lido.withdraw",
		Name:        "Withdraw ETH from Lido (stETH -> ETH)",
		Description: "Queue stETH for withdrawal; claim the ETH later.",
		Fields:      []Field{amountField("Amount (stETH)", "stETH to withdraw")},
		contracts:   map[uint64]common.Address{1: lidoUnstMainnet},
		build: func(a Action, chainID uint64, in Inputs) (Prepared, error) {
			amt, err := in.amount("amount")
			if err != nil {
				return Prepared{}, err
			}
			to := a.contracts[chainID]
			data, err := lidoWithdrawABI.Pack("requestWithdrawals", []*big.Int{amt}, in.Account)
			if err != nil {
				return Prepared{}, err
			}
			return Prepared{
				Call:      tx.Call{To: to, Value: big.NewInt(0), Data: data},
				Summary:   fmt.Sprintf("Request Lido withdrawal of %s stETH", eth18(amt)),
				Approvals: []Approval{{Token: stethMainnet, Spender: to, Amount: amt, Symbol: "stETH", Decimals: 18}},
				Note:      "Creates a withdrawal request; claim the ETH later once processed.",
				Review: []ReviewRow{
					{"Action", "Request Lido withdrawal (stETH -> ETH)"},
					{"Contract", "Lido Withdrawal Queue · " + to.Hex()},
					{"Function", "requestWithdrawals(uint256[], address)"},
					{"Amount", eth18(amt) + " stETH"},
					{"Owner", in.Account.Hex()},
				},
			}, nil
		},
	},
	{
		ID:          "lido.claim",
		Name:        "Claim Lido withdrawal (get ETH)",
		Description: "Claim ETH from a finalized withdrawal request.",
		Fields:      []Field{{Key: "request_id", Label: "Request ID (NFT token id)", Kind: FieldUint256, Hint: "e.g. 12345"}},
		contracts:   map[uint64]common.Address{1: lidoUnstMainnet},
		build: func(a Action, chainID uint64, in Inputs) (Prepared, error) {
			id, err := in.uint("request_id")
			if err != nil {
				return Prepared{}, err
			}
			to := a.contracts[chainID]
			data, err := lidoClaimABI.Pack("claimWithdrawal", id)
			if err != nil {
				return Prepared{}, err
			}
			return Prepared{
				Call:    tx.Call{To: to, Value: big.NewInt(0), Data: data},
				Summary: fmt.Sprintf("Claim Lido withdrawal request #%s", id),
				Note:    "Only claimable once the request is finalized (processed by Lido) and owned by this account; otherwise it will revert.",
				Review: []ReviewRow{
					{"Action", "Claim Lido withdrawal (get ETH)"},
					{"Contract", "Lido Withdrawal Queue · " + to.Hex()},
					{"Function", "claimWithdrawal(uint256)"},
					{"Request ID", id.String()},
				},
			}, nil
		},
	},
	{
		ID:          "wsteth.wrap",
		Name:        "Wrap stETH (stETH -> wstETH)",
		Description: "stETH in, non-rebasing wstETH out.",
		Fields:      []Field{amountField("Amount (stETH)", "stETH to wrap")},
		contracts:   map[uint64]common.Address{1: wstethMainnet},
		build: func(a Action, chainID uint64, in Inputs) (Prepared, error) {
			amt, err := in.amount("amount")
			if err != nil {
				return Prepared{}, err
			}
			to := a.contracts[chainID]
			data, err := wstethWrapABI.Pack("wrap", amt)
			if err != nil {
				return Prepared{}, err
			}
			return Prepared{
				Call:      tx.Call{To: to, Value: big.NewInt(0), Data: data},
				Summary:   fmt.Sprintf("Wrap %s stETH -> wstETH", eth18(amt)),
				Approvals: []Approval{{Token: stethMainnet, Spender: to, Amount: amt, Symbol: "stETH", Decimals: 18}},
				Review: []ReviewRow{
					{"Action", "Wrap stETH to wstETH"},
					{"Contract", "wstETH · " + to.Hex()},
					{"Function", "wrap(uint256)"},
					{"Amount", eth18(amt) + " stETH"},
				},
			}, nil
		},
	},
	{
		ID:          "wsteth.unwrap",
		Name:        "Unwrap wstETH (wstETH -> stETH)",
		Description: "wstETH in, stETH out.",
		Fields:      []Field{amountField("Amount (wstETH)", "wstETH to unwrap")},
		contracts:   map[uint64]common.Address{1: wstethMainnet},
		build: func(a Action, chainID uint64, in Inputs) (Prepared, error) {
			amt, err := in.amount("amount")
			if err != nil {
				return Prepared{}, err
			}
			to := a.contracts[chainID]
			data, err := wstethUnwrapABI.Pack("unwrap", amt)
			if err != nil {
				return Prepared{}, err
			}
			return Prepared{
				Call:    tx.Call{To: to, Value: big.NewInt(0), Data: data},
				Summary: fmt.Sprintf("Unwrap %s wstETH -> stETH", eth18(amt)),
				Review: []ReviewRow{
					{"Action", "Unwrap wstETH to stETH"},
					{"Contract", "wstETH · " + to.Hex()},
					{"Function", "unwrap(uint256)"},
					{"Amount", eth18(amt) + " wstETH"},
				},
			}, nil
		},
	},
}
