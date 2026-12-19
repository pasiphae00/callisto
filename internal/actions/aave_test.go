package actions

import (
	"context"
	"math/big"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"

	"github.com/pasiphae00/callisto/internal/rpc"
	"github.com/pasiphae00/callisto/internal/tx"
)

var (
	testSafe  = common.HexToAddress("0x1111111111111111111111111111111111111111")
	testRecip = common.HexToAddress("0x2222222222222222222222222222222222222222")
	usdc      = Token{Address: common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"), Symbol: "USDC", Decimals: 6}
	poolMain  = common.HexToAddress("0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2")
)

func borrowInputs(amount int64, recipient common.Address) Inputs {
	return Inputs{
		Amounts: map[string]*big.Int{"amount": big.NewInt(amount)},
		Tokens:  map[string]Token{"asset": usdc},
		Addrs:   map[string]common.Address{"recipient": recipient},
		Account: testSafe,
	}
}

// word returns the i-th 32-byte argument word of ABI calldata.
func word(data []byte, i int) []byte { return data[4+32*i : 4+32*(i+1)] }

func TestAaveBorrowCalldata(t *testing.T) {
	a, ok := ByID("aave3.borrow")
	if !ok || !a.AvailableOn(1) {
		t.Fatal("aave3.borrow missing or not on mainnet")
	}
	p, err := a.Build(1, borrowInputs(1_500_000_000, common.Address{})) // 1500 USDC
	if err != nil {
		t.Fatal(err)
	}
	if p.Call.To != poolMain || p.Call.Value.Sign() != 0 {
		t.Errorf("call = to %s value %s, want the mainnet Pool and zero value", p.Call.To, p.Call.Value)
	}
	// borrow(address,uint256,uint256,uint16,address) = 0xa415bcad
	if got := selector(p.Call.Data); got != "a415bcad" {
		t.Errorf("selector = %s, want a415bcad", got)
	}
	if len(p.Call.Data) != 4+5*32 {
		t.Fatalf("calldata length = %d", len(p.Call.Data))
	}
	if common.BytesToAddress(word(p.Call.Data, 0)) != usdc.Address {
		t.Error("arg 0 should be the asset")
	}
	if new(big.Int).SetBytes(word(p.Call.Data, 1)).Int64() != 1_500_000_000 {
		t.Error("arg 1 should be the amount in base units")
	}
	if new(big.Int).SetBytes(word(p.Call.Data, 2)).Int64() != 2 {
		t.Error("arg 2 should be rate mode 2 (variable)")
	}
	if new(big.Int).SetBytes(word(p.Call.Data, 3)).Sign() != 0 {
		t.Error("arg 3 (referral) should be 0")
	}
	if common.BytesToAddress(word(p.Call.Data, 4)) != testSafe {
		t.Error("the debt must be taken on behalf of the Safe itself")
	}
	if len(p.Then) != 0 || len(p.Approvals) != 0 {
		t.Error("a plain borrow is one call with no approval")
	}
	if !strings.Contains(p.Summary, "1500 USDC") {
		t.Errorf("summary = %q", p.Summary)
	}
}

func TestAaveBorrowAndSendIsTwoStepsOfTheSameAmount(t *testing.T) {
	a, _ := ByID("aave3.borrow_send")
	p, err := a.Build(1, borrowInputs(250_000_000, testRecip))
	if err != nil {
		t.Fatal(err)
	}
	calls := p.Calls()
	if len(calls) != 2 {
		t.Fatalf("calls = %d, want borrow then transfer", len(calls))
	}
	if calls[0].To != poolMain || selector(calls[0].Data) != "a415bcad" {
		t.Error("step 1 should be Pool.borrow")
	}
	x := calls[1]
	if x.To != usdc.Address || selector(x.Data) != "a9059cbb" || len(x.Data) != 4+2*32 {
		t.Fatalf("step 2 should be USDC.transfer, got to=%s sel=%s", x.To, selector(x.Data))
	}
	if common.BytesToAddress(word(x.Data, 0)) != testRecip {
		t.Error("transfer recipient mismatch")
	}
	if string(word(x.Data, 1)) != string(word(calls[0].Data, 1)) {
		t.Error("the transferred amount must equal the borrowed amount")
	}
	if !strings.Contains(p.Summary, testRecip.Hex()) {
		t.Errorf("summary should carry the full recipient: %q", p.Summary)
	}
	if len(p.Then[0].Review) == 0 {
		t.Error("the transfer step needs its own review rows")
	}
}

func TestAaveBorrowAndSendRejectsBadRecipients(t *testing.T) {
	a, _ := ByID("aave3.borrow_send")
	for name, to := range map[string]common.Address{
		"zero":      {},
		"the Safe":  testSafe,
		"the token": usdc.Address,
		"the Pool":  poolMain,
	} {
		if _, err := a.Build(1, borrowInputs(1, to)); err == nil {
			t.Errorf("recipient = %s should be rejected", name)
		}
	}
	if _, err := a.Build(1, borrowInputs(0, testRecip)); err == nil {
		t.Error("zero amount should be rejected")
	}
	if _, err := a.Build(8453, borrowInputs(1, testRecip)); err == nil {
		t.Error("a chain with no vetted Pool should be rejected")
	}
}

// stubClient answers eth_call from a function; every other method is absent.
type stubClient struct {
	rpc.Client
	call func(to common.Address, data []byte) ([]byte, error)
}

func (s stubClient) CallContract(_ context.Context, msg ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	return s.call(*msg.To, msg.Data)
}

// aaveStub serves getConfiguration + getUserAccountData with the given values.
func aaveStub(cfg *big.Int, collateral, debt, available int64, health *big.Int) stubClient {
	return stubClient{call: func(to common.Address, data []byte) ([]byte, error) {
		m, _ := aavePoolABI.MethodById(data[:4])
		switch m.Name {
		case "getConfiguration":
			return m.Outputs.Pack(cfg)
		case "getUserAccountData":
			return m.Outputs.Pack(big.NewInt(collateral), big.NewInt(debt), big.NewInt(available),
				big.NewInt(8000), big.NewInt(7500), health)
		}
		return nil, ethereum.NotFound
	}}
}

func reserveCfg(bits ...uint) *big.Int {
	v := big.NewInt(0x1e78) // some non-zero risk params so "listed" != flags
	for _, b := range bits {
		v.SetBit(v, int(b), 1)
	}
	return v
}

func TestAaveBorrowPrecheck(t *testing.T) {
	a, _ := ByID("aave3.borrow")
	in := borrowInputs(1, common.Address{})
	healthy := new(big.Int).Mul(big.NewInt(231), big.NewInt(1e16)) // 2.31
	ok := reserveCfg(aaveBitActive, aaveBitBorrowing)

	rows, err := a.Precheck(context.Background(), aaveStub(ok, 5_000_00000000, 1_000_00000000, 2_500_00000000, healthy), 1, in)
	if err != nil {
		t.Fatalf("healthy account should pass: %v", err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.Key] = r.Value
	}
	if got["Borrowing power"] != "$2500 available" || got["Health factor before"] != "2.31" {
		t.Errorf("context rows = %v", got)
	}

	// No debt: Aave reports max uint for the health factor.
	maxU := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	rows, err = a.Precheck(context.Background(), aaveStub(ok, 1, 0, 1, maxU), 1, in)
	if err != nil || rows[len(rows)-1].Value != "no debt" {
		t.Errorf("no-debt account: rows=%v err=%v", rows, err)
	}

	fails := map[string]stubClient{
		"not listed":         aaveStub(big.NewInt(0), 1, 0, 1, healthy),
		"inactive":           aaveStub(reserveCfg(aaveBitBorrowing), 1, 0, 1, healthy),
		"frozen":             aaveStub(reserveCfg(aaveBitActive, aaveBitBorrowing, aaveBitFrozen), 1, 0, 1, healthy),
		"paused":             aaveStub(reserveCfg(aaveBitActive, aaveBitBorrowing, aaveBitPaused), 1, 0, 1, healthy),
		"borrowing disabled": aaveStub(reserveCfg(aaveBitActive), 1, 0, 1, healthy),
		"no collateral":      aaveStub(ok, 0, 0, 0, maxU),
		"no borrowing power": aaveStub(ok, 5, 5, 0, healthy),
	}
	for name, c := range fails {
		if _, err := a.Precheck(context.Background(), c, 1, in); err == nil {
			t.Errorf("%s: precheck should fail", name)
		}
	}
}

func TestDescribe(t *testing.T) {
	lookup := func(a common.Address) (Token, bool) {
		if a == usdc.Address {
			return usdc, true
		}
		return Token{}, false
	}
	a, _ := ByID("aave3.borrow_send")
	p, _ := a.Build(1, borrowInputs(250_000_000, testRecip))
	calls := p.Calls()

	borrow := Describe(1, calls[0], lookup)
	for _, want := range []string{"Aave v3 Pool", "borrow 250 USDC", "variable", testSafe.Hex()} {
		if !strings.Contains(borrow, want) {
			t.Errorf("borrow line %q lacks %q", borrow, want)
		}
	}
	xfer := Describe(1, calls[1], lookup)
	if !strings.Contains(xfer, "transfer 250 USDC to "+testRecip.Hex()) {
		t.Errorf("transfer line = %q", xfer)
	}
	// Without metadata the amount is honest base units, not a guess at decimals.
	if raw := Describe(1, calls[1], nil); !strings.Contains(raw, "250000000 base units") {
		t.Errorf("raw transfer line = %q", raw)
	}
	if toks := Tokens(1, calls[0]); len(toks) != 1 || toks[0] != usdc.Address {
		t.Errorf("Tokens(borrow) = %v, want the borrowed asset", toks)
	}

	// A borrow() selector on a contract that is not the vetted Pool is not
	// presented as an Aave borrow.
	fake := tx.Call{To: testRecip, Value: big.NewInt(0), Data: calls[0].Data}
	if got := Describe(1, fake, lookup); !strings.Contains(got, "unrecognized call 0xa415bcad") {
		t.Errorf("fake pool line = %q", got)
	}
	// Extra trailing bytes: not decoded as a transfer.
	padded := tx.Call{To: usdc.Address, Value: big.NewInt(0), Data: append(append([]byte{}, calls[1].Data...), 0)}
	if got := Describe(1, padded, lookup); !strings.Contains(got, "unrecognized call") {
		t.Errorf("padded transfer line = %q", got)
	}
	// Unlimited approvals are called out.
	maxU := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	data, _ := describeABI.Pack("approve", testRecip, maxU)
	if got := Describe(1, tx.Call{To: usdc.Address, Data: data}, lookup); !strings.Contains(got, "UNLIMITED") {
		t.Errorf("approve line = %q", got)
	}
	if got := Describe(1, tx.Call{To: testRecip, Value: big.NewInt(1e18)}, nil); got != "Send 1 native to "+testRecip.Hex() {
		t.Errorf("value transfer line = %q", got)
	}
}
