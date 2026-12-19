package rpc

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
)

// pollInterval is how often HTTP endpoints (no subscriptions) are polled for a
// new head. WebSocket endpoints get pushed heads and ignore this. A var so tests
// can shorten it.
var pollInterval = 12 * time.Second

// maxPollFailures is how many consecutive head-poll failures mark the connection
// unreachable (≈ maxPollFailures × pollInterval of unresponsiveness).
const maxPollFailures = 5

// ErrSuperseded is returned by Connect when a newer Connect or Disconnect was
// issued while this one was still dialing. The newer request wins; callers
// should drop the result silently rather than report an error.
var ErrSuperseded = errors.New("rpc: connection attempt superseded")

// Manager owns the single active connection and a head-watching goroutine that
// fans new block headers out to registered listeners.
//
// Connection requests are latest-wins: a Connect that is still dialing when a
// newer Connect/Disconnect arrives is cancelled and returns ErrSuperseded, so a
// slow startup auto-connect can never replace the chain the user just picked.
//
// Listeners are invoked from manager goroutines (or the caller's, for change
// listeners); a GUI listener must marshal onto the UI thread itself.
type Manager struct {
	mu          sync.RWMutex
	conn        *Connection
	unreachable bool // the active connection has stopped answering head polls
	seq         uint64
	dialCancel  context.CancelFunc

	watchCancel context.CancelFunc
	watchDone   chan struct{}

	listenerMu sync.Mutex
	listeners  map[int]func(*types.Header)
	changes    map[int]func()
	nextID     int
	onLost     func(*Connection)
}

// NewManager returns an unconnected manager.
func NewManager() *Manager {
	return &Manager{
		listeners: make(map[int]func(*types.Header)),
		changes:   make(map[int]func()),
	}
}

// SetOnConnectionLost registers a callback fired (on its own goroutine) when the
// active connection stops responding, so the app can fail over. It receives the
// connection that was lost. The manager keeps polling it, so a connection the
// app leaves in place recovers on its own once the endpoint answers again.
func (m *Manager) SetOnConnectionLost(fn func(*Connection)) {
	m.listenerMu.Lock()
	m.onLost = fn
	m.listenerMu.Unlock()
}

// OnChange registers a listener fired whenever the active connection changes
// (connect, disconnect) or its reachability flips. It returns an unregister func.
func (m *Manager) OnChange(fn func()) (cancel func()) {
	m.listenerMu.Lock()
	id := m.nextID
	m.nextID++
	m.changes[id] = fn
	m.listenerMu.Unlock()
	return func() {
		m.listenerMu.Lock()
		delete(m.changes, id)
		m.listenerMu.Unlock()
	}
}

func (m *Manager) fireChange() {
	m.listenerMu.Lock()
	fns := make([]func(), 0, len(m.changes))
	for _, fn := range m.changes {
		fns = append(fns, fn)
	}
	m.listenerMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// Connect dials the endpoint, replaces any existing connection, and starts
// watching for new heads. The previous connection (if any) is closed. On dial
// failure the existing connection is left untouched.
func (m *Manager) Connect(ctx context.Context, e Endpoint) (*Connection, error) {
	m.mu.Lock()
	m.seq++
	ticket := m.seq
	if m.dialCancel != nil {
		m.dialCancel() // abandon an older in-flight dial
	}
	dialCtx, cancel := context.WithCancel(ctx)
	m.dialCancel = cancel
	m.mu.Unlock()

	conn, err := Dial(dialCtx, e)
	cancel()

	m.mu.Lock()
	if m.seq != ticket {
		m.mu.Unlock()
		conn.Close()
		return nil, ErrSuperseded
	}
	m.dialCancel = nil
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	old := m.conn
	oldCancel := m.watchCancel
	oldDone := m.watchDone

	m.conn = conn
	m.unreachable = false
	watchCtx, watchCancel := context.WithCancel(context.Background())
	m.watchCancel = watchCancel
	done := make(chan struct{})
	m.watchDone = done
	// Started under the lock so a concurrent Connect/Disconnect that captures
	// `done` is guaranteed a running watcher to wait for.
	go m.watchHeads(watchCtx, conn, done)
	m.mu.Unlock()

	// Tear down the previous watcher/connection outside the lock.
	if oldCancel != nil {
		oldCancel()
	}
	if oldDone != nil {
		<-oldDone
	}
	old.Close()

	m.fireChange()
	return conn, nil
}

// Disconnect stops the head watcher and closes the active connection. It also
// supersedes any Connect still dialing.
func (m *Manager) Disconnect() {
	m.mu.Lock()
	m.seq++
	if m.dialCancel != nil {
		m.dialCancel()
		m.dialCancel = nil
	}
	conn := m.conn
	cancel := m.watchCancel
	done := m.watchDone
	m.conn = nil
	m.unreachable = false
	m.watchCancel = nil
	m.watchDone = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	conn.Close()
	if conn != nil {
		m.fireChange()
	}
}

// Active returns the current connection and whether one exists.
func (m *Manager) Active() (*Connection, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.conn, m.conn != nil
}

// Reachable reports whether there is an active connection that is currently
// answering. It is false while disconnected and while the endpoint is failing
// head polls.
func (m *Manager) Reachable() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.conn != nil && !m.unreachable
}

// Client returns the active low-level client and whether one exists.
func (m *Manager) Client() (Client, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.conn == nil {
		return nil, false
	}
	return m.conn.Client, true
}

// OnNewHead registers a listener for new block headers and returns a function
// that unregisters it. Listeners fire on the watcher goroutine.
func (m *Manager) OnNewHead(fn func(*types.Header)) (cancel func()) {
	m.listenerMu.Lock()
	id := m.nextID
	m.nextID++
	m.listeners[id] = fn
	m.listenerMu.Unlock()
	return func() {
		m.listenerMu.Lock()
		delete(m.listeners, id)
		m.listenerMu.Unlock()
	}
}

// emit delivers a header to all current listeners.
func (m *Manager) emit(h *types.Header) {
	m.listenerMu.Lock()
	fns := make([]func(*types.Header), 0, len(m.listeners))
	for _, fn := range m.listeners {
		fns = append(fns, fn)
	}
	m.listenerMu.Unlock()
	for _, fn := range fns {
		fn(h)
	}
}

// setUnreachable records a reachability flip for conn, if it is still the active
// connection, notifying change listeners (and the lost hook on a loss).
func (m *Manager) setUnreachable(conn *Connection, unreachable bool) {
	m.mu.Lock()
	if m.conn != conn || m.unreachable == unreachable {
		m.mu.Unlock()
		return
	}
	m.unreachable = unreachable
	m.mu.Unlock()

	m.fireChange()
	if unreachable {
		m.listenerMu.Lock()
		fn := m.onLost
		m.listenerMu.Unlock()
		if fn != nil {
			go fn(conn)
		}
	}
}

// watchHeads pushes new block headers to listeners for the lifetime of ctx. It
// prefers WebSocket subscriptions and falls back to polling — either because the
// endpoint is HTTP, or because a subscription could not be established or broke.
func (m *Manager) watchHeads(ctx context.Context, conn *Connection, done chan struct{}) {
	defer close(done)

	if conn.Endpoint.SupportsSubscriptions() {
		m.subscribeHeads(ctx, conn)
		if ctx.Err() != nil {
			return
		}
	}
	m.pollHeads(ctx, conn)
}

// subscribeHeads runs a live eth_subscribe loop until ctx is cancelled or the
// subscription can't be established / breaks (the caller then polls instead).
func (m *Manager) subscribeHeads(ctx context.Context, conn *Connection) {
	headers := make(chan *types.Header, 16)
	sub, err := conn.Client.SubscribeNewHead(ctx, headers)
	if err != nil {
		return
	}
	defer sub.Unsubscribe()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.Err():
			return
		case h := <-headers:
			m.emit(h)
		}
	}
}

// pollHeads polls the latest header on a fixed interval until ctx is cancelled,
// emitting only when the head advances. After maxPollFailures consecutive
// failures it marks the connection unreachable (firing the lost hook) and keeps
// polling, clearing the mark on the next success.
func (m *Manager) pollHeads(ctx context.Context, conn *Connection) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var lastNum uint64
	poll := func() bool {
		reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		h, err := conn.Client.HeaderByNumber(reqCtx, nil)
		if err != nil || h == nil {
			return false
		}
		if n := h.Number.Uint64(); n > lastNum {
			lastNum = n
			m.emit(h)
		}
		return true
	}
	poll() // emit an initial head promptly
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if poll() {
				failures = 0
				m.setUnreachable(conn, false)
				continue
			}
			if ctx.Err() != nil {
				return
			}
			if failures++; failures == maxPollFailures {
				m.setUnreachable(conn, true)
			}
		}
	}
}
