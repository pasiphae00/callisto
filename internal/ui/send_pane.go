package ui

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/widget"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/pasiphae00/callisto/internal/address"
	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/chain"
	"github.com/pasiphae00/callisto/internal/history"
	"github.com/pasiphae00/callisto/internal/rpc"
	"github.com/pasiphae00/callisto/internal/sim"
	"github.com/pasiphae00/callisto/internal/tx"
)

// sendPane is the basic-transfer flow shared by ETH and ERC-20: pick an asset,
// enter a recipient (address or ENS) and amount (with Max), and prepare the
// transfer. Preparing produces a tx.Send (recipient/value/calldata); gas
// estimation, review, and broadcast are added in later phases.
type sendPane struct {
	app *App

	assetSelect *widget.Select
	recipient   *addressField
	amount      *widget.Entry
	maxBtn      *widget.Button
	prepareBtn  *widget.Button
	status      *widget.Label

	items          []assets.Asset
	lastHeadReload time.Time // throttles head-driven reloads (see onHead)
	loadGen        int       // bumped per reload; a stale load's result is dropped
}

func newSendPane(a *App) *sendPane {
	return &sendPane{app: a}
}

// onHead reloads assets on a new head, but only while the Send pane is shown and no
// more often than headReloadInterval — every-block reloads on a hidden pane are wasted
// RPC calls. onShow does an immediate, unthrottled reload on navigation.
func (p *sendPane) onHead() {
	if !p.app.navShown("Send") {
		return
	}
	if time.Since(p.lastHeadReload) < headReloadInterval {
		return
	}
	p.lastHeadReload = time.Now()
	p.reload()
}

// onShow refreshes immediately when the pane is navigated to (bypassing the throttle).
func (p *sendPane) onShow() { p.reload() }

func (p *sendPane) build() fyne.CanvasObject {
	p.status = widget.NewLabel("")
	p.status.Wrapping = fyne.TextWrapWord

	p.assetSelect = widget.NewSelect(nil, func(string) { p.updatePrepareState() })
	p.assetSelect.PlaceHolder = "Select an asset"

	p.recipient = newAddressField(p.app.currentResolver, p.updatePrepareState)

	p.amount = widget.NewEntry()
	p.amount.SetPlaceHolder("0.0")
	p.amount.OnChanged = func(string) { p.updatePrepareState() }
	p.maxBtn = widget.NewButton("Max", p.fillMax)

	p.prepareBtn = widget.NewButton("Prepare transfer", p.prepare)
	p.prepareBtn.Importance = widget.HighImportance

	// Reload when balances are refreshed from anywhere (this pane or Assets). The
	// asset list updates automatically on each new block, so there is no Refresh.
	p.app.registerAssetsReloader(p.reload)
	// Also reload on each new head so the pane recovers once the RPC connects
	// (auto-connect finishes after build) — otherwise it can stay stuck on the
	// "connect an RPC" state, since discovery only fires refreshAssets when it finds
	// new tokens (and won't on a later launch where the token set is already cached).
	p.app.rpc.OnNewHead(func(*types.Header) {
		fyne.Do(p.onHead)
	})
	// A new connection may be a different chain: never leave the old chain's assets
	// selectable. Reload now if shown; otherwise clear (onShow reloads).
	p.app.onConnChange(func() {
		if p.app.navShown("Send") {
			p.setUnavailable("")
			p.reload()
		} else {
			p.setUnavailable("")
		}
	})

	amountRow := container.NewBorder(nil, nil, nil, p.maxBtn, p.amount)
	form := widget.NewForm(
		widget.NewFormItem("Asset", p.assetSelect),
		widget.NewFormItem("To", p.recipient.container()),
		widget.NewFormItem("Amount", amountRow),
	)

	header := widget.NewLabelWithStyle("Send", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	top := container.NewVBox(
		header,
		form,
		indentToText(container.NewHBox(p.prepareBtn)),
		p.status,
	)

	p.reload()
	return container.NewVScroll(top)
}

// reload refreshes the asset choices for the active wallet/connection.
func (p *sendPane) reload() {
	desc, ok := p.app.cfg.WalletByID(p.app.cfg.ActiveWallet)
	if !ok {
		p.setUnavailable("Select a wallet in the Wallets tab.")
		return
	}
	addr, err := address.Parse(desc.Address)
	if err != nil {
		p.setUnavailable("This wallet has an invalid address on record.")
		return
	}
	conn, ok := p.app.rpc.Active()
	if !ok {
		p.setUnavailable("Connect an RPC endpoint in Settings.")
		return
	}

	if len(p.items) == 0 {
		p.status.SetText("Loading assets…")
	}
	p.loadGen++
	gen := p.loadGen
	client := conn.Client
	chainID := conn.ChainID.Uint64()
	tokens := p.app.knownTokens(chainID, addr)

	// Kick off / advance token discovery so held tokens populate automatically.
	p.app.disc.ensure(chainID, addr, client)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		got, loadErr := p.app.assetService(chainID, client).Load(ctx, addr, tokens)
		fyne.Do(func() {
			// Drop a result that a newer reload (wallet/chain switch) has overtaken —
			// applying it would offer another chain's or account's assets.
			if cur, _ := p.app.rpc.Active(); gen != p.loadGen || cur != conn {
				return
			}
			if loadErr != nil {
				p.setUnavailable("Could not load assets: " + loadErr.Error())
				return
			}
			// Drop user-hidden tokens and sort into a stable order, then keep only
			// assets with a spendable balance (native is always kept so ETH is
			// always sendable).
			got = p.app.displayAssets(chainID, addr, got)
			got, _ = visibleAssets(got)
			// The option text embeds the balance, so a balance change would
			// otherwise silently drop the user's selection mid-form: carry it
			// across by asset identity.
			selKey := ""
			if cur, ok := p.selectedAsset(); ok {
				selKey = assetKey(cur)
			}
			p.items = got
			opts := make([]string, len(got))
			sel := -1
			for i, a := range got {
				opts[i] = fmt.Sprintf("%s (%s)", a.Symbol, assets.FormatDisplay(a.Balance, a.Decimals, assets.DisplayDecimals))
				if selKey != "" && assetKey(a) == selKey {
					sel = i
				}
			}
			p.assetSelect.Options = opts
			if sel >= 0 {
				p.assetSelect.SetSelectedIndex(sel)
			} else {
				p.assetSelect.ClearSelected()
			}
			p.assetSelect.Refresh()
			status := fmt.Sprintf("Ready · %s · %s", desc.Label, conn.ChainInfo.Name)
			// You can prepare a transfer while locked, but signing needs the wallet
			// unlocked — say so here instead of silently disabling at the sign step.
			if _, id, unlocked := p.app.currentSigner(); !desc.IsWatchOnly() && !(unlocked && id == desc.ID) {
				status += " · locked — unlock in Wallets to sign"
			}
			p.status.SetText(status)
			p.updatePrepareState()
		})
	}()
}

func (p *sendPane) setUnavailable(msg string) {
	p.items = nil
	if p.assetSelect != nil {
		p.assetSelect.Options = nil
		p.assetSelect.ClearSelected()
		p.assetSelect.Refresh()
	}
	p.status.SetText(msg)
	p.updatePrepareState()
}

// selectedAsset returns the asset matching the current dropdown selection.
func (p *sendPane) selectedAsset() (assets.Asset, bool) {
	i := p.assetSelect.SelectedIndex()
	if i < 0 || i >= len(p.items) {
		return assets.Asset{}, false
	}
	return p.items[i], true
}

// fillMax sets the amount to the selected asset's full balance. For the native
// asset a gas reserve is applied later at the review/gas stage.
func (p *sendPane) fillMax() {
	a, ok := p.selectedAsset()
	if !ok {
		return
	}
	p.amount.SetText(assets.FormatUnits(a.Balance, a.Decimals))
	p.updatePrepareState()
}

// updatePrepareState enables Prepare only when asset, recipient, and a positive,
// well-formed amount are all present.
func (p *sendPane) updatePrepareState() {
	if p.prepareBtn == nil {
		return
	}
	ready := false
	if a, ok := p.selectedAsset(); ok {
		if _, valid := p.recipient.Address(); valid {
			if v, err := assets.ParseUnits(p.amount.Text, a.Decimals); err == nil && v.Sign() > 0 {
				ready = true
			}
		}
	}
	if ready {
		p.prepareBtn.Enable()
	} else {
		p.prepareBtn.Disable()
	}
}

// prepare validates inputs, builds the tx.Send, and shows a summary. Signing and
// broadcast are wired in a later phase.
func (p *sendPane) prepare() {
	a, ok := p.selectedAsset()
	if !ok {
		return
	}
	recipient, ok := p.recipient.Address()
	if !ok {
		dialog.ShowError(fmt.Errorf("enter a valid recipient address or ENS name"), p.app.window)
		return
	}
	amount, err := assets.ParseUnits(p.amount.Text, a.Decimals)
	if err != nil {
		dialog.ShowError(err, p.app.window)
		return
	}
	if a.Balance != nil && amount.Cmp(a.Balance) > 0 {
		dialog.ShowError(fmt.Errorf("amount exceeds balance (%s %s available)",
			assets.FormatUnits(a.Balance, a.Decimals), a.Symbol), p.app.window)
		return
	}

	desc, _ := p.app.cfg.WalletByID(p.app.cfg.ActiveWallet)
	from, _ := address.Parse(desc.Address)

	var send tx.Send
	if a.Kind == assets.Native {
		send, err = tx.BuildNativeSend(from, recipient, amount, a.Symbol, a.Decimals)
	} else {
		send, err = tx.BuildERC20Send(from, a.Contract, recipient, amount, a.Symbol, a.Decimals)
	}
	if err != nil {
		dialog.ShowError(err, p.app.window)
		return
	}

	// Estimate gas + assemble the transaction off the UI thread, then review.
	conn, ok := p.app.rpc.Active()
	if !ok {
		dialog.ShowError(fmt.Errorf("connect an RPC endpoint first"), p.app.window)
		return
	}
	p.prepareBtn.Disable()
	p.status.SetText("Estimating gas…")
	client := conn.Client
	chainID := new(big.Int).Set(conn.ChainID)
	// Read the fee tier here, on the UI thread, rather than inside the goroutine.
	priority := p.app.cfg.TxPriorityTier()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		prep, prepErr := tx.Prepare(ctx, client, chainID, send, priority)
		fyne.Do(func() {
			p.prepareBtn.Enable()
			p.updatePrepareState()
			if prepErr != nil {
				dialog.ShowError(fmt.Errorf("could not prepare transaction: %w", prepErr), p.app.window)
				p.status.SetText("Ready")
				return
			}
			p.showReview(prep, conn.ChainInfo)
		})
	}()
}

// addressCell renders an address in the mono font and, when the connected chain
// has ENS, reverse-resolves it and appends the primary name in a smaller accent
// font below. The lookup is async so it never blocks showing the review.
func (p *sendPane) addressCell(addr common.Address) fyne.CanvasObject {
	box := container.NewVBox(monoLabel(address.Format(addr)))
	resolver := p.app.currentResolver()
	if resolver == nil {
		return box
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		name, err := resolver.ReverseResolve(ctx, addr)
		if err != nil || name == "" {
			return
		}
		fyne.Do(func() {
			box.Add(ensAnnotation(name))
			box.Refresh()
		})
	}()
	return box
}

// showReview presents the full pre-sign review: decoded transfer, fees, and a
// Sign & send action enabled only when the matching wallet is unlocked.
func (p *sendPane) showReview(prep tx.Prepared, info chain.Info) {
	s := prep.Send
	nativeSym := info.Native.Symbol

	rows := [][2]string{
		{"Amount", fmt.Sprintf("%s %s", assets.FormatUnits(s.Amount, s.Decimals), s.Symbol)},
		{"To", address.Format(s.Recipient)},
		{"From", address.Format(s.From)},
		{"Network", info.Name},
		{"Nonce", fmt.Sprintf("%d", prep.Nonce)},
	}
	if !s.IsNative {
		rows = append(rows,
			[2]string{"Type", "ERC-20 transfer"},
			[2]string{"Token", address.Format(s.Token)},
			[2]string{"Call", fmt.Sprintf("transfer(%s, %s)", address.Short(s.Recipient), assets.FormatUnits(s.Amount, s.Decimals))},
		)
	} else {
		rows = append(rows, [2]string{"Type", "Native transfer"})
	}
	rows = append(rows,
		[2]string{"Gas limit", fmt.Sprintf("%d", prep.Fees.GasLimit)},
		[2]string{"Base fee", assets.FormatUnits(prep.Fees.BaseFee, 9) + " gwei"},
		// Name the tier alongside the number: the tip is otherwise an unanchored
		// figure, and this is where a mis-set default becomes visible.
		[2]string{"Priority tip", assets.FormatUnits(prep.Fees.GasTipCap, 9) + " gwei (" + prep.Fees.Priority.Label() + ")"},
		[2]string{"Max fee/gas", assets.FormatUnits(prep.Fees.GasFeeCap, 9) + " gwei"},
		[2]string{"Max total fee", assets.FormatUnits(prep.Fees.MaxFeeWei(), 18) + " " + nativeSym},
	)

	grid := container.New(layout.NewFormLayout())
	addRow := func(key string, value fyne.CanvasObject) {
		grid.Add(widget.NewLabelWithStyle(key, fyne.TextAlignLeading, fyne.TextStyle{Bold: true}))
		grid.Add(value)
	}
	for _, r := range rows {
		switch r[0] {
		case "To":
			addRow(r[0], p.addressCell(s.Recipient))
		case "From":
			addRow(r[0], p.addressCell(s.From))
		default:
			addRow(r[0], monoLabel(r[1])) // values: addresses, amounts, fees
		}
	}

	// Determine whether we can sign right now.
	signReady, signMsg := p.signAvailability(s.From)
	notice := widget.NewLabel(signMsg)
	notice.Wrapping = fyne.TextWrapWord

	// Simulation: auto revert-check on open, asset preview on request.
	simulation := newSimSection(p.app, func(ctx context.Context, sm *sim.Simulator, rich bool) (sim.Result, error) {
		req := sim.Request{From: s.From, To: s.Call.To, Value: s.Call.Value, Data: s.Call.Data}
		if rich {
			return sm.SimulateEOA(ctx, req)
		}
		return sm.RevertCheckEOA(ctx, req)
	})

	// Scrolled: the simulation section grows with however many asset changes
	// the transaction produces, and must not push Sign & send off the dialog.
	content := container.NewVScroll(
		container.NewVBox(grid, simulation.object(), widget.NewSeparator(), notice))

	d := dialog.NewCustomConfirm("Review transaction", "Sign & send", "Cancel", content,
		func(confirm bool) {
			if confirm {
				p.signAndSend(prep, info)
			}
		}, p.app.window)
	d.Resize(fyne.NewSize(640, 520))
	// Only allow confirming when a matching unlocked signer is available.
	// Fyne can't disable a dialog's confirm button, so relabel it; signAndSend
	// re-checks and reports if no matching signer is unlocked.
	if !signReady {
		d.SetConfirmText("Unlock to sign")
	}
	d.Show()
}

// signAvailability reports whether the active signer can sign for `from`.
func (p *sendPane) signAvailability(from common.Address) (bool, string) {
	s, _, ok := p.app.currentSigner()
	if !ok {
		return false, "No wallet is unlocked. Unlock the sending wallet in the Wallets tab, then sign."
	}
	if s.Address() != from {
		return false, "The unlocked wallet does not match the sender. Unlock " + address.Short(from) + " to sign."
	}
	return true, "Ready to sign with the unlocked wallet."
}

// signAndSend signs the prepared transaction with the active signer, broadcasts
// it, records history, and tracks inclusion — all off the UI thread.
func (p *sendPane) signAndSend(prep tx.Prepared, info chain.Info) {
	from := prep.Send.From
	ready, msg := p.signAvailability(from)
	if !ready {
		dialog.ShowError(fmt.Errorf("%s", msg), p.app.window)
		return
	}
	signerObj, _, _ := p.app.currentSigner()
	conn, err := p.app.connForChain(prep.ChainID)
	if err != nil {
		dialog.ShowError(err, p.app.window)
		return
	}
	client := conn.Client

	// Record the intent up front so history reflects even a failed submit.
	rec := history.Record{
		ChainID:       info.ID,
		WalletAddress: address.Format(from),
		Kind:          sendKind(prep.Send),
		Instructions:  sendSummary(prep.Send),
		ToAddress:     address.Format(prep.Send.Recipient),
		ValueWei:      prep.Send.Amount.String(),
		Status:        history.StatusPrepared,
	}
	recID := p.insertHistory(rec)

	p.status.SetText("Signing…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		signed, err := signerObj.SignTx(ctx, prep.Tx, prep.ChainID)
		if err != nil {
			p.finishError(recID, "sign: "+err.Error())
			return
		}
		hash, err := tx.Broadcast(ctx, client, signed)
		if err != nil {
			p.finishError(recID, err.Error())
			return
		}
		p.markSubmitted(recID, hash.Hex())

		fyne.Do(func() {
			p.status.SetText("Submitted: " + hash.Hex())
			broadcastDlg := p.showBroadcastResult(hash.Hex(), info)
			p.notifyHistory()
			// Started from here, rather than after the fyne.Do, so the dialog
			// handle is already assigned. Tracking runs on its own context and
			// outlives the dialog; the handle lets the inclusion result replace
			// this dialog instead of stacking on top of it.
			go p.trackInclusion(recID, client, hash, info, broadcastDlg)
		})
	}()
}

// trackInclusion waits for the receipt, records the outcome, and notifies the
// user. It uses its own context so it outlives the review dialog.
func (p *sendPane) trackInclusion(recID int64, client rpc.Client, hash common.Hash, info chain.Info, broadcastDlg *dialog.CustomDialog) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	receipt, err := tx.WaitForReceipt(ctx, client, hash)
	if err != nil {
		fyne.Do(func() { p.status.SetText("Could not confirm inclusion: " + err.Error()) })
		return
	}
	success := tx.Succeeded(receipt)
	blockNum := receipt.BlockNumber.Int64()

	// Fetch the block timestamp (best-effort).
	var blockTime int64
	if head, herr := client.HeaderByNumber(ctx, receipt.BlockNumber); herr == nil && head != nil {
		blockTime = int64(head.Time)
	}
	p.markIncluded(recID, blockNum, blockTime, success)

	fyne.Do(func() {
		outcome := "succeeded"
		if !success {
			outcome = "failed"
		}
		p.status.SetText(fmt.Sprintf("Tx %s in block %d", outcome, blockNum))
		p.notifyHistory()
		dismissTxResult(broadcastDlg)
		p.showInclusionResult(hash.Hex(), blockNum, blockTime, success, info)
	})
}

// showBroadcastResult shows the submitted hash with the shared post-broadcast
// actions (see App.showTxResult).
func (p *sendPane) showBroadcastResult(hash string, info chain.Info) *dialog.CustomDialog {
	return p.app.showTxResult("Broadcast", hash, info,
		widget.NewLabel("Transaction submitted. Waiting for inclusion…"))
}

// showInclusionResult reports the mined outcome. Field values (status, block,
// time) render in the monospace font; the labels stay in the default font.
func (p *sendPane) showInclusionResult(hash string, block, blockTime int64, success bool, info chain.Info) {
	title := "Transaction included"
	status := "success ✓"
	if !success {
		title = "Transaction reverted"
		status = "failed ✗"
	}
	rows := [][2]string{
		{"Execution:", status},
		{"Block:", fmt.Sprintf("%d", block)},
	}
	if blockTime > 0 {
		rows = append(rows, [2]string{"Time:", time.Unix(blockTime, 0).Local().Format(time.RFC1123)})
	}
	grid := container.New(layout.NewFormLayout())
	for _, r := range rows {
		grid.Add(widget.NewLabel(r[0]))
		grid.Add(monoLabel(r[1]))
	}
	p.app.showTxResult(title, hash, info, grid)
	// Refresh balances after a state change.
	p.reload()
}

// --- history helpers (nil-safe for tests without a store) -------------------

func (p *sendPane) insertHistory(rec history.Record) int64 {
	if p.app.history == nil {
		return 0
	}
	id, err := p.app.history.Insert(rec)
	if err != nil {
		return 0
	}
	return id
}

func (p *sendPane) markSubmitted(id int64, hash string) {
	if p.app.history != nil && id != 0 {
		_ = p.app.history.MarkSubmitted(id, hash)
	}
}

func (p *sendPane) markIncluded(id, block, blockTime int64, success bool) {
	if p.app.history != nil && id != 0 {
		_ = p.app.history.MarkIncluded(id, block, blockTime, success)
	}
}

// finishError records a terminal error and surfaces it on the UI thread.
func (p *sendPane) finishError(id int64, msg string) {
	if p.app.history != nil && id != 0 {
		_ = p.app.history.MarkError(id, msg)
	}
	fyne.Do(func() {
		p.status.SetText("Failed: " + msg)
		dialog.ShowError(fmt.Errorf("%s", msg), p.app.window)
		p.notifyHistory()
	})
}

func (p *sendPane) notifyHistory() {
	if p.app.historyReload != nil {
		p.app.historyReload()
	}
}

// sendKind classifies a Send for history.
func sendKind(s tx.Send) string {
	if s.IsNative {
		return "send-native"
	}
	return "send-erc20"
}

// sendSummary is a human description stored with the history record.
func sendSummary(s tx.Send) string {
	return fmt.Sprintf("Send %s %s to %s",
		assets.FormatUnits(s.Amount, s.Decimals), s.Symbol, address.Short(s.Recipient))
}
