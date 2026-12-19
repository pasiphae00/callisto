package actions

import (
	"context"
	"fmt"
	"math/big"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"

	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/rpc"
	"github.com/pasiphae00/callisto/internal/tx"
)

// Aave v3 Pool per chain. Mainnet verified on-chain 2026-12: the Pool and the
// PoolAddressesProvider (0x2f39…4e9e, market id "Aave Ethereum Market") name each
// other. Add a chain only with the same two-way check.
var aaveV3Pool = map[uint64]common.Address{
	1: common.HexToAddress("0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"),
}

// aaveVariableRate is Aave's interestRateMode for variable-rate debt. It is the
// only mode v3 still supports for new borrows (stable-rate borrowing is disabled).
const aaveVariableRate = 2

var (
	aavePoolABI = mustABI(`[
	  {"name":"borrow","type":"function","stateMutability":"nonpayable","inputs":[
	    {"name":"asset","type":"address"},{"name":"amount","type":"uint256"},
	    {"name":"interestRateMode","type":"uint256"},{"name":"referralCode","type":"uint16"},
	    {"name":"onBehalfOf","type":"address"}],"outputs":[]},
	  {"name":"getConfiguration","type":"function","stateMutability":"view","inputs":[
	    {"name":"asset","type":"address"}],"outputs":[{"name":"data","type":"uint256"}]},
	  {"name":"getUserAccountData","type":"function","stateMutability":"view","inputs":[
	    {"name":"user","type":"address"}],"outputs":[
	    {"name":"totalCollateralBase","type":"uint256"},{"name":"totalDebtBase","type":"uint256"},
	    {"name":"availableBorrowsBase","type":"uint256"},{"name":"currentLiquidationThreshold","type":"uint256"},
	    {"name":"ltv","type":"uint256"},{"name":"healthFactor","type":"uint256"}]}
	]`)
	erc20TransferABI = mustABI(`[{"name":"transfer","type":"function","stateMutability":"nonpayable","inputs":[{"name":"to","type":"address"},{"name":"amount","type":"uint256"}],"outputs":[{"name":"","type":"bool"}]}]`)
)

// Reserve-configuration bitmap flags (Aave v3 ReserveConfiguration).
const (
	aaveBitActive    = 56
	aaveBitFrozen    = 57
	aaveBitBorrowing = 58
	aaveBitPaused    = 60
)

func init() {
	borrowFields := []Field{
		{Key: "asset", Label: "Asset", Kind: FieldToken, Hint: "token to borrow (0x… contract)"},
		{Key: "amount", Label: "Amount", Kind: FieldTokenAmount, Of: "asset", Hint: "in whole tokens, e.g. 1000.5"},
	}
	registry = append(registry,
		Action{
			ID:          "aave3.borrow",
			Name:        "Aave v3: Borrow",
			Description: "Borrow against the Safe's Aave collateral (variable rate).",
			Fields:      borrowFields,
			contracts:   aaveV3Pool,
			build:       buildAaveBorrow(false),
			precheck:    precheckAaveBorrow,
		},
		Action{
			ID:          "aave3.borrow_send",
			Name:        "Aave v3: Borrow and send",
			Description: "Borrow, then transfer the borrowed amount — one atomic transaction.",
			Fields: append(append([]Field{}, borrowFields...),
				Field{Key: "recipient", Label: "Send to", Kind: FieldAddress}),
			contracts: aaveV3Pool,
			build:     buildAaveBorrow(true),
			precheck:  precheckAaveBorrow,
		},
	)
}

// buildAaveBorrow builds Pool.borrow(asset, amount, variable, 0, safe) and, when
// send is set, a following asset.transfer(recipient, amount) of the same amount.
// The debt is always taken on behalf of the acting Safe itself.
func buildAaveBorrow(send bool) func(Action, uint64, Inputs) (Prepared, error) {
	return func(a Action, chainID uint64, in Inputs) (Prepared, error) {
		asset, err := in.token("asset")
		if err != nil {
			return Prepared{}, err
		}
		amt, err := in.amount("amount")
		if err != nil {
			return Prepared{}, err
		}
		if in.Account == (common.Address{}) {
			return Prepared{}, fmt.Errorf("no Safe selected")
		}
		pool := a.contracts[chainID]
		data, err := aavePoolABI.Pack("borrow", asset.Address, amt, big.NewInt(aaveVariableRate), uint16(0), in.Account)
		if err != nil {
			return Prepared{}, err
		}
		p := Prepared{
			Call:    tx.Call{To: pool, Value: big.NewInt(0), Data: data},
			Summary: fmt.Sprintf("Borrow %s from Aave v3", asset.format(amt)),
			Note:    "Adds variable-rate debt to this Safe.",
			Review: []ReviewRow{
				{"Action", "Borrow from Aave v3"},
				{"Contract", "Aave v3 Pool · " + pool.Hex()},
				{"Function", "borrow(asset, amount, rateMode, referral, onBehalfOf)"},
				{"Asset", asset.label() + " · " + asset.Address.Hex()},
				{"Amount", asset.format(amt)},
				{"Rate", "variable"},
				{"On behalf of", in.Account.Hex() + " (this Safe)"},
			},
		}
		if !send {
			return p, nil
		}

		to, err := in.addr("recipient")
		if err != nil {
			return Prepared{}, fmt.Errorf("enter a valid recipient")
		}
		switch to {
		case in.Account:
			return Prepared{}, fmt.Errorf("the recipient is this Safe — use \"Aave v3: Borrow\" to keep the funds")
		case asset.Address, pool:
			return Prepared{}, fmt.Errorf("the recipient is a contract in this transaction (%s) — tokens sent there would be lost", to.Hex())
		}
		xfer, err := erc20TransferABI.Pack("transfer", to, amt)
		if err != nil {
			return Prepared{}, err
		}
		p.Then = []Step{{
			Call: tx.Call{To: asset.Address, Value: big.NewInt(0), Data: xfer},
			Review: []ReviewRow{
				{"Action", "Transfer " + asset.label()},
				{"Contract", asset.label() + " · " + asset.Address.Hex()},
				{"Function", "transfer(to, amount)"},
				{"To", to.Hex()},
				{"Amount", asset.format(amt)},
			},
		}}
		p.Summary = fmt.Sprintf("Borrow %s from Aave v3 and send to %s", asset.format(amt), to.Hex())
		return p, nil
	}
}

// precheckAaveBorrow reads the reserve's configuration and the Safe's Aave account
// before review. It rejects a borrow that cannot succeed (asset not listed, or
// frozen/paused/not borrowable; Safe has no borrowing power) and returns the
// account's current standing as review context. Whether *this amount* fits is left
// to the simulation: sizing it here would need the asset's oracle price.
func precheckAaveBorrow(ctx context.Context, client rpc.Client, a Action, chainID uint64, in Inputs) ([]ReviewRow, error) {
	asset, err := in.token("asset")
	if err != nil {
		return nil, err
	}
	pool := a.contracts[chainID]

	var cfg *big.Int
	if err := aaveCall(ctx, client, pool, &cfg, "getConfiguration", asset.Address); err != nil {
		return nil, fmt.Errorf("read Aave reserve: %w", err)
	}
	switch {
	case cfg.Sign() == 0:
		return nil, fmt.Errorf("%s is not listed on Aave v3", asset.label())
	case cfg.Bit(aaveBitActive) == 0:
		return nil, fmt.Errorf("the Aave v3 %s reserve is not active", asset.label())
	case cfg.Bit(aaveBitPaused) == 1:
		return nil, fmt.Errorf("the Aave v3 %s reserve is paused", asset.label())
	case cfg.Bit(aaveBitFrozen) == 1:
		return nil, fmt.Errorf("the Aave v3 %s reserve is frozen (no new borrows)", asset.label())
	case cfg.Bit(aaveBitBorrowing) == 0:
		return nil, fmt.Errorf("borrowing %s is disabled on Aave v3", asset.label())
	}

	var acct struct {
		TotalCollateralBase         *big.Int
		TotalDebtBase               *big.Int
		AvailableBorrowsBase        *big.Int
		CurrentLiquidationThreshold *big.Int
		Ltv                         *big.Int
		HealthFactor                *big.Int
	}
	if err := aaveCall(ctx, client, pool, &acct, "getUserAccountData", in.Account); err != nil {
		return nil, fmt.Errorf("read Aave account: %w", err)
	}
	if acct.TotalCollateralBase.Sign() == 0 {
		return nil, fmt.Errorf("this Safe has no collateral on Aave v3 — supply collateral before borrowing")
	}
	if acct.AvailableBorrowsBase.Sign() == 0 {
		return nil, fmt.Errorf("this Safe has no borrowing power left on Aave v3")
	}
	return []ReviewRow{
		{"Borrowing power", "$" + aaveUSD(acct.AvailableBorrowsBase) + " available"},
		{"Debt before", "$" + aaveUSD(acct.TotalDebtBase)},
		{"Health factor before", aaveHealth(acct.HealthFactor)},
	}, nil
}

// aaveCall eth_calls a Pool view method and unpacks the result into out.
func aaveCall(ctx context.Context, client rpc.Client, pool common.Address, out interface{}, method string, args ...interface{}) error {
	input, err := aavePoolABI.Pack(method, args...)
	if err != nil {
		return err
	}
	raw, err := client.CallContract(ctx, ethereum.CallMsg{To: &pool, Data: input}, nil)
	if err != nil {
		return err
	}
	return aavePoolABI.UnpackIntoInterface(out, method, raw)
}

// aaveUSD formats an Aave "base currency" amount (USD, 8 decimals) to 2 dp.
func aaveUSD(v *big.Int) string { return assets.FormatDisplay(v, 8, 2) }

// aaveHealth formats a health factor (1e18 fixed point). With no debt Aave
// reports uint256 max, shown as "no debt".
func aaveHealth(hf *big.Int) string {
	if hf.BitLen() > 128 {
		return "no debt"
	}
	return assets.FormatDisplay(hf, 18, 2)
}
