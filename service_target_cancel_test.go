package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

// Installed after Connect on a production-owned page and root controller.
// The barrier is before forwarding the selected Target query to Chrome.
// It verifies client/context cancellation, not Chrome-side query completion.
type serviceTargetCancelClient struct {
	upstream serviceCDPCaller
	method   string
	calls    atomic.Int32
	entered  chan struct{}
	abort    chan struct{}
	stop     sync.Once
}

func (c *serviceTargetCancelClient) Event() <-chan *cdp.Event { return nil }

func (c *serviceTargetCancelClient) Call(ctx context.Context, sessionID, method string, params interface{}) ([]byte, error) {
	if c.method == "Page.navigate" && method == "Target.getTargetInfo" && c.calls.Load() == 0 {
		return nil, errors.New("unexpected target preflight before navigation")
	}
	if method == c.method {
		if method != "Page.navigate" && sessionID != "" {
			return nil, fmt.Errorf("expected browser-level target query: session=%q", sessionID)
		}
		switch method {
		case "Page.navigate":
			request, ok := params.(proto.PageNavigate)
			if !ok || sessionID == "" || request.URL != xiaohongshu.ExploreURL {
				return nil, errors.New("expected page navigation to explore")
			}
		case "Target.getTargetInfo":
			request, ok := params.(proto.TargetGetTargetInfo)
			if !ok || request.TargetID == "" {
				return nil, fmt.Errorf("expected explicit target query: params=%#v", params)
			}
		case "Target.getTargets":
			if _, ok := params.(proto.TargetGetTargets); !ok {
				return nil, fmt.Errorf("expected target list query: params=%#v", params)
			}
		}
		if c.calls.Add(1) == 1 {
			close(c.entered)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-c.abort:
				return nil, errors.New("target query gate aborted by watchdog")
			}
		}
	}
	return c.upstream.Call(ctx, sessionID, method, params)
}

func newServiceTargetCancelFixture(t *testing.T, method string) (*XiaohongshuService, *browser.Manager, *hrod.Page, *serviceTargetCancelClient) {
	t.Helper()
	profileDir := t.TempDir()
	manager := browser.NewManager(newServiceBrowserFactory(t, nil, nil, nil, nil, profileDir),
		browser.WithIdleTimeout(time.Minute))
	sessions := xiaohongshu.NewBrowseSessionManager(time.Minute)
	service := &XiaohongshuService{browserManager: manager, browseSessions: sessions}
	t.Cleanup(func() {
		if err := runFixtureCloseWithWatchdog(15*time.Second, 2*time.Second, sessions.CloseAllContext); err != nil {
			t.Errorf("session cleanup: %v", err)
		}
		if err := runFixtureCloseWithWatchdog(15*time.Second, 2*time.Second, manager.Close); err != nil {
			t.Errorf("manager cleanup: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	page, err := acquireForWithWatchdog(manager, profileDir, ctx, cancel, "seed", 35*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.ReleaseContext(ctx, page); err != nil {
		t.Fatal(err)
	}
	controller := page.Browser().Rod().Rod()
	gate := &serviceTargetCancelClient{
		upstream: controller.Context(controller.GetContext()), method: method,
		entered: make(chan struct{}), abort: make(chan struct{}),
	}
	controller.Client(gate)
	t.Cleanup(func() { gate.stop.Do(func() { close(gate.abort) }) })
	return service, manager, page, gate
}

func cancelEnteredServiceTarget(t *testing.T, gate *serviceTargetCancelClient, cancel context.CancelFunc, done <-chan error) error {
	t.Helper()
	joined := false
	defer func() {
		cancel()
		gate.stop.Do(func() { close(gate.abort) })
		if !joined {
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Error("operation did not join after target gate abort")
			}
		}
	}()
	select {
	case <-gate.entered:
		cancel()
	case err := <-done:
		joined = true
		t.Fatalf("operation returned before target gate: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("Target query did not enter gate")
	}
	select {
	case err := <-done:
		joined = true
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("operation did not return after Target query cancellation")
		return nil
	}
}

func TestCreateBrowseSessionNavigationCancellationReturnsGateAndLease(t *testing.T) {
	service, manager, seed, gate := newServiceTargetCancelFixture(t, "Page.navigate")
	lifetime := seed.Browser().Rod().Rod().GetContext()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var returnedResult atomic.Bool
	go func() {
		result, err := service.CreateBrowseSession(ctx, false)
		returnedResult.Store(result != nil)
		done <- err
	}()
	if err := cancelEnteredServiceTarget(t, gate, cancel, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("creation cancellation lost: %v", err)
	}
	if returnedResult.Load() {
		t.Fatal("canceled creation returned a session result")
	}
	if _, ok := service.browseSessions.ActiveInfo(); ok {
		t.Fatal("canceled EnsureReady committed a session")
	}
	if lifetime.Err() != nil {
		t.Fatal("creation canceled the shared browser lifetime")
	}
	if manager.Stats().PagesCreated != 2 {
		t.Fatal("fixture must cancel a distinct newly created target")
	}
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelProbe()
	releaseGate, err := service.acquireCreateSessionGate(probeCtx, false)
	if err != nil {
		t.Fatalf("creation gate leaked: %v", err)
	}
	releaseGate()
	page, fresh, err := manager.AcquireForWithSource(probeCtx, "after-canceled-create")
	if err != nil || !fresh || page.Browser() != seed.Browser() || page.Rod.TargetID == seed.Rod.TargetID {
		t.Fatalf("Manager lease or browser not reusable: page=%v fresh=%t err=%v", page, fresh, err)
	}
	defer manager.Release(page)
	if _, err := (proto.TargetGetTargetInfo{TargetID: page.Rod.TargetID}).Call(page.Rod.Browser().Context(probeCtx)); err != nil {
		t.Fatalf("fresh-context Target query failed: %v", err)
	}
	// An extra release would allow this contender to steal a live owner's lease.
	contendCtx, cancelContend := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelContend()
	contender, _, err := manager.AcquireForWithSource(contendCtx, "contender")
	if contender != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("creation returned lease more than once: page=%v err=%v", contender, err)
	}
}

func TestStartPageReturnFields(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	check := func(err error, class string, done bool) {
		t.Helper()
		got := startPageReturnFields(ctx, err)
		if len(got) != 2 || got["return_class"] != class || got["request_done"] != done {
			t.Fatalf("unexpected return fields %v", got)
		}
	}
	mixed := errors.Join(errors.New("newPage failed"), context.Canceled)
	check(nil, "none", false)
	check(context.Canceled, "canceled", false)
	check(context.DeadlineExceeded, "deadline", false)
	check(mixed, "other", false)
	cancel()
	check(mixed, "other", true)
}
