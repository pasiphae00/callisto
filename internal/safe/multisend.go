package safe

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

// multiSendCallOnly is the canonical Safe MultiSendCallOnly v1.3.0 deployment. The
// "CallOnly" variant reverts if any bundled sub-call uses DELEGATECALL, so batching
// through it can only ever perform plain Calls — the safe choice for approve+action
// bundles. It has the same address across the chains Safe supports.
var multiSendCallOnly = common.HexToAddress("0x40A2aCCbd92BCA938b02010E17A5b8929b49130D")

var multiSendABI = mustABI(`[{"name":"multiSend","type":"function","stateMutability":"payable","inputs":[{"name":"transactions","type":"bytes"}],"outputs":[]}]`)

// MultiSendCall is one plain Call in a MultiSend batch.
type MultiSendCall struct {
	To    common.Address
	Value *big.Int
	Data  []byte
}

// BuildMultiSend packs calls into a MultiSend "transactions" blob and returns a SafeTx
// that executes them atomically. The SafeTx targets MultiSendCallOnly with
// operation=DelegateCall, so the batched calls originate from the Safe itself and
// either all succeed or all revert.
//
// Each entry is packed as: operation(1) ‖ to(20) ‖ value(32) ‖ dataLength(32) ‖ data,
// with operation fixed to 0 (Call) — MultiSendCallOnly rejects anything else.
func BuildMultiSend(calls []MultiSendCall, nonce uint64) (SafeTx, error) {
	if len(calls) == 0 {
		return SafeTx{}, fmt.Errorf("safe: empty MultiSend batch")
	}
	var packed []byte
	for _, c := range calls {
		value := c.Value
		if value == nil {
			value = big.NewInt(0)
		}
		packed = append(packed, 0) // operation = Call
		packed = append(packed, c.To.Bytes()...)
		packed = append(packed, common.LeftPadBytes(value.Bytes(), 32)...)
		packed = append(packed, common.LeftPadBytes(big.NewInt(int64(len(c.Data))).Bytes(), 32)...)
		packed = append(packed, c.Data...)
	}
	data, err := multiSendABI.Pack("multiSend", packed)
	if err != nil {
		return SafeTx{}, fmt.Errorf("safe: pack multiSend: %w", err)
	}
	tx := NewSafeTx(multiSendCallOnly, big.NewInt(0), data, nonce)
	tx.Operation = DelegateCall
	return tx, nil
}

// DecodeMultiSend unpacks a SafeTx built by BuildMultiSend back into its calls, so
// a review can show what a batch does rather than an opaque MultiSend blob. ok is
// false unless tx is exactly a DelegateCall to MultiSendCallOnly whose payload
// parses completely into plain Calls — anything else (another target, a
// delegatecall entry, trailing or truncated bytes) is not described as a batch.
func DecodeMultiSend(tx SafeTx) (calls []MultiSendCall, ok bool) {
	if tx.To != multiSendCallOnly || tx.Operation != DelegateCall || len(tx.Data) < 4 {
		return nil, false
	}
	m, err := multiSendABI.MethodById(tx.Data[:4])
	if err != nil {
		return nil, false
	}
	args, err := m.Inputs.Unpack(tx.Data[4:])
	if err != nil || len(args) != 1 {
		return nil, false
	}
	packed, isBytes := args[0].([]byte)
	if !isBytes {
		return nil, false
	}
	const header = 1 + 20 + 32 + 32
	for len(packed) > 0 {
		if len(packed) < header || packed[0] != 0 {
			return nil, false
		}
		n := new(big.Int).SetBytes(packed[53:header])
		if !n.IsUint64() || n.Uint64() > uint64(len(packed)-header) {
			return nil, false
		}
		end := header + int(n.Uint64())
		calls = append(calls, MultiSendCall{
			To:    common.BytesToAddress(packed[1:21]),
			Value: new(big.Int).SetBytes(packed[21:53]),
			Data:  append([]byte(nil), packed[header:end]...),
		})
		packed = packed[end:]
	}
	return calls, len(calls) > 0
}
