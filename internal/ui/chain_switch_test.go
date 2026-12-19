package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2/test"

	"github.com/pasiphae00/callisto/internal/actions"
	"github.com/pasiphae00/callisto/internal/config"
	"github.com/pasiphae00/callisto/internal/rpc"
	"github.com/pasiphae00/callisto/internal/safe"
	"github.com/pasiphae00/callisto/internal/store"
)

// fakeNode is a minimal JSON-RPC server that reports a chain ID and a head, and
// refuses everything else — enough for the app to connect and for panes to react.
func fakeNode(t *testing.T, chainID uint64) rpc.Endpoint {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_chainId":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x%x"}`, req.ID, chainID)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"not served by the test node"}}`, req.ID)
		}
	}))
	t.Cleanup(srv.Close)
	return rpc.Endpoint{Name: fmt.Sprintf("test-%d", chainID), URL: srv.URL}
}

func connect(t *testing.T, a *App, e rpc.Endpoint) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.rpc.Connect(ctx, e); err != nil {
		t.Fatalf("connect %s: %v", e.Name, err)
	}
}

func safeTestApp(t *testing.T) (*App, *safePane, *config.Config) {
	t.Helper()
	test.NewApp()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	st, err := store.OpenAt(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{}
	if err := cfg.UpsertSafe(safe.Descriptor{
		ID: "s1", Label: "Treasury", Address: "0x1c511D88ba898b4D9cd9113D13B9c360a02Fcea1",
		ChainID: 1, Threshold: 2,
		Owners: []safe.OwnerLabel{{Address: "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", Label: "Alice"}},
	}); err != nil {
		t.Fatal(err)
	}
	cfg.ActiveSafe = "s1"
	a := New(cfg, st)
	t.Cleanup(a.rpc.Disconnect)
	p := newSafePane(a)
	w := test.NewWindow(p.build())
	t.Cleanup(w.Close)
	a.window = w
	return a, p, cfg
}

// Connecting to another chain must leave a Safe exactly as configured. It used to
// be re-read at the same address on whatever chain was connected and have its
// chain ID (and owners) overwritten — which also hid its proposals.
func TestSafeIsNotRewrittenWhenConnectedToAnotherChain(t *testing.T) {
	a, p, cfg := safeTestApp(t)
	before := cfg.Safes[0]

	connect(t, a, fakeNode(t, 8453)) // Base
	if !strings.Contains(p.status.Text, "This Safe is on Ethereum") {
		t.Errorf("status should say the Safe is on another chain, got %q", p.status.Text)
	}
	desc, _ := p.selectedSafe()
	if _, err := p.safeConn(desc); err == nil {
		t.Error("no proposing/executing against a Safe while connected to another chain")
	}
	if _, _, ok := p.assetsView.target(); ok {
		t.Error("Safe balances must not be loaded from another chain")
	}
	after := cfg.Safes[0]
	if after.ChainID != 1 || after.Threshold != before.Threshold || len(after.Owners) != len(before.Owners) {
		t.Errorf("Safe descriptor changed by a chain switch: %+v", after)
	}
	if cfg.ActiveEndpoint != "test-8453" {
		t.Errorf("active endpoint = %q, want it to follow the live connection", cfg.ActiveEndpoint)
	}

	// Back on the Safe's chain it is usable again.
	connect(t, a, fakeNode(t, 1))
	if _, err := p.safeConn(desc); err != nil {
		t.Errorf("Safe should be usable on its own chain: %v", err)
	}
}

// The Build tab offers the Aave actions on mainnet with the right inputs, and
// drops them (selection and fields included) when the chain has no vetted Pool.
func TestBuildTabAaveFieldsFollowTheChain(t *testing.T) {
	a, p, _ := safeTestApp(t)
	b := p.buildView

	connect(t, a, fakeNode(t, 1))
	found := false
	for _, name := range b.actionSel.Options {
		if name == "Aave v3: Borrow and send" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Aave borrow-and-send not offered on mainnet: %v", b.actionSel.Options)
	}
	b.actionSel.SetSelected("Aave v3: Borrow and send")
	if len(b.inputs) != 3 {
		t.Fatalf("inputs = %d, want asset + amount + recipient", len(b.inputs))
	}
	if b.inputs[0].token == nil || b.inputs[1].entry == nil || b.inputs[2].addr == nil {
		t.Errorf("wrong widgets for the fields: %+v", b.inputs)
	}
	if b.inputs[1].def.Kind != actions.FieldTokenAmount || b.inputs[1].def.Of != "asset" {
		t.Error("the amount must be denominated in the chosen asset")
	}
	// Nothing entered yet: collecting inputs fails on the token, in words.
	if _, err := b.collectInputs(tSafe); err == nil || !strings.Contains(err.Error(), "Asset") {
		t.Errorf("empty form should be refused at the asset field, got %v", err)
	}

	connect(t, a, fakeNode(t, 8453))
	if b.current != nil || len(b.inputs) != 0 || len(b.actionSel.Options) != 0 {
		t.Errorf("switching to a chain without the action should clear it: current=%v inputs=%d opts=%v",
			b.current, len(b.inputs), b.actionSel.Options)
	}
}
