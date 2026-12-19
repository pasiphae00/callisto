package rpc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// A slow, older Connect must not replace the connection a newer Connect made —
// the chain the user picked last wins, whatever order the dials finish in.
func TestManagerNewerConnectSupersedesOlder(t *testing.T) {
	slow, fast := newMockClient(1), newMockClient(8453)
	release := make(chan struct{})
	orig := dialFunc
	t.Cleanup(func() { dialFunc = orig })
	dialFunc = func(ctx context.Context, rawURL, authToken string) (Client, error) {
		if rawURL == "https://slow" {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return slow, nil
		}
		return fast, nil
	}

	mgr := NewManager()
	defer mgr.Disconnect()
	slowErr := make(chan error, 1)
	go func() {
		_, err := mgr.Connect(context.Background(), Endpoint{Name: "slow", URL: "https://slow"})
		slowErr <- err
	}()
	// Let the slow dial register before issuing the newer one.
	deadline := time.Now().Add(2 * time.Second)
	for {
		mgr.mu.RLock()
		dialing := mgr.dialCancel != nil
		mgr.mu.RUnlock()
		if dialing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slow dial never started")
		}
		time.Sleep(time.Millisecond)
	}

	if _, err := mgr.Connect(context.Background(), Endpoint{Name: "fast", URL: "https://fast"}); err != nil {
		t.Fatalf("newer Connect: %v", err)
	}
	close(release)
	select {
	case err := <-slowErr:
		if !errors.Is(err, ErrSuperseded) {
			t.Errorf("older Connect error = %v, want ErrSuperseded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("older Connect never returned")
	}
	conn, ok := mgr.Active()
	if !ok || conn.Endpoint.Name != "fast" {
		t.Fatalf("active = %+v, want the newer endpoint", conn)
	}
	if fast.isClosed() {
		t.Error("the winning connection must stay open")
	}
}

func TestManagerFiresChangeOnConnectAndDisconnect(t *testing.T) {
	withDial(t, newMockClient(1), nil)
	mgr := NewManager()
	var n atomic.Int32
	mgr.OnChange(func() { n.Add(1) })

	if _, err := mgr.Connect(context.Background(), Endpoint{Name: "a", URL: "https://a"}); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 1 {
		t.Errorf("changes after Connect = %d, want 1", n.Load())
	}
	mgr.Disconnect()
	if n.Load() != 2 {
		t.Errorf("changes after Disconnect = %d, want 2", n.Load())
	}
	mgr.Disconnect() // already disconnected: nothing changed
	if n.Load() != 2 {
		t.Errorf("redundant Disconnect fired a change (%d)", n.Load())
	}
}

// An endpoint that stops answering is flagged unreachable and reported once; the
// manager keeps polling, so it recovers without a reconnect when it comes back.
func TestManagerUnreachableThenRecovers(t *testing.T) {
	origPoll := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = origPoll })

	mc := newMockClient(137)
	mc.headNum = 1
	withDial(t, mc, nil)
	mgr := NewManager()
	lost := make(chan *Connection, 4)
	mgr.SetOnConnectionLost(func(c *Connection) { lost <- c })

	conn, err := mgr.Connect(context.Background(), Endpoint{Name: "poly", URL: "https://poly"})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Disconnect()
	if !mgr.Reachable() {
		t.Fatal("fresh connection should be reachable")
	}

	mc.mu.Lock()
	mc.headErr = errors.New("429 too many requests")
	mc.mu.Unlock()
	select {
	case got := <-lost:
		if got != conn {
			t.Error("lost hook should receive the lost connection")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lost hook never fired")
	}
	if mgr.Reachable() {
		t.Error("should be unreachable while polls fail")
	}
	if _, ok := mgr.Active(); !ok {
		t.Error("an unreachable connection stays active (no silent disconnect)")
	}

	mc.mu.Lock()
	mc.headErr = nil
	mc.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for !mgr.Reachable() {
		if time.Now().After(deadline) {
			t.Fatal("connection never recovered")
		}
		time.Sleep(2 * time.Millisecond)
	}
	select {
	case <-lost:
		t.Error("lost hook fired more than once for one outage")
	default:
	}
}
