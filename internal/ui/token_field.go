package ui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"

	"github.com/ethereum/go-ethereum/common"

	"github.com/pasiphae00/callisto/internal/actions"
	"github.com/pasiphae00/callisto/internal/address"
	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/rpc"
)

// tokenField is an ERC-20 input: type or paste a contract address, or pick a
// well-known token. Whatever is entered, the symbol and decimals shown (and used
// to parse amounts) are read from the contract on the connected chain — a quick
// pick is only a shortcut for its address. The lookup is debounced, runs off the
// UI thread, and is generation-guarded like addressField.
type tokenField struct {
	entry  *widget.SelectEntry
	status *canvas.Text

	conn     func() (*rpc.Connection, bool)
	onChange func()

	mu    sync.Mutex
	token actions.Token
	valid bool
	gen   int
}

// tokenOption is one quick pick: a token and an optional note (e.g. a balance).
type tokenOption struct {
	Symbol  string
	Note    string
	Address common.Address
}

// tokenOptionText renders a quick pick. The address is always the last word —
// that is all the field parses back out of a picked option.
func tokenOptionText(o tokenOption) string {
	s := o.Symbol
	if o.Note != "" {
		s += " (" + o.Note + ")"
	}
	return s + "  " + address.Format(o.Address)
}

// setOptions replaces the quick picks (e.g. once the account's balances load).
func (f *tokenField) setOptions(opts []tokenOption) {
	texts := make([]string, len(opts))
	for i, o := range opts {
		texts[i] = tokenOptionText(o)
	}
	f.entry.SetOptions(texts)
}

func newTokenField(conn func() (*rpc.Connection, bool), hints []assets.TokenHint, onChange func()) *tokenField {
	opts := make([]string, len(hints))
	for i, h := range hints {
		opts[i] = tokenOptionText(tokenOption{Symbol: h.Symbol, Address: h.Address})
	}
	f := &tokenField{
		entry:    widget.NewSelectEntry(opts),
		status:   canvas.NewText("", colorNeutral),
		conn:     conn,
		onChange: onChange,
	}
	f.status.TextStyle = fyne.TextStyle{Monospace: true}
	f.entry.SetPlaceHolder("0x… token contract")
	f.entry.OnChanged = f.onEntryChanged
	return f
}

func (f *tokenField) container() fyne.CanvasObject {
	return container.NewVBox(f.entry, f.status)
}

// Token returns the resolved token and whether the field holds a contract whose
// metadata has been read on the connected chain.
func (f *tokenField) Token() (actions.Token, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token, f.valid
}

func (f *tokenField) set(t actions.Token, valid bool, msg string, ok bool) {
	f.mu.Lock()
	f.token, f.valid = t, valid
	f.mu.Unlock()
	f.status.Text = msg
	f.status.Color = colorNeutral
	if valid {
		f.status.Color = colorOK
	} else if !ok {
		f.status.Color = colorError
	}
	f.status.Refresh()
	if f.onChange != nil {
		f.onChange()
	}
}

func (f *tokenField) onEntryChanged(text string) {
	f.mu.Lock()
	f.gen++
	gen := f.gen
	f.mu.Unlock()

	// A quick pick reads "SYMBOL (note)  0x…"; the address is always the last word.
	words := strings.Fields(text)
	if len(words) == 0 {
		f.set(actions.Token{}, false, "", true)
		return
	}
	addr, err := address.Parse(words[len(words)-1])
	switch err {
	case nil:
	case address.ErrBadChecksum:
		f.set(actions.Token{}, false, "✗ invalid EIP-55 checksum — check for a typo", false)
		return
	default:
		f.set(actions.Token{}, false, "enter a token contract address", true)
		return
	}
	conn, ok := f.conn()
	if !ok {
		f.set(actions.Token{}, false, "connect an RPC to read the token", true)
		return
	}
	f.set(actions.Token{}, false, "reading token…", true)
	go f.resolve(gen, conn, addr)
}

func (f *tokenField) resolve(gen int, conn *rpc.Connection, addr common.Address) {
	time.Sleep(resolveDebounce)
	if f.stale(gen) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	meta, err := assets.Metadata(ctx, conn.Client, addr)
	fyne.Do(func() {
		if f.stale(gen) {
			return
		}
		if err != nil {
			f.set(actions.Token{}, false, "✗ not an ERC-20 on "+conn.ChainInfo.Name, false)
			return
		}
		t := actions.Token{Address: addr, Symbol: meta.Symbol, Decimals: meta.Decimals}
		name := meta.Symbol
		if name == "" {
			name = "(no symbol)"
		}
		f.set(t, true, fmt.Sprintf("✓ %s · %d decimals", name, meta.Decimals), true)
	})
}

func (f *tokenField) stale(gen int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return gen != f.gen
}
