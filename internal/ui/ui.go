// Package ui builds Callisto's Fyne GUI. It depends on the domain packages but
// they never depend on it — the GUI is a thin presentation layer over config,
// store, and (in later phases) the RPC/asset/tx services.
//
// Root layout construction (buildRoot) is intentionally separable from the
// windowing/run loop so it can be exercised in headless tests via fyne's test
// app, without requiring a display.
package ui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"math/big"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/pasiphae00/callisto/internal/assets"
	"github.com/pasiphae00/callisto/internal/config"
	"github.com/pasiphae00/callisto/internal/ens"
	"github.com/pasiphae00/callisto/internal/history"
	"github.com/pasiphae00/callisto/internal/rpc"
	"github.com/pasiphae00/callisto/internal/safe"
	"github.com/pasiphae00/callisto/internal/signer"
	"github.com/pasiphae00/callisto/internal/sim"
	"github.com/pasiphae00/callisto/internal/store"
	"github.com/pasiphae00/callisto/internal/walletconnect"
)

// App holds the wiring shared across panes. Panes read/update Config and persist
// via Config.Save(); Store backs history and the contract address book; rpc is
// the live connection manager.
type App struct {
	cfg           *config.Config
	store         *store.Store
	rpc           *rpc.Manager
	history       *history.Repo
	safeProposals *safe.ProposalRepo

	fyneApp fyne.App
	window  fyne.Window

	statusBarBox *fyne.Container

	// historyReload, if set by the History pane, refreshes it after a send.
	historyReload func()

	// currentNav is the name of the nav pane currently shown; used to gate
	// head-driven balance refreshes so only the visible pane hits the RPC.
	currentNav string

	// connHooks run on the UI thread whenever the active connection is replaced or
	// dropped (chain switch, reconnect, failover), so panes can drop state that
	// belonged to the old chain. lastConn tells a real change from a reachability
	// blip on the same connection. closing stops UI work during shutdown.
	connHooks []func()
	lastConn  *rpc.Connection
	closing   atomic.Bool

	// assetsReloaders are pane reload callbacks (Assets, Send) invoked together so
	// refreshing balances on one pane refreshes the other too.
	assetsReloaders []func()

	// disc auto-discovers the tokens each wallet holds (Transfer-log scan) so
	// balances populate without a curated list or a Refresh button.
	disc *tokenDiscovery

	// safeNavBtn is the sidebar "Safe" button; its label carries a live count of
	// active proposals (e.g. "Safe (2)") so pending multisig work is visible from
	// anywhere. Updated via updateSafeBadge.
	safeNavBtn *widget.Button

	// svc caches an assets.Service (token-metadata cache) per (chain, client) so
	// per-head balance reloads don't re-fetch immutable metadata each block.
	svcMu  sync.Mutex
	svc    *assets.Service
	svcKey string

	// sim caches a sim.Simulator per client so the endpoint capability probe
	// (which methods it serves) runs once per connection rather than once per
	// review dialog.
	simMu  sync.Mutex
	sim    *sim.Simulator
	simKey string

	// Live signer session for the currently unlocked wallet, if any. Held in
	// memory only; wiped on lock/disconnect/close. Never persisted.
	signerMu     sync.Mutex
	activeSigner signer.Signer
	signerWallet string // wallet ID the active signer belongs to

	// wc is the WalletConnect client, created lazily by the WalletConnect pane on
	// first connect and torn down on app close.
	wcMu sync.Mutex
	wc   *walletconnect.Client

	// Auto-lock: last user-activity time; the background watcher (autolock.go)
	// locks the signer after the configured idle period or on wake-from-sleep.
	secMu      sync.Mutex
	lastActive time.Time
}

// setWalletConnect stores the WalletConnect client for teardown at app close.
func (a *App) setWalletConnect(c *walletconnect.Client) {
	a.wcMu.Lock()
	a.wc = c
	a.wcMu.Unlock()
}

// closeWalletConnect cleanly shuts down WalletConnect at exit: it notifies every
// connected dApp (wc_sessionDelete) before dropping the relay connection, so dApps
// see a proper disconnect rather than a dead socket. Bounded so it can't hang exit.
func (a *App) closeWalletConnect() {
	a.wcMu.Lock()
	c := a.wc
	a.wc = nil
	a.wcMu.Unlock()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.DisconnectAll(ctx)
	c.Close()
}

// New constructs the App wiring. It does not create any windows or a driver, so
// it is safe to call in tests; call Run to actually launch the GUI.
func New(cfg *config.Config, st *store.Store) *App {
	a := &App{cfg: cfg, store: st, rpc: rpc.NewManager()}
	a.rpc.OnChange(a.connChanged)
	a.disc = newTokenDiscovery(a)
	if st != nil {
		a.history = history.New(st)
		a.safeProposals = safe.NewProposalRepo(st.DB())
	}
	return a
}

// onConnChange registers a pane callback run (on the UI thread) each time the
// active connection is replaced or dropped. Register during pane construction.
func (a *App) onConnChange(fn func()) {
	a.connHooks = append(a.connHooks, fn)
}

// connChanged is the rpc.Manager change listener: it keeps the config's active
// endpoint and the status bar in step with the live connection, and tells the
// panes when the connection itself (not just its reachability) changed.
func (a *App) connChanged() {
	if a.closing.Load() {
		return
	}
	fyne.Do(func() {
		conn, ok := a.rpc.Active()
		if ok {
			a.cfg.ActiveEndpoint = conn.Endpoint.Name
		}
		a.refreshStatusBar()
		if conn == a.lastConn {
			return
		}
		a.lastConn = conn
		for _, fn := range a.connHooks {
			fn()
		}
	})
}

// registerAssetsReloader lets a pane (Assets, Send) be reloaded when balances are
// refreshed from anywhere, so the user needn't press Refresh on each pane.
func (a *App) registerAssetsReloader(fn func()) {
	a.assetsReloaders = append(a.assetsReloaders, fn)
}

// refreshAssets reloads every registered assets pane (both Assets and Send).
func (a *App) refreshAssets() {
	for _, fn := range a.assetsReloaders {
		fn()
	}
}

// updateSafeBadge sets the sidebar "Safe" label to "Safe (n)" when n proposals are
// awaiting action across all Safes, or plain "Safe" when none. Called on startup and
// whenever proposals change (the Safe pane's refreshProposals). Must run on the UI
// goroutine.
func (a *App) updateSafeBadge() {
	if a.safeNavBtn == nil {
		return
	}
	n := 0
	if a.safeProposals != nil {
		if c, err := a.safeProposals.CountActive(); err == nil {
			n = c
		}
	}
	label := "Safe"
	if n > 0 {
		label = fmt.Sprintf("Safe (%d)", n)
	}
	if a.safeNavBtn.Text != label {
		a.safeNavBtn.SetText(label)
	}
}

// openURL opens a URL in the user's browser if a Fyne app is running.
func (a *App) openURL(raw string) {
	if a.fyneApp == nil || raw == "" {
		return
	}
	if u, err := url.Parse(raw); err == nil {
		_ = a.fyneApp.OpenURL(u)
	}
}

// autoConnectOnStart tries the startup endpoints in order. Failures are silent
// (the status bar shows the result; the user can connect manually).
func (a *App) autoConnectOnStart() {
	for _, e := range a.cfg.ConnectCandidates() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err := a.rpc.Connect(ctx, e)
		cancel()
		if err == nil || errors.Is(err, rpc.ErrSuperseded) {
			return // connected, or the user already picked something else
		}
	}
}

// failoverToFallback is invoked when the active connection stops responding. On
// Ethereum mainnet it reconnects to the Flashbots fallback so the app stays
// usable; it does not auto-return to the primary. On any other chain it does
// nothing — Flashbots is mainnet, so failing over would silently switch chains.
// There the status bar shows the endpoint as unreachable and the manager keeps
// polling, so it recovers on its own.
func (a *App) failoverToFallback(lost *rpc.Connection) {
	if lost == nil || lost.ChainID == nil || lost.ChainID.Uint64() != 1 {
		return
	}
	fb, ok := a.cfg.FallbackEndpoint()
	if !ok || lost.Endpoint.Name == fb.Name {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := a.rpc.Connect(ctx, fb); err != nil {
		return
	}
	fyne.Do(func() {
		if a.window != nil {
			dialog.ShowInformation("Connection failed over",
				lost.Endpoint.Name+" became unreachable; reconnected to "+fb.Name+".", a.window)
		}
	})
}

// connForChain returns the active connection if it is on chainID. A transaction is
// prepared (nonce, fees, chain ID) against one chain; if the network was switched
// while its review was open it must be re-prepared, not signed and sent elsewhere.
func (a *App) connForChain(chainID *big.Int) (*rpc.Connection, error) {
	conn, ok := a.rpc.Active()
	if !ok {
		return nil, errors.New("connection lost; reconnect and try again")
	}
	if chainID == nil || conn.ChainID.Cmp(chainID) != 0 {
		return nil, fmt.Errorf("the network changed since this was prepared (now %s) — prepare it again", conn.ChainInfo.Name)
	}
	return conn, nil
}

// currentResolver returns an ENS resolver bound to the active connection, or nil
// if no RPC is connected. Widgets call this each time they need to resolve so
// they always use the current endpoint.
func (a *App) currentResolver() *ens.Resolver {
	if conn, ok := a.rpc.Active(); ok {
		return ens.NewResolver(conn.Client)
	}
	return nil
}

// setSigner installs a live signer session for a wallet, locking and replacing
// any previous one so key material never lingers.
func (a *App) setSigner(walletID string, s signer.Signer) {
	a.signerMu.Lock()
	old := a.activeSigner
	a.activeSigner = s
	a.signerWallet = walletID
	a.signerMu.Unlock()
	lockSigner(old)
	a.touchActivity() // unlocking counts as activity (resets the idle timer)
}

// clearSigner locks and drops the active signer session (if any).
func (a *App) clearSigner() {
	a.signerMu.Lock()
	old := a.activeSigner
	a.activeSigner = nil
	a.signerWallet = ""
	a.signerMu.Unlock()
	lockSigner(old)
}

// currentSigner returns the active signer session and the wallet ID it belongs
// to, or ok=false if no wallet is unlocked.
func (a *App) currentSigner() (s signer.Signer, walletID string, ok bool) {
	a.signerMu.Lock()
	defer a.signerMu.Unlock()
	if a.activeSigner == nil {
		return nil, "", false
	}
	return a.activeSigner, a.signerWallet, true
}

// lockSigner wipes a signer's key material if it supports locking.
func lockSigner(s signer.Signer) {
	if l, ok := s.(signer.Lockable); ok {
		l.Lock()
	}
}

// Run creates the Fyne application + main window and blocks until the window is
// closed. It must be called on the main goroutine.
func (a *App) Run() {
	a.fyneApp = app.NewWithID("io.pasiphae.callisto")
	a.fyneApp.SetIcon(appIcon)
	a.applyMonoFont() // BerkeleyMono for addresses/amounts, if available
	a.window = a.fyneApp.NewWindow("Callisto")
	a.window.SetIcon(appIcon)
	// The item label must be exactly "About" (not "About Callisto"): Fyne's
	// macOS driver special-cases that exact string and splices it into the
	// native app menu Cocoa already auto-generates (replacing its default
	// action with ours), rather than creating a menu item of our own. Any
	// other label creates a second, separate "Callisto" menu next to the
	// auto-generated one — confirmed live, that's the bug this fixes.
	a.window.SetMainMenu(fyne.NewMainMenu(
		fyne.NewMenu("Callisto", fyne.NewMenuItem("About", func() { showAbout(a) })),
	))
	a.window.SetContent(a.buildRoot())
	a.window.Resize(fyne.NewSize(1024, 720))
	a.window.CenterOnScreen()
	// Fail over to the fallback endpoint if the active connection drops mid-session.
	a.rpc.SetOnConnectionLost(a.failoverToFallback)
	// Keyboard activity resets the auto-lock idle timer; start the lock watcher.
	a.window.Canvas().SetOnTypedKey(func(*fyne.KeyEvent) { a.touchActivity() })
	a.startAutoLock()
	// Auto-connect the default endpoint (if any) once the event loop is running.
	go a.autoConnectOnStart()

	// Ensure the live connection (and its head-watching goroutine) is torn down,
	// and any unlocked signer's key material is wiped, when the window closes.
	defer a.rpc.Disconnect()
	defer a.closing.Store(true) // before Disconnect: no UI work once the loop has ended
	defer a.clearSigner()
	defer a.closeWalletConnect()
	a.window.ShowAndRun()
}

// navWidth is the fixed width of the left navigation column — a bit wider than the
// longest label so the left-aligned names have breathing room.
const navWidth = 210

// buildRoot assembles the top-level layout: a fixed-width left nav of left-aligned
// buttons that swap the active pane in the content area, over the shared status
// bar. (Replaces Fyne's AppTabs, whose tab labels are centered and auto-width.)
func (a *App) buildRoot() fyne.CanvasObject {
	type navItem struct {
		name    string
		content fyne.CanvasObject
		onShow  func() // optional: called each time the pane is selected
	}
	approvals := newApprovalsPane(a)
	settings := newSettingsPane(a)
	assetsP := newAssetsPane(a)
	sendP := newSendPane(a)
	safeP := newSafePane(a)
	items := []navItem{
		{name: "Wallets", content: newWalletsPane(a).build()},
		{name: "Assets", content: assetsP.build(), onShow: assetsP.onShow},
		{name: "Approvals", content: approvals.build(), onShow: approvals.onShow},
		{name: "Send", content: sendP.build(), onShow: sendP.onShow},
		{name: "Safe", content: safeP.build(), onShow: safeP.onShow},
		{name: "WalletConnect", content: newWalletConnectPane(a).build()},
		{name: "History", content: newHistoryPane(a).build()},
		{name: "Settings", content: settings.build(), onShow: settings.refreshStatus},
	}

	content := container.NewStack()
	buttons := make([]*widget.Button, len(items))
	selectItem := func(i int) {
		a.touchActivity()            // switching panes counts as activity
		a.currentNav = items[i].name // gates head-driven refreshes to the visible pane
		content.Objects = []fyne.CanvasObject{items[i].content}
		content.Refresh()
		if items[i].onShow != nil {
			items[i].onShow()
		}
		for j, b := range buttons {
			if j == i {
				b.Importance = widget.HighImportance
			} else {
				b.Importance = widget.LowImportance
			}
			b.Refresh()
		}
	}

	// A transparent spacer fixes the nav column width; VBox children stretch to it,
	// so the buttons are full-width with left-aligned labels.
	spacer := canvas.NewRectangle(color.Transparent)
	spacer.SetMinSize(fyne.NewSize(navWidth, 0))
	navObjs := []fyne.CanvasObject{spacer}
	for i, it := range items {
		i := i
		b := widget.NewButton(it.name, func() { selectItem(i) })
		b.Alignment = widget.ButtonAlignLeading
		buttons[i] = b
		if it.name == "Safe" {
			a.safeNavBtn = b
		}
		navObjs = append(navObjs, b)
	}
	nav := container.NewVBox(navObjs...)
	selectItem(0)
	a.updateSafeBadge() // reflect any pending proposals from a previous session

	a.statusBarBox = container.NewHBox()
	a.refreshStatusBar()

	// nav (left, with a divider) + padded content (fills the rest), over the
	// status bar. The padding gives every pane a consistent left/edge margin so
	// content isn't flush against the nav divider.
	navCol := container.NewBorder(nil, nil, nil, widget.NewSeparator(), container.NewVScroll(nav))
	return container.NewBorder(nil, a.statusBarBox, navCol, nil, container.NewPadded(content))
}

// headReloadInterval throttles head-driven balance refreshes: balances rarely change
// faster than this for a watched account, and every-block reloads burn public-endpoint
// rate limits. Explicit refreshes (pane show, wallet switch, post-send) bypass it.
const headReloadInterval = 30 * time.Second

// navShown reports whether the named nav pane is the one currently displayed.
func (a *App) navShown(name string) bool { return a.currentNav == name }

// Status-indicator colors. The connection dot is the at-a-glance health signal:
//
//	green  — connected to a live endpoint
//	amber  — an endpoint is selected but not currently connected
//	gray   — no endpoint configured/selected
var (
	statusGreen = color.NRGBA{R: 0x2e, G: 0x7d, B: 0x32, A: 0xff}
	statusAmber = color.NRGBA{R: 0xef, G: 0x6c, B: 0x00, A: 0xff}
	statusGray  = color.NRGBA{R: 0x9e, G: 0x9e, B: 0x9e, A: 0xff}
	statusRed   = color.NRGBA{R: 0xc6, G: 0x28, B: 0x28, A: 0xff}
	// colorTransparent hides a status glyph while preserving its layout space.
	colorTransparent = color.NRGBA{}
)

// refreshStatusBar rebuilds the bottom status bar to reflect live connection and
// wallet-selection state. Safe to call from the UI thread at any time; callers on
// a background goroutine must wrap it in fyne.Do.
func (a *App) refreshStatusBar() {
	if a.statusBarBox == nil {
		return
	}
	// The whole footer is a single monospace RichText line so every piece shares
	// one baseline (mixing fonts/sizes across separate labels looked uneven). The
	// "RPC:"/"Active wallet:" labels are smaller and muted; the values are normal.
	dotColor := theme.ColorNameDisabled
	rpcLabel := "none"
	rpcSuffix := ""
	if conn, ok := a.rpc.Active(); ok {
		dotColor = theme.ColorNameSuccess
		rpcLabel = conn.Endpoint.Name
		rpcSuffix = " · " + conn.ChainInfo.Name
		if !a.rpc.Reachable() {
			dotColor = theme.ColorNameWarning
			rpcSuffix += " (unreachable — retrying)"
		}
	} else if e, ok := a.cfg.ActiveEndpointConfig(); ok {
		dotColor = theme.ColorNameWarning
		rpcLabel = e.Name
		rpcSuffix = " (not connected)"
	}

	segs := []widget.RichTextSegment{
		statusSeg("● ", theme.SizeNameText, dotColor),
		statusSeg("RPC: ", theme.SizeNameCaptionText, theme.ColorNamePlaceHolder),
		statusSeg(rpcLabel, theme.SizeNameText, theme.ColorNameForeground),
	}
	if rpcSuffix != "" {
		segs = append(segs, statusSeg(rpcSuffix, theme.SizeNameCaptionText, theme.ColorNamePlaceHolder))
	}
	segs = append(segs,
		statusSeg("   |   ", theme.SizeNameText, theme.ColorNamePlaceHolder),
		statusSeg("Active wallet: ", theme.SizeNameCaptionText, theme.ColorNamePlaceHolder),
	)
	if w, ok := a.cfg.WalletByID(a.cfg.ActiveWallet); ok && w.Label != "" {
		state := "locked"
		if _, id, unlocked := a.currentSigner(); unlocked && id == w.ID {
			state = "unlocked"
		}
		segs = append(segs,
			statusSeg(w.Label, theme.SizeNameText, theme.ColorNameForeground),
			statusSeg("  ("+state+")", theme.SizeNameCaptionText, theme.ColorNamePlaceHolder),
		)
	} else {
		segs = append(segs, statusSeg("none", theme.SizeNameText, theme.ColorNameForeground))
	}

	rt := widget.NewRichText(segs...)
	rt.Wrapping = fyne.TextWrapOff
	a.statusBarBox.Objects = []fyne.CanvasObject{rt}
	a.statusBarBox.Refresh()
}

// statusSeg builds a monospace RichText segment for the footer with a theme size
// and color.
func statusSeg(text string, size fyne.ThemeSizeName, color fyne.ThemeColorName) *widget.TextSegment {
	return &widget.TextSegment{
		Text: text,
		Style: widget.RichTextStyle{
			Inline:    true,
			TextStyle: fyne.TextStyle{Monospace: true},
			SizeName:  size,
			ColorName: color,
		},
	}
}
