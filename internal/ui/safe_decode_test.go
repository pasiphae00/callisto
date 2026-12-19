package ui

import (
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/pasiphae00/callisto/internal/actions"
	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/safe"
)

var (
	tSafe  = common.HexToAddress("0x1111111111111111111111111111111111111111")
	tRecip = common.HexToAddress("0x2222222222222222222222222222222222222222")
	tUSDC  = actions.Token{Address: common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"), Symbol: "USDC", Decimals: 6}
)

func usdcLookup(a common.Address) (actions.Token, bool) {
	if a == tUSDC.Address {
		return tUSDC, true
	}
	return actions.Token{}, false
}

// The whole feature end to end, minus the network: "borrow 1000 USDC from Aave v3
// and send it to X" becomes ONE Safe transaction — a MultiSend of exactly
// [Pool.borrow, USDC.transfer] — and decoding that stored transaction (as a
// co-owner's Callisto would) reads back the same two steps.
func TestBorrowAndSendPacksOneAtomicSafeTxAndDecodesBack(t *testing.T) {
	act, ok := actions.ByID("aave3.borrow_send")
	if !ok {
		t.Fatal("aave3.borrow_send not registered")
	}
	prepared, err := act.Build(1, actions.Inputs{
		Amounts: map[string]*big.Int{"amount": big.NewInt(1_000_000_000)},
		Tokens:  map[string]actions.Token{"asset": tUSDC},
		Addrs:   map[string]common.Address{"recipient": tRecip},
		Account: tSafe,
	})
	if err != nil {
		t.Fatal(err)
	}
	stx, err := packSafeTx(nil, prepared, 42)
	if err != nil {
		t.Fatal(err)
	}
	if stx.Operation != safe.DelegateCall || stx.Nonce.Uint64() != 42 {
		t.Fatalf("expected a MultiSend delegatecall at nonce 42, got op=%d nonce=%s", stx.Operation, stx.Nonce)
	}
	calls, ok := safe.DecodeMultiSend(stx)
	if !ok || len(calls) != 2 {
		t.Fatalf("batch should hold exactly borrow + transfer, got %d (ok=%v)", len(calls), ok)
	}

	d := describeSafeTx(1, tSafe, stx, usdcLookup)
	if d.Warn != "" {
		t.Errorf("a registry-built batch should not warn: %q", d.Warn)
	}
	if len(d.Lines) != 2 ||
		!strings.Contains(d.Lines[0], "Aave v3 Pool: borrow 1000 USDC") ||
		!strings.Contains(d.Lines[0], "on behalf of "+tSafe.Hex()) ||
		!strings.Contains(d.Lines[1], "transfer 1000 USDC to "+tRecip.Hex()) {
		t.Errorf("decoded lines = %q", d.Lines)
	}
	if len(d.Tokens) != 2 || d.Tokens[0] != tUSDC.Address {
		t.Errorf("tokens to look up = %v", d.Tokens)
	}
}

// A single-call action is not wrapped in a MultiSend; an action needing an
// approval is, with the approve first.
func TestPackSafeTxSingleVersusBatched(t *testing.T) {
	act, _ := actions.ByID("aave3.borrow")
	prepared, _ := act.Build(1, actions.Inputs{
		Amounts: map[string]*big.Int{"amount": big.NewInt(1)},
		Tokens:  map[string]actions.Token{"asset": tUSDC},
		Account: tSafe,
	})
	stx, err := packSafeTx(nil, prepared, 0)
	if err != nil || stx.Operation != safe.Call || stx.To != prepared.Call.To {
		t.Fatalf("single call should go out as a plain Call: %+v (%v)", stx, err)
	}

	ap := []actions.Approval{{Token: tUSDC.Address, Spender: tRecip, Amount: big.NewInt(7)}}
	stx, err = packSafeTx(ap, prepared, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls, ok := safe.DecodeMultiSend(stx)
	if !ok || len(calls) != 2 || calls[0].To != tUSDC.Address || calls[1].To != prepared.Call.To {
		t.Fatalf("approval must be batched ahead of the action, got %+v", calls)
	}
	if d := describeSafeTx(1, tSafe, stx, usdcLookup); !strings.Contains(d.Lines[0], "approve "+tRecip.Hex()) {
		t.Errorf("approve line = %q", d.Lines[0])
	}
}

func TestDescribeSafeTxFlagsWhatItCannotVouchFor(t *testing.T) {
	// Owner management is decoded from calldata.
	add, _ := safe.EncodeAddOwner(tRecip, 2)
	d := describeSafeTx(1, tSafe, safe.NewSafeTx(tSafe, big.NewInt(0), add, 0), nil)
	if d.Warn != "" || d.Lines[0] != "Add owner "+tRecip.Hex()+", threshold 2" {
		t.Errorf("add owner: %+v", d)
	}

	// An unknown self-call (e.g. enableModule) is dangerous and says so.
	d = describeSafeTx(1, tSafe, safe.NewSafeTx(tSafe, big.NewInt(0), []byte{0x61, 0x0b, 0x59, 0x25, 0, 0}, 0), nil)
	if d.Warn != warnSelf {
		t.Errorf("unknown self-call should warn, got %+v", d)
	}

	// ...including when it hides inside an otherwise ordinary batch.
	xfer := safe.MultiSendCall{To: tUSDC.Address, Value: big.NewInt(0), Data: []byte{1, 2, 3, 4}}
	self := safe.MultiSendCall{To: tSafe, Value: big.NewInt(0), Data: []byte{0x61, 0x0b, 0x59, 0x25}}
	batch, _ := safe.BuildMultiSend([]safe.MultiSendCall{xfer, self}, 0)
	if d = describeSafeTx(1, tSafe, batch, nil); d.Warn != warnSelf || len(d.Lines) != 2 {
		t.Errorf("self-call inside a batch should warn, got %+v", d)
	}

	// A delegatecall to anything but the recognized MultiSend is flagged.
	evil := safe.NewSafeTx(tRecip, big.NewInt(0), []byte{1, 2, 3, 4}, 0)
	evil.Operation = safe.DelegateCall
	if d = describeSafeTx(1, tSafe, evil, nil); d.Warn != warnDelegate || !strings.Contains(d.Lines[0], "DELEGATECALL to "+tRecip.Hex()) {
		t.Errorf("foreign delegatecall should warn, got %+v", d)
	}
}

// Token pickers list what the account holds (with balances) ahead of the
// well-known tokens, never the native asset, and never a token twice. A picked
// option parses back to its address whatever the symbol or note contain.
func TestHeldTokenOptions(t *testing.T) {
	dai := common.HexToAddress("0x6B175474E89094C44Da98b954EedeAC495271d0F")
	held := []assets.Asset{
		{Kind: assets.Native, Symbol: "ETH", Decimals: 18, Balance: big.NewInt(1e18)},
		{Kind: assets.Token, Symbol: "USDC", Decimals: 6, Balance: big.NewInt(2_500_000), Contract: tUSDC.Address},
	}
	hints := []assets.TokenHint{{Symbol: "USDC", Address: tUSDC.Address}, {Symbol: "DAI", Address: dai}}

	opts := heldTokenOptions(held, hints)
	if len(opts) != 2 || opts[0].Address != tUSDC.Address || opts[0].Note != "2.5" || opts[1].Address != dai || opts[1].Note != "" {
		t.Fatalf("options = %+v, want held USDC (2.5) then DAI", opts)
	}
	text := tokenOptionText(tokenOption{Symbol: "we ird 0xsym", Note: "1 000", Address: dai})
	words := strings.Fields(text)
	if got := common.HexToAddress(words[len(words)-1]); got != dai {
		t.Errorf("option %q does not end in its address", text)
	}
}
