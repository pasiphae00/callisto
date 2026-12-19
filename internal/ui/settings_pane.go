package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"github.com/pasiphae00/callisto/internal/chain"
	"github.com/pasiphae00/callisto/internal/config"
	"github.com/pasiphae00/callisto/internal/rpc"
)

// endpointRow is a settings-list row: a single tap selects it (driven explicitly,
// because a custom tappable widget consumes the tap the List would otherwise use
// for selection), and a double tap opens the editor.
type endpointRow struct {
	widget.BaseWidget
	dot         *canvas.Text
	name        *widget.Label
	url         *widget.Label
	def         *widget.Label
	onTap       func()
	onDoubleTap func()
}

func newEndpointRow() *endpointRow {
	r := &endpointRow{
		dot:  canvas.NewText("●", statusGray),
		name: widget.NewLabel("name"),
		url:  monoLabel("url"),
		def:  widget.NewLabel(""),
	}
	r.ExtendBaseWidget(r)
	return r
}

func (r *endpointRow) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(container.NewHBox(r.dot, r.name, r.url, r.def))
}

// Tapped selects this row.
func (r *endpointRow) Tapped(*fyne.PointEvent) {
	if r.onTap != nil {
		r.onTap()
	}
}

// DoubleTapped opens the edit dialog for this endpoint.
func (r *endpointRow) DoubleTapped(*fyne.PointEvent) {
	if r.onDoubleTap != nil {
		r.onDoubleTap()
	}
}

const rpcHelpText = `The starred endpoint connects on startup. Double-click an endpoint to edit it. Use Switch chain for the built-in networks; add an endpoint here for any other chain or provider.`

// settingsPane manages the network (chain picker + the persisted RPC endpoint
// list) and hosts the fee, security, and update settings. Connection state is
// reflected in the shared status bar.
type settingsPane struct {
	app *App

	list       *widget.List
	statusLbl  *widget.Label
	chainLbl   *widget.Label // monospace "Current chain: …" line in the Network box
	connectBtn *widget.Button
	removeBtn  *widget.Button
	defaultBtn *widget.Button

	selected int // index into app.cfg.Endpoints, or -1
}

func newSettingsPane(a *App) *settingsPane {
	return &settingsPane{app: a, selected: -1}
}

func (p *settingsPane) build() fyne.CanvasObject {
	p.statusLbl = widget.NewLabel("")
	p.statusLbl.Wrapping = fyne.TextWrapWord
	p.chainLbl = monoLabel("")
	p.refreshStatus()

	// The compact launcher shows the current connection and two actions: Switch chain
	// (move between Ethereum and the built-in L2s) and Manage endpoints (add/customize
	// the underlying RPC nodes, in a pop-out to keep this pane uncluttered).
	header := widget.NewLabelWithStyle("Network & RPC", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	switchBtn := widget.NewButton("Switch chain…", p.showSwitchChain)
	switchBtn.Importance = widget.HighImportance
	manageBtn := widget.NewButton("Manage endpoints…", p.showRPCManager)
	rpcBox := container.NewVBox(header, p.chainLbl, p.statusLbl, indentToText(container.NewHBox(switchBtn, manageBtn)))

	content := container.NewVBox(
		rpcBox,
		p.buildFeesBox(),
		p.buildSecurityBox(),
		p.buildUpdatesBox(),
	)

	// Keep the network line live across connects, chain switches, and failover.
	p.app.onConnChange(func() {
		p.refreshStatus()
		p.refreshList()
	})

	return container.NewVScroll(content)
}

// buildRPCManager creates the full endpoint-management UI (list + Add/Connect/Set
// Default/Remove + help), shown in the pop-out. It (re)assigns the list/button fields
// each time it opens, so its transient selection state resets — fine for a dialog.
func (p *settingsPane) buildRPCManager() fyne.CanvasObject {
	p.selected = -1
	p.list = widget.NewList(
		func() int { return len(p.app.cfg.Endpoints) },
		func() fyne.CanvasObject { return newEndpointRow() },
		func(i widget.ListItemID, o fyne.CanvasObject) {
			e := p.app.cfg.Endpoints[i]
			row := o.(*endpointRow)

			if p.app.cfg.ActiveEndpoint == e.Name {
				row.dot.Color = statusGreen
			} else {
				row.dot.Color = colorTransparent
			}
			row.dot.Refresh()
			row.name.SetText(e.Name + "  —")
			row.url.SetText(e.URL)
			if e.AutoConnect {
				row.def.SetText("  ⭐ default")
			} else {
				row.def.SetText("")
			}
			row.onTap = func() { p.list.Select(i) }          // single-click selects
			row.onDoubleTap = func() { p.showEditDialog(i) } // double-click edits
		},
	)
	p.list.OnSelected = func(id widget.ListItemID) {
		p.selected = id
		p.updateButtons()
	}
	p.list.OnUnselected = func(widget.ListItemID) {
		p.selected = -1
		p.updateButtons()
	}

	addBtn := widget.NewButton("Add endpoint…", p.showAddDialog)
	p.connectBtn = widget.NewButton("Connect", p.connectSelected)
	p.defaultBtn = widget.NewButton("Set Default", p.setDefaultSelected)
	p.removeBtn = widget.NewButton("Remove", p.removeSelected)
	p.updateButtons()

	buttons := container.NewHBox(addBtn, p.connectBtn, p.defaultBtn, p.removeBtn)
	help := widget.NewLabel(rpcHelpText)
	help.Wrapping = fyne.TextWrapWord

	top := container.NewVBox(help, indentToText(buttons), widget.NewSeparator())
	return container.NewBorder(top, nil, nil, nil, p.list)
}

// showRPCManager opens the endpoint-management pop-out.
func (p *settingsPane) showRPCManager() {
	d := dialog.NewCustom("RPC endpoints", "Close", p.buildRPCManager(), p.app.window)
	d.Resize(fyne.NewSize(720, 560))
	d.SetOnClosed(func() { p.refreshStatus() }) // reflect any connection change in the launcher
	d.Show()
}

// showSwitchChain presents the built-in chains (Ethereum + L2s) as a one-click network
// picker, with the currently-connected chain marked. Picking one connects to that
// chain's default RPC (adding it to the endpoint list if needed) and makes it the
// startup default. "Custom endpoint…" drops into the full add-endpoint form for any
// chain/RPC not listed here.
func (p *settingsPane) showSwitchChain() {
	var d dialog.Dialog

	activeChainID := uint64(0)
	if conn, ok := p.app.rpc.Active(); ok {
		activeChainID = conn.ChainID.Uint64()
	}

	box := container.NewVBox()
	for _, opt := range config.ChainCatalog() {
		opt := opt
		info, _ := chain.Lookup(opt.ChainID)
		current := opt.ChainID == activeChainID

		dot := canvas.NewText("●", colorTransparent)
		if current {
			dot.Color = statusGreen
		}
		title := widget.NewLabel(fmt.Sprintf("%s  ·  %s", opt.Label, info.Native.Symbol))
		if current {
			title.TextStyle = fyne.TextStyle{Bold: true}
		}
		url := monoLabel(p.chainTarget(opt).URL)
		labels := container.NewVBox(title, url)

		btn := widget.NewButton("Switch", func() {
			d.Hide()
			p.switchToChain(opt)
		})
		if current {
			btn.SetText("Connected")
			btn.Disable()
		}
		box.Add(container.NewBorder(nil, nil, dot, btn, labels))
	}

	box.Add(widget.NewSeparator())
	customBtn := widget.NewButton("Custom endpoint…", func() {
		d.Hide()
		p.showAddDialog()
	})
	box.Add(indentToText(container.NewHBox(customBtn)))

	d = dialog.NewCustom("Switch chain", "Close", container.NewVScroll(box), p.app.window)
	d.Resize(fyne.NewSize(640, 560))
	d.SetOnClosed(func() { p.refreshStatus() })
	d.Show()
}

// chainTarget is the endpoint Switch chain dials for a catalog chain: the
// catalog default, or the user's own version of it when they have edited the
// endpoint of that name — a switch must never dial (or write back) a URL the user
// replaced.
func (p *settingsPane) chainTarget(opt config.ChainOption) rpc.Endpoint {
	target := opt.ConnectTarget()
	if mine, ok := p.app.cfg.EndpointByName(target.Name); ok {
		return mine
	}
	return target
}

// switchToChain connects to a catalog chain's RPC, seeding its endpoint(s) into
// the config if absent, and makes it the startup auto-connect default so a restart
// returns to the same chain.
func (p *settingsPane) switchToChain(opt config.ChainOption) {
	for _, e := range opt.Endpoints {
		if _, ok := p.app.cfg.EndpointByName(e.Name); !ok {
			_ = p.app.cfg.UpsertEndpoint(e)
		}
	}
	target := p.chainTarget(opt)
	p.statusLbl.SetText("Connecting to " + opt.Label + "…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		conn, err := p.app.rpc.Connect(ctx, target)
		fyne.Do(func() {
			if errors.Is(err, rpc.ErrSuperseded) {
				return // a newer connect took over; it reports its own result
			}
			if err != nil {
				dialog.ShowError(fmt.Errorf("could not connect to %s: %w", opt.Label, err), p.app.window)
				p.refreshStatus()
				return
			}
			if got := conn.ChainID.Uint64(); got != opt.ChainID {
				// The endpoint of this name was edited to point somewhere else. Stay
				// connected (the user chose that URL) but don't make it the default
				// for a chain it isn't on.
				dialog.ShowInformation("Different chain",
					fmt.Sprintf("%q is on chain %d, not %s. Connected, but not set as the startup default.", target.Name, got, opt.Label), p.app.window)
				return
			}
			p.adoptConnected(target, conn, true)
		})
	}()
}

// adoptConnected persists the outcome of a successful user-initiated connect: the
// observed chain ID on the endpoint and, optionally, the startup default. The
// status bar and panes update through the connection-change hook.
func (p *settingsPane) adoptConnected(e rpc.Endpoint, conn *rpc.Connection, makeDefault bool) {
	if cur, ok := p.app.cfg.EndpointByName(e.Name); ok {
		cur.ChainID = conn.ChainID.Uint64()
		_ = p.app.cfg.UpsertEndpoint(cur)
	}
	if makeDefault {
		p.app.cfg.SetAutoConnect(e.Name)
	}
	if err := p.app.cfg.Save(); err != nil {
		dialog.ShowError(err, p.app.window)
	}
	p.refreshList()
	p.refreshStatus()
}

// refreshList / unselectList are nil-safe: the endpoint list only exists while the
// RPC-manager pop-out is open, but the mutating methods can also run from tests.
func (p *settingsPane) refreshList() {
	if p.list != nil {
		p.list.Refresh()
	}
}

func (p *settingsPane) unselectList() {
	if p.list != nil {
		p.list.UnselectAll()
	}
}

func (p *settingsPane) updateButtons() {
	has := p.selected >= 0 && p.selected < len(p.app.cfg.Endpoints)
	if p.connectBtn == nil {
		return
	}
	for _, b := range []*widget.Button{p.connectBtn, p.removeBtn, p.defaultBtn} {
		if has {
			b.Enable()
		} else {
			b.Disable()
		}
	}
}

// setDefaultSelected makes the selected endpoint the exclusive auto-connect
// default (the one Callisto connects to on startup).
func (p *settingsPane) setDefaultSelected() {
	if p.selected < 0 || p.selected >= len(p.app.cfg.Endpoints) {
		return
	}
	name := p.app.cfg.Endpoints[p.selected].Name
	p.app.cfg.SetAutoConnect(name)
	if err := p.app.cfg.Save(); err != nil {
		dialog.ShowError(err, p.app.window)
		return
	}
	p.refreshList()
}

// showEditDialog opens an editor for the endpoint at idx: change its label and
// URL, plus Set Default / Remove shortcuts (Remove in a danger-red shade).
func (p *settingsPane) showEditDialog(idx int) {
	if idx < 0 || idx >= len(p.app.cfg.Endpoints) {
		return
	}
	e := p.app.cfg.Endpoints[idx]
	oldName := e.Name

	label := widget.NewEntry()
	label.SetText(e.Name)
	urlEntry := widget.NewEntry()
	urlEntry.SetText(e.URL)

	var d dialog.Dialog
	setDefaultBtn := widget.NewButton("Set Default", func() {
		p.app.cfg.SetAutoConnect(oldName)
		if err := p.app.cfg.Save(); err != nil {
			dialog.ShowError(err, p.app.window)
			return
		}
		p.refreshList()
		d.Hide()
	})
	removeBtn := widget.NewButton("Remove", func() {
		p.app.cfg.RemoveEndpoint(oldName)
		if err := p.app.cfg.Save(); err != nil {
			dialog.ShowError(err, p.app.window)
		}
		p.selected = -1
		p.unselectList()
		p.updateButtons()
		p.refreshList()
		p.app.refreshStatusBar()
		d.Hide()
	})
	removeBtn.Importance = widget.DangerImportance

	form := widget.NewForm(
		widget.NewFormItem("Label", label),
		widget.NewFormItem("URL", urlEntry),
	)
	content := container.NewVBox(form, widget.NewSeparator(), container.NewHBox(setDefaultBtn, removeBtn))

	d = dialog.NewCustomConfirm("Edit endpoint", "Save", "Cancel", content, func(save bool) {
		if save {
			p.saveEdit(oldName, label.Text, urlEntry.Text, e.AutoConnect)
		}
	}, p.app.window)
	d.Resize(fyne.NewSize(600, 320))
	d.Show()
}

// saveEdit applies label/URL changes to an endpoint. Endpoints are keyed by label
// (Name), so a label change is a rename (remove old + add new), preserving the
// active selection, default flag, and list position.
func (p *settingsPane) saveEdit(oldName, newLabel, newURL string, wasDefault bool) {
	newLabel = strings.TrimSpace(newLabel)
	// Start from the stored endpoint so fields the form doesn't show (the bearer-auth
	// reference, the observed chain ID) survive an edit. A new URL may be a different
	// chain, so its recorded chain ID is cleared until the next connect.
	e, _ := p.app.cfg.EndpointByName(oldName)
	if u := strings.TrimSpace(newURL); u != e.URL {
		e.URL = u
		e.ChainID = 0
	}
	e.Name = newLabel
	e.AutoConnect = wasDefault
	if err := e.Validate(); err != nil {
		dialog.ShowError(err, p.app.window)
		return
	}
	if newLabel != oldName {
		if _, taken := p.app.cfg.EndpointByName(newLabel); taken {
			dialog.ShowError(fmt.Errorf("an endpoint named %q already exists", newLabel), p.app.window)
			return
		}
		// Rename in place (keeps the row where it was in the list).
		for i := range p.app.cfg.Endpoints {
			if p.app.cfg.Endpoints[i].Name == oldName {
				p.app.cfg.Endpoints[i] = e
			}
		}
		if p.app.cfg.ActiveEndpoint == oldName {
			p.app.cfg.ActiveEndpoint = newLabel
		}
	} else if err := p.app.cfg.UpsertEndpoint(e); err != nil {
		dialog.ShowError(err, p.app.window)
		return
	}
	if wasDefault {
		p.app.cfg.SetAutoConnect(newLabel)
	}
	if err := p.app.cfg.Save(); err != nil {
		dialog.ShowError(err, p.app.window)
		return
	}
	p.refreshList()
	p.app.refreshStatusBar()
}

func (p *settingsPane) refreshStatus() {
	if conn, ok := p.app.rpc.Active(); ok {
		name := conn.ChainInfo.Name
		if !conn.Known {
			name = fmt.Sprintf("unknown chain %d", conn.ChainID)
		}
		if p.chainLbl != nil {
			p.chainLbl.SetText(fmt.Sprintf("%s (chain %d)", name, conn.ChainID))
		}
		p.statusLbl.SetText(fmt.Sprintf("via %s (%s)", conn.Endpoint.Name, conn.Endpoint.Scheme()))
	} else {
		if p.chainLbl != nil {
			p.chainLbl.SetText("Not connected")
		}
		p.statusLbl.SetText("")
	}
}

// showAddDialog collects a name + URL, validates, persists, and refreshes.
func (p *settingsPane) showAddDialog() {
	nameEntry := widget.NewEntry()
	nameEntry.SetPlaceHolder("e.g. Sepolia (Infura)")
	urlEntry := widget.NewEntry()
	urlEntry.SetPlaceHolder("https://… or wss://…")
	defaultCheck := widget.NewCheck("Auto-connect on startup (default endpoint)", nil)

	items := []*widget.FormItem{
		widget.NewFormItem("Name", nameEntry),
		widget.NewFormItem("URL", urlEntry),
		widget.NewFormItem("", defaultCheck),
	}
	d := dialog.NewForm("Add RPC endpoint", "Add", "Cancel", items, func(ok bool) {
		if !ok {
			return
		}
		e := rpc.Endpoint{Name: nameEntry.Text, URL: urlEntry.Text}
		if err := p.app.cfg.UpsertEndpoint(e); err != nil {
			dialog.ShowError(err, p.app.window)
			return
		}
		if defaultCheck.Checked {
			// Exclusive default: this endpoint auto-connects, others don't.
			p.app.cfg.SetAutoConnect(e.Name)
		}
		if err := p.app.cfg.Save(); err != nil {
			dialog.ShowError(err, p.app.window)
			return
		}
		p.refreshList()
	}, p.app.window)
	d.Resize(fyne.NewSize(480, 240))
	d.Show()
}

// connectSelected dials the selected endpoint in the background and, on success,
// records the chain ID it reported.
func (p *settingsPane) connectSelected() {
	if p.selected < 0 || p.selected >= len(p.app.cfg.Endpoints) {
		return
	}
	e := p.app.cfg.Endpoints[p.selected]
	p.connectBtn.Disable()
	p.statusLbl.SetText("Connecting to " + e.Name + "…")

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		conn, err := p.app.rpc.Connect(ctx, e)
		fyne.Do(func() {
			p.updateButtons()
			if errors.Is(err, rpc.ErrSuperseded) {
				return
			}
			if err != nil {
				dialog.ShowError(err, p.app.window)
				p.refreshStatus()
				return
			}
			p.adoptConnected(e, conn, false)
		})
	}()
}

func (p *settingsPane) removeSelected() {
	if p.selected < 0 || p.selected >= len(p.app.cfg.Endpoints) {
		return
	}
	e := p.app.cfg.Endpoints[p.selected]
	dialog.ShowConfirm("Remove endpoint", "Remove \""+e.Name+"\"?", func(ok bool) {
		if !ok {
			return
		}
		wasActive := p.app.cfg.ActiveEndpoint == e.Name
		p.app.cfg.RemoveEndpoint(e.Name)
		if wasActive {
			p.app.rpc.Disconnect()
		}
		if err := p.app.cfg.Save(); err != nil {
			dialog.ShowError(err, p.app.window)
		}
		p.selected = -1
		p.unselectList()
		p.refreshList()
		p.updateButtons()
		p.refreshStatus()
		p.app.refreshStatusBar()
	}, p.app.window)
}
