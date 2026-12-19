package ui

import (
	"context"
	"fmt"
	"time"

	"fyne.io/fyne/v2"

	"github.com/ethereum/go-ethereum/common"

	"github.com/pasiphae00/callisto/internal/actions"
	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/safe"
	"github.com/pasiphae00/callisto/internal/tx"
)

// safeTxDecoded is what a Safe transaction does, read from its calldata alone —
// never from the proposal's free-text description, which for an imported proposal
// was written by whoever sent it.
type safeTxDecoded struct {
	Lines  []string         // one decoded line per call, in execution order
	Warn   string           // set when something can't be vouched for
	Tokens []common.Address // tokens whose metadata would improve Lines
}

const (
	warnDelegate = "This proposal DELEGATECALLs a contract Callisto does not recognize. That contract's code runs as the Safe and can change its owners or move everything it holds. Sign only if you know exactly what it is."
	warnSelf     = "This proposal calls the Safe itself with a function Callisto does not recognize. Such calls can change owners, modules, or guards. Sign only if you know exactly what it is."
)

// describeSafeTx decodes a Safe transaction: a recognized MultiSend batch is
// expanded into its calls; a call to the Safe itself is decoded as owner/threshold
// management; anything else goes through the action registry's decoder. What can't
// be decoded is shown as opaque, with a warning where it is dangerous.
func describeSafeTx(chainID uint64, safeAddr common.Address, stx safe.SafeTx, lookup actions.TokenLookup) safeTxDecoded {
	var d safeTxDecoded
	one := func(c tx.Call) {
		if c.To == safeAddr {
			if line, ok := safe.DescribeSelfCall(c.Data); ok {
				d.Lines = append(d.Lines, line)
				return
			}
			d.Lines = append(d.Lines, fmt.Sprintf("Unrecognized call to the Safe itself: 0x%x (%d bytes)", c.Data[:min(4, len(c.Data))], len(c.Data)))
			d.Warn = warnSelf
			return
		}
		d.Lines = append(d.Lines, actions.Describe(chainID, c, lookup))
		d.Tokens = append(d.Tokens, actions.Tokens(chainID, c)...)
	}

	if calls, ok := safe.DecodeMultiSend(stx); ok {
		for _, c := range calls {
			one(tx.Call{To: c.To, Value: c.Value, Data: c.Data})
		}
		return d
	}
	if stx.Operation == safe.DelegateCall {
		d.Lines = []string{fmt.Sprintf("DELEGATECALL to %s (%d bytes of calldata)", stx.To.Hex(), len(stx.Data))}
		d.Warn = warnDelegate
		return d
	}
	one(tx.Call{To: stx.To, Value: stx.Value, Data: stx.Data})
	return d
}

// tokenLookup serves token metadata from the pane's cache.
func (p *safePane) tokenLookup(a common.Address) (actions.Token, bool) {
	t, ok := p.tokenMeta[a]
	return t, ok && t.Address != (common.Address{})
}

// fetchTokenMeta reads metadata for tokens not yet looked up (on the Safe's own
// chain) and calls done on the UI thread if any arrived. A token is fetched once;
// a failed read is forgotten so the next render retries it.
func (p *safePane) fetchTokenMeta(desc safe.Descriptor, tokens []common.Address, done func()) {
	conn, err := p.safeConn(desc)
	if err != nil {
		return
	}
	var want []common.Address
	for _, t := range tokens {
		if _, tried := p.tokenMeta[t]; !tried {
			p.tokenMeta[t] = actions.Token{} // in flight; a zero entry is "not known yet"
			want = append(want, t)
		}
	}
	if len(want) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		got := map[common.Address]actions.Token{}
		for _, t := range want {
			if m, merr := assets.Metadata(ctx, conn.Client, t); merr == nil {
				got[t] = actions.Token{Address: t, Symbol: m.Symbol, Decimals: m.Decimals}
			}
		}
		fyne.Do(func() {
			for _, t := range want {
				if m, ok := got[t]; ok {
					p.tokenMeta[t] = m
				} else {
					delete(p.tokenMeta, t) // failed read: retry next time it's shown
				}
			}
			if len(got) > 0 {
				done()
			}
		})
	}()
}
