package ui

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/widget"

	"github.com/ethereum/go-ethereum/common"

	"github.com/pasiphae00/callisto/internal/actions"
	"github.com/pasiphae00/callisto/internal/address"
	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/rpc"
	"github.com/pasiphae00/callisto/internal/safe"
)

// safeBuildView is the Safe "Build" sub-tab: prepare a curated ecosystem action
// (internal/actions) as a Safe proposal. Callisto builds and decodes every call
// deterministically. An action may be several calls (e.g. Aave borrow, then
// transfer), and any token approval it needs is prepended; whenever that makes
// more than one call they are batched into a single atomic MultiSend, so owners
// sign and execute once.
//
// EOAs deliberately do not get this — they connect to dApps over WalletConnect and
// use native flows. A Safe can't drive a synchronous dApp handshake, so curated
// on-Safe preparation is how it reaches the same ecosystem actions.
type safeBuildView struct {
	app  *App
	pane *safePane // for the selected Safe + refreshing the proposal list

	actionSel  *widget.Select
	fieldsBox  *fyne.Container
	content    *fyne.Container // the top VBox, refreshed when fields change
	inputs     []buildInput
	prepareBtn *widget.Button
	status     *widget.Label

	acts    []actions.Action
	current *actions.Action
	chainID uint64 // chain the action list (and any typed form) belongs to
}

// buildInput is one rendered action field; exactly one widget is set, by kind.
type buildInput struct {
	def   actions.Field
	entry *widget.Entry // amounts and integers
	token *tokenField   // FieldToken
	addr  *addressField // FieldAddress
}

func newSafeBuildView(pane *safePane) *safeBuildView {
	return &safeBuildView{app: pane.app, pane: pane}
}

// safeBuildNoRPC is the disconnected status; kept as a const so reloadActions can tell
// a stale disconnect message from a transient one (and clear it once connected).
const safeBuildNoRPC = "Not connected."

func (b *safeBuildView) build() fyne.CanvasObject {
	b.status = widget.NewLabel("")
	b.status.Wrapping = fyne.TextWrapWord

	b.actionSel = widget.NewSelect(nil, func(string) { b.onActionSelected() })
	b.actionSel.PlaceHolder = "Select an action"
	b.fieldsBox = container.NewVBox()
	b.prepareBtn = widget.NewButton("Prepare proposal", b.prepare)
	b.prepareBtn.Importance = widget.HighImportance
	b.prepareBtn.Disable()

	top := container.NewVBox(
		container.New(layout.NewFormLayout(),
			widget.NewLabelWithStyle("Action", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}), b.actionSel),
		b.fieldsBox,
		indentToText(container.NewHBox(b.prepareBtn)),
		b.status,
	)
	b.content = top
	b.reloadActions() // the Safe pane re-runs this on every connection change
	return container.NewVScroll(top)
}

// reloadActions repopulates the action dropdown for the connected chain, preserving
// the current selection when it is still available.
func (b *safeBuildView) reloadActions() {
	if b.actionSel == nil {
		return
	}
	conn, ok := b.app.rpc.Active()
	if !ok {
		b.acts = nil
		b.actionSel.Options = nil
		b.actionSel.ClearSelected()
		b.actionSel.Refresh()
		b.status.SetText(safeBuildNoRPC)
		return
	}
	// A form filled in on one chain (token metadata, resolved names) means nothing
	// on another, so the selection only survives a reconnect to the same chain.
	sameChain := conn.ChainID.Uint64() == b.chainID
	b.chainID = conn.ChainID.Uint64()
	b.acts = actions.All(b.chainID)
	names := make([]string, len(b.acts))
	keep := false
	for i, a := range b.acts {
		names[i] = a.Name
		if sameChain && b.current != nil && a.ID == b.current.ID {
			keep = true
		}
	}
	b.actionSel.Options = names
	if !keep {
		b.actionSel.ClearSelected() // drops the action's fields too
	}
	b.actionSel.Refresh()
	if len(names) == 0 {
		b.status.SetText("No actions on " + conn.ChainInfo.Name + " yet.")
	} else if b.status.Text == safeBuildNoRPC || strings.HasPrefix(b.status.Text, "No actions on ") {
		b.status.SetText("")
	}
}

func (b *safeBuildView) onActionSelected() {
	i := b.actionSel.SelectedIndex()
	if i < 0 || i >= len(b.acts) {
		b.current = nil
		b.inputs = nil
		b.fieldsBox.Objects = nil
		b.fieldsBox.Refresh()
		if b.content != nil {
			b.content.Refresh()
		}
		b.prepareBtn.Disable()
		return
	}
	a := b.acts[i]
	if b.current != nil && b.current.ID == a.ID {
		return // unchanged (e.g. a list refresh): keep what the user has typed
	}
	b.current = &a
	b.inputs = nil

	var hints []assets.TokenHint
	if conn, ok := b.app.rpc.Active(); ok {
		hints = assets.Hints(conn.ChainID.Uint64())
	}
	form := container.New(layout.NewFormLayout())
	form.Add(widget.NewLabel(""))
	form.Add(widget.NewLabel(a.Description))
	for _, f := range a.Fields {
		in := buildInput{def: f}
		var w fyne.CanvasObject
		switch f.Kind {
		case actions.FieldToken:
			in.token = newTokenField(b.app.rpc.Active, hints, nil)
			w = in.token.container()
		case actions.FieldAddress:
			in.addr = newAddressField(b.app.currentResolver, nil)
			w = in.addr.container()
		default:
			in.entry = widget.NewEntry()
			in.entry.SetPlaceHolder(f.Hint)
			w = in.entry
		}
		b.inputs = append(b.inputs, in)
		form.Add(widget.NewLabelWithStyle(f.Label, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}))
		form.Add(w)
	}
	b.loadHeldTokens(hints)
	b.fieldsBox.Objects = []fyne.CanvasObject{form}
	b.fieldsBox.Refresh()
	// Re-lay-out the parent so subsequent rows (Prepare, status) reposition instead of
	// overlapping the newly-sized fields.
	if b.content != nil {
		b.content.Refresh()
	}
	b.prepareBtn.Enable()
}

// loadHeldTokens fills the form's token pickers with what the selected Safe
// actually holds — the same set as its Assets tab (non-zero, not dust, not hidden
// as spam), with balances — followed by the well-known tokens it doesn't hold.
// The pickers start with just the well-known list and are upgraded when the
// balances arrive.
func (b *safeBuildView) loadHeldTokens(hints []assets.TokenHint) {
	var fields []*tokenField
	for _, in := range b.inputs {
		if in.token != nil {
			fields = append(fields, in.token)
		}
	}
	desc, ok := b.pane.selectedSafe()
	if len(fields) == 0 || !ok {
		return
	}
	conn, err := b.pane.safeConn(desc)
	if err != nil {
		return
	}
	safeAddr, err := address.Parse(desc.Address)
	if err != nil {
		return
	}
	chainID := desc.ChainID
	tokens := b.app.knownTokens(chainID, safeAddr)
	b.app.disc.ensure(chainID, safeAddr, conn.Client)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		got, lerr := b.app.assetService(chainID, conn.Client).Load(ctx, safeAddr, tokens)
		if lerr != nil {
			return // keep the well-known list
		}
		fyne.Do(func() {
			held, _ := visibleAssets(b.app.displayAssets(chainID, safeAddr, got))
			opts := heldTokenOptions(held, hints)
			for _, f := range fields {
				f.setOptions(opts)
			}
		})
	}()
}

// heldTokenOptions orders token quick picks: held ERC-20s (with balance) first,
// then well-known tokens not already listed.
func heldTokenOptions(held []assets.Asset, hints []assets.TokenHint) []tokenOption {
	var opts []tokenOption
	seen := map[common.Address]bool{}
	for _, a := range held {
		if a.Kind != assets.Token || seen[a.Contract] {
			continue
		}
		seen[a.Contract] = true
		opts = append(opts, tokenOption{
			Symbol:  a.Symbol,
			Note:    assets.FormatDisplay(a.Balance, a.Decimals, assets.DisplayDecimals),
			Address: a.Contract,
		})
	}
	for _, h := range hints {
		if !seen[h.Address] {
			seen[h.Address] = true
			opts = append(opts, tokenOption{Symbol: h.Symbol, Address: h.Address})
		}
	}
	return opts
}

// collectInputs parses the form into action inputs. Token fields are read first
// so amounts denominated in them can be parsed with the right decimals.
func (b *safeBuildView) collectInputs(account common.Address) (actions.Inputs, error) {
	in := actions.Inputs{
		Amounts: map[string]*big.Int{},
		Uints:   map[string]*big.Int{},
		Tokens:  map[string]actions.Token{},
		Addrs:   map[string]common.Address{},
		Account: account,
	}
	for _, f := range b.inputs {
		if f.def.Kind != actions.FieldToken {
			continue
		}
		t, ok := f.token.Token()
		if !ok {
			return in, fmt.Errorf("%s: enter a token contract (and wait for it to be read)", f.def.Label)
		}
		in.Tokens[f.def.Key] = t
	}
	for _, f := range b.inputs {
		switch f.def.Kind {
		case actions.FieldAmount18, actions.FieldTokenAmount:
			decimals := uint8(18)
			if f.def.Kind == actions.FieldTokenAmount {
				decimals = in.Tokens[f.def.Of].Decimals
			}
			v, err := assets.ParseUnits(strings.TrimSpace(f.entry.Text), decimals)
			if err != nil {
				return in, fmt.Errorf("%s: %w", f.def.Label, err)
			}
			in.Amounts[f.def.Key] = v
		case actions.FieldUint256:
			v, ok := new(big.Int).SetString(strings.TrimSpace(f.entry.Text), 10)
			if !ok {
				return in, fmt.Errorf("%s: enter a whole number", f.def.Label)
			}
			in.Uints[f.def.Key] = v
		case actions.FieldAddress:
			a, ok := f.addr.Address()
			if !ok {
				return in, fmt.Errorf("%s: enter a valid address or ENS name", f.def.Label)
			}
			in.Addrs[f.def.Key] = a
		}
	}
	return in, nil
}

// prepare parses inputs, builds the action for the selected Safe, runs its live
// pre-flight, and shows a proposal review.
func (b *safeBuildView) prepare() {
	if b.current == nil {
		return
	}
	act := *b.current
	desc, ok := b.pane.selectedSafe()
	if !ok {
		dialog.ShowError(fmt.Errorf("select a Safe first"), b.app.window)
		return
	}
	conn, err := b.pane.safeConn(desc)
	if err != nil {
		dialog.ShowError(err, b.app.window)
		return
	}
	safeAddr, err := address.Parse(desc.Address)
	if err != nil {
		dialog.ShowError(err, b.app.window)
		return
	}
	// Account is the Safe itself, so owner/recipient params resolve to it.
	in, err := b.collectInputs(safeAddr)
	if err != nil {
		dialog.ShowError(err, b.app.window)
		return
	}
	prepared, err := act.Build(desc.ChainID, in)
	if err != nil {
		dialog.ShowError(err, b.app.window)
		return
	}

	client := conn.Client
	b.prepareBtn.Disable()
	b.status.SetText("Preparing…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		review, rerr := b.assemble(ctx, client, act, desc, safeAddr, in, prepared)
		fyne.Do(func() {
			b.prepareBtn.Enable()
			b.status.SetText("")
			// The proposal review decodes amounts with this cache: seed it with the
			// tokens just read on-chain so they show in human units immediately.
			for _, t := range in.Tokens {
				b.pane.tokenMeta[t.Address] = t
			}
			if rerr != nil {
				dialog.ShowError(rerr, b.app.window)
				return
			}
			b.showSafeReview(review)
		})
	}()
}

// buildReview is everything the review dialog shows and the proposal stores.
type buildReview struct {
	desc      safe.Descriptor
	prepared  actions.Prepared
	approvals []actions.Approval  // approvals batched in ahead of the action
	context   []actions.ReviewRow // live pre-flight context (e.g. Aave account standing)
	stx       safe.SafeTx
	nonce     uint64
	hash      common.Hash
}

// assemble runs the action's pre-flight, reads the Safe nonce and any missing
// allowances, and packs the calls: a single call goes out as-is, more than one
// (approvals and/or a multi-step action) as one atomic MultiSend.
func (b *safeBuildView) assemble(ctx context.Context, client rpc.Client, act actions.Action, desc safe.Descriptor, safeAddr common.Address, in actions.Inputs, prepared actions.Prepared) (buildReview, error) {
	r := buildReview{desc: desc, prepared: prepared}
	var err error
	if r.context, err = act.Precheck(ctx, client, desc.ChainID, in); err != nil {
		return r, err
	}
	if r.nonce, err = safe.Nonce(ctx, client, safeAddr); err != nil {
		return r, fmt.Errorf("read Safe nonce: %w", err)
	}
	if r.approvals, err = neededApprovals(ctx, client, safeAddr, prepared.Approvals); err != nil {
		return r, err
	}
	if r.stx, err = packSafeTx(r.approvals, prepared, r.nonce); err != nil {
		return r, err
	}
	if r.hash, err = r.stx.OnChainHash(ctx, client, safeAddr); err != nil {
		return r, fmt.Errorf("compute safeTxHash: %w", err)
	}
	return r, nil
}

// packSafeTx turns approvals + the action's calls into the Safe transaction.
func packSafeTx(approvals []actions.Approval, prepared actions.Prepared, nonce uint64) (safe.SafeTx, error) {
	var calls []safe.MultiSendCall
	for _, ap := range approvals {
		data, err := assets.EncodeApprove(ap.Spender, ap.Amount)
		if err != nil {
			return safe.SafeTx{}, err
		}
		calls = append(calls, safe.MultiSendCall{To: ap.Token, Value: big.NewInt(0), Data: data})
	}
	for _, c := range prepared.Calls() {
		calls = append(calls, safe.MultiSendCall{To: c.To, Value: c.Value, Data: c.Data})
	}
	if len(calls) == 1 {
		return safe.NewSafeTx(calls[0].To, calls[0].Value, calls[0].Data, nonce), nil
	}
	return safe.BuildMultiSend(calls, nonce)
}

// neededApprovals returns the approvals whose live allowance (from the Safe) is below
// the required amount, so they can be prepended to the MultiSend batch.
func neededApprovals(ctx context.Context, client rpc.Client, owner common.Address, approvals []actions.Approval) ([]actions.Approval, error) {
	var need []actions.Approval
	for _, ap := range approvals {
		allow, err := assets.Allowance(ctx, client, ap.Token, owner, ap.Spender)
		if err != nil {
			return nil, fmt.Errorf("check allowance: %w", err)
		}
		if allow.Cmp(ap.Amount) < 0 {
			need = append(need, ap)
		}
	}
	return need, nil
}

// reviewSections lays the transaction out as its ordered calls: batched approvals
// first, then each step of the action, each with its decoded rows.
func (r buildReview) reviewSections() [][]actions.ReviewRow {
	var out [][]actions.ReviewRow
	for _, ap := range r.approvals {
		out = append(out, []actions.ReviewRow{
			{Key: "Action", Value: "Approve (needed by the next step)"},
			{Key: "Token", Value: ap.Token.Hex()},
			{Key: "Spender", Value: ap.Spender.Hex()},
			{Key: "Amount", Value: ap.AmountText()},
		})
	}
	out = append(out, r.prepared.Review)
	for _, s := range r.prepared.Then {
		out = append(out, s.Review)
	}
	return out
}

// showSafeReview presents the decoded calls and the Safe proposal details, then
// creates the proposal on confirm.
func (b *safeBuildView) showSafeReview(r buildReview) {
	grid := func(rows []actions.ReviewRow) fyne.CanvasObject {
		g := container.New(layout.NewFormLayout())
		for _, row := range rows {
			g.Add(widget.NewLabelWithStyle(row.Key, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}))
			v := monoLabel(row.Value)
			v.Wrapping = fyne.TextWrapBreak
			g.Add(v)
		}
		return g
	}

	body := container.NewVBox()
	sections := r.reviewSections()
	if len(sections) > 1 {
		body.Add(widget.NewLabelWithStyle(
			fmt.Sprintf("%d calls in one atomic transaction (MultiSend): all succeed or none do.", len(sections)),
			fyne.TextAlignLeading, fyne.TextStyle{Bold: true}))
	}
	for i, rows := range sections {
		if len(sections) > 1 {
			body.Add(widget.NewSeparator())
			body.Add(widget.NewLabelWithStyle(fmt.Sprintf("Step %d of %d", i+1, len(sections)),
				fyne.TextAlignLeading, fyne.TextStyle{Bold: true}))
		}
		body.Add(grid(rows))
	}
	body.Add(widget.NewSeparator())
	body.Add(grid(append([]actions.ReviewRow{
		{Key: "Safe", Value: r.desc.Address},
		{Key: "Safe nonce", Value: fmt.Sprintf("%d", r.nonce)},
		{Key: "safeTxHash", Value: r.hash.Hex()},
	}, r.context...)))
	if r.prepared.Note != "" {
		body.Add(cautionBox(r.prepared.Note))
	}
	body.Add(newSimSection(b.app, safeSimRun(r.desc, r.stx)).object())

	d := dialog.NewCustomConfirm("Review proposal", "Create proposal", "Cancel",
		container.NewVScroll(body),
		func(confirm bool) {
			if confirm {
				b.createSafeProposal(r)
			}
		}, b.app.window)
	d.Resize(fyne.NewSize(720, 600))
	d.Show()
}

func (b *safeBuildView) createSafeProposal(r buildReview) {
	if b.app.safeProposals == nil {
		dialog.ShowError(fmt.Errorf("proposal store unavailable"), b.app.window)
		return
	}
	safeAddr, _ := address.Parse(r.desc.Address)
	_, err := b.app.safeProposals.Insert(safe.Proposal{
		SafeAddress: safeAddr,
		ChainID:     r.desc.ChainID,
		To:          r.stx.To,
		Value:       r.stx.Value,
		Data:        r.stx.Data,
		Operation:   r.stx.Operation,
		SafeNonce:   r.nonce,
		SafeTxHash:  r.hash,
		Kind:        safe.KindContractCall,
		Description: r.prepared.Summary,
		Status:      safe.StatusCollecting,
	})
	if err != nil {
		dialog.ShowError(fmt.Errorf("save proposal: %w", err), b.app.window)
		return
	}
	b.pane.refreshProposals(r.desc)
	b.status.SetText(fmt.Sprintf("Proposal created (nonce %d).", r.nonce))
	// Jump to the Proposals tab so the new proposal is right there.
	if b.pane.tabs != nil && b.pane.proposalsTab != nil {
		b.pane.tabs.Select(b.pane.proposalsTab)
	}
}
