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

	"github.com/pasiphae00/callisto/internal/address"
	"github.com/pasiphae00/callisto/internal/approvals"
	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/chain"
	"github.com/pasiphae00/callisto/internal/history"
	"github.com/pasiphae00/callisto/internal/rpc"
	"github.com/pasiphae00/callisto/internal/tx"
)

// approvalsPane discovers and revokes the active wallet's outstanding ERC-20 and
// Permit2 approvals. Discovery scans Approval logs on the active RPC (see
// internal/approvals), so it needs a full/archive endpoint; a scan against an
// endpoint that can't serve eth_getLogs surfaces a clear message.
type approvalsPane struct {
	app *App

	status   *widget.Label
	scanBtn  *widget.Button
	progress *widget.ProgressBar
	autoChk  *widget.Check
	list     *widget.List
	items    []approvals.Approval
	scanning bool
	cache    *approvals.Cache

	// scan progress / ETA
	scanStart time.Time
	scanFrac  float64

	// live watcher
	watchCancel context.CancelFunc
	watchOwner  common.Address
}

func newApprovalsPane(a *App) *approvalsPane {
	p := &approvalsPane{app: a}
	if a.store != nil {
		p.cache = approvals.NewCache(a.store)
	}
	return p
}

func (p *approvalsPane) build() fyne.CanvasObject {
	// Mono so status text (which embeds short addresses / the "…" and "→" glyphs)
	// renders in the bundled font rather than falling back to a replacement glyph.
	p.status = monoLabel("")
	p.status.Wrapping = fyne.TextWrapWord

	p.list = widget.NewList(
		func() int { return len(p.items) },
		func() fyne.CanvasObject { return newApprovalRow() },
		func(i widget.ListItemID, o fyne.CanvasObject) {
			ap := p.items[i]
			row := o.(*approvalRow)
			row.set(ap)
			row.revoke.OnTapped = func() { p.revoke(ap) }
		},
	)

	p.scanBtn = widget.NewButton("Scan approvals", p.scan)
	p.progress = widget.NewProgressBar()
	p.progress.TextFormatter = p.progressText
	p.progress.Hide()

	p.autoChk = widget.NewCheck("Auto-detect new approvals (WSS)", p.toggleAuto)
	p.autoChk.Checked = p.app.cfg.AutoDetectApprovals // set field directly; don't fire OnChanged at build

	header := widget.NewLabelWithStyle("Approvals", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	help := widget.NewLabel("ERC-20 and Permit2 allowances for the active wallet. Full history needs an archive endpoint.")
	help.Wrapping = fyne.TextWrapWord

	// Approvals are per chain: on a new connection drop the old chain's rows and
	// its live watcher, then reload from cache if the pane is showing.
	p.app.onConnChange(func() {
		p.stopWatch()
		p.items = nil
		p.list.Refresh()
		if !p.scanning {
			p.status.SetText("")
		}
		if p.app.navShown("Approvals") {
			p.onShow()
		}
	})

	controls := indentToText(container.NewHBox(p.scanBtn, p.autoChk))
	top := container.NewVBox(header, help, controls, p.status, p.progress, widget.NewSeparator())
	return container.NewBorder(top, nil, nil, nil, p.list)
}

// onShow loads cached approvals for instant display and starts the live watcher
// (if enabled + WSS). Called each time the pane is selected.
func (p *approvalsPane) onShow() {
	owner, conn, chainID, ok := p.activeContext()
	if !ok {
		return
	}
	if !p.scanning && p.cache != nil {
		if items, err := p.cache.List(chainID, owner); err == nil {
			p.items = items
			p.list.Refresh()
			if _, hasWM, _ := p.cache.Watermark(chainID, owner); hasWM && len(items) > 0 {
				p.status.SetText(fmt.Sprintf("%d approval(s) from the last scan — Scan to refresh.", len(items)))
			}
		}
	}
	if p.watchCancel == nil || p.watchOwner != owner {
		p.startWatch(owner, conn)
	}
}

// activeContext returns the active wallet's owner address and connection, or
// ok=false if either is missing.
func (p *approvalsPane) activeContext() (common.Address, *rpc.Connection, uint64, bool) {
	desc, ok := p.app.cfg.WalletByID(p.app.cfg.ActiveWallet)
	if !ok {
		return common.Address{}, nil, 0, false
	}
	owner, err := address.Parse(desc.Address)
	if err != nil {
		return common.Address{}, nil, 0, false
	}
	conn, ok := p.app.rpc.Active()
	if !ok {
		return common.Address{}, nil, 0, false
	}
	return owner, conn, conn.ChainID.Uint64(), true
}

// scan discovers approvals for the active wallet off the UI thread. It is
// incremental when a prior scan watermark exists (only new blocks are scanned),
// else a full scan.
func (p *approvalsPane) scan() {
	if p.scanning {
		return
	}
	owner, conn, chainID, ok := p.activeContext()
	if !ok {
		p.status.SetText("Select a wallet and connect a full-node RPC first.")
		return
	}

	var watermark uint64
	var haveWM bool
	var cached []approvals.Approval
	if p.cache != nil {
		if wm, ok, _ := p.cache.Watermark(chainID, owner); ok {
			watermark, haveWM = wm, true
		}
		cached, _ = p.cache.List(chainID, owner)
		p.items = cached // show what we have while the (incremental) scan runs
		p.list.Refresh()
	}

	p.scanning = true
	p.scanBtn.Disable()
	p.scanStart = time.Now()
	p.scanFrac = 0
	p.progress.SetValue(0)
	p.progress.Show()
	scanner := approvals.NewScanner(conn.Client, chainID)

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		onProgress := func(pr approvals.Progress) {
			fyne.Do(func() {
				p.scanFrac = pr.Fraction
				p.status.SetText(pr.Stage)
				p.progress.SetValue(pr.Fraction)
			})
		}
		var found []approvals.Approval
		var newWM uint64
		var scanErr error
		if haveWM {
			found, newWM, scanErr = scanner.Refresh(ctx, owner, watermark, cached, onProgress)
		} else {
			found, newWM, scanErr = scanner.Scan(ctx, owner, onProgress)
		}
		fyne.Do(func() {
			p.scanning = false
			p.scanBtn.Enable()
			p.progress.Hide()
			// The network or wallet changed mid-scan: keep the result in the cache
			// (it's keyed by chain + owner) but don't show it under the new context.
			curOwner, curConn, _, _ := p.activeContext()
			stale := curConn != conn || curOwner != owner
			if scanErr != nil {
				p.status.SetText("")
				if !stale {
					dialog.ShowError(fmt.Errorf("could not scan approvals: %w\n\nThe active RPC may not serve (or may prune) log queries — use an archive endpoint.", scanErr), p.app.window)
				}
				return
			}
			if p.cache != nil {
				_ = p.cache.Save(chainID, owner, found, newWM)
			}
			if stale {
				p.status.SetText("")
				p.onShow()
				return
			}
			p.items = found
			p.list.Refresh()
			if len(found) == 0 {
				p.status.SetText("No outstanding approvals for " + address.Short(owner) + ".")
			} else {
				p.status.SetText(fmt.Sprintf("%d outstanding approval(s) for %s.", len(found), address.Short(owner)))
			}
			p.startWatch(owner, conn) // (re)start live detection for this owner/connection
		})
	}()
}

// progressText renders the ETA overlay text on the progress bar.
func (p *approvalsPane) progressText() string {
	frac := p.scanFrac
	pct := int(frac*100 + 0.5)
	if frac < 0.02 || p.scanStart.IsZero() {
		return fmt.Sprintf("%d%% (estimating…)", pct)
	}
	remaining := time.Duration(float64(time.Since(p.scanStart)) * (1 - frac) / frac)
	return fmt.Sprintf("%d%% (~%s remaining)", pct, humanizeDuration(remaining))
}

func humanizeDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds())+1)
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes())+1)
	default:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// --- live watcher -----------------------------------------------------------

// toggleAuto handles the "Auto-detect new approvals" checkbox.
func (p *approvalsPane) toggleAuto(checked bool) {
	p.app.cfg.AutoDetectApprovals = checked
	_ = p.app.cfg.Save()
	if !checked {
		p.stopWatch()
		p.status.SetText("Live detection off.")
		return
	}
	if owner, conn, _, ok := p.activeContext(); ok {
		p.startWatch(owner, conn)
	}
}

// startWatch subscribes to live approval changes for owner over a WSS endpoint.
// No-op if auto-detect is off or the active endpoint isn't WSS.
func (p *approvalsPane) startWatch(owner common.Address, conn *rpc.Connection) {
	p.stopWatch()
	if !p.app.cfg.AutoDetectApprovals || conn == nil {
		return
	}
	if sch, _ := rpc.SchemeOf(conn.Endpoint.URL); sch != rpc.SchemeWS {
		if p.autoChk != nil && p.autoChk.Checked {
			p.status.SetText("Live detection needs a WSS endpoint; connect one in Settings.")
		}
		return
	}
	chainID := conn.ChainID.Uint64()
	scanner := approvals.NewScanner(conn.Client, chainID)
	ctx, cancel := context.WithCancel(context.Background())
	err := scanner.Watch(ctx, owner, func(a approvals.Approval, outstanding bool, block uint64) {
		fyne.Do(func() { p.applyLiveChange(chainID, owner, a, outstanding, block) })
	})
	if err != nil {
		cancel()
		return
	}
	p.watchCancel = cancel
	p.watchOwner = owner
}

func (p *approvalsPane) stopWatch() {
	if p.watchCancel != nil {
		p.watchCancel()
		p.watchCancel = nil
		p.watchOwner = common.Address{}
	}
}

// applyLiveChange updates the list + cache when a live approval event arrives.
func (p *approvalsPane) applyLiveChange(chainID uint64, owner common.Address, a approvals.Approval, outstanding bool, block uint64) {
	if outstanding {
		p.upsertItem(a)
		if p.cache != nil {
			_ = p.cache.Upsert(chainID, owner, a, block)
		}
		p.status.SetText(fmt.Sprintf("Live: %s → %s updated.", a.DisplayToken(), a.DisplaySpender()))
	} else {
		p.removeItem(a)
		if p.cache != nil {
			_ = p.cache.Delete(chainID, owner, a)
		}
		p.status.SetText(fmt.Sprintf("Live: %s → %s revoked.", a.DisplayToken(), a.DisplaySpender()))
	}
	if p.cache != nil {
		_ = p.cache.SetWatermark(chainID, owner, block)
	}
}

// upsertItem replaces or appends an approval in the list.
func (p *approvalsPane) upsertItem(a approvals.Approval) {
	for i, it := range p.items {
		if it.Layer == a.Layer && it.Token == a.Token && it.Spender == a.Spender {
			p.items[i] = a
			p.list.Refresh()
			return
		}
	}
	p.items = append(p.items, a)
	p.list.Refresh()
}

// revoke prepares, reviews, signs, and submits a revocation for ap.
func (p *approvalsPane) revoke(ap approvals.Approval) {
	desc, ok := p.app.cfg.WalletByID(p.app.cfg.ActiveWallet)
	if !ok {
		dialog.ShowError(fmt.Errorf("select a wallet first"), p.app.window)
		return
	}
	owner, err := address.Parse(desc.Address)
	if err != nil {
		dialog.ShowError(err, p.app.window)
		return
	}
	conn, ok := p.app.rpc.Active()
	if !ok {
		dialog.ShowError(fmt.Errorf("connect an RPC endpoint first"), p.app.window)
		return
	}
	to, data, err := ap.RevokeCall()
	if err != nil {
		dialog.ShowError(fmt.Errorf("build revoke: %w", err), p.app.window)
		return
	}
	send := tx.Send{
		From:      owner,
		Recipient: to,
		Token:     to,
		Symbol:    ap.DisplayToken(),
		Decimals:  ap.TokenDecimals,
		Amount:    big.NewInt(0),
		Call:      tx.Call{To: to, Value: big.NewInt(0), Data: data},
	}

	client := conn.Client
	chainID := new(big.Int).Set(conn.ChainID)
	priority := p.app.cfg.TxPriorityTier()
	p.status.SetText("Estimating gas…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		prep, prepErr := tx.Prepare(ctx, client, chainID, send, priority)
		fyne.Do(func() {
			p.status.SetText("")
			if prepErr != nil {
				dialog.ShowError(fmt.Errorf("could not prepare revoke: %w", prepErr), p.app.window)
				return
			}
			p.showRevokeReview(prep, ap, conn.ChainInfo)
		})
	}()
}

// showRevokeReview presents the pre-sign review for a revocation.
func (p *approvalsPane) showRevokeReview(prep tx.Prepared, ap approvals.Approval, info chain.Info) {
	nativeSym := info.Native.Symbol
	rows := [][2]string{
		{"Action", "Revoke approval (" + ap.Layer.String() + ")"},
		{"Token", ap.DisplayToken() + "  " + address.Short(ap.Token)},
		{"Spender", ap.DisplaySpender()},
		{"New allowance", "0"},
		{"From", address.Format(prep.Send.From)},
		{"Network", info.Name},
		{"Nonce", fmt.Sprintf("%d", prep.Nonce)},
		{"Gas limit", fmt.Sprintf("%d", prep.Fees.GasLimit)},
		{"Max fee/gas", assets.FormatUnits(prep.Fees.GasFeeCap, 9) + " gwei"},
		{"Max total fee", assets.FormatUnits(prep.Fees.MaxFeeWei(), 18) + " " + nativeSym},
	}
	grid := container.New(layout.NewFormLayout())
	for _, r := range rows {
		grid.Add(widget.NewLabelWithStyle(r[0], fyne.TextAlignLeading, fyne.TextStyle{Bold: true}))
		grid.Add(monoLabel(r[1]))
	}

	ready, msg := p.revokeSignAvailability(prep.Send.From)
	notice := widget.NewLabel(msg)
	notice.Wrapping = fyne.TextWrapWord
	content := container.NewVBox(grid, widget.NewSeparator(), notice)

	d := dialog.NewCustomConfirm("Revoke approval", "Sign & revoke", "Cancel", content,
		func(confirm bool) {
			if confirm {
				p.signAndRevoke(prep, ap, info)
			}
		}, p.app.window)
	d.Resize(fyne.NewSize(620, 480))
	if !ready {
		d.SetConfirmText("Unlock to sign")
	}
	d.Show()
}

func (p *approvalsPane) revokeSignAvailability(from common.Address) (bool, string) {
	s, _, ok := p.app.currentSigner()
	if !ok {
		return false, "No wallet is unlocked. Unlock this wallet in the Wallets tab, then sign."
	}
	if s.Address() != from {
		return false, "The unlocked wallet does not match this account. Unlock " + address.Short(from) + " to sign."
	}
	return true, "Ready to sign with the unlocked wallet."
}

// signAndRevoke signs and broadcasts the revocation, logs it, tracks inclusion,
// and drops the row once mined.
func (p *approvalsPane) signAndRevoke(prep tx.Prepared, ap approvals.Approval, info chain.Info) {
	ready, msg := p.revokeSignAvailability(prep.Send.From)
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

	rec := history.Record{
		ChainID:       info.ID,
		WalletAddress: address.Format(prep.Send.From),
		Kind:          "revoke",
		Instructions:  fmt.Sprintf("Revoke %s approval: %s → %s", ap.Layer.String(), ap.DisplayToken(), ap.DisplaySpender()),
		ToAddress:     address.Format(prep.Send.Call.To),
		ValueWei:      "0",
		Status:        history.StatusPrepared,
	}
	recID := p.insertHistory(rec)

	p.status.SetText("Signing…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		signed, err := signerObj.SignTx(ctx, prep.Tx, prep.ChainID)
		if err != nil {
			p.revokeError(recID, "sign: "+err.Error())
			return
		}
		hash, err := tx.Broadcast(ctx, client, signed)
		if err != nil {
			p.revokeError(recID, err.Error())
			return
		}
		p.markSubmitted(recID, hash.Hex())
		fyne.Do(func() {
			p.status.SetText("Revoke submitted: " + hash.Hex())
			p.notifyHistory()
			p.app.showTxResult("Revoke approval", hash.Hex(), info,
				widget.NewLabel("Revocation submitted. Waiting for inclusion…"))
		})
		p.trackRevoke(recID, conn.Client, hash, ap, prep.Send.From, info)
	}()
}

// trackRevoke waits for the receipt, updates history, and removes the row on
// success (the allowance is now zero).
func (p *approvalsPane) trackRevoke(recID int64, client rpc.Client, hash common.Hash, ap approvals.Approval, owner common.Address, info chain.Info) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	receipt, err := tx.WaitForReceipt(ctx, client, hash)
	if err != nil {
		fyne.Do(func() { p.status.SetText("Could not confirm revocation: " + err.Error()) })
		return
	}
	success := tx.Succeeded(receipt)
	block := receipt.BlockNumber.Int64()
	var blockTime int64
	if head, herr := client.HeaderByNumber(ctx, receipt.BlockNumber); herr == nil && head != nil {
		blockTime = int64(head.Time)
	}
	p.markIncluded(recID, block, blockTime, success)
	fyne.Do(func() {
		p.notifyHistory()
		if success {
			p.removeItem(ap)
			if p.cache != nil {
				_ = p.cache.Delete(info.ID, owner, ap)
			}
			p.status.SetText(fmt.Sprintf("Revoked %s → %s (block %d).", ap.DisplayToken(), ap.DisplaySpender(), block))
		} else {
			p.status.SetText("Revocation transaction reverted.")
		}
	})
}

// removeItem drops the revoked approval from the list.
func (p *approvalsPane) removeItem(ap approvals.Approval) {
	out := p.items[:0]
	for _, it := range p.items {
		if it.Layer == ap.Layer && it.Token == ap.Token && it.Spender == ap.Spender {
			continue
		}
		out = append(out, it)
	}
	p.items = out
	p.list.Refresh()
}

// --- history helpers (nil-safe for tests without a store) -------------------

func (p *approvalsPane) insertHistory(rec history.Record) int64 {
	if p.app.history == nil {
		return 0
	}
	id, err := p.app.history.Insert(rec)
	if err != nil {
		return 0
	}
	return id
}

func (p *approvalsPane) markSubmitted(id int64, hash string) {
	if p.app.history != nil && id != 0 {
		_ = p.app.history.MarkSubmitted(id, hash)
	}
}

func (p *approvalsPane) markIncluded(id, block, blockTime int64, success bool) {
	if p.app.history != nil && id != 0 {
		_ = p.app.history.MarkIncluded(id, block, blockTime, success)
	}
}

func (p *approvalsPane) revokeError(id int64, msg string) {
	if p.app.history != nil && id != 0 {
		_ = p.app.history.MarkError(id, msg)
	}
	fyne.Do(func() {
		p.status.SetText("Failed: " + msg)
		dialog.ShowError(fmt.Errorf("%s", msg), p.app.window)
		p.notifyHistory()
	})
}

func (p *approvalsPane) notifyHistory() {
	if p.app.historyReload != nil {
		p.app.historyReload()
	}
}

// --- row ---------------------------------------------------------------------

// approvalRow renders one approval: token → spender on top, amount/flags beneath,
// and a red Revoke button on the right.
type approvalRow struct {
	widget.BaseWidget
	title  *widget.Label
	sub    *widget.Label
	revoke *widget.Button
}

func newApprovalRow() *approvalRow {
	r := &approvalRow{
		title:  monoLabel("token → spender"),
		sub:    monoLabel("amount"),
		revoke: widget.NewButton("Revoke", nil),
	}
	r.revoke.Importance = widget.DangerImportance
	r.ExtendBaseWidget(r)
	return r
}

func (r *approvalRow) CreateRenderer() fyne.WidgetRenderer {
	left := container.NewVBox(r.title, r.sub)
	return widget.NewSimpleRenderer(container.NewBorder(nil, nil, nil, r.revoke, left))
}

// set fills the row from an approval.
func (r *approvalRow) set(ap approvals.Approval) {
	r.title.SetText(ap.DisplayToken() + "  →  " + ap.DisplaySpender())
	r.sub.SetText(approvalAmountLine(ap))
}

// approvalAmountLine formats the amount/flags subtitle.
func approvalAmountLine(ap approvals.Approval) string {
	amount := "UNLIMITED"
	if !ap.Unlimited {
		amount = assets.FormatUnits(ap.Amount, ap.TokenDecimals)
		if ap.TokenSymbol != "" {
			amount += " " + ap.TokenSymbol
		}
	}
	line := amount + "   ·   " + ap.Layer.String()
	if ap.Expiration > 0 {
		line += " · expires " + time.Unix(ap.Expiration, 0).Local().Format("2006-01-02")
	}
	return line
}
