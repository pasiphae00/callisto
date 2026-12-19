//go:build integration

// Live checks of the Aave v3 action against Ethereum mainnet:
//
//	go test -tags integration ./internal/actions/
//
// Override the endpoint with CALLISTO_TEST_MAINNET_RPC. Nothing is signed or
// sent: every call is an eth_call.
package actions

import (
	"context"
	"math/big"
	"os"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/pasiphae00/callisto/internal/rpc"
)

func dialMainnet(t *testing.T) (*rpc.Connection, context.Context) {
	t.Helper()
	url := os.Getenv("CALLISTO_TEST_MAINNET_RPC")
	if url == "" {
		url = "https://ethereum-rpc.publicnode.com"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	conn, err := rpc.Dial(ctx, rpc.Endpoint{Name: "integration", URL: url})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(conn.Close)
	if conn.ChainID.Uint64() != 1 {
		t.Skipf("endpoint is chain %s, not mainnet", conn.ChainID)
	}
	return conn, ctx
}

// The registry's Pool address is the one Aave's own PoolAddressesProvider names.
func TestIntegrationAavePoolIsCanonical(t *testing.T) {
	conn, ctx := dialMainnet(t)
	pool := aaveV3Pool[1]
	call := func(to common.Address, sig string) common.Address {
		out, err := conn.Client.CallContract(ctx, ethereum.CallMsg{To: &to, Data: crypto.Keccak256([]byte(sig))[:4]}, nil)
		if err != nil || len(out) != 32 {
			t.Fatalf("%s on %s: %v (%d bytes)", sig, to.Hex(), err, len(out))
		}
		return common.BytesToAddress(out)
	}
	provider := call(pool, "ADDRESSES_PROVIDER()")
	if got := call(provider, "getPool()"); got != pool {
		t.Fatalf("provider %s names pool %s, registry has %s", provider.Hex(), got.Hex(), pool.Hex())
	}
	t.Logf("Pool %s <-> PoolAddressesProvider %s", pool.Hex(), provider.Hex())
}

// The pre-flight reads real reserve + account state: a listed, borrowable asset
// gets past the reserve check; an unlisted token and an account with no
// collateral are refused in words.
func TestIntegrationAavePrecheckAgainstMainnet(t *testing.T) {
	conn, ctx := dialMainnet(t)
	a, _ := ByID("aave3.borrow")
	usdc := Token{Address: common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"), Symbol: "USDC", Decimals: 6}
	// An address nobody uses (well-known burn addresses hold dust collateral).
	nobody := common.BytesToAddress(crypto.Keccak256([]byte("callisto: no aave position"))[12:])

	in := Inputs{Amounts: map[string]*big.Int{"amount": big.NewInt(1_000_000)}, Tokens: map[string]Token{"asset": usdc}, Account: nobody}
	_, err := a.Precheck(ctx, conn.Client, 1, in)
	if err == nil || err.Error() != "this Safe has no collateral on Aave v3 — supply collateral before borrowing" {
		t.Errorf("an account with no collateral should be refused for that reason, got: %v", err)
	}

	// The Pool itself is certainly not a listed reserve asset.
	in.Tokens["asset"] = Token{Address: aaveV3Pool[1], Symbol: "POOL"}
	if _, err := a.Precheck(ctx, conn.Client, 1, in); err == nil || err.Error() != "POOL is not listed on Aave v3" {
		t.Errorf("an unlisted asset should be refused for that reason, got: %v", err)
	}
}

// The borrow calldata is accepted by the real Pool: find an account that recently
// supplied collateral and still has borrowing power, pass the pre-flight for it,
// and eth_call the exact borrow the action builds from that account.
func TestIntegrationAaveBorrowCallSucceedsForARealBorrower(t *testing.T) {
	conn, ctx := dialMainnet(t)
	a, _ := ByID("aave3.borrow")
	pool := aaveV3Pool[1]
	usdc := Token{Address: common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"), Symbol: "USDC", Decimals: 6}

	head, err := conn.Client.BlockNumber(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Supply(address indexed reserve, address user, address indexed onBehalfOf, uint256 amount, uint16 indexed referralCode)
	topic := crypto.Keccak256Hash([]byte("Supply(address,address,address,uint256,uint16)"))
	logs, err := conn.Client.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(head - 3000), ToBlock: new(big.Int).SetUint64(head),
		Addresses: []common.Address{pool}, Topics: [][]common.Hash{{topic}},
	})
	if err != nil {
		t.Skipf("endpoint did not serve the Supply log scan: %v", err)
	}

	tried := map[common.Address]bool{}
	for i := len(logs) - 1; i >= 0 && len(tried) < 40; i-- {
		user := common.BytesToAddress(logs[i].Topics[2].Bytes())
		if tried[user] {
			continue
		}
		tried[user] = true
		in := Inputs{Amounts: map[string]*big.Int{"amount": big.NewInt(1_000_000)}, Tokens: map[string]Token{"asset": usdc}, Account: user}
		rows, perr := a.Precheck(ctx, conn.Client, 1, in)
		if perr != nil {
			continue // no borrowing power; try the next supplier
		}
		p, berr := a.Build(1, in)
		if berr != nil {
			t.Fatal(berr)
		}
		if _, cerr := conn.Client.CallContract(ctx, ethereum.CallMsg{From: user, To: &p.Call.To, Data: p.Call.Data}, nil); cerr != nil {
			t.Logf("%s: borrow eth_call reverted (%v); trying another account", user.Hex(), cerr)
			continue
		}
		t.Logf("borrow of 1 USDC accepted by the Pool for %s; pre-flight context: %v", user.Hex(), rows)
		return
	}
	t.Skipf("no account with spare borrowing power among %d recent suppliers", len(tried))
}
