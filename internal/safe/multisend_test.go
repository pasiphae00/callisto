package safe

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestBuildMultiSend(t *testing.T) {
	a := common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48")
	b := common.HexToAddress("0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0")
	calls := []MultiSendCall{
		{To: a, Value: big.NewInt(0), Data: []byte{0x01, 0x02}},       // 2-byte data
		{To: b, Value: big.NewInt(5), Data: []byte{0x03, 0x04, 0x05}}, // 3-byte data
	}
	stx, err := BuildMultiSend(calls, 7)
	if err != nil {
		t.Fatalf("BuildMultiSend: %v", err)
	}
	if stx.To != multiSendCallOnly {
		t.Errorf("To = %s, want MultiSendCallOnly %s", stx.To, multiSendCallOnly)
	}
	if stx.Operation != DelegateCall {
		t.Errorf("operation = %d, want DelegateCall (1)", stx.Operation)
	}
	if stx.Nonce.Uint64() != 7 {
		t.Errorf("nonce = %d, want 7", stx.Nonce.Uint64())
	}
	// multiSend(bytes) selector 0x8d80ff0a, then abi-encoded bytes.
	if len(stx.Data) < 4 || common.Bytes2Hex(stx.Data[:4]) != "8d80ff0a" {
		t.Errorf("selector = %x, want 8d80ff0a", stx.Data[:4])
	}

	// Empty batch is rejected.
	if _, err := BuildMultiSend(nil, 0); err == nil {
		t.Error("expected error for empty batch")
	}
}

func TestDecodeMultiSendRoundTrip(t *testing.T) {
	a := common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48")
	b := common.HexToAddress("0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0")
	in := []MultiSendCall{
		{To: a, Value: big.NewInt(0), Data: []byte{0x01, 0x02}},
		{To: b, Value: big.NewInt(5), Data: nil},
		{To: a, Value: big.NewInt(0), Data: make([]byte, 100)},
	}
	stx, err := BuildMultiSend(in, 3)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := DecodeMultiSend(stx)
	if !ok || len(out) != len(in) {
		t.Fatalf("decode ok=%v len=%d, want %d calls", ok, len(out), len(in))
	}
	for i := range in {
		if out[i].To != in[i].To || out[i].Value.Cmp(in[i].Value) != 0 || string(out[i].Data) != string(in[i].Data) {
			t.Errorf("call %d = %+v, want %+v", i, out[i], in[i])
		}
	}
}

// Only an exact, fully-parsing CallOnly batch is ever presented as a batch.
func TestDecodeMultiSendRejectsAnythingElse(t *testing.T) {
	a := common.HexToAddress("0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48")
	good, _ := BuildMultiSend([]MultiSendCall{{To: a, Value: big.NewInt(0), Data: []byte{1, 2, 3}}}, 0)

	plain := good
	plain.Operation = Call
	if _, ok := DecodeMultiSend(plain); ok {
		t.Error("a plain Call to MultiSend is not a batch from the Safe")
	}
	other := good
	other.To = a
	if _, ok := DecodeMultiSend(other); ok {
		t.Error("a delegatecall to some other contract must not decode as a batch")
	}
	if _, ok := DecodeMultiSend(NewSafeTx(a, big.NewInt(0), []byte{1, 2, 3, 4}, 0)); ok {
		t.Error("an ordinary call must not decode as a batch")
	}

	// Hand-pack a payload and corrupt it in the ways that matter.
	entry := func(op byte, data []byte, declared int) []byte {
		p := []byte{op}
		p = append(p, a.Bytes()...)
		p = append(p, make([]byte, 32)...)
		p = append(p, common.LeftPadBytes(big.NewInt(int64(declared)).Bytes(), 32)...)
		return append(p, data...)
	}
	wrap := func(payload []byte) SafeTx {
		data, err := multiSendABI.Pack("multiSend", payload)
		if err != nil {
			t.Fatal(err)
		}
		stx := NewSafeTx(multiSendCallOnly, big.NewInt(0), data, 0)
		stx.Operation = DelegateCall
		return stx
	}
	if _, ok := DecodeMultiSend(wrap(entry(0, []byte{9, 9}, 2))); !ok {
		t.Fatal("hand-packed control case should decode")
	}
	for name, payload := range map[string][]byte{
		"delegatecall entry": entry(1, []byte{9, 9}, 2),
		"truncated data":     entry(0, []byte{9}, 2),
		"trailing bytes":     append(entry(0, []byte{9, 9}, 2), 0xff),
		"empty":              nil,
	} {
		if _, ok := DecodeMultiSend(wrap(payload)); ok {
			t.Errorf("%s: must not decode", name)
		}
	}
}
