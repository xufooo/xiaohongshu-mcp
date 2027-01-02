package xiaohongshu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	xerrors "github.com/xpzouying/xiaohongshu-mcp/errors"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
	"github.com/ysmood/gson"
)

func TestMergeOpenedNoteUserFromSearchResult(t *testing.T) {
	tests := []struct {
		name    string
		content OpenedNoteContent
		feed    Feed
		wantUID string
		wantTok string
	}{
		{
			name:    "两个字段都空则补齐",
			feed:    Feed{NoteCard: NoteCard{User: User{UserID: "u1", XsecToken: "t1"}}},
			wantUID: "u1",
			wantTok: "t1",
		},
		{
			name:    "两个字段都非空则不覆盖",
			content: OpenedNoteContent{User: User{UserID: "detail-u", XsecToken: "detail-t"}},
			feed:    Feed{NoteCard: NoteCard{User: User{UserID: "search-u", XsecToken: "search-t"}}},
			wantUID: "detail-u",
			wantTok: "detail-t",
		},
		{
			name:    "仅 userId 空则只补 userId",
			content: OpenedNoteContent{User: User{XsecToken: "detail-t"}},
			feed:    Feed{NoteCard: NoteCard{User: User{UserID: "search-u", XsecToken: "search-t"}}},
			wantUID: "search-u",
			wantTok: "detail-t",
		},
		{
			name:    "仅 xsecToken 空则只补 token",
			content: OpenedNoteContent{User: User{UserID: "detail-u"}},
			feed:    Feed{NoteCard: NoteCard{User: User{UserID: "search-u", XsecToken: "search-t"}}},
			wantUID: "detail-u",
			wantTok: "search-t",
		},
		{
			name:    "搜索结果字段为空则保持空",
			content: OpenedNoteContent{User: User{UserID: "detail-u"}},
			feed:    Feed{NoteCard: NoteCard{User: User{}}},
			wantUID: "detail-u",
			wantTok: "",
		},
		{
			name:    "搜索结果只提供 token 时 userId 保持空",
			feed:    Feed{NoteCard: NoteCard{User: User{XsecToken: "search-t"}}},
			wantUID: "",
			wantTok: "search-t",
		},
		{
			name:    "搜索结果无 token 时结果保持空而非笔记 token",
			feed:    Feed{XsecToken: "note-token", NoteCard: NoteCard{User: User{UserID: "search-u"}}},
			wantUID: "search-u",
			wantTok: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := tt.content
			mergeOpenedNoteUserFromSearchResult(&content, tt.feed)
			if content.User.UserID != tt.wantUID {
				t.Errorf("UserID = %q, want %q", content.User.UserID, tt.wantUID)
			}
			if content.User.XsecToken != tt.wantTok {
				t.Errorf("XsecToken = %q, want %q", content.User.XsecToken, tt.wantTok)
			}
		})
	}
}

func TestMergeOpenedNoteUserDoesNotUseNoteToken(t *testing.T) {
	content := OpenedNoteContent{User: User{}}
	feed := Feed{XsecToken: "note-token", NoteCard: NoteCard{User: User{UserID: "u", XsecToken: "author-token"}}}
	mergeOpenedNoteUserFromSearchResult(&content, feed)
	if content.User.XsecToken != "author-token" {
		t.Errorf("XsecToken = %q, want author token", content.User.XsecToken)
	}
	if content.User.XsecToken == "note-token" {
		t.Errorf("XsecToken 不得冒充笔记 token")
	}
}

func TestMergeOpenedNoteUserFromSearchResultNilContent(t *testing.T) {
	mergeOpenedNoteUserFromSearchResult(nil, Feed{NoteCard: NoteCard{User: User{UserID: "u", XsecToken: "t"}}})
}

func TestEvalTimeoutCounterConsecutiveTimeouts(t *testing.T) {
	counter := &evalTimeoutCounter{}
	timeoutErr := context.DeadlineExceeded
	probeCalls := 0
	probeTimeout := func() error {
		probeCalls++
		return context.DeadlineExceeded
	}
	if err := counter.add(context.Background(), timeoutErr, probeTimeout); IsFatalRendererError(err) {
		t.Fatal("首次 timeout 不应 fatal")
	}
	if err := counter.add(context.Background(), timeoutErr, probeTimeout); IsFatalRendererError(err) {
		t.Fatal("连续第二次 timeout 不应 fatal")
	}
	if err := counter.add(context.Background(), timeoutErr, probeTimeout); IsFatalRendererError(err) {
		t.Fatalf("probe timeout 但无确认失效证据不应 fatal: %v", err)
	}
	if probeCalls != 1 {
		t.Fatalf("第三次 timeout 应执行一次 probe，实际 %d", probeCalls)
	}
	if counter.timeouts != 0 {
		t.Fatalf("probe 无法确认失效后应清零计数: %d", counter.timeouts)
	}
	counter = &evalTimeoutCounter{}
	_ = counter.add(context.Background(), timeoutErr, probeTimeout)
	_ = counter.add(context.Background(), nil, probeTimeout)
	if err := counter.add(context.Background(), timeoutErr, probeTimeout); IsFatalRendererError(err) {
		t.Fatal("成功 Eval 后应清零连续 timeout")
	}
}

func TestEvalTimeoutCounterProbeSuccessResetsCounter(t *testing.T) {
	counter := &evalTimeoutCounter{}
	timeoutErr := context.DeadlineExceeded
	probeCalls := 0
	probeSuccess := func() error {
		probeCalls++
		return nil
	}
	_ = counter.add(context.Background(), timeoutErr, probeSuccess)
	_ = counter.add(context.Background(), timeoutErr, probeSuccess)
	if err := counter.add(context.Background(), timeoutErr, probeSuccess); IsFatalRendererError(err) {
		t.Fatalf("probe 成功不应 fatal: %v", err)
	}
	if probeCalls != 1 || counter.timeouts != 0 {
		t.Fatalf("probe 成功应执行一次并清零 counter: calls=%d timeouts=%d", probeCalls, counter.timeouts)
	}
	if err := counter.add(context.Background(), timeoutErr, probeSuccess); IsFatalRendererError(err) {
		t.Fatal("probe 成功清零后下一次 timeout 应重新计数")
	}
}

func TestEvalTimeoutCounterProbeFatalSentinelIsFatal(t *testing.T) {
	counter := &evalTimeoutCounter{}
	timeoutErr := context.DeadlineExceeded
	fatalErr := fmt.Errorf("%w: browser health: %v", ErrFatalRendererError, errors.New("cdp disconnected"))
	_ = counter.add(context.Background(), timeoutErr, func() error { return nil })
	_ = counter.add(context.Background(), timeoutErr, func() error { return nil })
	err := counter.add(context.Background(), timeoutErr, func() error { return fatalErr })
	if !IsFatalRendererError(err) {
		t.Fatalf("probe 返回 fatal 哨兵应 fatal: %v", err)
	}
	if !strings.Contains(err.Error(), "browser health") {
		t.Fatalf("fatal 错误应包含 probe 详情: %v", err)
	}
}

func TestEvalTimeoutCounterProbePlainErrorIsTolerated(t *testing.T) {
	counter := &evalTimeoutCounter{}
	timeoutErr := context.DeadlineExceeded
	probeErr := errors.New("renderer connection closed")
	_ = counter.add(context.Background(), timeoutErr, func() error { return nil })
	_ = counter.add(context.Background(), timeoutErr, func() error { return nil })
	err := counter.add(context.Background(), timeoutErr, func() error { return probeErr })
	if IsFatalRendererError(err) {
		t.Fatalf("无法确认失效的 probe 错误不应 fatal: %v", err)
	}
	if !errors.Is(err, timeoutErr) {
		t.Fatalf("应返回原业务 timeout: %v", err)
	}
	if counter.timeouts != 0 {
		t.Fatalf("probe 普通错误后应清零计数: %d", counter.timeouts)
	}
}

func TestEvalTimeoutCounterParentContextCancellationResetsCounter(t *testing.T) {
	counter := &evalTimeoutCounter{timeouts: 2}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	probeCalls := 0
	err := counter.add(ctx, context.DeadlineExceeded, func() error {
		probeCalls++
		return context.DeadlineExceeded
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("父 context 取消后应返回原错误: %v", err)
	}
	if counter.timeouts != 0 || probeCalls != 0 {
		t.Fatalf("父 context 取消后应清零且不 probe: timeouts=%d calls=%d", counter.timeouts, probeCalls)
	}
}

func TestIsConfirmedRendererDead(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "io.EOF", err: io.EOF, want: true},
		{name: "io.ErrUnexpectedEOF", err: io.ErrUnexpectedEOF, want: true},
		{name: "net.ErrClosed", err: net.ErrClosed, want: true},
		{name: "connection closed", err: errors.New("rpc: connection closed"), want: true},
		{name: "connection reset", err: errors.New("connection reset by peer"), want: true},
		{name: "target closed", err: errors.New("target closed"), want: true},
		{name: "target crashed", err: errors.New("target crashed"), want: true},
		{name: "session closed", err: errors.New("session closed"), want: true},
		{name: "browser closed", err: errors.New("browser has been closed"), want: true},
		{name: "websocket close", err: errors.New("websocket: close 1006"), want: true},
		{name: "broken pipe", err: errors.New("write: broken pipe"), want: true},
		{name: "cdp closed", err: errors.New("cdp: closed"), want: true},
		{name: "deadline", err: context.DeadlineExceeded, want: false},
		{name: "canceled", err: context.Canceled, want: false},
		{name: "普通 CDP 错误", err: errors.New("protocol error: some rpc failed"), want: false},
		{name: "上下文销毁", err: errors.New("Execution context was destroyed"), want: false},
		{name: "websocket 普通错误", err: errors.New("websocket bad handshake"), want: false},
	}
	for _, tc := range cases {
		if got := isConfirmedRendererDead(tc.err); got != tc.want {
			t.Errorf("%s: isConfirmedRendererDead(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

func TestClassifyProbeError(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		fatal bool
	}{
		{name: "nil", err: nil, fatal: false},
		{name: "io.EOF 直接断连", err: io.EOF, fatal: true},
		{name: "net.ErrClosed 直接断连", err: net.ErrClosed, fatal: true},
		{name: "wrapped EOF", err: fmt.Errorf("eval: %w", io.EOF), fatal: true},
		{name: "connection reset", err: errors.New("connection reset by peer"), fatal: true},
		{name: "普通 CDP 错误容忍", err: errors.New("protocol error: some rpc failed"), fatal: false},
		{name: "上下文销毁容忍", err: errors.New("Execution context was destroyed"), fatal: false},
		{name: "websocket handshake 容忍", err: errors.New("websocket bad handshake"), fatal: false},
	}
	for _, tc := range cases {
		err := classifyProbeError(tc.err)
		if got := IsFatalRendererError(err); got != tc.fatal {
			t.Errorf("%s: classifyProbeError(%v) fatal=%v, want %v (err=%v)", tc.name, tc.err, got, tc.fatal, err)
		}
	}
}

func TestBrowseSessionCloseReleasesActivePageOnce(t *testing.T) {
	manager := NewBrowseSessionManager(time.Minute)
	var releases atomic.Int32
	session := &BrowseSession{
		id:        "test-session",
		opToken:   make(chan struct{}, 1),
		closedCh:  make(chan struct{}),
		page:      &hrod.Page{},
		timeout:   time.Minute,
		expiresAt: time.Now().Add(time.Minute),
		onClose: func(*hrod.Page) {
			releases.Add(1)
		},
		onRemove: manager.remove,
	}
	session.opToken <- struct{}{}
	manager.mu.Lock()
	manager.sessions[session.id] = session
	manager.mu.Unlock()
	opCtx, err := session.beginLockedOperation(context.Background(), true)
	if err != nil {
		t.Fatalf("beginLockedOperation: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session.Close()
		}()
	}
	wg.Wait()
	if releases.Load() != 1 {
		t.Fatalf("Close 应立即释放一次，实际 %d", releases.Load())
	}
	session.finishOperation(opCtx.Err())
	session.Close()
	if releases.Load() != 1 {
		t.Fatalf("operation 收尾或重复 Close 不得二次释放，实际 %d", releases.Load())
	}
	if _, err := manager.Get(session.ID()); err == nil {
		t.Fatal("关闭后 session 应从 manager 移除")
	}
}

func TestBrowseSessionManagerCancelsAndJoinsFatalCleanupWorker(t *testing.T) {
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(func() {
		manager.StopCleanupWorkers()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = manager.CloseAllContext(ctx)
	})
	var attempts atomic.Int32
	started := make(chan struct{}, 1)
	session := &BrowseSession{id: newBrowseSessionID(), page: &hrod.Page{}, closedCh: make(chan struct{}), onRemove: manager.remove}
	session.onCloseContext = func(ctx context.Context, _ *hrod.Page, _, _ bool) error {
		if attempts.Add(1) == 1 {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	manager.mu.Lock()
	manager.sessions[session.id] = session
	manager.mu.Unlock()
	if !manager.CloseInvalidatedAsync(session.id) {
		t.Fatal("fatal cleanup 应登记 worker")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 未在 watchdog 内开始")
	}
	manager.mu.Lock()
	worker := manager.workers[session.id]
	manager.mu.Unlock()
	if worker == nil {
		t.Fatal("worker 完成前必须保留登记")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- manager.CloseAllContext(ctx) }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("CloseAllContext 应 join worker 并重试资源清理: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CloseAllContext 未在 watchdog 内完成")
	}
	select {
	case <-worker.done:
	case <-time.After(2 * time.Second):
		t.Fatal("CloseAllContext 返回后 worker done 尚未关闭")
	}
	if attempts.Load() != 2 || session.page != nil {
		t.Fatalf("应在停止 worker 后只由 CloseAll 重试一次: attempts=%d page=%v", attempts.Load(), session.page)
	}
	manager.mu.Lock()
	_, tracked := manager.workers[session.id]
	_, closing := manager.closing[session.id]
	manager.mu.Unlock()
	if tracked || closing {
		t.Fatalf("完成后不应保留 worker/closing: tracked=%t closing=%t", tracked, closing)
	}

	var nextAttempts atomic.Int32
	nextStarted := make(chan struct{}, 1)
	next := &BrowseSession{id: newBrowseSessionID(), page: &hrod.Page{}, closedCh: make(chan struct{}), onRemove: manager.remove}
	next.onCloseContext = func(ctx context.Context, _ *hrod.Page, _, _ bool) error {
		if nextAttempts.Add(1) == 1 {
			nextStarted <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	manager.mu.Lock()
	manager.sessions[next.id] = next
	manager.mu.Unlock()
	if !manager.CloseInvalidatedAsync(next.id) {
		t.Fatal("普通 CloseAll 后新 generation 应仍能登记 cleanup worker")
	}
	select {
	case <-nextStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("新 generation worker 未在 watchdog 内开始")
	}
	manager.mu.Lock()
	nextWorker := manager.workers[next.id]
	manager.mu.Unlock()
	if nextWorker == nil {
		t.Fatal("新 generation worker 应受 manager 跟踪")
	}
	manager.StopCleanupWorkers()
	var stoppedAttempts atomic.Int32
	stopped := &BrowseSession{id: newBrowseSessionID(), page: &hrod.Page{}, closedCh: make(chan struct{}), onRemove: manager.remove}
	stopped.onCloseContext = func(context.Context, *hrod.Page, bool, bool) error {
		stoppedAttempts.Add(1)
		return nil
	}
	manager.mu.Lock()
	manager.sessions[stopped.id] = stopped
	manager.mu.Unlock()
	if !manager.CloseInvalidatedAsync(stopped.id) {
		t.Fatal("停止 worker 后 fatal session 仍应转入 closing")
	}
	manager.mu.Lock()
	_, stoppedTracked := manager.workers[stopped.id]
	stoppedClosing := manager.closing[stopped.id] == stopped
	manager.mu.Unlock()
	if stoppedTracked || !stoppedClosing {
		t.Fatalf("停止后不得登记新 worker，但资源责任须保留: worker=%t closing=%t", stoppedTracked, stoppedClosing)
	}
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelStop()
	stopDone := make(chan error, 1)
	go func() { stopDone <- manager.CloseAllContext(stopCtx) }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("StopCleanupWorkers 后 CloseAll 清理失败: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StopCleanupWorkers 后 CloseAll 未在 watchdog 内返回")
	}
	select {
	case <-nextWorker.done:
	case <-time.After(2 * time.Second):
		t.Fatal("停止 worker 后 done 未关闭")
	}
	if nextAttempts.Load() != 2 || next.page != nil {
		t.Fatalf("停止 worker 后资源应由 CloseAll 重试完成: attempts=%d page=%v", nextAttempts.Load(), next.page)
	}
	if stoppedAttempts.Load() != 1 || stopped.page != nil {
		t.Fatalf("CloseAll 应接手无 worker 登记的 closing 资源: attempts=%d page=%v", stoppedAttempts.Load(), stopped.page)
	}
}

func TestBrowseSessionManagerBoundsWorkerJoinAndRetainsPending(t *testing.T) {
	manager := NewBrowseSessionManager(time.Minute)
	var attempts atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{}, 1)
	releaseWorker := func() {
		select {
		case release <- struct{}{}:
		default:
		}
	}
	t.Cleanup(func() {
		releaseWorker()
		manager.StopCleanupWorkers()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = manager.CloseAllContext(ctx)
	})
	session := &BrowseSession{id: newBrowseSessionID(), page: &hrod.Page{}, closedCh: make(chan struct{}), onRemove: manager.remove}
	session.onCloseContext = func(context.Context, *hrod.Page, bool, bool) error {
		if attempts.Add(1) == 1 {
			started <- struct{}{}
			<-release
			return errors.New("controlled cleanup failure")
		}
		return nil
	}
	manager.mu.Lock()
	manager.sessions[session.id] = session
	manager.mu.Unlock()
	if !manager.CloseInvalidatedAsync(session.id) {
		t.Fatal("fatal cleanup 应登记 worker")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 未在 watchdog 内开始")
	}
	manager.mu.Lock()
	worker := manager.workers[session.id]
	manager.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- manager.CloseAllContext(ctx) }()
	select {
	case err := <-closed:
		if !errors.Is(err, context.DeadlineExceeded) {
			releaseWorker()
			t.Fatalf("worker 未退出时 CloseAll 应返回 deadline: %v", err)
		}
	case <-time.After(2 * time.Second):
		releaseWorker()
		t.Fatal("CloseAll 未在独立 watchdog 内有界返回")
	}
	manager.mu.Lock()
	stillTracked := manager.workers[session.id] == worker
	stillClosing := manager.closing[session.id] == session
	manager.mu.Unlock()
	if !stillTracked || !stillClosing {
		releaseWorker()
		t.Fatalf("worker join 超时后必须保留责任: worker=%t closing=%t", stillTracked, stillClosing)
	}
	releaseWorker()
	select {
	case <-worker.done:
	case <-time.After(2 * time.Second):
		t.Fatal("释放受控回调后 worker 未退出")
	}
	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelRetry()
	if err := manager.CloseAllContext(retryCtx); err != nil {
		t.Fatalf("worker 退出后重试 CloseAll 失败: %v", err)
	}
	if attempts.Load() != 2 || session.page != nil {
		t.Fatalf("pending session 应经后续入口完成清理: attempts=%d page=%v", attempts.Load(), session.page)
	}
}

func TestBrowseSessionManagerCloseJoinsWorkerAfterClosingEntryRemoved(t *testing.T) {
	manager := NewBrowseSessionManager(time.Minute)
	releaseWorker := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWorker) }) }
	removed := make(chan struct{})
	var removeCalls atomic.Int32
	session := &BrowseSession{id: newBrowseSessionID(), page: &hrod.Page{}, closedCh: make(chan struct{})}
	session.onCloseContext = func(context.Context, *hrod.Page, bool, bool) error { return nil }
	session.onRemove = func(session *BrowseSession) {
		manager.remove(session)
		if removeCalls.Add(1) == 3 {
			close(removed)
			<-releaseWorker
		}
	}
	manager.mu.Lock()
	manager.sessions[session.id] = session
	manager.mu.Unlock()
	t.Cleanup(func() {
		release()
		manager.StopCleanupWorkers()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = manager.CloseAllContext(ctx)
	})
	if !manager.CloseInvalidatedAsync(session.id) {
		t.Fatal("fatal cleanup worker 未登记")
	}
	select {
	case <-removed:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 未进入 closing entry 移除后的等待窗口")
	}
	manager.mu.Lock()
	worker := manager.workers[session.id]
	_, closing := manager.closing[session.id]
	manager.mu.Unlock()
	if worker == nil || closing {
		t.Fatalf("测试窗口应只保留 worker 登记: worker=%t closing=%t", worker != nil, closing)
	}
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err := manager.CloseContext(shortCtx, session.id)
	cancelShort()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CloseContext 应有界等待被取消 worker: %v", err)
	}
	manager.mu.Lock()
	tracked := manager.workers[session.id] == worker
	closingSession := manager.closing[session.id]
	manager.mu.Unlock()
	if !tracked || closingSession != session {
		t.Fatalf("join 超时后须保留 worker 与资源责任: worker=%t closing=%t", tracked, closingSession == session)
	}
	select {
	case <-worker.done:
		t.Fatal("worker 未退出时 done 不得提前关闭")
	default:
	}
	release()
	select {
	case <-worker.done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 在放行后未退出")
	}
	retryCtx, cancelRetry := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelRetry()
	if err := manager.CloseContext(retryCtx, session.id); err == nil || !strings.Contains(err.Error(), "browse session 不存在") {
		t.Fatalf("worker 退出且资源已清理后 session 应完全退休: %v", err)
	}
	manager.mu.Lock()
	_, tracked = manager.workers[session.id]
	_, closing = manager.closing[session.id]
	manager.mu.Unlock()
	if tracked || closing || session.page != nil {
		t.Fatalf("显式重试完成后不应残留资源或 worker: worker=%t closing=%t page=%v", tracked, closing, session.page)
	}
}

func TestBrowseSessionMarkClosedCancelsActiveBeforeSessionLock(t *testing.T) {
	opCtx, cancelOp := context.WithCancel(context.Background())
	defer cancelOp()
	session := &BrowseSession{closedCh: make(chan struct{}), opCtx: opCtx, activeOp: cancelOp, activeCancel: cancelOp}
	session.mu.Lock()
	closed := make(chan struct{})
	go func() {
		session.markClosed(true)
		close(closed)
	}()
	select {
	case <-opCtx.Done():
	case <-time.After(2 * time.Second):
		session.mu.Unlock()
		t.Fatal("关闭必须先取消 active operation，再等待 session mutex")
	}
	select {
	case <-closed:
		session.mu.Unlock()
		t.Fatal("markClosed 不得绕过 session mutex")
	default:
	}
	session.mu.Unlock()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("释放 session mutex 后 markClosed 未完成")
	}
}

func TestBrowseSessionCloseRetryDoesNotReleaseLeaseTwice(t *testing.T) {
	var releases, cleanupRetries atomic.Int32
	var retrySawReleasedLease atomic.Bool
	session := &BrowseSession{
		id:       "lease-retry-session",
		page:     &hrod.Page{},
		closedCh: make(chan struct{}),
		onCloseContext: func(_ context.Context, _ *hrod.Page, _ bool, leaseReleased bool) error {
			if !leaseReleased {
				releases.Add(1)
				return errors.New("first resource cleanup failed")
			}
			cleanupRetries.Add(1)
			retrySawReleasedLease.Store(true)
			return nil
		},
	}
	if err := session.CloseContext(context.Background()); err == nil {
		t.Fatal("first cleanup attempt should report its failure")
	}
	if err := session.CloseContext(context.Background()); err != nil {
		t.Fatalf("resource-only cleanup retry failed: %v", err)
	}
	if releases.Load() != 1 || cleanupRetries.Load() != 1 || !retrySawReleasedLease.Load() || session.page != nil {
		t.Fatalf("retry must clean the retained page without releasing a new lease: releases=%d retries=%d released=%t page=%v", releases.Load(), cleanupRetries.Load(), retrySawReleasedLease.Load(), session.page)
	}
}

func TestFinishOperationSkipsRefreshAndTTLOnFatal(t *testing.T) {
	page := &hrod.Page{}
	opCtx, cancel := context.WithCancel(context.Background())
	expiresAt := time.Now().Add(time.Minute)
	var evals atomic.Int32
	session := &BrowseSession{
		opToken:       make(chan struct{}, 1),
		closedCh:      make(chan struct{}),
		opCtx:         opCtx,
		activeOp:      cancel,
		page:          page,
		touchOnFinish: true,
		expiresAt:     expiresAt,
		timeout:       time.Minute,
		evalJS: func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
			evals.Add(1)
			return nil, nil
		},
	}
	session.finishOperation(fmt.Errorf("wrapped: %w", ErrFatalRendererError))
	if evals.Load() != 0 {
		t.Fatalf("fatal 收尾不得刷新页面，实际 Eval %d", evals.Load())
	}
	if !session.expiresAt.Equal(expiresAt) {
		t.Fatal("fatal 收尾不得刷新 TTL")
	}
}

func TestFinishOperationKeepsDeadlineNonFatal(t *testing.T) {
	page := &hrod.Page{}
	expiresAt := time.Now().Add(time.Minute)
	var evals atomic.Int32
	session := &BrowseSession{
		opToken:       make(chan struct{}, 1),
		closedCh:      make(chan struct{}),
		opCtx:         context.Background(),
		activeOp:      func() {},
		page:          page,
		touchOnFinish: true,
		expiresAt:     expiresAt,
		timeout:       time.Minute,
		evalJS: func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
			evals.Add(1)
			return nil, context.DeadlineExceeded
		},
	}
	session.finishOperation(fmt.Errorf("wrapped: %w", context.DeadlineExceeded))
	if evals.Load() != 1 {
		t.Fatalf("普通 deadline 收尾应尝试刷新页面状态，实际 Eval %d", evals.Load())
	}
	if !session.expiresAt.After(expiresAt) {
		t.Fatal("普通 deadline 收尾应保留 session 并刷新 TTL")
	}
}

func TestDetailBatchResponseKeepsNote(t *testing.T) {
	note := FeedDetail{NoteID: "feed-1", Title: "title", ImageList: []DetailImageInfo{{URLDefault: "default"}}}
	resp := detailBatchResponse(note, []Comment{{ID: "comment-1"}}, true)
	if resp.Note.NoteID != "feed-1" || resp.Note.Title != "title" || len(resp.Note.ImageList) != 1 {
		t.Fatalf("详情响应丢失 note: %+v", resp.Note)
	}
	if len(resp.Comments.List) != 1 || resp.Comments.List[0].ID != "comment-1" || !resp.Comments.HasMore {
		t.Fatalf("详情响应评论字段错误: %+v", resp.Comments)
	}
}

func TestOpenedNoteFeedDetailCopiesContent(t *testing.T) {
	session := &BrowseSession{seenNotes: map[string]bool{}}
	content := OpenedNoteContent{
		NoteID:       "feed-1",
		Title:        "title",
		Desc:         "desc",
		Type:         "normal",
		User:         User{UserID: "user-1", XsecToken: "author-token"},
		InteractInfo: InteractInfo{Liked: true, Collected: true, CommentCount: "3"},
		ImageList:    []DetailImageInfo{{URLDefault: "default", URLPre: "pre"}},
	}
	session.commitOpenedNote(Feed{ID: "feed-1", XsecToken: "note-token"}, "", "", nil, content)
	content.ImageList[0].URLDefault = "mutated-input"

	got := session.openedNoteFeedDetail("feed-1")
	if got.NoteID != "feed-1" || got.Title != "title" || got.Desc != "desc" || got.Type != "normal" {
		t.Fatalf("正文映射错误: %+v", got)
	}
	if got.XsecToken != "note-token" || got.User.XsecToken != "author-token" || got.User.UserID != "user-1" {
		t.Fatalf("token或作者映射错误: %+v", got)
	}
	if !got.InteractInfo.Liked || !got.InteractInfo.Collected || got.InteractInfo.CommentCount != "3" {
		t.Fatalf("互动信息映射错误: %+v", got.InteractInfo)
	}
	if len(got.ImageList) != 1 || got.ImageList[0].URLDefault != "default" {
		t.Fatalf("写入时未隔离 ImageList: %+v", got.ImageList)
	}
	got.ImageList[0].URLDefault = "mutated-output"
	again := session.openedNoteFeedDetail("feed-1")
	if again.ImageList[0].URLDefault != "default" {
		t.Fatalf("读取时未隔离 ImageList: %+v", again.ImageList)
	}
	if got := session.openedNoteFeedDetail("other-feed"); got.NoteID != "" || got.Title != "" || got.Desc != "" || len(got.ImageList) != 0 || got.XsecToken != "" {
		t.Fatalf("feed 不匹配时应返回零值: %+v", got)
	}
}

func TestBrowseSessionOpenNoteProductionCommitPath(t *testing.T) {
	tests := []struct {
		name       string
		failRecord bool
	}{
		{name: "commits snapshot after image and identity checks"},
		{name: "state recording failure does not commit opened note", failRecord: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page := newOfficialURLCommentPagingPage(t, "feed-1")
			state, err := NewActionStateStore(t.TempDir(), "open-note-production-path")
			if err != nil {
				t.Fatalf("创建状态存储: %v", err)
			}
			if tt.failRecord {
				if err := state.Save(ActionState{LastOpenedFeedID: "previous-feed", LastOpenSource: OpenSourceHome, SessionActions: 3}); err != nil {
					t.Fatalf("初始化已有状态: %v", err)
				}
				if err := os.Mkdir(state.path+".tmp", 0700); err != nil {
					t.Fatalf("构造状态落盘失败: %v", err)
				}
			}
			manager := NewBrowseSessionManager(time.Minute)
			t.Cleanup(manager.CloseAll)
			session := manager.Create(page, state, nil)
			session.mu.Lock()
			session.results["result-1"] = Feed{ID: "feed-1", XsecToken: "token"}
			session.mu.Unlock()

			response, openErr := session.OpenNote(context.Background(), "result-1", "", "")
			if tt.failRecord {
				if openErr == nil || !strings.Contains(openErr.Error(), "记录打开笔记状态失败") {
					t.Fatalf("状态记录失败应返回错误，got response=%+v err=%v", response, openErr)
				}
				info := session.Info()
				if info.Opened || info.Read || info.CurrentFeedID != "" || response != nil {
					t.Fatalf("状态记录失败后不应提交成功 session 状态: info=%+v response=%+v", info, response)
				}
				stored, err := state.Load()
				if err != nil || stored.LastOpenedFeedID != "previous-feed" || stored.LastOpenSource != OpenSourceHome || stored.SessionActions != 3 {
					t.Fatalf("状态落盘失败后不得部分更新 ActionState: state=%+v err=%v", stored, err)
				}
				return
			}
			if openErr != nil {
				t.Fatalf("OpenNote 生产调用链失败: %v", openErr)
			}
			if response == nil || !response.Opened || !response.Read || response.CurrentFeedID != "feed-1" {
				t.Fatalf("成功 OpenNote 未提交 session 状态: %+v", response)
			}
			if response.Note.NoteID != "feed-1" || response.Note.Title != "Test Note Title" || response.Note.Desc != "state description text with more DOM content" || len(response.Note.ImageList) != 1 || response.Note.ImageList[0].URLDefault != "https://example.com/img1.jpg" {
				t.Fatalf("OpenNote snapshot/image read 结果不完整: %+v", response.Note)
			}
			stored, err := state.Load()
			if err != nil || stored.LastOpenedFeedID != "feed-1" || stored.LastOpenSource != OpenSourceSearch || stored.SessionActions != 1 || stored.LastReadAt.IsZero() {
				t.Fatalf("状态记录未成功完成: state=%+v err=%v", stored, err)
			}
			if len(response.Comments) != 1 || response.Comments[0].ID != "parent-1" {
				t.Fatalf("OpenNote 未保留首屏评论快照: %+v", response.Comments)
			}
			if got := session.openedNoteFeedDetail("feed-1"); got.NoteID != "feed-1" || len(got.ImageList) != 1 {
				t.Fatalf("commitOpenedNote 未保存已验证详情: %+v", got)
			}
		})
	}
}

func TestBrowseSessionOpenNoteSnapshotReadFailuresDoNotCommit(t *testing.T) {
	tests := []struct {
		name     string
		injectJS string
	}{
		{
			name: "正文快照读取失败",
			injectJS: `() => {
				const root = Array.from(document.querySelectorAll(".note-detail-mask")).find((el) => {
					const rect = el.getBoundingClientRect();
					return rect.width > 0 && rect.height > 0;
				});
				const original = root.querySelector.bind(root);
				root.querySelector = (selector) => {
					if (selector === ".author img") throw new Error("injected body snapshot failure");
					return original(selector);
				};
			}`,
		},
		{
			name: "评论读取失败",
			injectJS: `() => {
				const root = Array.from(document.querySelectorAll(".note-detail-mask")).find((el) => {
					const rect = el.getBoundingClientRect();
					return rect.width > 0 && rect.height > 0;
				});
				const original = root.querySelectorAll.bind(root);
				root.querySelectorAll = (selector) => {
					if (selector === ".parent-comment") throw new Error("injected comment snapshot failure");
					return original(selector);
				};
			}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page := newOfficialURLCommentPagingPage(t, "feed-1")
			state, err := NewActionStateStore(t.TempDir(), "open-note-read-failure")
			if err != nil {
				t.Fatalf("创建状态存储: %v", err)
			}
			manager := NewBrowseSessionManager(time.Minute)
			t.Cleanup(manager.CloseAll)
			session := manager.Create(page, state, nil)
			session.mu.Lock()
			session.results["result-1"] = Feed{ID: "feed-1", XsecToken: "token"}
			session.mu.Unlock()
			if _, err := page.Rod.Eval(tt.injectJS); err != nil {
				t.Fatalf("安装读取失败注入: %v", err)
			}
			response, openErr := session.OpenNote(context.Background(), "result-1", "", "")
			if openErr == nil || response != nil || !strings.Contains(openErr.Error(), "首屏内容读取阶段") {
				t.Fatalf("首屏读取失败必须阻止 OpenNote 提交: response=%+v err=%v", response, openErr)
			}
			info := session.Info()
			if info.Opened || info.Read || info.CurrentFeedID != "" {
				t.Fatalf("首屏读取失败后不应提交 session 状态: %+v", info)
			}
			if got := session.openedNoteFeedDetail("feed-1"); got.NoteID != "" {
				t.Fatalf("首屏读取失败后不应提交已打开详情: %+v", got)
			}
			stored, err := state.Load()
			if err != nil || stored != (ActionState{}) {
				t.Fatalf("首屏读取失败后不应记录 ActionState: state=%+v err=%v", stored, err)
			}
		})
	}
}

func TestBrowseSessionOpenNoteRejectsFinalIdentityMismatch(t *testing.T) {
	page := newOfficialURLCommentPagingPage(t, "feed-1")
	state, err := NewActionStateStore(t.TempDir(), "open-note-final-identity")
	if err != nil {
		t.Fatalf("创建状态存储: %v", err)
	}
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	session := manager.Create(page, state, nil)
	session.mu.Lock()
	session.results["result-1"] = Feed{ID: "feed-1", XsecToken: "token"}
	session.mu.Unlock()
	if _, err := page.Rod.Eval(`() => {
		const note = window.__INITIAL_STATE__.note;
		const image = note.noteDetailMap["feed-1"].note.imageList[0];
		Object.defineProperty(image, "snapshotMarker", {
			enumerable: true,
			get() {
				note.currentNoteId = "other-feed";
				return true;
			}
		});
	}`); err != nil {
		t.Fatalf("安装最终身份变化探针: %v", err)
	}
	response, openErr := session.OpenNote(context.Background(), "result-1", "", "")
	if !errors.Is(openErr, ErrDetailIdentityConflict) || !strings.Contains(openErr.Error(), "状态提交前目标详情复核失败") || response != nil {
		t.Fatalf("最终身份不匹配必须阻止 OpenNote 提交: response=%+v err=%v", response, openErr)
	}
	info := session.Info()
	if info.Opened || info.Read || info.CurrentFeedID != "" {
		t.Fatalf("最终身份不匹配后不应提交 session 状态: %+v", info)
	}
	stored, err := state.Load()
	if err != nil || stored.LastOpenedFeedID != "" {
		t.Fatalf("最终身份不匹配后不应记录打开状态: state=%+v err=%v", stored, err)
	}
}

func TestOpenNoteAtomicCommit(t *testing.T) {
	session := &BrowseSession{
		seenNotes:         map[string]bool{"old": true},
		initialCommentIDs: []string{"old-comment"},
		notification:      browseNotificationState{active: true},
	}
	feed := Feed{ID: "5f4d8e7b00000000010001a2", XsecToken: "token-1"}
	content := OpenedNoteContent{NoteID: "5f4d8e7b00000000010001a2", Title: "t", Desc: "d", Type: "normal"}
	info := session.commitOpenedNote(feed, "https://example.test/search", "ref-1", []string{"c1", "c2"}, content)
	if !info.Opened || !info.Read || !info.SeenNotes[feed.ID] {
		t.Fatalf("原子提交状态错误: %+v", info)
	}
	if got := session.GetInitialCommentIDs(); len(got) != 2 || got[0] != "c1" {
		t.Fatalf("原子提交评论 cursor 错误: %v", got)
	}
	if session.notification.active {
		t.Fatal("原子提交应重置通知 surface")
	}
	if len(session.timeline) != 2 || session.timeline[0].Action != "open_note" || session.timeline[1].Action != "read_note" {
		t.Fatalf("原子提交 timeline 错误: %+v", session.timeline)
	}
	if !strings.Contains(session.timeline[0].Note, "ref-1") {
		t.Fatalf("result_ref timeline detail 应包含 ref-1: %s", session.timeline[0].Note)
	}
	stageTools := strings.Join(session.Guidance("", nil).AvailableTools, ",")
	for _, tool := range []string{"get_note_detail", "like_feed", "favorite_feed", "comment_feed", "reply_comment_in_feed"} {
		if !strings.Contains(stageTools, tool) {
			t.Fatalf("原子提交应暴露工具 %s: %s", tool, stageTools)
		}
	}

	session2 := &BrowseSession{
		seenNotes:         map[string]bool{},
		initialCommentIDs: []string{},
		notification:      browseNotificationState{active: false},
	}
	feed2 := Feed{ID: "6a5e9f8c10000000020002b3", XsecToken: "token-share"}
	content2 := OpenedNoteContent{NoteID: "6a5e9f8c10000000020002b3", Title: "shared", Desc: "desc", Type: "normal"}
	info2 := session2.commitOpenedNote(feed2, "https://example.test/redacted?xsec_token=***", "share_url", []string{"sc1"}, content2)
	if !info2.Opened || !info2.Read || !info2.SeenNotes[feed2.ID] {
		t.Fatalf("share原子提交状态错误: %+v", info2)
	}
	if got := session2.GetInitialCommentIDs(); len(got) != 1 || got[0] != "sc1" {
		t.Fatalf("share原子提交评论 cursor 错误: %v", got)
	}
	if len(session2.timeline) != 2 {
		t.Fatalf("share原子提交 timeline 数量错误: %+v", session2.timeline)
	}
	if session2.timeline[0].Action != "open_note" || session2.timeline[1].Action != "read_note" {
		t.Fatalf("share原子提交 timeline action 错误: %+v", session2.timeline)
	}
	if !strings.Contains(session2.timeline[0].Note, "share_url") {
		t.Fatalf("share timeline detail 应包含 share_url: %s", session2.timeline[0].Note)
	}
	if strings.Contains(info2.SourceURL, "token-share") || !strings.Contains(info2.SourceURL, "xsec_token") {
		t.Fatalf("sourceURL 应仅保留脱敏参数名和值: %s", info2.SourceURL)
	}
	rawURL := "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2?xsec_token=secret-value"
	redactedURL := redactSensitiveURL(rawURL)
	if strings.Contains(redactedURL, "secret-value") || !strings.Contains(redactedURL, "xsec_token") {
		t.Fatalf("URL脱敏错误: %s", redactedURL)
	}
	session2.currentURL = rawURL
	session2.sourceURL = rawURL
	session2.mu.Lock()
	redactedInfo := session2.infoLocked()
	session2.mu.Unlock()
	if strings.Contains(redactedInfo.CurrentURL, "secret-value") || strings.Contains(redactedInfo.SourceURL, "secret-value") {
		t.Fatalf("状态URL脱敏错误: %+v", redactedInfo)
	}
}

func TestLivePageKindPrefersVisibleDetail(t *testing.T) {
	probe := xhsReadyProbe{
		URL:                "https://www.xiaohongshu.com/search_result?keyword=%E4%B8%89%E4%BA%9A",
		VisibleDetailCount: 1,
	}
	if kind := inferLivePageKind(probe, true); kind != XHSReadyDetail {
		t.Fatalf("搜索 URL + 详情弹层可见时应判 detail: %s", kind)
	}
	probe.VisibleDetailCount = 0
	if kind := inferLivePageKind(probe, false); kind != XHSReadySearch {
		t.Fatalf("详情弹层消失后应判 search: %s", kind)
	}
}

func TestSessionResultsCapacityAndBounds(t *testing.T) {
	feeds := make([]Feed, maxBrowseSessionResults+25)
	for i := range feeds {
		feeds[i].ID = fmt.Sprintf("feed-%d", i)
	}
	results, next := replaceSessionResults(feeds)
	if next != maxBrowseSessionResults {
		t.Fatalf("nextResultIndex=%d, want %d", next, maxBrowseSessionResults)
	}
	session := &BrowseSession{results: results, nextResultIndex: next}
	if _, err := session.resolveResult(strconv.Itoa(maxBrowseSessionResults)); err == nil || !strings.Contains(err.Error(), "索引越界") {
		t.Fatalf("越界 result_ref 应返回明确错误: %v", err)
	}
	more := []Feed{{ID: "overflow"}}
	results, next, registered := appendSessionResults(results, next, more)
	if next != maxBrowseSessionResults {
		t.Fatalf("容量满后 nextResultIndex 不应增长: %d", next)
	}
	if len(registered) != 0 {
		t.Fatalf("容量满后不得返回未登记 feed: %+v", registered)
	}
	if _, ok := results["overflow"]; ok {
		t.Fatal("容量满后不得继续缓存 feed ID")
	}
}

func TestAppendSessionResultsReturnsOnlyResolvableFeedsNearCapacity(t *testing.T) {
	initial := make([]Feed, maxBrowseSessionResults-2)
	for i := range initial {
		initial[i].ID = fmt.Sprintf("feed-%d", i)
	}
	results, next := replaceSessionResults(initial)
	more := []Feed{{ID: "feed-498"}, {ID: "feed-499"}, {ID: "feed-500"}}
	results, next, registered := appendSessionResults(results, next, more)
	if len(registered) != 2 || next != maxBrowseSessionResults {
		t.Fatalf("登记结果不符合容量上限: registered=%d next=%d", len(registered), next)
	}
	session := &BrowseSession{results: results, nextResultIndex: next}
	for _, feed := range registered {
		resolved, err := session.resolveResult(strconv.Itoa(feed.Index))
		if err != nil {
			t.Fatalf("响应 index=%d 无法 resolveResult: %v", feed.Index, err)
		}
		if resolved.ID != feed.ID {
			t.Fatalf("响应 index=%d 打开目标错误: got=%s want=%s", feed.Index, resolved.ID, feed.ID)
		}
	}
	if _, ok := results["feed-500"]; ok {
		t.Fatal("未返回 feed 不得登记到 result_ref")
	}
}

func TestPollOpenedNoteSnapshotDoesNotSwallowFatal(t *testing.T) {
	calls := 0
	_, err := pollOpenedNoteSnapshot(context.Background(), time.Second, time.Millisecond, func(_ context.Context) (*OpenedNoteSnapshot, error) {
		calls++
		return nil, fmt.Errorf("probe: %w", ErrFatalRendererError)
	})
	if !IsFatalRendererError(err) || calls != 1 {
		t.Fatalf("fatal 应立即返回: calls=%d err=%v", calls, err)
	}
}

func TestPollOpenedNoteSnapshotRetriesNoDetail(t *testing.T) {
	calls := 0
	want := &OpenedNoteSnapshot{}
	got, err := pollOpenedNoteSnapshot(context.Background(), time.Second, time.Millisecond, func(_ context.Context) (*OpenedNoteSnapshot, error) {
		calls++
		if calls == 1 {
			return nil, xerrors.ErrNoFeedDetail
		}
		return want, nil
	})
	if err != nil || got != want || calls != 2 {
		t.Fatalf("ErrNoFeedDetail 后应重试成功: calls=%d err=%v", calls, err)
	}
	_, err = pollOpenedNoteSnapshot(context.Background(), 0, time.Millisecond, func(_ context.Context) (*OpenedNoteSnapshot, error) {
		return nil, xerrors.ErrNoFeedDetail
	})
	if !errors.Is(err, xerrors.ErrNoFeedDetail) {
		t.Fatalf("轮询耗尽应保留 ErrNoFeedDetail: %v", err)
	}
}

func TestPollOpenedNoteSnapshotStopsOnEvalTimeout(t *testing.T) {
	calls := 0
	_, err := pollOpenedNoteSnapshot(context.Background(), time.Second, time.Millisecond, func(_ context.Context) (*OpenedNoteSnapshot, error) {
		calls++
		return nil, fmt.Errorf("snapshot: %w", context.DeadlineExceeded)
	})
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("Eval timeout 后应立即返回: calls=%d err=%v", calls, err)
	}
}

func TestPollOpenedNoteSnapshotAttemptReceivesBudget(t *testing.T) {
	calls := 0
	var firstRemaining, secondRemaining time.Duration
	_, err := pollOpenedNoteSnapshot(context.Background(), 200*time.Millisecond, 10*time.Millisecond, func(attemptCtx context.Context) (*OpenedNoteSnapshot, error) {
		calls++
		deadline, ok := attemptCtx.Deadline()
		if !ok {
			t.Fatalf("attempt %d ctx 应带 deadline", calls)
		}
		remaining := time.Until(deadline)
		if calls == 1 {
			firstRemaining = remaining
			return nil, xerrors.ErrNoFeedDetail
		}
		secondRemaining = remaining
		return &OpenedNoteSnapshot{}, nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("ErrNoFeedDetail 后应重试成功: calls=%d err=%v", calls, err)
	}
	if firstRemaining <= 0 || firstRemaining > 250*time.Millisecond {
		t.Fatalf("首个 attempt 预算应接近 timeout: %v", firstRemaining)
	}
	if secondRemaining > firstRemaining {
		t.Fatalf("attempt 预算应随轮询递减: first=%v second=%v", firstRemaining, secondRemaining)
	}
}

func TestBackSnapshot(t *testing.T) {
	const search = "https://www.xiaohongshu.com/search_result?keyword=a"
	const home = "https://www.xiaohongshu.com/explore"
	for _, tc := range []struct {
		name, url, wantErr string
		evals, refreshes   int
	}{
		{"detail", search, "", 3, 0},
		{"non-detail", home, "", 3, 0},
		{"empty", "", "", 3, 1},
		{"truncated", search + strings.Repeat("a", 300-len(search)), "", 3, 1},
		{"missing", search, "页面状态不一致", 1, 1},
		{"action", search, "history.back 失败", 2, 1},
		{"risk", search, "返回页出现风险信号: risk", 3, 1},
		{"cancel", search, "context canceled", 2, 0},
		{"fatal", search, "读取后退前 URL", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visible, risk := 1, ""
			if tc.name == "missing" || tc.name == "non-detail" {
				visible = 0
			}
			if tc.name == "risk" {
				risk = "risk"
			}
			client := &currentPageURLCDPClient{
				response: []byte(`{"targetInfo":{"url":"` + search + `"}}`),
				runtimeResponses: [][]byte{
					runtimeEvaluateStringResponse(t, fmt.Sprintf(`{"visible_detail_count":%d}`, visible)),
					[]byte(`{"result":{"type":"undefined"}}`),
					runtimeEvaluateStringResponse(t, fmt.Sprintf(`{"url":%q,"scroll_y":42,"search_feed_count":1,"home_feed_count":1,"risk_text":%q}`, tc.url, risk)),
				},
			}
			page := newCurrentPageURLSession(t, client).page
			manager := NewBrowseSessionManager(time.Minute)
			t.Cleanup(manager.CloseAll)
			closes, refreshes := 0, 0
			s := manager.Create(nil, nil, func(*hrod.Page) { closes++ })
			s.page = page
			if tc.name != "non-detail" {
				s.opened, s.read, s.commentsComplete = true, true, true
				s.currentFeedID, s.currentXsecToken, s.sourceURL = "note", "token", search
			}
			s.evalJS = func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
				refreshes++
				return &proto.RuntimeRemoteObject{Value: gson.New(`{"url":"` + search + `full","scroll_y":99}`)}, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch tc.name {
			case "action":
				client.runtimeResponses[1] = []byte(`{`)
			case "fatal":
				client.err = ErrFatalRendererError
			case "cancel":
				client.runtimeBlockUntilDone = []bool{false, true}
				client.runtimeStarted = make(chan struct{}, 1)
				go func() {
					select {
					case <-client.runtimeStarted:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			expires, generation := s.expiresAt, s.feedGeneration
			err := s.Back(ctx)
			if len(s.opToken) != 1 || s.activeOp != nil || s.activeCancel != nil || s.opCtx != nil || closes != 0 || s.closed {
				t.Fatal("unexpected operation or close state")
			}
			if len(client.methodHistory) != 1+tc.evals || client.methodHistory[0] != "Target.getTargetInfo" || client.runtimeCall != tc.evals || refreshes != tc.refreshes {
				t.Fatalf("methods=%v refreshes=%d err=%v", client.methodHistory, refreshes, err)
			}
			for i, expr := range client.runtimeExpressions {
				if strings.Contains(expr, "window.history.back()") != (i == 1) {
					t.Fatalf("unexpected action at eval %d", i)
				}
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !s.opened || s.currentFeedID != "note" || len(s.timeline) != 0 {
					t.Fatalf("unexpected failure state: %v", err)
				}
				if tc.evals < 2 && s.feedGeneration != generation ||
					tc.name == "cancel" && !errors.Is(err, context.Canceled) ||
					tc.name == "fatal" && !IsFatalRendererError(err) ||
					tc.name == "action" && errors.Unwrap(err) == nil {
					t.Fatalf("cursor or error chain changed: %v", err)
				}
				return
			}
			url, y := tc.url, 42
			if tc.refreshes != 0 {
				url, y = search+"full", 99
			}
			if err != nil || s.currentURL != url || s.scrollY != y || !s.expiresAt.After(expires) || len(s.timeline) != 1 || s.timeline[0].Action != "back" {
				t.Fatalf("url=%q scroll=%d timeline=%v err=%v", s.currentURL, s.scrollY, s.timeline, err)
			}
			if s.opened || s.read || s.commentsComplete || s.currentFeedID != "" || s.currentXsecToken != "" || s.sourceURL != "" {
				t.Fatal("detail state not cleared")
			}
		})
	}
}

func TestHistoryTargetReadyDetailOverlay(t *testing.T) {
	fromProbe := xhsReadyProbe{
		URL:                "https://www.xiaohongshu.com/search_result?keyword=%E4%B8%89%E4%BA%9A",
		VisibleDetailCount: 1,
	}
	fromURL := "https://www.xiaohongshu.com/search_result?keyword=%E4%B8%89%E4%BA%9A"
	targetProbe := xhsReadyProbe{
		URL:                fromURL,
		VisibleDetailCount: 0,
		SearchResultCount:  12,
		SearchFeedCount:    12,
	}
	if !historyTargetReady(targetProbe, fromURL, XHSReadySearch, true) {
		t.Fatalf("详情弹层返回：URL 不变且 VisibleDetailCount=0 时应成功")
	}
	if historyTargetReady(fromProbe, fromURL, XHSReadySearch, true) {
		t.Fatalf("详情弹层返回：VisibleDetailCount 仍为正数时不得判定成功")
	}
}

func TestHistoryTargetReadyNonDetailRequiresURLChange(t *testing.T) {
	fromURL := "https://www.xiaohongshu.com/search_result?keyword=%E4%B8%89%E4%BA%9A"
	probe := xhsReadyProbe{
		URL:           fromURL,
		HomeFeedCount: 10,
	}
	if historyTargetReady(probe, fromURL, XHSReadyHome, false) {
		t.Fatalf("非详情后退：URL 未改变时不得判定成功")
	}
	probe.URL = "https://www.xiaohongshu.com/explore"
	if !historyTargetReady(probe, fromURL, XHSReadyHome, false) {
		t.Fatalf("非详情后退：URL 改变且目标页 ready 时应成功")
	}
}

func TestMismatchActionsExcludeDetailTools(t *testing.T) {
	session := &BrowseSession{
		results: map[string]Feed{
			"0": {ID: "feed-0"},
			"1": {ID: "feed-1"},
		},
		nextResultIndex: 2,
	}
	results := session.semanticResultsLocked()
	guidance := session.Guidance("", nil)
	mismatch := session.guidanceLocked(guidanceQuery{Ready: true, Mismatch: true}, results)
	if guidance.NextStep == nil || mismatch.NextStep == nil {
		t.Fatal("指引必须给出 next_step")
	}
	available, actions := mismatch.AvailableTools, mismatch.Actions
	for _, tool := range []string{"get_note_detail", "like_feed", "favorite_feed", "comment_feed", "reply_comment_in_feed", "go_back"} {
		for _, a := range available {
			if a == tool {
				t.Fatalf("mismatch available actions 不得暴露详情/后退工具: %s", tool)
			}
		}
	}
	for _, tool := range []string{"open_note", "search_feeds", "get_page_state", "close_page"} {
		found := false
		for _, a := range available {
			if a == tool {
				found = true
			}
		}
		if !found {
			t.Fatalf("mismatch available actions 应包含 %s: %v", tool, available)
		}
	}
	if len(actions) != 5 {
		t.Fatalf("mismatch semantic actions 数量错误: %d -> %+v", len(actions), actions)
	}
	for _, action := range actions {
		switch action.Tool {
		case "get_note_detail", "like_feed", "favorite_feed", "comment_feed", "reply_comment_in_feed", "go_back":
			t.Fatalf("mismatch semantic actions 不得暴露详情/后退工具: %s", action.Tool)
		}
		if action.Tool == "open_note" && action.ResultRef == "" {
			t.Fatalf("mismatch open_note 必须带 result_ref: %+v", action)
		}
	}
	hasOpenNote := false
	for _, action := range actions {
		if action.Tool == "open_note" {
			hasOpenNote = true
		}
	}
	if !hasOpenNote {
		t.Fatalf("mismatch semantic actions 应包含 open_note: %+v", actions)
	}
}

func TestCheckReusableExploreUsesLightweightHealthCheck(t *testing.T) {
	page := &hrod.Page{}
	evalCalls := 0
	session := &BrowseSession{
		page:      page,
		opToken:   make(chan struct{}, 1),
		expiresAt: time.Now().Add(time.Minute),
		evalJS: func(ctx context.Context, p *hrod.Page, script string) (*proto.RuntimeRemoteObject, error) {
			evalCalls++
			return &proto.RuntimeRemoteObject{
				Type:  proto.RuntimeRemoteObjectTypeString,
				Value: gson.NewFrom(`"{\"url\":\"https://www.xiaohongshu.com/explore\",\"readyState\":\"complete\"}"`),
			}, nil
		},
	}
	session.opToken <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	check := session.CheckReusable(ctx)
	if check.Status != SessionReady || !check.Ready {
		t.Fatalf("explore 页健康时应 SessionReady，得到 %+v", check)
	}
	if check.LastError != "" {
		t.Fatalf("explore 页健康时不应有错误: %s", check.LastError)
	}
	if evalCalls != 1 {
		t.Fatalf("explore 复用应只执行一次健康 Eval，实际 %d", evalCalls)
	}
}

func TestCheckReusableRetriesOnceAfterTimeout(t *testing.T) {
	// CheckReusable's backoff binds the request context to a real Rod page.
	// Only Eval is injected; no Chrome process is needed for this fixture.
	page := newCurrentPageURLSession(t, &currentPageURLCDPClient{}).page
	evalCalls := 0
	session := &BrowseSession{
		page:      page,
		opToken:   make(chan struct{}, 1),
		expiresAt: time.Now().Add(time.Minute),
		evalJS: func(ctx context.Context, p *hrod.Page, script string) (*proto.RuntimeRemoteObject, error) {
			evalCalls++
			if evalCalls == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &proto.RuntimeRemoteObject{
				Type:  proto.RuntimeRemoteObjectTypeString,
				Value: gson.NewFrom(`"{\"url\":\"https://www.xiaohongshu.com/explore\",\"readyState\":\"complete\"}"`),
			}, nil
		},
	}
	session.opToken <- struct{}{}
	start := time.Now()
	check := session.CheckReusable(context.Background())
	elapsed := time.Since(start)
	if check.Status != SessionReady || !check.Ready {
		t.Fatalf("第一次超时后重试应 SessionReady，得到 %+v", check)
	}
	if evalCalls != 2 {
		t.Fatalf("超时后应重试一次，实际 %d 次 Eval", evalCalls)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("总预算应约 5s（首次2s+退避+重试），实际 %v", elapsed)
	}
}

func TestCheckReusableDeadlineIsUnconfirmedAndKeepsPage(t *testing.T) {
	page := newCurrentPageURLSession(t, &currentPageURLCDPClient{}).page
	evalCalls := 0
	session := &BrowseSession{
		page:      page,
		opToken:   make(chan struct{}, 1),
		expiresAt: time.Now().Add(time.Minute),
		evalJS: func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
			evalCalls++
			return nil, context.DeadlineExceeded
		},
	}
	session.opToken <- struct{}{}
	check := session.CheckReusable(context.Background())
	if check.Status != SessionUnconfirmed || check.Ready || check.Risk != "" || session.page != page || session.closed || len(session.opToken) != 1 || evalCalls != 2 {
		t.Fatalf("a safety deadline became unhealthy or lost the page: %+v", check)
	}
}

func TestCheckReusableAmbiguousTransportRetainsPage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		err   error
		want  BrowseSessionStatus
	}{
		{"navigation context replaced", "", errors.New("execution context destroyed"), SessionUnconfirmed},
		{"missing JS state", `{}`, nil, SessionUnconfirmed},
		{"blank transition", `{"url":"about:blank","readyState":"complete"}`, nil, SessionUnconfirmed},
		{"fatal renderer", "", ErrFatalRendererError, SessionUnhealthy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := &hrod.Page{}
			session := &BrowseSession{
				page: page, opToken: make(chan struct{}, 1), expiresAt: time.Now().Add(time.Minute),
				evalJS: func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
					if tc.err != nil {
						return nil, tc.err
					}
					encoded, _ := json.Marshal(tc.state)
					return &proto.RuntimeRemoteObject{Type: proto.RuntimeRemoteObjectTypeString, Value: gson.NewFrom(string(encoded))}, nil
				},
			}
			session.opToken <- struct{}{}
			check := session.CheckReusable(context.Background())
			if check.Status != tc.want || check.Ready || session.closed || session.page != page || len(session.opToken) != 1 {
				t.Fatalf("ambiguous page became ready/closed: %+v", check)
			}
		})
	}
}

func TestCheckReusableParentContextCanceled(t *testing.T) {
	page := &hrod.Page{}
	session := &BrowseSession{
		page:      page,
		opToken:   make(chan struct{}, 1),
		expiresAt: time.Now().Add(time.Minute),
		evalJS: func(ctx context.Context, p *hrod.Page, script string) (*proto.RuntimeRemoteObject, error) {
			return nil, ctx.Err()
		},
	}
	session.opToken <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	check := session.CheckReusable(ctx)
	if check.LastError != "请求已取消" {
		t.Fatalf("父 ctx 取消应返回请求已取消，得到 %s", check.LastError)
	}
	if check.HealthCheckedAt.IsZero() {
		t.Fatalf("HealthCheckedAt 应为完成时间，得到零值")
	}
}

func TestTryCloseIdleClosesWhenFree(t *testing.T) {
	page := &hrod.Page{}
	closed := false
	session := &BrowseSession{
		page:     page,
		opToken:  make(chan struct{}, 1),
		closedCh: make(chan struct{}),
		onRemove: func(s *BrowseSession) { closed = true },
	}
	session.opToken <- struct{}{}
	if !session.TryCloseIdle() {
		t.Fatalf("空闲 session 应可关闭")
	}
	if !closed {
		t.Fatalf("onRemove 应被调用")
	}
}

func TestTryCloseIdleRefusesWhenBusy(t *testing.T) {
	page := &hrod.Page{}
	closed := false
	session := &BrowseSession{
		page:     page,
		opToken:  make(chan struct{}, 1),
		closedCh: make(chan struct{}),
		onRemove: func(s *BrowseSession) { closed = true },
	}
	// opToken 空 = 操作占用中（busy）
	if session.TryCloseIdle() {
		t.Fatalf("busy session 不应可关闭")
	}
	if closed {
		t.Fatalf("busy session 不应触发 onRemove")
	}
}

func TestSearchTimeoutIs180Seconds(t *testing.T) {
	if sessionSearchTimeout != 180*time.Second {
		t.Fatalf("sessionSearchTimeout = %v, 期望 180s", sessionSearchTimeout)
	}
}

func TestSearchDeadlineKeepsEarlierCallerDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	searchCtx, searchCancel := context.WithTimeout(ctx, sessionSearchTimeout)
	defer searchCancel()
	if d, ok := searchCtx.Deadline(); !ok || time.Until(d) > 30*time.Second {
		t.Fatalf("search ctx deadline 不应长于 caller 的 30s，得到 %v", time.Until(d))
	}
}

func TestSearchDeadlineReleasesOperationToken(t *testing.T) {
	session := &BrowseSession{
		page:      &hrod.Page{},
		opToken:   make(chan struct{}, 1),
		closedCh:  make(chan struct{}),
		expiresAt: time.Now().Add(time.Minute),
		timeout:   time.Minute,
		evalJS: func(ctx context.Context, p *hrod.Page, script string) (*proto.RuntimeRemoteObject, error) {
			return &proto.RuntimeRemoteObject{
				Type:  proto.RuntimeRemoteObjectTypeString,
				Value: gson.NewFrom(`"{\"url\":\"https://www.xiaohongshu.com/explore\",\"scroll_y\":0}"`),
			}, nil
		},
	}
	defer session.close()
	session.opToken <- struct{}{}
	opCtx, err := session.beginLockedOperation(context.Background(), true)
	if err != nil {
		t.Fatalf("beginLockedOperation 失败: %v", err)
	}
	_ = opCtx
	session.finishOperation(context.DeadlineExceeded)
	select {
	case <-session.opToken:
	default:
		t.Fatalf("deadline 后 opToken 应可再次取得")
	}
}

func TestSearchDeadlineKeepsSession(t *testing.T) {
	session := &BrowseSession{
		page:      &hrod.Page{},
		opToken:   make(chan struct{}, 1),
		closedCh:  make(chan struct{}),
		expiresAt: time.Now().Add(time.Minute),
		timeout:   time.Minute,
		evalJS: func(ctx context.Context, p *hrod.Page, script string) (*proto.RuntimeRemoteObject, error) {
			return &proto.RuntimeRemoteObject{
				Type:  proto.RuntimeRemoteObjectTypeString,
				Value: gson.NewFrom(`"{\"url\":\"https://www.xiaohongshu.com/explore\",\"scroll_y\":0}"`),
			}, nil
		},
	}
	defer session.close()
	session.opToken <- struct{}{}
	before := session.expiresAt
	opCtx, err := session.beginLockedOperation(context.Background(), true)
	if err != nil {
		t.Fatalf("beginLockedOperation 失败: %v", err)
	}
	_ = opCtx
	session.finishOperation(context.DeadlineExceeded)
	if session.closed {
		t.Fatalf("deadline 不应关闭 session")
	}
	if session.page == nil {
		t.Fatalf("deadline 不应清空 page")
	}
	if !session.expiresAt.After(before) {
		t.Fatalf("deadline 后 TTL 应被续期")
	}
}

// externalMCPResult 等价复刻 mcp_handlers.go 的 jsonMCPResultWithTools 外部 JSON 包装结构，
// 使测试锁定 agent 实际看到的真实外部路径（data.*）。
type externalMCPResult struct {
	Data           any      `json:"data"`
	AvailableTools []string `json:"available_tools"`
}

// TestOpenNoteJSONImageListContract 锁定 open_note 外部 JSON：正文/作者/互动/首屏评论保留，
// 且 data.note.imageList[].urlDefault/urlPre 必须随 open_note 返回；不含 media/implemented 占位。
func TestOpenNoteJSONImageListContract(t *testing.T) {
	open := &SessionOpenNoteResponse{
		BrowseSessionInfo: BrowseSessionInfo{ID: "s1", Opened: true, Read: true},
		Note: OpenedNoteContent{
			NoteID:       "n1",
			Title:        "标题",
			Desc:         "正文",
			Type:         "normal",
			User:         User{Nickname: "作者"},
			InteractInfo: InteractInfo{LikedCount: "10"},
			ImageList: []DetailImageInfo{
				{Width: 400, Height: 300, URLDefault: "https://example.com/image-default.jpg", URLPre: "https://example.com/image-pre.jpg"},
			},
		},
		Comments: []Comment{{ID: "c1"}},
	}
	raw, err := json.Marshal(externalMCPResult{Data: open, AvailableTools: []string{"get_note_detail"}})
	if err != nil {
		t.Fatalf("open_note 外部 JSON 序列化失败: %v", err)
	}
	for _, absent := range []string{"media", "implemented", "video", "images"} {
		assertJSONAbsent(t, raw, absent)
	}
	var payload struct {
		Data struct {
			Note struct {
				NoteID       string       `json:"note_id"`
				Title        string       `json:"title"`
				Desc         string       `json:"desc"`
				Type         string       `json:"type"`
				User         User         `json:"user"`
				InteractInfo InteractInfo `json:"interactInfo"`
				ImageList    []struct {
					URLDefault string `json:"urlDefault"`
					URLPre     string `json:"urlPre"`
				} `json:"imageList"`
			} `json:"note"`
			Comments []Comment `json:"comments"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("open_note 外部 JSON 解析失败: %v", err)
	}
	note := payload.Data.Note
	if note.NoteID != "n1" || note.Title != "标题" || note.Desc != "正文" {
		t.Fatalf("open_note data.note 基础信息/正文缺失: %+v", note)
	}
	if note.User.Nickname != "作者" || note.InteractInfo.LikedCount != "10" {
		t.Fatalf("open_note 作者/互动数据缺失: %+v", note)
	}
	if len(payload.Data.Comments) != 1 || payload.Data.Comments[0].ID != "c1" {
		t.Fatalf("open_note 首屏评论缺失: %+v", payload.Data.Comments)
	}
	images := note.ImageList
	if len(images) != 1 || images[0].URLDefault != "https://example.com/image-default.jpg" || images[0].URLPre != "https://example.com/image-pre.jpg" {
		t.Fatalf("open_note data.note.imageList[].urlDefault/urlPre 缺失或不准确: %+v", images)
	}
}

// TestGetNoteDetailSessionDetailNoMediaPlaceholders 锁定无分页 get_note_detail 外部 JSON：
// 只读评论，data.note_id/data.comments 保留，不含 images/video/implemented/media 占位字段。
func TestGetNoteDetailSessionDetailNoMediaPlaceholders(t *testing.T) {
	detail := &SessionDetailResponse{
		NoteID:   "n1",
		Comments: []Comment{{ID: "c1"}, {ID: "c2"}},
	}
	raw, err := json.Marshal(externalMCPResult{Data: detail, AvailableTools: []string{"get_note_detail"}})
	if err != nil {
		t.Fatalf("get_note_detail 外部 JSON 序列化失败: %v", err)
	}
	for _, absent := range []string{"imageList", "images", "media", "implemented", "video"} {
		assertJSONAbsent(t, raw, absent)
	}
	var payload struct {
		Data struct {
			NoteID   string    `json:"note_id"`
			Comments []Comment `json:"comments"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("get_note_detail 外部 JSON 解析失败: %v", err)
	}
	if payload.Data.NoteID != "n1" || len(payload.Data.Comments) != 2 {
		t.Fatalf("get_note_detail 外部 JSON 应保留 data.note_id 与 data.comments: %+v", payload.Data)
	}
}

// TestGetNoteDetailPaginationKeepsComments 锁定分页 get_note_detail 外部 JSON：
// 真实路径为 data.data.comments.cursor/hasMore/complete（详情数据嵌套在 service FeedDetailResponse.data 内），
// 评论分页字段保留，不含媒体占位字段。
func TestGetNoteDetailPaginationKeepsComments(t *testing.T) {
	paged := struct {
		FeedID string             `json:"feed_id"`
		Data   FeedDetailResponse `json:"data"`
	}{
		FeedID: "n1",
		Data: FeedDetailResponse{
			Note: FeedDetail{NoteID: "n1"},
			Comments: CommentList{
				List:             []Comment{{ID: "c1"}},
				Cursor:           "cc_n1_1",
				HasMore:          true,
				TotalItems:       3,
				SeenCount:        1,
				Complete:         false,
				IncompleteReason: "more_comments_available",
			},
		},
	}
	raw, err := json.Marshal(externalMCPResult{Data: paged, AvailableTools: []string{"get_note_detail"}})
	if err != nil {
		t.Fatalf("get_note_detail 分页外部 JSON 序列化失败: %v", err)
	}
	for _, absent := range []string{"images", "media", "implemented", "video"} {
		assertJSONAbsent(t, raw, absent)
	}
	var payload struct {
		Data struct {
			Data struct {
				Comments CommentList `json:"comments"`
			} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("get_note_detail 分页外部 JSON 解析失败: %v", err)
	}
	comments := payload.Data.Data.Comments
	if comments.Cursor != "cc_n1_1" || !comments.HasMore || comments.TotalItems != 3 || comments.SeenCount != 1 ||
		comments.Complete || comments.IncompleteReason != "more_comments_available" || len(comments.List) != 1 {
		t.Fatalf("data.data.comments 分页字段未保留: %+v", comments)
	}
}

// TestVideoNoteFieldPreserved 锁定搜索/发布链路合法视频字段：解析对象并精确断言 noteCard.video.capa.duration。
func TestVideoNoteFieldPreserved(t *testing.T) {
	feed := Feed{
		ID: "v1",
		NoteCard: NoteCard{
			Type:  "video",
			Video: &Video{Capa: VideoCapability{Duration: 360}},
		},
	}
	raw, err := json.Marshal(feed)
	if err != nil {
		t.Fatalf("feed 序列化失败: %v", err)
	}
	var payload struct {
		NoteCard struct {
			Video *struct {
				Capa *struct {
					Duration int `json:"duration"`
				} `json:"capa"`
			} `json:"video"`
		} `json:"noteCard"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("feed 解析失败: %v", err)
	}
	if payload.NoteCard.Video == nil || payload.NoteCard.Video.Capa == nil || payload.NoteCard.Video.Capa.Duration != 360 {
		t.Fatalf("noteCard.video.capa.duration 缺失或不准确: %s", raw)
	}
}

// TestFeedDetailKeepsImageList 锁定详情页 FeedDetail.imageList 合法字段不被误删。
func TestFeedDetailKeepsImageList(t *testing.T) {
	detail := FeedDetail{
		NoteID: "n1",
		ImageList: []DetailImageInfo{
			{Width: 400, Height: 300, URLDefault: "https://example.com/d.jpg", URLPre: "https://example.com/p.jpg"},
		},
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("FeedDetail 序列化失败: %v", err)
	}
	var payload struct {
		NoteID    string `json:"noteId"`
		ImageList []struct {
			URLDefault string `json:"urlDefault"`
			URLPre     string `json:"urlPre"`
		} `json:"imageList"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("FeedDetail 解析失败: %v", err)
	}
	if payload.NoteID != "n1" || len(payload.ImageList) != 1 ||
		payload.ImageList[0].URLDefault != "https://example.com/d.jpg" || payload.ImageList[0].URLPre != "https://example.com/p.jpg" {
		t.Fatalf("FeedDetail.imageList 缺失或不准确: %s", raw)
	}
}

// assertJSONAbsent 断言外部 JSON 字节中不存在指定 key 的占位字段。
func assertJSONAbsent(t *testing.T, raw []byte, key string) {
	t.Helper()
	if bytes.Contains(raw, []byte(`"`+key+`"`)) {
		t.Errorf("响应不应包含 %q 占位字段: %s", key, raw)
	}
}

func TestFilterStubContentImages(t *testing.T) {
	images := []DetailImageInfo{
		{Width: 400, Height: 300, URLDefault: "https://example.com/real.jpg"},
		{Width: 48, Height: 48, URLDefault: "https://example.com/logo.jpg"},
		{Width: 0, Height: 0, URLDefault: ""},
	}
	got := filterStubContentImages(images)
	if len(got) != 1 || got[0].URLDefault != "https://example.com/real.jpg" {
		t.Fatalf("过滤后应仅保留真实图片: %+v", got)
	}
	if filtered := filterStubContentImages([]DetailImageInfo{{Width: 48, Height: 48, URLDefault: "https://example.com/logo.jpg"}}); len(filtered) != 0 {
		t.Fatalf("仅有 48x48 占位 logo 时正文图片结果应为空: %+v", filtered)
	}
}

func TestOpenedNoteImagePolling(t *testing.T) {
	for _, tt := range []struct {
		name    string
		elapsed time.Duration
		calls   int
		image   string
		err     error
	}{
		{"expiry", 2 * time.Second, 1, "dom", nil},
		{"retry", 250 * time.Millisecond, 2, "state", nil},
		{"parent", 100 * time.Millisecond, 1, "", context.Canceled},
		{"page", 100 * time.Millisecond, 1, "", context.Canceled},
		{"fatal", 0, 1, "", ErrFatalRendererError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &currentPageURLCDPClient{}
			page := newCurrentPageURLSession(t, client).page
			client.response = runtimeEvaluateStringResponse(t, "")
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				pageCtx, stop := context.WithCancel(context.Background())
				defer stop()
				switch tt.name {
				case "expiry":
					client.runtimeDelays = []time.Duration{1900 * time.Millisecond}
				case "retry":
					client.runtimeResponses = [][]byte{client.response, runtimeEvaluateStringResponse(t, `{"note":{"imageList":[{"urlDefault":"state"}]}}`)}
				case "parent":
					time.AfterFunc(tt.elapsed, cancel)
				case "page":
					time.AfterFunc(tt.elapsed, stop)
				case "fatal":
					client.err = ErrFatalRendererError
				}
				dom := []DetailImageInfo{{Width: 800, Height: 600, URLDefault: "dom"}}
				start := time.Now()
				got, err := preferOpenedNoteImages(ctx, page.Context(pageCtx), &evalTimeoutCounter{}, "feed", dom)
				if !errors.Is(err, tt.err) || len(client.runtimeExpressions) != tt.calls || time.Since(start) != tt.elapsed {
					t.Fatalf("err=%v calls=%d elapsed=%v", err, len(client.runtimeExpressions), time.Since(start))
				}
				if err == nil && (len(got) != 1 || got[0].URLDefault != tt.image) {
					t.Fatalf("images=%+v, want %s", got, tt.image)
				}
			})
		})
	}
}

func TestMergePreferredImageLists(t *testing.T) {
	state := []DetailImageInfo{{Width: 400, Height: 300, URLDefault: "https://example.com/state.jpg"}}
	domStub := []DetailImageInfo{{Width: 48, Height: 48, URLDefault: "https://example.com/logo.jpg"}}
	domReal := []DetailImageInfo{{Width: 800, Height: 600, URLDefault: "https://example.com/dom.jpg"}}
	if got := mergePreferredImageLists(state, domStub); len(got) != 1 || got[0].URLDefault != "https://example.com/state.jpg" {
		t.Fatalf("state 有图时应优先采用 state: %+v", got)
	}
	if got := mergePreferredImageLists(nil, domStub); len(got) != 0 {
		t.Fatalf("state 不可用且 DOM 仅有 48x48 占位时应返回空: %+v", got)
	}
	if got := mergePreferredImageLists(nil, domReal); len(got) != 1 || got[0].URLDefault != "https://example.com/dom.jpg" {
		t.Fatalf("state 不可用时保留 DOM 真实图片: %+v", got)
	}
}

func TestParseAndValidateShareURL(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantErr     bool
		isShort     bool
		expectedID  string
		xsecToken   string
		errContains string
	}{
		{name: "合法explore", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2", expectedID: "5f4d8e7b00000000010001a2"},
		{name: "合法discovery", input: "https://www.xiaohongshu.com/discovery/item/6a5e9f8c10000000020002b3", expectedID: "6a5e9f8c10000000020002b3"},
		{name: "带xsec_token", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2?xsec_token=tok123", expectedID: "5f4d8e7b00000000010001a2", xsecToken: "tok123"},
		{name: "合法短链xhslink", input: "https://xhslink.com/abc123", isShort: true},
		{name: "合法短链www", input: "https://www.xhslink.com/abc123", isShort: true},
		{name: "合法短链xhslink.cn", input: "https://xhslink.cn/abc123", isShort: true},
		{name: "合法短链www.xhslink.cn", input: "https://www.xhslink.cn/abc123", isShort: true},
		// 分享文案里给的就是 http://（甚至不带 scheme），只升级 scheme 后照常接受。
		{name: "http笔记URL升级为https", input: "http://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2", expectedID: "5f4d8e7b00000000010001a2"},
		{name: "无scheme短链", input: "xhslink.com/abc123", isShort: true},
		{name: "http短链升级为https", input: "http://xhslink.com/abc123", isShort: true},
		{name: "无scheme短链cn", input: "www.xhslink.cn/abc123", isShort: true},
		{name: "整句分享文案-短链", input: "【露营装备清单】 😆 http://xhslink.com/a/AbC123 ，复制本条信息，打开【小红书】App查看精彩内容！", isShort: true},
		{name: "整句分享文案-长链", input: "看看这篇笔记 https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2?xsec_token=tok9 复制打开", expectedID: "5f4d8e7b00000000010001a2", xsecToken: "tok9"},
		{name: "相对URL", input: "/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "绝对URL"},
		{name: "协议相对", input: "//www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "绝对URL"},
		{name: "userinfo", input: "https://user:pass@www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "userinfo"},
		{name: "fragment", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2#section", wantErr: true, errContains: "fragment"},
		{name: "显式端口", input: "https://www.xiaohongshu.com:443/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "端口"},
		{name: "第三方host", input: "https://evil.com/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "host"},
		{name: "伪后缀host", input: "https://xiaohongshu.com.evil.com/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "host"},
		{name: "非www完整URL", input: "https://xiaohongshu.com/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "host"},
		{name: "空短链path", input: "https://xhslink.com/", wantErr: true, errContains: "path"},
		{name: "完整URL缺少noteID", input: "https://www.xiaohongshu.com/explore/", wantErr: true, errContains: "笔记页面"},
		{name: "完整URL额外segment", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2/extra", wantErr: true, errContains: "笔记页面"},
		{name: "非24hex-太短", input: "https://www.xiaohongshu.com/explore/abc123", wantErr: true, errContains: "笔记页面"},
		{name: "非24hex-太长", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a200", wantErr: true, errContains: "笔记页面"},
		{name: "非24hex-非hex字符", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001zz", wantErr: true, errContains: "笔记页面"},
		{name: "非24hex-大写有效", input: "https://www.xiaohongshu.com/explore/5F4D8E7B00000000010001A2", expectedID: "5F4D8E7B00000000010001A2"},
		{name: "编码斜杠", input: "https://www.xiaohongshu.com/explore/5f4d8e7b0000%2F00010001a2", wantErr: true, errContains: "笔记页面"},
		{name: "编码点号", input: "https://www.xiaohongshu.com/explore/5f4d8e7b0000%2e00010001a2", wantErr: true, errContains: "笔记页面"},
		{name: "编码双点", input: "https://www.xiaohongshu.com/explore/5f4d8e7b0000%2e%2e00010001a2", wantErr: true, errContains: "笔记页面"},
		{name: "点号", input: "https://www.xiaohongshu.com/explore/5f4d8e7b0000.00010001a2", wantErr: true, errContains: "笔记页面"},
		{name: "双点", input: "https://www.xiaohongshu.com/explore/5f4d8e7b0000..00010001a2", wantErr: true, errContains: "笔记页面"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := parseAndValidateShareURL(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("期望错误但得到 nil")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("错误信息应包含 %q: %v", tt.errContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("不期望错误: %v", err)
			}
			if strings.HasPrefix(parsed.NormalizedURL, "http://") {
				t.Fatalf("NormalizedURL 必须已升级为 https: %q", parsed.NormalizedURL)
			}
			if parsed.IsShortLink != tt.isShort {
				t.Fatalf("IsShortLink = %v, 期望 %v", parsed.IsShortLink, tt.isShort)
			}
			if !parsed.IsShortLink && parsed.ExpectedID != tt.expectedID {
				t.Fatalf("ExpectedID = %q, 期望 %q", parsed.ExpectedID, tt.expectedID)
			}
			if tt.xsecToken != "" && parsed.XsecToken != tt.xsecToken {
				t.Fatalf("XsecToken = %q, 期望 %q", parsed.XsecToken, tt.xsecToken)
			}
		})
	}
}

func TestValidateFinalNoteURL(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantErr     bool
		noteID      string
		xsecToken   string
		errContains string
	}{
		{name: "合法explore", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2", noteID: "5f4d8e7b00000000010001a2"},
		{name: "合法discovery", input: "https://www.xiaohongshu.com/discovery/item/6a5e9f8c10000000020002b3", noteID: "6a5e9f8c10000000020002b3"},
		{name: "带token", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2?xsec_token=tok", noteID: "5f4d8e7b00000000010001a2", xsecToken: "tok"},
		{name: "相对URL", input: "/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "绝对URL"},
		{name: "userinfo", input: "https://user:pass@www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "userinfo"},
		{name: "fragment", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2#section", wantErr: true, errContains: "fragment"},
		{name: "显式端口", input: "https://www.xiaohongshu.com:443/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "端口"},
		{name: "非www", input: "https://xiaohongshu.com/explore/5f4d8e7b00000000010001a2", wantErr: true, errContains: "笔记页面"},
		{name: "错误路径", input: "https://www.xiaohongshu.com/search", wantErr: true, errContains: "笔记页面"},
		{name: "额外segment", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2/extra", wantErr: true, errContains: "笔记页面"},
		{name: "空noteID", input: "https://www.xiaohongshu.com/explore/", wantErr: true, errContains: "笔记页面"},
		{name: "非24hex-太短", input: "https://www.xiaohongshu.com/explore/abc123", wantErr: true, errContains: "笔记页面"},
		{name: "非24hex-太长", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a200", wantErr: true, errContains: "笔记页面"},
		{name: "非24hex-非hex", input: "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001zz", wantErr: true, errContains: "笔记页面"},
		{name: "编码斜杠", input: "https://www.xiaohongshu.com/explore/5f4d8e7b0000%2F00010001a2", wantErr: true, errContains: "笔记页面"},
		{name: "编码点号", input: "https://www.xiaohongshu.com/explore/5f4d8e7b0000%2e00010001a2", wantErr: true, errContains: "笔记页面"},
		{name: "短链未展开", input: "https://xhslink.com/abc123", wantErr: true, errContains: "笔记页面"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noteID, token, err := validateFinalNoteURL(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("期望错误但得到 nil")
				}
				if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Fatalf("错误信息应包含 %q: %v", tt.errContains, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("不期望错误: %v", err)
			}
			if noteID != tt.noteID {
				t.Fatalf("noteID = %q, 期望 %q", noteID, tt.noteID)
			}
			if tt.xsecToken != "" && token != tt.xsecToken {
				t.Fatalf("token = %q, 期望 %q", token, tt.xsecToken)
			}
		})
	}
}

func TestShareURLTokenPrecedence(t *testing.T) {
	if got := shareURLToken("final-token", "input-token"); got != "final-token" {
		t.Fatalf("最终 URL token 应优先: %q", got)
	}
	if got := shareURLToken("", "input-token"); got != "input-token" {
		t.Fatalf("最终 URL 无 token 时应回退输入 token: %q", got)
	}
}

type currentPageURLCDPClient struct {
	response              []byte
	runtimeResponses      [][]byte
	runtimeBlockUntilDone []bool
	runtimeDelays         []time.Duration
	runtimeDeadlineErr    error
	runtimeDeadlineIndex  int
	runtimeCall           int
	runtimeTimeouts       []proto.RuntimeTimeDelta
	runtimeExpressions    []string
	runtimeStarted        chan struct{}
	runtimeRelease        chan struct{}
	methodHistory         []string
	keyEvents             []proto.InputDispatchKeyEvent
	err                   error
	calls                 int
	ctx                   context.Context
	method                string
	params                interface{}
	eventCh               chan *cdp.Event
	forceErr              bool
	eventOnce             sync.Once
	closeOnce             sync.Once
}

func (c *currentPageURLCDPClient) Event() <-chan *cdp.Event {
	c.eventOnce.Do(func() {
		c.eventCh = make(chan *cdp.Event)
	})
	return c.eventCh
}

func (c *currentPageURLCDPClient) Close() {
	c.eventOnce.Do(func() {
		c.eventCh = make(chan *cdp.Event)
	})
	c.closeOnce.Do(func() {
		close(c.eventCh)
	})
}

func (c *currentPageURLCDPClient) Call(ctx context.Context, _ string, method string, params interface{}) ([]byte, error) {
	c.calls++
	c.ctx = ctx
	c.method = method
	c.params = params
	c.methodHistory = append(c.methodHistory, method)
	if request, ok := params.(proto.RuntimeEvaluate); ok {
		c.runtimeTimeouts = append(c.runtimeTimeouts, request.Timeout)
		c.runtimeExpressions = append(c.runtimeExpressions, request.Expression)
	}
	if c.forceErr && c.err != nil {
		return nil, c.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch method {
	case "Target.setDiscoverTargets":
		return []byte(`{}`), nil
	case "Target.attachToTarget":
		return []byte(`{"sessionId":"session-1"}`), nil
	case "Runtime.evaluate":
		index := c.runtimeCall
		c.runtimeCall++
		if index < len(c.runtimeDelays) {
			select {
			case <-time.After(c.runtimeDelays[index]):
			case <-ctx.Done():
				if index == c.runtimeDeadlineIndex && c.runtimeDeadlineErr != nil {
					return nil, c.runtimeDeadlineErr
				}
				return nil, ctx.Err()
			}
		}
		if index < len(c.runtimeBlockUntilDone) && c.runtimeBlockUntilDone[index] {
			if c.runtimeStarted != nil {
				select {
				case c.runtimeStarted <- struct{}{}:
				default:
				}
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-c.runtimeRelease:
			}
		}
		if index < len(c.runtimeResponses) {
			return c.runtimeResponses[index], nil
		}
	case "Input.dispatchKeyEvent":
		if request, ok := params.(proto.InputDispatchKeyEvent); ok {
			c.keyEvents = append(c.keyEvents, request)
		}
		return []byte(`{}`), nil
	}
	if c.err != nil {
		return nil, c.err
	}
	return c.response, nil
}

func TestBrowseSessionManagerCreateContextCancelsDuringRefreshAndClosesOnce(t *testing.T) {
	client := &currentPageURLCDPClient{
		runtimeBlockUntilDone: []bool{true},
		runtimeStarted:        make(chan struct{}, 1),
	}
	pageSession := newCurrentPageURLSession(t, client)
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var releases atomic.Int32
	type createResult struct {
		session *BrowseSession
		err     error
	}
	done := make(chan createResult, 1)
	go func() {
		session, err := manager.CreateContext(ctx, pageSession.page, nil, func(*hrod.Page) {
			releases.Add(1)
		})
		done <- createResult{session: session, err: err}
	}()
	select {
	case <-client.runtimeStarted:
		if _, ok := manager.ActiveInfo(); ok {
			cancel()
			t.Fatal("refresh 尚未结束时不得向 manager 发布 session")
		}
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("CreateContext 未进入 refreshPageState 的 Runtime.evaluate")
	}
	select {
	case result := <-done:
		if result.session != nil || !errors.Is(result.err, context.Canceled) {
			t.Fatalf("refresh 期间取消应返回 context.Canceled 且不返回 session: session=%v err=%v", result.session, result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("取消 refresh 后 CreateContext 未及时返回")
	}
	if _, ok := manager.ActiveInfo(); ok {
		t.Fatal("refresh 期间取消后不得保留已登记 session")
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("取消清理必须经 session close 路径释放一次，实际 %d", got)
	}
}

func TestBrowseSessionManagerCloseAllDuringRefreshPreventsPublish(t *testing.T) {
	client := &currentPageURLCDPClient{
		runtimeBlockUntilDone: []bool{true},
		runtimeStarted:        make(chan struct{}, 1),
		runtimeRelease:        make(chan struct{}, 1),
	}
	pageSession := newCurrentPageURLSession(t, client)
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	var releases atomic.Int32
	type createResult struct {
		session *BrowseSession
		err     error
	}
	done := make(chan createResult, 1)
	go func() {
		session, err := manager.CreateContext(context.Background(), pageSession.page, nil, func(*hrod.Page) {
			releases.Add(1)
		})
		done <- createResult{session: session, err: err}
	}()
	select {
	case <-client.runtimeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("CreateContext 未进入 refreshPageState 的 Runtime.evaluate")
	}
	if _, ok := manager.ActiveInfo(); ok {
		t.Fatal("初始化期间 session 不得暴露")
	}
	manager.CloseAll()
	client.runtimeRelease <- struct{}{}
	select {
	case result := <-done:
		if result.session != nil || result.err == nil || !strings.Contains(result.err.Error(), "closed during creation") {
			t.Fatalf("CloseAll 期间创建必须失败且不返回 session: session=%v err=%v", result.session, result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("CloseAll 后 CreateContext 未及时返回")
	}
	if _, ok := manager.ActiveInfo(); ok {
		t.Fatal("CloseAll 取消创建后不得登记 session")
	}
	if got := releases.Load(); got != 1 {
		t.Fatalf("取消创建应释放页面一次，实际 %d", got)
	}
}

func newCurrentPageURLSession(t *testing.T, client *currentPageURLCDPClient) *BrowseSession {
	t.Helper()
	browserCtx, cancelBrowser := context.WithCancel(context.Background())
	browser := rod.New().Context(browserCtx).NoDefaultDevice().ControlURL("").Client(client)
	connectErr := browser.Connect()
	browserEvents := browser.Event()
	t.Cleanup(func() {
		client.Close()
		select {
		case <-browserEvents:
		case <-time.After(time.Second):
			t.Errorf("rod browser 事件 goroutine 未退出")
		}
		cancelBrowser()
	})
	if connectErr != nil {
		t.Fatalf("初始化 rod browser: %v", connectErr)
	}
	page, err := browser.PageFromTarget("target-1")
	if err != nil {
		t.Fatalf("初始化 rod page: %v", err)
	}
	client.calls = 0
	client.ctx = nil
	client.method = ""
	client.params = nil
	client.runtimeCall = 0
	client.runtimeTimeouts = nil
	client.runtimeExpressions = nil
	client.methodHistory = nil
	client.keyEvents = nil
	return &BrowseSession{page: (&hrod.Page{Rod: page, Keyboard: page.Keyboard}).Context(context.Background())}
}

func TestAdvanceCarouselRightUsesArrowRightWithoutMouseClick(t *testing.T) {
	client := &currentPageURLCDPClient{
		runtimeResponses: [][]byte{
			[]byte(`{"result":{"type":"boolean","value":true}}`),
			[]byte(`{"result":{"type":"number","value":1}}`),
		},
	}
	session := newCurrentPageURLSession(t, client)

	got, err := advanceCarouselRight(context.Background(), session.page.Context(context.Background()), &evalTimeoutCounter{}, 0)
	if err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	if got != 1 {
		t.Fatalf("切换后的索引 = %d，期望 1", got)
	}
	if len(client.keyEvents) != 2 {
		t.Fatalf("应发送成对键盘事件，实际 %d 个", len(client.keyEvents))
	}
	if client.keyEvents[0].Type != proto.InputDispatchKeyEventTypeRawKeyDown ||
		client.keyEvents[1].Type != proto.InputDispatchKeyEventTypeKeyUp {
		t.Fatalf("ArrowRight 键盘事件未成对发送: %#v", client.keyEvents)
	}
	for i, event := range client.keyEvents {
		if event.Key != "ArrowRight" || event.Code != "ArrowRight" {
			t.Fatalf("第 %d 个键盘事件不是 ArrowRight: %#v", i, event)
		}
	}
	for _, method := range client.methodHistory {
		if method == "Input.dispatchMouseEvent" {
			t.Fatalf("不应发送鼠标事件: %v", client.methodHistory)
		}
	}
	if len(client.runtimeExpressions) != 2 {
		t.Fatalf("应发送安全条件和索引等待两个 Runtime.evaluate，实际 %d 个", len(client.runtimeExpressions))
	}
	safetyExpression := client.runtimeExpressions[0]
	for _, check := range []struct {
		name     string
		fragment string
	}{
		{name: "页面可见性检查", fragment: "document.visibilityState"},
		{name: "焦点检查", fragment: "document.hasFocus()"},
		{name: "编辑元素焦点排除", fragment: "focused.isContentEditable"},
		{name: "输入元素焦点排除", fragment: `focused.matches("input, textarea, select")`},
		{name: "Swiper realIndex 状态", fragment: "swiper.realIndex"},
		{name: "Swiper isEnd 状态", fragment: "swiper.isEnd"},
		{name: "剩余索引读取", fragment: `getAttribute("data-swiper-slide-index")`},
	} {
		if !strings.Contains(safetyExpression, check.fragment) {
			t.Fatalf("安全条件 Runtime.evaluate 缺少%s %q，实际表达式: %s", check.name, check.fragment, safetyExpression)
		}
	}
	for _, expression := range client.runtimeExpressions {
		for _, forbidden := range []string{"getBoundingClientRect", "elementFromPoint"} {
			if strings.Contains(expression, forbidden) {
				t.Fatalf("Runtime.evaluate 不应包含旧鼠标坐标逻辑 %q: %s", forbidden, expression)
			}
		}
	}
	request, ok := client.params.(proto.RuntimeEvaluate)
	if !ok {
		t.Fatalf("索引等待 Eval 参数类型 = %T", client.params)
	}
	if !request.AwaitPromise || !strings.Contains(request.Expression, "MutationObserver") {
		t.Fatalf("索引变化等待 Eval 应带 AwaitPromise 和 MutationObserver: %#v", request)
	}
}

func TestAdvanceCarouselRightStopsWhenKeyboardAdvanceIsUnsafe(t *testing.T) {
	client := &currentPageURLCDPClient{
		runtimeResponses: [][]byte{
			[]byte(`{"result":{"type":"boolean","value":false}}`),
		},
	}
	session := newCurrentPageURLSession(t, client)

	got, err := advanceCarouselRight(context.Background(), session.page.Context(context.Background()), &evalTimeoutCounter{}, 0)
	if got != 0 || err == nil {
		t.Fatalf("不安全条件应返回原索引和错误: got=%d err=%v", got, err)
	}
	if len(client.keyEvents) != 0 {
		t.Fatalf("不安全条件下不应发送键盘事件: %#v", client.keyEvents)
	}
	for _, method := range client.methodHistory {
		if method == "Input.dispatchKeyEvent" || method == "Input.dispatchMouseEvent" {
			t.Fatalf("不安全条件下不应发送输入事件: %v", client.methodHistory)
		}
	}
	if len(client.runtimeExpressions) != 1 {
		t.Fatalf("不安全条件下不应进入索引等待 Eval，实际 Runtime.evaluate %d 次", len(client.runtimeExpressions))
	}
}

func TestExtractInteractStateFromDOMUsesDataLayerState(t *testing.T) {
	tests := []struct {
		name          string
		response      string
		wantLiked     bool
		wantCollected bool
	}{
		{
			name:          "未点赞已收藏",
			response:      `{"liked":false,"collected":true}`,
			wantLiked:     false,
			wantCollected: true,
		},
		{
			name:          "已点赞未收藏",
			response:      `{"liked":true,"collected":false}`,
			wantLiked:     true,
			wantCollected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, tt.response)}
			session := newCurrentPageURLSession(t, client)
			liked, collected, err := ExtractInteractStateFromDOM(context.Background(), session.page, &evalTimeoutCounter{}, "feed-state-test")
			if err != nil {
				t.Fatalf("不期望错误: %v", err)
			}
			if liked != tt.wantLiked || collected != tt.wantCollected {
				t.Fatalf("互动状态 = liked:%t collected:%t，期望 liked:%t collected:%t", liked, collected, tt.wantLiked, tt.wantCollected)
			}
		})
	}
}

func TestExtractInteractStateFromDOMExpressionUsesFeedIDDataLayer(t *testing.T) {
	feedID := "feed-state-exact"
	client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, `{"liked":false,"collected":true}`)}
	session := newCurrentPageURLSession(t, client)
	if _, _, err := ExtractInteractStateFromDOM(context.Background(), session.page, &evalTimeoutCounter{}, feedID); err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	request, ok := client.params.(proto.RuntimeEvaluate)
	if !ok {
		t.Fatalf("Runtime.evaluate 参数类型 = %T", client.params)
	}
	expression := request.Expression
	if !strings.HasSuffix(expression, fmt.Sprintf(`("%s")`, feedID)) {
		t.Fatalf("Runtime.evaluate 未传入精确 feedID 实参: %q", expression)
	}
	for _, required := range []string{
		"noteDetailMap[feedID]",
		`typeof interactInfo.liked !== "boolean"`,
		`typeof interactInfo.collected !== "boolean"`,
	} {
		if !strings.Contains(expression, required) {
			t.Fatalf("Runtime.evaluate expression 缺少 %q: %s", required, expression)
		}
	}
	for _, forbidden := range []string{"likeHref", "collectHref", "#like_b", "#liked", "#like"} {
		if strings.Contains(expression, forbidden) {
			t.Fatalf("Runtime.evaluate expression 不应包含旧 href 痕迹 %q: %s", forbidden, expression)
		}
	}
}

func TestExtractInteractStateFromDOMUnknownReturnsNoFeedDetail(t *testing.T) {
	client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, "")}
	session := newCurrentPageURLSession(t, client)
	liked, collected, err := ExtractInteractStateFromDOM(context.Background(), session.page, &evalTimeoutCounter{}, "feed-state-empty")
	if liked || collected {
		t.Fatalf("unknown 状态不应伪装成已互动: liked=%t collected=%t", liked, collected)
	}
	if !errors.Is(err, xerrors.ErrNoFeedDetail) {
		t.Fatalf("空结果应返回 ErrNoFeedDetail: %v", err)
	}
}

func TestExtractOpenedNoteFieldsFromDOMUnknownInteractReturnsNoFeedDetail(t *testing.T) {
	client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, "")}
	session := newCurrentPageURLSession(t, client)
	_, err := extractOpenedNoteFieldsFromDOM(context.Background(), session.page, "feed-snapshot-empty")
	if !errors.Is(err, xerrors.ErrNoFeedDetail) {
		t.Fatalf("首屏互动状态 unknown 应进入 ErrNoFeedDetail 路径: %v", err)
	}
	request, ok := client.params.(proto.RuntimeEvaluate)
	if !ok {
		t.Fatalf("Runtime.evaluate 参数类型 = %T", client.params)
	}
	expression := request.Expression
	if !strings.Contains(expression, `if (!interact) return "";`) {
		t.Fatal("首屏快照 Eval 缺少 unknown 时返回空结果的分支")
	}
	if !strings.Contains(expression, "liked: interact.liked") || !strings.Contains(expression, "collected: interact.collected") {
		t.Fatal("首屏快照互动字段应直接读取 interact 状态")
	}
	for _, fallback := range []string{
		"liked: interact ? interact.liked : false",
		"collected: interact ? interact.collected : false",
		"liked: false",
		"collected: false",
	} {
		if strings.Contains(expression, fallback) {
			t.Fatalf("首屏快照不应保留 false 回退 %q", fallback)
		}
	}
}

func TestReadFeedDetailStateUnknownInteractReturnsNoFeedDetail(t *testing.T) {
	client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, "")}
	session := newCurrentPageURLSession(t, client)
	response, err := readFeedDetailState(context.Background(), session.page, &evalTimeoutCounter{}, "feed-detail-state-empty")
	if !errors.Is(err, xerrors.ErrNoFeedDetail) {
		t.Fatalf("缺失 interactInfo 应返回 ErrNoFeedDetail: %v", err)
	}
	if response != nil {
		t.Fatalf("unknown 状态不应返回成功响应: liked=%t collected=%t", response.Note.InteractInfo.Liked, response.Note.InteractInfo.Collected)
	}

	request, ok := client.params.(proto.RuntimeEvaluate)
	if !ok {
		t.Fatalf("Runtime.evaluate 参数类型 = %T", client.params)
	}
	expression := request.Expression
	for _, required := range []string{
		"if (!interactInfo ||",
		`typeof interactInfo.liked !== "boolean"`,
		`typeof interactInfo.collected !== "boolean"`,
	} {
		if !strings.Contains(expression, required) {
			t.Fatalf("Runtime.evaluate expression 缺少 %q: %s", required, expression)
		}
	}
}

func TestCurrentPageURLUsesTargetInfo(t *testing.T) {
	client := &currentPageURLCDPClient{
		response: []byte(`{"targetInfo":{"targetId":"target-1","url":"https://www.xiaohongshu.com/explore"}}`),
	}
	session := newCurrentPageURLSession(t, client)

	got, err := session.currentPageURL(context.Background(), nil)
	if err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	if got != "https://www.xiaohongshu.com/explore" {
		t.Fatalf("URL = %q, 期望有效 TargetInfo URL", got)
	}
	if client.calls != 1 || client.method != "Target.getTargetInfo" {
		t.Fatalf("应调用一次 Target.getTargetInfo: calls=%d method=%q", client.calls, client.method)
	}
	request, ok := client.params.(proto.TargetGetTargetInfo)
	if !ok || request.TargetID != "target-1" {
		t.Fatalf("Target.getTargetInfo 参数错误: %#v", client.params)
	}
}

func TestCurrentPageURLEmptyTargetInfoOrCallError(t *testing.T) {
	wantErr := errors.New("target info call failed")
	tests := []struct {
		name     string
		response []byte
		callErr  error
		contains string
	}{
		{name: "TargetInfo为空", response: []byte(`{}`), contains: "页面信息为空"},
		{name: "调用错误", callErr: wantErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &currentPageURLCDPClient{response: tt.response, err: tt.callErr}
			session := newCurrentPageURLSession(t, client)
			_, err := session.currentPageURL(context.Background(), nil)
			if err == nil {
				t.Fatal("期望 currentPageURL 返回错误")
			}
			if tt.callErr != nil && !errors.Is(err, tt.callErr) {
				t.Fatalf("错误未原样传播: got=%v want=%v", err, tt.callErr)
			}
			if tt.contains != "" && !strings.Contains(err.Error(), tt.contains) {
				t.Fatalf("错误应包含 %q: %v", tt.contains, err)
			}
		})
	}
}

func TestCurrentPageURLPropagatesOuterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &currentPageURLCDPClient{
		response: []byte(`{"targetInfo":{"url":"https://www.xiaohongshu.com/explore"}}`),
	}
	session := newCurrentPageURLSession(t, client)

	got, err := session.currentPageURL(ctx, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("外层取消应原样传播: got=%v", err)
	}
	if got != "" {
		t.Fatalf("取消时不应返回 URL: %q", got)
	}
	if client.calls != 0 {
		t.Fatalf("已取消的外层 context 不应发起 Target 调用: calls=%d", client.calls)
	}
}

func TestWaitForNoteURLStableSuccessAfterRedirects(t *testing.T) {
	callCount := 0
	urls := []string{
		"https://xhslink.cn/o/abc123",
		"https://www.xiaohongshu.com/explore",
		"https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2",
	}
	result, err := waitForNoteURLStable(context.Background(), 5*time.Second, func(_ context.Context) (string, error) {
		defer func() { callCount++ }()
		if callCount < len(urls) {
			return urls[callCount], nil
		}
		return urls[len(urls)-1], nil
	})
	if err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	if result.NoteID != "5f4d8e7b00000000010001a2" {
		t.Fatalf("noteID = %q, 期望 5f4d8e7b00000000010001a2", result.NoteID)
	}
	if callCount < 3 {
		t.Fatalf("应轮询至少3次，实际 %d", callCount)
	}
}

func TestWaitForNoteURLStableTransientContextErrorRetries(t *testing.T) {
	callCount := 0
	result, err := waitForNoteURLStable(context.Background(), 5*time.Second, func(_ context.Context) (string, error) {
		callCount++
		if callCount == 1 {
			return "", errors.New("Execution context was destroyed")
		}
		if callCount == 2 {
			return "", errors.New("Cannot find context with specified id")
		}
		return "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2", nil
	})
	if err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	if result.NoteID != "5f4d8e7b00000000010001a2" {
		t.Fatalf("noteID = %q, 期望 5f4d8e7b00000000010001a2", result.NoteID)
	}
	if callCount != 3 {
		t.Fatalf("应轮询3次（2次瞬态+1次成功），实际 %d", callCount)
	}
}

func TestWaitForNoteURLStableStaysOnHomepageTimeout(t *testing.T) {
	_, err := waitForNoteURLStable(context.Background(), 100*time.Millisecond, func(_ context.Context) (string, error) {
		return "https://www.xiaohongshu.com/explore", nil
	})
	if err == nil {
		t.Fatal("始终首页应超时返回错误")
	}
	if !strings.Contains(err.Error(), "等待笔记URL稳定超时") {
		t.Fatalf("错误信息应包含超时提示: %v", err)
	}
}

func TestWaitForNoteURLStableTransientErrorPropagation(t *testing.T) {
	wantErr := errors.New("读取 URL 失败")
	_, err := waitForNoteURLStable(context.Background(), time.Second, func(_ context.Context) (string, error) {
		return "", wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("非 transient 错误应原样传播: %v", err)
	}
}

func TestWaitForNoteURLStableSleepCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	_, err := waitForNoteURLStable(ctx, time.Second, func(_ context.Context) (string, error) {
		return "https://www.xiaohongshu.com/explore", nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("sleep 期间取消应返回 Canceled: %v", err)
	}
}

func TestWaitForNoteURLStableCallbackBoundedByWallClock(t *testing.T) {
	started := time.Now()
	called := false
	hasDeadline := false
	_, err := waitForNoteURLStable(context.Background(), 50*time.Millisecond, func(ctx context.Context) (string, error) {
		called = true
		_, hasDeadline = ctx.Deadline()
		<-ctx.Done()
		return "https://www.xiaohongshu.com/explore/5f4d8e7b00000000010001a2", nil
	})
	if !called {
		t.Fatal("应调用 URL callback")
	}
	if !hasDeadline {
		t.Fatal("URL callback 应收到剩余预算 deadline")
	}
	if err == nil {
		t.Fatal("callback 超过剩余预算后返回成功结果时应返回错误")
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("callback 不应突破 wall-clock 预算，耗时 %v", elapsed)
	}
}

func TestClickAndWaitDoesNotRecoverAfterLocalClickDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := context.Background()
		trace := &detailWaitTrace{parent: parent, page: context.Background()}
		withTrace := context.WithValue(parent, detailWaitTraceKey{}, trace)
		scan, cancel := context.WithTimeout(withTrace, time.Second)
		defer cancel()
		clicks, waits, recoveries := 0, 0, 0
		clickFailure := context.DeadlineExceeded
		recoveredFrom, err := clickAndWaitWithRecovery(scan,
			func() error {
				clicks++
				time.Sleep(2 * time.Second)
				return clickFailure
			},
			func() error { waits++; return nil },
			func(error) bool { recoveries++; return true },
		)
		if recoveredFrom != nil || !errors.Is(err, context.DeadlineExceeded) || clicks != 1 || waits != 0 || recoveries != 0 {
			t.Fatalf("ambiguous click deadline must fail closed without confirmation: recovered=%v err=%v calls=%d/%d/%d", recoveredFrom, err, clicks, waits, recoveries)
		}
	})
}

func TestClickAndWaitDoesNotConfirmAfterParentCancellation(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	trace := &detailWaitTrace{parent: parent, page: context.Background()}
	scan := context.WithValue(parent, detailWaitTraceKey{}, trace)
	clicks, waits := 0, 0
	_, err := clickAndWaitWithRecovery(scan,
		func() error {
			clicks++
			cancel()
			return nil
		},
		func() error { waits++; return nil },
		func(error) bool { t.Fatal("parent cancellation must not enter recovery"); return true },
	)
	if !errors.Is(err, context.Canceled) || clicks != 1 || waits != 0 {
		t.Fatalf("parent cancellation must stop confirmation: err=%v calls=%d/%d", err, clicks, waits)
	}
}

func TestWaitForNoteURLStableFatalErrorImmediateFail(t *testing.T) {
	calls := 0
	_, err := waitForNoteURLStable(context.Background(), 30*time.Second, func(_ context.Context) (string, error) {
		calls++
		return "", fmt.Errorf("browser health: %w", ErrFatalRendererError)
	})
	if !IsFatalRendererError(err) {
		t.Fatalf("fatal 错误应立即返回: %v", err)
	}
	if calls != 1 {
		t.Fatalf("fatal 应只调用一次，实际 %d", calls)
	}
}

func TestWaitForNoteURLStableContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := waitForNoteURLStable(ctx, 30*time.Second, func(_ context.Context) (string, error) {
		return "https://xhslink.cn/o/abc", nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("context 取消应返回 Canceled: %v", err)
	}
}

func TestCurrentDetailProbeErrorCategories(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "parent canceled", err: context.Canceled, want: "context_canceled"},
		{name: "attempt deadline", err: context.DeadlineExceeded, want: "attempt_context_deadline"},
		{name: "local eval timeout", err: errCurrentDetailEvalTimeout, want: "eval_timeout"},
		{name: "execution context destroyed", err: errors.New("Execution context was destroyed"), want: "execution_context_destroyed"},
		{name: "other cdp error", err: errors.New("temporary probe failure"), want: "other_cdp_error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := detailProbeErrorCategory("transient_error", tt.err); got != tt.want {
				t.Fatalf("detailProbeErrorCategory() = %q, 期望 %q", got, tt.want)
			}
		})
	}
}

func TestCurrentDetailProbeRuntimeEvaluateResponseHandling(t *testing.T) {
	wantTransportErr := errors.New("transport failure")
	validJSON := `{"url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":1,"state_matched":true,"reject":"none","media_mismatch":"unknown"}`
	tests := []struct {
		name          string
		response      []byte
		callErr       error
		wantErr       error
		wantEvalError bool
		wantProbe     *currentFeedDetailProbe
	}{
		{
			name:    "transport error",
			callErr: wantTransportErr,
			wantErr: wantTransportErr,
		},
		{
			name:          "exception details",
			response:      []byte(`{"result":{"type":"undefined"},"exceptionDetails":{"text":"Uncaught","exception":{"type":"string","description":"probe failed","value":"probe failed"}}}`),
			wantEvalError: true,
		},
		{
			name:     "nil result",
			response: []byte(`{"result":null}`),
			wantErr:  errPermanentCurrentDetailProbe,
		},
		{
			name:     "invalid JSON",
			response: runtimeEvaluateStringResponse(t, "not-json"),
			wantErr:  errPermanentCurrentDetailProbe,
		},
		{
			name:     "success",
			response: runtimeEvaluateStringResponse(t, validJSON),
			wantProbe: &currentFeedDetailProbe{
				URLMatched:                true,
				VisibleDetailCount:        1,
				VisibleMatchedDetailCount: 1,
				StateMatched:              true,
				Reject:                    "none",
				MediaMismatch:             "unknown",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &currentPageURLCDPClient{response: tt.response, err: tt.callErr}
			session := newCurrentPageURLSession(t, client)
			got, err := probeCurrentFeedDetail(context.Background(), session.page, "feed-1")
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("错误 = %v, 期望 errors.Is(_, %v)", err, tt.wantErr)
			}
			if tt.callErr != nil && err != tt.callErr {
				t.Fatalf("transport error 未原样返回: got=%v want=%v", err, tt.callErr)
			}
			if tt.wantEvalError {
				var evalErr *rod.EvalError
				if !errors.As(err, &evalErr) {
					t.Fatalf("错误类型 = %T, 期望 *rod.EvalError", err)
				}
			}
			if tt.wantProbe != nil && got != *tt.wantProbe {
				t.Fatalf("probe = %#v, 期望 %#v", got, *tt.wantProbe)
			}
			if client.calls != 1 || client.method != "Runtime.evaluate" {
				t.Fatalf("Runtime.evaluate 应只调用一次: calls=%d method=%q", client.calls, client.method)
			}
		})
	}
}

func TestCurrentDetailProbeRuntimeEvaluateRequest(t *testing.T) {
	validJSON := `{"url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":1,"state_matched":true,"reject":"none","media_mismatch":"unknown"}`
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, validJSON)}
	session := newCurrentPageURLSession(t, client)

	if _, err := probeCurrentFeedDetail(ctx, session.page, "feed-1"); err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	request, ok := client.params.(proto.RuntimeEvaluate)
	if !ok {
		t.Fatalf("Runtime.evaluate 参数类型 = %T", client.params)
	}
	if request.Expression == "" {
		t.Fatal("Runtime.evaluate expression 不应为空")
	}
	if strings.Contains(request.Expression, "url: location.href") || !strings.Contains(request.Expression, "reject: detailRejectReason") {
		t.Fatal("同次 evaluate 应只返回脱敏拒绝分类，不返回原始 URL")
	}
	if !request.ReturnByValue || !request.AwaitPromise {
		t.Fatalf("Runtime.evaluate 应设置 ReturnByValue/AwaitPromise: %#v", request)
	}
	if request.Timeout <= 0 || request.Timeout > proto.RuntimeTimeDelta(15000) {
		t.Fatalf("Runtime.evaluate timeout = %v, 期望在 (0,15000] 内", request.Timeout)
	}
	if request.ContextID != 0 || request.UniqueContextID != "" {
		t.Fatalf("Runtime.evaluate 不应设置 context ID: %#v", request)
	}
	if client.ctx != ctx {
		t.Fatalf("Runtime.evaluate 未收到原始 attempt context: got=%p want=%p", client.ctx, ctx)
	}
	if client.calls != 1 || client.method != "Runtime.evaluate" {
		t.Fatalf("Runtime.evaluate 应只调用一次: calls=%d method=%q", client.calls, client.method)
	}
}

func TestCurrentDetailProbeExpressionJSONEncodesArguments(t *testing.T) {
	probeJS := `(feedID, detailSelector) => [feedID, detailSelector]`
	feedID := `feed"); throw new Error("injected")`
	detailSelector := `div[data-id="selector"]; throw new Error("injected")`
	got, err := currentDetailProbeExpression(probeJS, feedID, detailSelector)
	if err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	encodedFeedID, err := json.Marshal(feedID)
	if err != nil {
		t.Fatalf("feedID JSON 编码失败: %v", err)
	}
	encodedSelector, err := json.Marshal(detailSelector)
	if err != nil {
		t.Fatalf("selector JSON 编码失败: %v", err)
	}
	want := fmt.Sprintf("(%s)(%s, %s)", probeJS, encodedFeedID, encodedSelector)
	if got != want {
		t.Fatalf("expression = %q, 期望 %q", got, want)
	}
}

func TestCurrentDetailProbeRuntimeEvaluateContextPropagation(t *testing.T) {
	canceledCtx, cancelCanceled := context.WithCancel(context.Background())
	cancelCanceled()
	expiredCtx, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	validJSON := `{"url":"https://www.xiaohongshu.com/explore/feed-1","url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":1,"state_matched":true}`

	tests := []struct {
		name string
		ctx  context.Context
		want error
	}{
		{name: "canceled", ctx: canceledCtx, want: context.Canceled},
		{name: "deadline", ctx: expiredCtx, want: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, validJSON)}
			session := newCurrentPageURLSession(t, client)
			_, err := probeCurrentFeedDetail(tt.ctx, session.page, "feed-1")
			if !errors.Is(err, tt.want) {
				t.Fatalf("context 错误 = %v, 期望 errors.Is(_, %v)", err, tt.want)
			}
			if client.calls != 1 || client.method != "Runtime.evaluate" {
				t.Fatalf("取消/截止不应触发 Rod retry: calls=%d method=%q", client.calls, client.method)
			}
			if client.ctx != tt.ctx {
				t.Fatalf("未传播原始 context: got=%p want=%p", client.ctx, tt.ctx)
			}
		})
	}
}

func runtimeEvaluateStringResponse(t *testing.T, value string) []byte {
	t.Helper()
	response, err := json.Marshal(map[string]interface{}{
		"result": map[string]interface{}{
			"type":  "string",
			"value": value,
		},
	})
	if err != nil {
		t.Fatalf("构造 Runtime.evaluate 响应失败: %v", err)
	}
	return response
}

func TestDetailWaitTraceBeforeNormalization(t *testing.T) {
	client := &currentPageURLCDPClient{}
	page := newCurrentPageURLSession(t, client).page
	client.err, client.forceErr = errors.New("private-error"), true
	var trace detailWaitTrace
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), detailWaitTraceKey{}, &trace))
	defer cancel()
	err := waitFeedDetailVisibleWith(ctx, "private-id", page.Err,
		func(probeCtx context.Context) (currentFeedDetailProbe, error) {
			cancel()
			return probeCurrentFeedDetailWithCounter(probeCtx, &evalTimeoutCounter{}, page, "private-id")
		}, nil)
	if !errors.Is(err, context.Canceled) || len(trace.Primary) != 1 || trace.Recovery != nil || client.calls != 1 {
		t.Fatalf("err=%v trace=%+v calls=%d", err, trace, client.calls)
	}
	p := trace.Primary[0]
	if p.Probe != 1 || p.RawType != "*errors.errorString" || p.Context != "canceled" || p.Exception ||
		p.WaitLeftUS <= 0 || p.CallLeftUS <= 0 || p.CallUS < 0 || p.EvalUS < p.CallUS || p.CounterUS < 0 {
		t.Fatalf("probe=%+v", p)
	}
	if data, err := json.Marshal(trace); err != nil || strings.Contains(string(data), "private-") {
		t.Fatal("invalid or unredacted trace")
	}
}

func TestProbeCurrentFeedDetailWithCounterUsesBoundedEval(t *testing.T) {
	validJSON := `{"url":"https://www.xiaohongshu.com/explore/feed-1","url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":1,"state_matched":true}`
	client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, validJSON)}
	session := newCurrentPageURLSession(t, client)
	page := session.page.Context(context.Background())

	if _, err := probeCurrentFeedDetailWithCounter(context.Background(), &evalTimeoutCounter{}, page, "feed-1"); err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	if len(client.runtimeTimeouts) != 1 {
		t.Fatalf("Runtime.evaluate 应只调用一次: %d", len(client.runtimeTimeouts))
	}
	if timeout := client.runtimeTimeouts[0]; timeout <= 0 || timeout > proto.RuntimeTimeDelta(5000) {
		t.Fatalf("Runtime.evaluate timeout = %v, 期望在 (0,5000] 内", timeout)
	}
}

// 点赞/收藏前置校验必须同样走有界 wrapper：改回裸 probeCurrentFeedDetail 时此测试会失败。
func TestIsCurrentFeedDetailUsesBoundedEval(t *testing.T) {
	validJSON := `{"url":"https://www.xiaohongshu.com/explore/feed-1","url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":1,"state_matched":true}`
	client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, validJSON)}
	session := newCurrentPageURLSession(t, client)
	page := session.page.Context(context.Background())

	ok, err := isCurrentFeedDetail(context.Background(), page, &evalTimeoutCounter{}, "feed-1")
	if err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	if !ok {
		t.Fatal("应判定为当前笔记详情")
	}
	if len(client.runtimeTimeouts) != 1 {
		t.Fatalf("Runtime.evaluate 应只调用一次: %d", len(client.runtimeTimeouts))
	}
	if timeout := client.runtimeTimeouts[0]; timeout <= 0 || timeout > proto.RuntimeTimeDelta(5000) {
		t.Fatalf("Runtime.evaluate timeout = %v, 期望在 (0,5000] 内", timeout)
	}
}

func TestWaitFeedDetailVisibleRetriesAfterProbeTimeoutWithinBudget(t *testing.T) {
	validJSON := `{"url":"https://www.xiaohongshu.com/explore/feed-1","url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":1,"state_matched":true}`
	response := runtimeEvaluateStringResponse(t, validJSON)
	client := &currentPageURLCDPClient{}
	session := newCurrentPageURLSession(t, client)
	client.runtimeResponses = [][]byte{response, nil, response, response}
	client.runtimeBlockUntilDone = []bool{false, true}
	page := session.page.Context(context.Background())
	started := time.Now()

	if err := waitFeedDetailVisible(context.Background(), page, &evalTimeoutCounter{}, "feed-1"); err != nil {
		t.Fatalf("第二次 probe 超时后应在总预算内连续命中成功: %v", err)
	}
	if client.runtimeCall != 4 {
		t.Fatalf("匹配、超时、再连续两次命中应调用4次 probe，实际 %d", client.runtimeCall)
	}
	if elapsed := time.Since(started); elapsed >= feedDetailVisibleWaitBudget {
		t.Fatalf("连续命中不应突破15s总预算，耗时 %v", elapsed)
	}
	for i, timeout := range client.runtimeTimeouts {
		if timeout <= 0 || timeout > proto.RuntimeTimeDelta(5000) {
			t.Fatalf("第%d次 Runtime.evaluate timeout = %v，超出5s级边界", i+1, timeout)
		}
	}
}

func TestOpenNoteRejectsOtherVisibleDetailBeforeCardActions(t *testing.T) {
	probeJSON := `{"url":"https://www.xiaohongshu.com/search_result?keyword=test","url_matched":false,"visible_detail_count":1,"visible_matched_detail_count":0,"state_matched":false}`
	client := &currentPageURLCDPClient{response: runtimeEvaluateStringResponse(t, probeJSON)}
	pageSession := newCurrentPageURLSession(t, client)
	page := pageSession.page.Context(context.Background())
	opToken := make(chan struct{}, 1)
	opToken <- struct{}{}
	session := &BrowseSession{
		id:              "session-1",
		opToken:         opToken,
		closedCh:        make(chan struct{}),
		page:            page,
		timeout:         time.Minute,
		expiresAt:       time.Now().Add(time.Minute),
		results:         map[string]Feed{"0": {ID: "feed-target", XsecToken: "token"}},
		nextResultIndex: 1,
	}
	t.Cleanup(session.Close)

	_, err := session.OpenNote(context.Background(), "0", "", "")
	if err == nil {
		t.Fatal("其他笔记详情可见时应拒绝打开目标卡片")
	}
	if !strings.Contains(err.Error(), "当前处于其他笔记详情") || !strings.Contains(err.Error(), "go_back") {
		t.Fatalf("错误应提示当前处于其他笔记详情并先 go_back: %v", err)
	}
	if client.calls != 1 || client.method != "Runtime.evaluate" {
		t.Fatalf("拒绝后不应调用 ScrollIntoView/ClickPoint: calls=%d method=%q", client.calls, client.method)
	}
	// 预探针必须走 5 秒有界 wrapper：改回裸 probeCurrentFeedDetail 时此断言会失败
	if len(client.runtimeTimeouts) != 1 {
		t.Fatalf("预探针应只记录一次 Runtime.evaluate timeout: %d", len(client.runtimeTimeouts))
	}
	if timeout := client.runtimeTimeouts[0]; timeout <= 0 || timeout > proto.RuntimeTimeDelta(5000) {
		t.Fatalf("预探针 Runtime.evaluate timeout = %v, 期望在 (0,5000] 内", timeout)
	}
}

func TestWaitFeedDetailVisibleMatched(t *testing.T) {
	matched := currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true}
	calls := 0
	sleeps := 0
	activeProbes := 0
	maxActiveProbes := 0
	err := waitFeedDetailVisibleWith(
		context.Background(),
		"feed-1",
		func() error { return nil },
		func(probeCtx context.Context) (currentFeedDetailProbe, error) {
			calls++
			activeProbes++
			if activeProbes > maxActiveProbes {
				maxActiveProbes = activeProbes
			}
			defer func() { activeProbes-- }()
			timer := time.NewTimer(2100 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-probeCtx.Done():
				t.Fatalf("总预算内 probe 不应被取消: %v", probeCtx.Err())
			case <-timer.C:
			}
			if err := probeCtx.Err(); err != nil {
				t.Fatalf("总预算内 probe 返回前不应取消: %v", err)
			}
			return matched, nil
		},
		func(_ context.Context, min, max time.Duration) error {
			sleeps++
			if min != 300*time.Millisecond || max != 500*time.Millisecond {
				t.Fatalf("SleepRandom 区间错误: min=%v max=%v", min, max)
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	if calls != 2 {
		t.Fatalf("probe 调用次数 = %d, 期望 2", calls)
	}
	if sleeps != 1 {
		t.Fatalf("首次 matched 后应等待第二次确认: %d", sleeps)
	}
	if maxActiveProbes != 1 {
		t.Fatalf("同一时刻应至多一个 probe: max=%d", maxActiveProbes)
	}
}

func TestWaitFeedDetailVisibleResetsMatchedSamples(t *testing.T) {
	probes := []currentFeedDetailProbe{
		{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true},
		{},
		{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true},
		{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true},
	}
	calls := 0
	err := waitFeedDetailVisibleWith(
		context.Background(),
		"feed-1",
		func() error { return nil },
		func(context.Context) (currentFeedDetailProbe, error) {
			probe := probes[calls]
			calls++
			return probe, nil
		},
		func(context.Context, time.Duration, time.Duration) error { return nil },
	)
	if err != nil {
		t.Fatalf("不期望错误: %v", err)
	}
	if calls != 4 {
		t.Fatalf("中间 unmatched 后应重新累计，probe 调用次数 = %d, 期望 4", calls)
	}
}

func TestWaitFeedDetailVisibleTerminalErrors(t *testing.T) {
	fatalErr := fmt.Errorf("renderer: %w", ErrFatalRendererError)
	tests := []struct {
		name     string
		probeErr error
		wantErr  error
	}{
		{name: "fatal", probeErr: fatalErr, wantErr: ErrFatalRendererError},
		{name: "permanent", probeErr: errPermanentCurrentDetailProbe, wantErr: errPermanentCurrentDetailProbe},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			sleeps := 0
			err := waitFeedDetailVisibleWith(
				context.Background(),
				"feed-1",
				func() error { return nil },
				func(context.Context) (currentFeedDetailProbe, error) {
					calls++
					return currentFeedDetailProbe{}, tt.probeErr
				},
				func(context.Context, time.Duration, time.Duration) error {
					sleeps++
					return nil
				},
			)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("错误 = %v, 期望 errors.Is(_, %v)", err, tt.wantErr)
			}
			if calls != 1 {
				t.Fatalf("probe 调用次数 = %d, 期望 1", calls)
			}
			if sleeps != 0 {
				t.Fatalf("terminal probe 错误不应 sleep: %d", sleeps)
			}
		})
	}
}

func TestWaitFeedDetailVisibleKeeps15SecondBudget(t *testing.T) {
	if feedDetailVisibleWaitBudget != 15*time.Second {
		t.Fatalf("feedDetailVisibleWaitBudget = %v, 期望 15s", feedDetailVisibleWaitBudget)
	}
	started := time.Now()
	var probeDeadline time.Time
	var waitDeadline time.Time
	probeDeadlineOK := false
	waitDeadlineOK := false
	err := waitFeedDetailVisibleWith(
		context.Background(),
		"feed-1",
		func() error { return nil },
		func(ctx context.Context) (currentFeedDetailProbe, error) {
			probeDeadline, probeDeadlineOK = ctx.Deadline()
			return currentFeedDetailProbe{}, nil
		},
		func(ctx context.Context, _, _ time.Duration) error {
			waitDeadline, waitDeadlineOK = ctx.Deadline()
			return errPermanentCurrentDetailProbe
		},
	)
	if !errors.Is(err, errPermanentCurrentDetailProbe) {
		t.Fatalf("应保留 sleep seam 错误: %v", err)
	}
	if !probeDeadlineOK || !waitDeadlineOK {
		t.Fatal("probe 和 sleep context 都应带 deadline")
	}
	if probeDeadline.Before(started.Add(14*time.Second)) || probeDeadline.After(started.Add(16*time.Second)) {
		t.Fatalf("probe deadline 不符合 15s 总预算: started=%v deadline=%v", started, probeDeadline)
	}
	if waitDeadline.Before(started.Add(14*time.Second)) || waitDeadline.After(started.Add(16*time.Second)) {
		t.Fatalf("wait context deadline 不符合 15s 总预算: started=%v deadline=%v", started, waitDeadline)
	}
	if !probeDeadline.Equal(waitDeadline) {
		t.Fatalf("probe 应使用 wait context deadline: probe=%v wait=%v", probeDeadline, waitDeadline)
	}
}

func TestWaitFeedDetailVisibleContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{}, 1)
	sleepErr := errors.New("sleep should not be called")
	done := make(chan error, 1)
	go func() {
		done <- waitFeedDetailVisibleWith(
			ctx,
			"feed-1",
			func() error { return nil },
			func(probeCtx context.Context) (currentFeedDetailProbe, error) {
				select {
				case started <- struct{}{}:
				default:
				}
				<-probeCtx.Done()
				return currentFeedDetailProbe{}, probeCtx.Err()
			},
			func(context.Context, time.Duration, time.Duration) error {
				return sleepErr
			},
		)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("probe 未启动")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("外层取消应立即返回 Canceled: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("外层取消后未立即返回")
	}
}

func TestWaitFeedDetailVisibleDoesNotOversleepDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	parentDeadline, _ := ctx.Deadline()
	probeDeadline := time.Time{}
	probeDeadlineOK := false
	sleeps := 0
	err := waitFeedDetailVisibleWith(
		ctx,
		"feed-1",
		func() error { return nil },
		func(probeCtx context.Context) (currentFeedDetailProbe, error) {
			probeDeadline, probeDeadlineOK = probeCtx.Deadline()
			return currentFeedDetailProbe{}, nil
		},
		func(sleepCtx context.Context, min, max time.Duration) error {
			sleeps++
			if min != 300*time.Millisecond || max != 500*time.Millisecond {
				t.Fatalf("SleepRandom 区间错误: min=%v max=%v", min, max)
			}
			timer := time.NewTimer(max)
			defer timer.Stop()
			select {
			case <-sleepCtx.Done():
				return sleepCtx.Err()
			case <-timer.C:
				t.Fatal("deadline 后仍等待完整的 SleepRandom 区间")
				return nil
			}
		},
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应返回 context deadline 错误: %v", err)
	}
	if !probeDeadlineOK {
		t.Fatal("probe context 应带总 deadline")
	}
	if probeDeadline.After(parentDeadline) {
		t.Fatalf("probe deadline 不应越过外层 deadline: probe=%v parent=%v", probeDeadline, parentDeadline)
	}
	if sleeps == 0 {
		t.Fatal("deadline 边界测试必须实际进入 sleep seam")
	}
	if sleeps != 1 {
		t.Fatalf("deadline 后不应重复 sleep: %d", sleeps)
	}
}

func TestNormalizeCurrentDetailProbeError(t *testing.T) {
	expiredCtx, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()
	canceledCtx, canceledCancel := context.WithCancel(context.Background())
	canceledCancel()
	rawEvalDeadline := errors.New("local eval deadline exceeded")
	fatalErr := fmt.Errorf("renderer failed: %w", ErrFatalRendererError)

	tests := []struct {
		name      string
		ctx       context.Context
		err       error
		want      error
		wantExact error
	}{
		{name: "live parent with raw local deadline", ctx: context.Background(), err: rawEvalDeadline, want: errCurrentDetailEvalTimeout},
		{name: "expired parent with raw deadline", ctx: expiredCtx, err: rawEvalDeadline, want: expiredCtx.Err(), wantExact: expiredCtx.Err()},
		{name: "canceled parent", ctx: canceledCtx, err: rawEvalDeadline, want: context.Canceled},
		{name: "fatal sentinel", ctx: expiredCtx, err: fatalErr, want: ErrFatalRendererError, wantExact: fatalErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeCurrentDetailProbeError(tt.ctx, tt.err)
			if !errors.Is(got, tt.want) {
				t.Fatalf("normalizeCurrentDetailProbeError() = %v, 期望 errors.Is(_, %v)", got, tt.want)
			}
			if tt.wantExact != nil && got != tt.wantExact {
				t.Fatalf("normalizeCurrentDetailProbeError() 未原样传播错误: got=%v want=%v", got, tt.wantExact)
			}
		})
	}

	normalized := normalizeCurrentDetailProbeError(context.Background(), rawEvalDeadline)
	if !errors.Is(normalized, errCurrentDetailEvalTimeout) {
		t.Fatalf("局部 Eval 超时应归一化为专用 sentinel: %v", normalized)
	}
	if errors.Is(normalized, context.DeadlineExceeded) {
		t.Fatal("局部 Eval 超时不得泄漏为 parent context deadline")
	}
	if !isTransientCurrentDetailProbeError(normalized) {
		t.Fatal("本地 Eval 超时应为瞬态错误")
	}
}

func TestNormalizeCurrentDetailProbeErrorClassifiesAttemptDeadlineAndOtherCDP(t *testing.T) {
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	cases := []struct {
		name     string
		ctx      context.Context
		cause    error
		category string
	}{
		{name: "attempt deadline", ctx: expiredCtx, cause: context.DeadlineExceeded, category: "attempt_context_deadline"},
		{name: "other cdp error", ctx: context.Background(), cause: errors.New("protocol error"), category: "other_cdp_error"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			normalized := normalizeCurrentDetailProbeError(tt.ctx, tt.cause)
			if !errors.Is(normalized, tt.cause) {
				t.Fatalf("分类包装不得改变 errors.Is: %v", normalized)
			}
			if got := detailProbeErrorCategory("transient_error", normalized); got != tt.category {
				t.Fatalf("分类 = %q, 期望 %q", got, tt.category)
			}
		})
	}
}

func TestDetailVisibilityErrorChain(t *testing.T) {
	tests := []struct {
		name  string
		cause error
	}{
		{name: "local eval timeout", cause: errCurrentDetailEvalTimeout},
		{name: "parent deadline", cause: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := newDetailVisibilityError("transient_error", tt.cause)
			if !errors.Is(err, tt.cause) {
				t.Fatalf("DetailVisibilityError 未通过 errors.Is 传播 cause: %v", err)
			}
			visibility, ok := err.(*DetailVisibilityError)
			if !ok {
				t.Fatalf("错误类型 = %T, 期望 *DetailVisibilityError", err)
			}
			if visibility.Unwrap() != tt.cause {
				t.Fatalf("Unwrap() = %v, 期望 %v", visibility.Unwrap(), tt.cause)
			}
		})
	}
}

func TestDetailVisibilityDiagnosticDoesNotExposeRawProbeError(t *testing.T) {
	rawErr := errors.New("Runtime.evaluate timeout: https://www.xiaohongshu.com/explore/secret-note?xsec_token=secret-token")
	err := newDetailVisibilityError("transient_error", rawErr)
	visibility, ok := err.(*DetailVisibilityError)
	if !ok {
		t.Fatalf("错误类型 = %T, 期望 *DetailVisibilityError", err)
	}
	diagnostic := visibility.Diagnostic()
	if !strings.Contains(diagnostic, "probe_error=eval_timeout") {
		t.Fatalf("诊断缺少 Eval 超时分类: %q", diagnostic)
	}
	for _, secret := range []string{"https://www.xiaohongshu.com/explore/secret-note", "secret-note", "secret-token", "Runtime.evaluate"} {
		if strings.Contains(diagnostic, secret) {
			t.Fatalf("诊断泄露敏感内容 %q: %q", secret, diagnostic)
		}
	}
}

func TestDetailVisibilityWaitDiagnosticPreservesPhaseAndLastSample(t *testing.T) {
	sample := currentFeedDetailProbe{
		URLMatched:                false,
		VisibleDetailCount:        1,
		VisibleMatchedDetailCount: 0,
		StateMatched:              true,
		Reject:                    "media",
		DescMismatch:              "dom_empty",
		MediaMismatch:             "scheme_only",
	}
	primaryErr := newDetailVisibilityWaitError("primary", "transient_error", errCurrentDetailEvalTimeout, 3, 2, &sample)
	var primary *DetailVisibilityError
	if !errors.As(primaryErr, &primary) {
		t.Fatalf("主等待错误类型 = %T", primaryErr)
	}
	diagnostic := primary.Diagnostic()
	for _, expected := range []string{"phase=primary", "probe_terminal=transient_error", "probe_error=eval_timeout", "probes=3", "valid_samples=2", "last_valid_sample=present", "last_reject=media", "media_mismatch=scheme_only"} {
		if !strings.Contains(diagnostic, expected) {
			t.Fatalf("诊断缺少 %q: %q", expected, diagnostic)
		}
	}

	recoveryErr := newDetailVisibilityWaitError("recovery", "transient_error", errCurrentDetailEvalTimeout, 2, 0, nil)
	var recovery *DetailVisibilityError
	if !errors.As(recoveryErr, &recovery) {
		t.Fatalf("恢复错误类型 = %T", recoveryErr)
	}
	recoveryDiagnostic := recovery.Diagnostic()
	if strings.Contains(diagnostic+recoveryDiagnostic, "desc_mismatch=") {
		t.Fatal("非正文拒绝或无样本不得输出正文分类")
	}
	sample.Reject = "desc"
	for _, reason := range []string{"", "private text"} {
		sample.DescMismatch = reason
		got := newDetailVisibilityWaitError("recovery", "unmatched", nil, 1, 1, &sample).(*DetailVisibilityError).Diagnostic()
		if !strings.Contains(got, "desc_mismatch=unknown") || strings.Contains(got, "private text") {
			t.Fatal("缺失或非法正文分类必须脱敏")
		}
	}
	for _, expected := range []string{"phase=recovery", "valid_samples=0", "last_valid_sample=none"} {
		if !strings.Contains(recoveryDiagnostic, expected) {
			t.Fatalf("无样本诊断缺少 %q: %q", expected, recoveryDiagnostic)
		}
	}
}

// TestGuidanceMatrixAcrossSessionStates 锁定「下一步工具」契约：
// 同一份会话状态只由 guidanceLocked 翻译成工具指引，且绝不推荐当前状态不允许的工具。
func TestGuidanceMatrixAcrossSessionStates(t *testing.T) {
	homeResults := map[string]Feed{}
	searchResults := map[string]Feed{
		"0": {ID: "feed-0", NoteCard: NoteCard{DisplayTitle: "t0"}},
		"1": {ID: "feed-1", NoteCard: NoteCard{DisplayTitle: "t1"}},
	}
	cases := []struct {
		name          string
		session       *BrowseSession
		ready         bool
		mismatch      bool
		wantTool      string
		wantArgKeys   map[string]string
		wantAvailable []string
		notAvailable  []string
		excludeTool   string
	}{
		{
			name:          "首页无结果推荐搜索",
			session:       &BrowseSession{id: "s-1", results: homeResults},
			ready:         true,
			wantTool:      "search_feeds",
			wantArgKeys:   map[string]string{"session_id": "s-1"},
			wantAvailable: []string{"get_page_state", "search_feeds", "list_feeds", "get_unread_count", "list_notifications", "close_page"},
			notAvailable:  []string{"open_note", "like_feed", "comment_feed"},
		},
		{
			name:          "有未读搜索结果推荐打开具体 result_ref",
			session:       &BrowseSession{id: "s-2", results: searchResults, nextResultIndex: 2, seenNotes: map[string]bool{"feed-0": true}},
			ready:         true,
			wantTool:      "open_note",
			wantArgKeys:   map[string]string{"session_id": "s-2", "result_ref": "1"},
			wantAvailable: []string{"open_note", "get_page_state", "search_feeds"},
			notAvailable:  []string{"like_feed", "get_note_detail", "go_back"},
		},
		{
			name:          "全部已读时仍给出可打开的 result_ref",
			session:       &BrowseSession{id: "s-3", results: searchResults, nextResultIndex: 2, seenNotes: map[string]bool{"feed-0": true, "feed-1": true}},
			ready:         true,
			wantTool:      "open_note",
			wantArgKeys:   map[string]string{"result_ref": "0"},
			wantAvailable: []string{"open_note"},
		},
		{
			name:          "已读笔记推荐继续读评论并暴露互动工具",
			session:       &BrowseSession{id: "s-4", results: searchResults, nextResultIndex: 2, opened: true, read: true, currentFeedID: "feed-0"},
			ready:         true,
			wantTool:      "get_note_detail",
			wantArgKeys:   map[string]string{"session_id": "s-4"},
			wantAvailable: []string{"get_note_detail", "like_feed", "favorite_feed", "comment_feed", "reply_comment_in_feed", "go_back"},
			notAvailable:  []string{"open_note"},
		},
		{
			name:          "打开但未读完推荐返回",
			session:       &BrowseSession{id: "s-5", opened: true, currentFeedID: "feed-0"},
			ready:         true,
			wantTool:      "go_back",
			wantArgKeys:   map[string]string{"session_id": "s-5"},
			wantAvailable: []string{"go_back"},
			notAvailable:  []string{"like_feed", "get_note_detail"},
		},
		{
			name: "通知页有可写条目推荐回复并带 notification_ref",
			session: &BrowseSession{
				id: "s-6",
				notification: browseNotificationState{
					active:  true,
					targets: map[string]notificationTarget{"n-1": {}},
					items: []NotificationItem{
						{NotificationRef: "n-0", Actionable: false},
						{NotificationRef: "n-1", Actionable: true, From: NotificationUser{Nickname: "青史拾页"}},
					},
				},
			},
			ready:         true,
			wantTool:      "reply_notification",
			wantArgKeys:   map[string]string{"session_id": "s-6", "notification_ref": "n-1"},
			wantAvailable: []string{"like_notification", "reply_notification", "list_notifications", "go_back"},
			notAvailable:  []string{"open_note", "search_feeds", "like_feed"},
		},
		{
			name: "通知页无可写条目推荐刷新列表",
			session: &BrowseSession{
				id:           "s-7",
				notification: browseNotificationState{active: true},
			},
			ready:         true,
			wantTool:      "list_notifications",
			wantArgKeys:   map[string]string{"session_id": "s-7", "tab": "mentions"},
			wantAvailable: []string{"get_page_state", "list_notifications"},
			notAvailable:  []string{"like_notification", "reply_notification", "open_note"},
		},
		{
			name:          "页面未就绪只允许确认状态或关闭",
			session:       &BrowseSession{id: "s-8", results: searchResults, nextResultIndex: 2},
			ready:         false,
			wantTool:      "get_page_state",
			wantArgKeys:   map[string]string{"session_id": "s-8"},
			wantAvailable: []string{"get_page_state", "close_page"},
			notAvailable:  []string{"open_note", "search_feeds", "like_feed"},
		},
		{
			name:          "状态不一致时禁用详情工具",
			session:       &BrowseSession{id: "s-9", opened: true, read: true, currentFeedID: "feed-0", results: searchResults, nextResultIndex: 2},
			ready:         false,
			mismatch:      true,
			wantTool:      "open_note",
			wantArgKeys:   map[string]string{"session_id": "s-9", "result_ref": "0"},
			wantAvailable: []string{"open_note", "get_page_state", "search_feeds", "close_page"},
			notAvailable:  []string{"like_feed", "get_note_detail", "go_back", "comment_feed"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guidance := tc.session.guidanceLocked(guidanceQuery{Ready: tc.ready, Mismatch: tc.mismatch, ExcludeTool: tc.excludeTool}, tc.session.semanticResultsLocked())
			if guidance.NextStep == nil {
				t.Fatal("next_step 不能为空")
			}
			if guidance.NextStep.Tool != tc.wantTool {
				t.Fatalf("next_step.tool = %q, 期望 %q", guidance.NextStep.Tool, tc.wantTool)
			}
			if guidance.NextStep.Reason == "" {
				t.Fatal("next_step.reason 不能为空")
			}
			for key, want := range tc.wantArgKeys {
				got, ok := guidance.NextStep.Args[key]
				if !ok || got != want {
					t.Fatalf("next_step.args[%s] = %v, 期望 %q（args=%v）", key, got, want, guidance.NextStep.Args)
				}
			}
			if tc.wantTool != "start_page" {
				if _, ok := guidance.NextStep.Args["session_id"]; !ok {
					t.Fatalf("session 工具的 next_step 必须带 session_id: %v", guidance.NextStep.Args)
				}
			}
			if tc.session.id != "" {
				has := func(list []string, tool string) bool {
					for _, item := range list {
						if item == tool {
							return true
						}
					}
					return false
				}
				for _, tool := range tc.wantAvailable {
					if !has(guidance.AvailableTools, tool) {
						t.Fatalf("available_tools 应包含 %s: %v", tool, guidance.AvailableTools)
					}
				}
				for _, tool := range tc.notAvailable {
					if has(guidance.AvailableTools, tool) {
						t.Fatalf("available_tools 不得包含 %s: %v", tool, guidance.AvailableTools)
					}
				}
				if has(guidance.AvailableTools, guidance.NextStep.Tool) == false {
					t.Fatalf("next_step.tool=%s 必须在 available_tools 内: %v", guidance.NextStep.Tool, guidance.AvailableTools)
				}
			}
		})
	}
}

// TestGuidancePrefersPaginationContinuationOverDeadEnd 覆盖「评论没读完却被推成 go_back」的回归：
// Continue 非 nil 时必须原样采用（同一个工具 + 新 cursor）——续页是推进，不受 ExcludeTool 排除；
// 但页面未就绪、状态不一致、通知页都不采用它。
func TestGuidancePrefersPaginationContinuationOverDeadEnd(t *testing.T) {
	continuation := &NextStep{
		Tool:   "get_note_detail",
		Args:   NextStepArgs(map[string]any{"session_id": "s-cont", "cursor": "cc_next", "max_items": 50}),
		Reason: "评论还没读完（complete=false），继续读下一批",
	}
	readSession := func() *BrowseSession {
		return &BrowseSession{id: "s-cont", opened: true, read: true, commentsComplete: true, currentFeedID: "feed-0"}
	}
	hasTool := func(list []string, tool string) bool {
		for _, item := range list {
			if item == tool {
				return true
			}
		}
		return false
	}

	t.Run("没读完就继续读同一个工具", func(t *testing.T) {
		guidance := readSession().guidanceLocked(guidanceQuery{Ready: true, ExcludeTool: "get_note_detail", Continue: continuation}, nil)
		if guidance.NextStep == nil || guidance.NextStep.Tool != "get_note_detail" {
			t.Fatalf("next_step.tool = %v, 期望 get_note_detail", guidance.NextStep)
		}
		if got := guidance.NextStep.Args["cursor"]; got != "cc_next" {
			t.Fatalf("next_step.args[cursor] = %v, 期望 cc_next", got)
		}
		if !hasTool(guidance.AvailableTools, "get_note_detail") {
			t.Fatalf("available_tools 应包含 get_note_detail: %v", guidance.AvailableTools)
		}
	})

	t.Run("没有续页信息时仍是 go_back", func(t *testing.T) {
		guidance := readSession().guidanceLocked(guidanceQuery{Ready: true, ExcludeTool: "get_note_detail"}, nil)
		if guidance.NextStep == nil || guidance.NextStep.Tool != "go_back" {
			t.Fatalf("next_step.tool = %v, 期望 go_back", guidance.NextStep)
		}
		if guidance.NextStep.Reason != "评论已全部读取，可返回列表" {
			t.Fatalf("next_step.reason = %q, 期望完成态文案", guidance.NextStep.Reason)
		}
	})

	t.Run("页面未就绪不续页", func(t *testing.T) {
		guidance := readSession().guidanceLocked(guidanceQuery{Ready: false, Continue: continuation}, nil)
		if guidance.NextStep == nil || guidance.NextStep.Tool != "get_page_state" {
			t.Fatalf("next_step.tool = %v, 期望 get_page_state", guidance.NextStep)
		}
	})

	t.Run("状态不一致不续页", func(t *testing.T) {
		guidance := readSession().guidanceLocked(guidanceQuery{Ready: false, Mismatch: true, Continue: continuation}, nil)
		if guidance.NextStep == nil || guidance.NextStep.Tool == "get_note_detail" {
			t.Fatalf("状态不一致时不得续页: %v", guidance.NextStep)
		}
	})

	t.Run("通知页优先处理条目而不是续页", func(t *testing.T) {
		session := &BrowseSession{id: "s-notif", notification: browseNotificationState{active: true}}
		guidance := session.guidanceLocked(guidanceQuery{Ready: true, Continue: continuation}, nil)
		if guidance.NextStep == nil || guidance.NextStep.Tool == "get_note_detail" {
			t.Fatalf("通知页不应被续页覆盖: %v", guidance.NextStep)
		}
	})
}

// TestReplyNotificationClearsActionableForGuidance 回复过的通知条目不再进入 next_step，
// 否则调用方会被指引回同一条通知重复回复。
func TestReplyNotificationClearsActionableForGuidance(t *testing.T) {
	session := &BrowseSession{
		id: "s-reply",
		notification: browseNotificationState{
			active: true,
			items: []NotificationItem{
				{NotificationRef: "n-1", Actionable: true, From: NotificationUser{Nickname: "甲"}},
				{NotificationRef: "n-2", Actionable: true, From: NotificationUser{Nickname: "乙"}},
			},
			targets: map[string]notificationTarget{"n-1": {}, "n-2": {}},
		},
	}
	session.mu.Lock()
	for i := range session.notification.items {
		if session.notification.items[i].NotificationRef == "n-1" {
			session.notification.items[i].Actionable = false
		}
	}
	guidance := session.guidanceLocked(guidanceQuery{Ready: true}, session.semanticResultsLocked())
	session.mu.Unlock()
	if guidance.NextStep == nil || guidance.NextStep.Tool != "reply_notification" {
		t.Fatalf("应继续推荐回复剩余条目: %+v", guidance.NextStep)
	}
	if got := guidance.NextStep.Args["notification_ref"]; got != "n-2" {
		t.Fatalf("应推荐未被回复的 n-2: %v", guidance.NextStep.Args)
	}
}

// TestGuidanceNeverRecommendsTheToolJustCalled 刚调用过的工具不再被推荐，
// 避免「读完评论又让你读评论」这类原地打转的调用。
func TestGuidanceNeverRecommendsTheToolJustCalled(t *testing.T) {
	session := &BrowseSession{
		id: "s-exclude", results: map[string]Feed{"0": {ID: "feed-0"}}, nextResultIndex: 1,
		opened: true, read: true, currentFeedID: "feed-0",
	}
	first := session.Guidance("", nil)
	if first.NextStep == nil || first.NextStep.Tool != "get_note_detail" {
		t.Fatalf("默认应推荐继续读评论: %+v", first.NextStep)
	}
	after := session.Guidance("get_note_detail", nil)
	if after.NextStep == nil || after.NextStep.Tool != "go_back" {
		t.Fatalf("刚读完评论后应改推 go_back: %+v", after.NextStep)
	}
	if after.NextStep.Args["session_id"] != "s-exclude" {
		t.Fatalf("go_back 指引应带 session_id: %v", after.NextStep.Args)
	}

	searched := &BrowseSession{id: "s-exclude2"}
	repeat := searched.Guidance("search_feeds", nil)
	if repeat.NextStep == nil || repeat.NextStep.Tool != "search_feeds" {
		t.Fatalf("无结果时没有别的候选，仍应推荐 search_feeds: %+v", repeat.NextStep)
	}
}

func TestCardWaitPageDeadlineAfterRecoveryProbe(t *testing.T) {
	match := runtimeFeedDetailResponse(t, "", true, 1, 1)
	client := &currentPageURLCDPClient{
		runtimeResponses: [][]byte{nil, nil, match, nil, runtimeFeedDetailResponse(t, "", true, 2, 1)},
		runtimeDelays:    []time.Duration{6 * time.Second, 6 * time.Second, 2800 * time.Millisecond, 2190 * time.Millisecond, 2190 * time.Millisecond},
	}
	session := newCurrentPageURLSession(t, client)
	synctest.Test(t, func(t *testing.T) {
		var trace detailWaitTrace
		ctx := context.WithValue(context.Background(), detailWaitTraceKey{}, &trace)
		page := session.page.Context(ctx).Timeout(17300 * time.Millisecond)
		a := NewNoteOpenActionWithState(page, nil)
		a.slowCardRecovery = true
		counter := &evalTimeoutCounter{}
		clicks := 0
		_, err := clickAndWaitWithRecovery(nil,
			func() error { clicks++; return nil },
			func() error { return waitFeedDetailVisible(ctx, page, counter, "feed-1") },
			func(err error) bool { return a.recoverOpenAttempt(ctx, page, counter, "feed-1", err) },
		)
		var primary *DetailVisibilityError
		if clicks != 1 || !errors.As(err, &primary) || primary.phase != "primary" || primary.validSamples != 1 ||
			a.recoveryProbeErr != context.DeadlineExceeded || len(trace.Primary) != 4 || len(trace.Recovery) != 1 {
			t.Fatalf("clicks=%d err=%v recovery=%v trace=%+v", clicks, err, a.recoveryProbeErr, trace)
		}
		p3, p4, r1 := trace.Primary[2], trace.Primary[3], trace.Recovery[0]
		if p3.StrictMatched == nil || !*p3.StrictMatched || p4.StrictMatched != nil || r1.StrictMatched == nil || *r1.StrictMatched ||
			p4.PageLeftUS == nil || *p4.PageLeftUS != p4.WaitLeftUS+2300000 || r1.PageLeftUS == nil || *r1.PageLeftUS != 2300000 ||
			p4.ParentLeftUS != nil || r1.ParentLeftUS != nil || trace.PrimaryExitReason != "wait_deadline" || trace.RecoveryExitReason != "page_deadline" {
			t.Fatalf("trace=%+v", trace)
		}
	})
}

type cancelOnSecondMatch struct {
	context.Context
	trace  *detailWaitTrace
	cancel context.CancelFunc
}

func (c cancelOnSecondMatch) Err() error {
	if samples := c.trace.Primary; len(samples) == 2 && samples[1].StrictMatched != nil && *samples[1].StrictMatched {
		c.cancel()
	} else if recovery := c.trace.Recovery; len(recovery) == 1 && recovery[0].CounterUS >= 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestCardConfirmationClock(t *testing.T) {
	const ms = time.Millisecond
	for _, name := range []string{
		"shared", "primary", "ordinary", "slow", "reserve", "ordinary blocked", "slow blocked",
		"page deadline", "page cancel", "page sleep", "page recovery", "page second match",
		"parent cancel", "parent primary", "parent ordinary", "parent deadline", "parent after probe",
		"click timeout", "click error", "click canceled", "click deadline",
	} {
		t.Run(name, func(t *testing.T) {
			match := runtimeFeedDetailResponse(t, "", true, 1, 1)
			client := &currentPageURLCDPClient{
				runtimeResponses: [][]byte{nil, nil, match, match, match},
				runtimeDelays:    []time.Duration{6000 * ms, 6000 * ms, 500 * ms, 500 * ms, 500 * ms},
			}
			session := newCurrentPageURLSession(t, client)
			synctest.Test(t, func(t *testing.T) {
				var trace detailWaitTrace
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx = context.WithValue(ctx, detailWaitTraceKey{}, &trace)
				pageCtx, closePage := context.WithCancel(t.Context())
				defer closePage()
				primary, recovery, exit := 4, 0, "matched"
				var clickErr, wantErr error
				var recoveryExit string
				prepareTime := 53778 * ms
				slow := false
				switch name {
				case "shared":
					primary, exit = 2, "page_deadline"
				case "ordinary blocked", "slow blocked":
					prepareTime = 59999 * ms
					for i := range client.runtimeDelays {
						client.runtimeDelays[i] = 20 * time.Second
					}
					primary, recovery, exit = 3, 1, "wait_deadline"
					if name == "ordinary blocked" {
						var stop context.CancelFunc
						ctx, stop = context.WithTimeout(ctx, 150*time.Second)
						defer stop()
					} else {
						slow, recovery = true, 2
					}
				case "ordinary", "slow", "reserve", "parent cancel", "parent ordinary", "page recovery", "parent after probe":
					slow = name == "slow" || name == "parent cancel" || name == "page recovery" || name == "parent after probe"
					client.runtimeDelays[2] = 6000 * ms
					if name == "reserve" {
						var cancelParent context.CancelFunc
						ctx, cancelParent = context.WithTimeout(ctx, 146*time.Second)
						defer cancelParent()
					}
					if name == "ordinary" || name == "parent ordinary" {
						client.runtimeResponses[0], client.runtimeDelays[0] = runtimeFeedDetailResponse(t, "", false, 1, 1), 4900*ms
					}
					if name == "slow" {
						var cancelPage context.CancelFunc
						pageCtx, cancelPage = context.WithTimeout(pageCtx, 80*time.Second)
						defer cancelPage()
					}
					primary, recovery, exit = 3, 2, "wait_deadline"
					if name == "parent cancel" || name == "parent ordinary" {
						time.AfterFunc(69000*ms, cancel)
						recovery, recoveryExit, wantErr = 1, "parent_canceled", context.Canceled
					} else if name == "parent after probe" {
						pageCtx = cancelOnSecondMatch{pageCtx, &trace, cancel}
						recovery, recoveryExit, wantErr = 1, "parent_canceled", context.Canceled
					} else if name == "page recovery" {
						time.AfterFunc(69000*ms, closePage)
						recovery, recoveryExit, wantErr = 1, "page_canceled", context.Canceled
					}
				case "parent primary":
					time.AfterFunc(55000*ms, cancel)
					primary, exit, wantErr = 1, "parent_canceled", context.Canceled
				case "parent deadline":
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, 55*time.Second)
					defer stop()
					primary, exit, wantErr = 1, "parent_deadline", context.DeadlineExceeded
				case "page sleep", "page second match":
					client.runtimeResponses[0], client.runtimeResponses[1] = match, match
					client.runtimeDelays[0], client.runtimeDelays[1] = 1100*ms, 500*ms
					primary, exit, wantErr = 1, "page_canceled", context.Canceled
					if name == "page sleep" {
						time.AfterFunc(55000*ms, closePage)
					} else {
						pageCtx = cancelOnSecondMatch{pageCtx, &trace, closePage}
						primary = 2
					}
				case "page deadline":
					var cancelPage context.CancelFunc
					pageCtx, cancelPage = context.WithTimeout(pageCtx, 55000*ms)
					defer cancelPage()
					primary, exit = 1, "page_deadline"
				case "page cancel":
					time.AfterFunc(55000*ms, closePage)
					primary, exit = 1, "page_canceled"
				case "click timeout", "click error", "click canceled", "click deadline":
					primary, exit = 0, ""
					switch name {
					case "click error":
						clickErr = errors.New("click failed")
					case "click canceled":
						clickErr = context.Canceled
					case "click deadline":
						clickErr = context.DeadlineExceeded
					case "click timeout":
						wantErr = context.DeadlineExceeded
					}
				}
				a := NewNoteOpenActionWithState(session.page.Context(pageCtx), nil)
				a.slowCardRecovery = name != "shared"
				clicks := 0
				start := time.Now()
				err := a.openCard(ctx, &evalTimeoutCounter{}, "feed-1", func(scan context.Context, page *hrod.Page, _ *evalTimeoutCounter, _ string) (func() error, error) {
					if a.slowCardRecovery && scan != page.Rod.GetContext() {
						t.Fatal("scan bypassed click clock")
					}
					time.Sleep(prepareTime)
					return func() error {
						clicks++
						if name == "click timeout" {
							time.Sleep(6300 * ms)
						}
						return clickErr
					}, nil
				})
				elapsed := time.Since(start)
				ok := exit == "matched" || recovery == 2 && name != "slow blocked"
				if clicks != 1 || (err == nil) != ok || len(trace.Primary) != primary || len(trace.Recovery) != recovery || trace.PrimaryExitReason != exit ||
					wantErr != nil && !errors.Is(err, wantErr) || recovery > 0 && trace.Recovery[0].slow != slow ||
					recoveryExit != "" && (trace.RecoveryExitReason != recoveryExit || name != "parent after probe" && elapsed != 69000*ms) || primary == 1 && elapsed != 55000*ms {
					t.Fatalf("clicks=%d elapsed=%v err=%v trace=%+v", clicks, time.Since(start), err, trace)
				}
				if primary == 0 && (strings.Contains(err.Error(), "Click 返回错误") != (clickErr != nil) ||
					clickErr != nil && !errors.Is(err, clickErr) || trace.RecoveryExitReason != "" || a.recoveryProbeErr != nil) {
					t.Fatalf("click=%v err=%v trace=%+v", clickErr, err, trace)
				}
				if name == "ordinary blocked" && elapsed != prepareTime+18*time.Second ||
					name == "slow blocked" && (elapsed <= prepareTime+18*time.Second || elapsed > prepareTime+30*time.Second) {
					t.Fatalf("elapsed=%v trace=%+v", elapsed, trace)
				}
				if primary == 4 && (trace.Primary[0].PageLeftUS != nil || trace.Primary[0].ParentLeftUS != nil || time.Since(start) <= 60*time.Second) {
					t.Fatalf("trace=%+v", trace)
				}
			})
		})
	}
}

func TestSlowCardRecoveryAfterFirstMatch(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name     string
		slow     bool
		recovery int
		min, max time.Duration
	}{
		{"pair", true, 2, 27300, 27500},
		{"single", true, 2, 28300, 28500},
		{"wrong second", true, 2, 27300, 27500},
		{"blocked", true, 2, 29300, 29500},
		{"desc", true, 1, 21000, 21000},
		{"wrong first", false, 1, 18000, 18000},
		{"late match", false, 1, 18000, 18000},
		{"mixed", false, 1, 18000, 18000},
		{"masked CDP error", false, 1, 18000, 18000},
		{"disabled", false, 1, 18000, 18000},
		{"reserve", false, 1, 18000, 18000},
		{"page limit", true, 1, 20000, 20000},
		{"parent cancel", true, 1, 17000, 17000},
		{"page cancel", true, 1, 17000, 17000},
		{"fatal", true, 1, 22000, 22000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match := runtimeFeedDetailResponse(t, "", true, 1, 1)
			wrong := runtimeFeedDetailResponse(t, "", false, 1, 1)
			client := &currentPageURLCDPClient{
				runtimeResponses: [][]byte{match, nil, nil, nil, match, match},
				runtimeDelays:    []time.Duration{310 * ms, 20000 * ms, 20000 * ms, 20000 * ms, 6000 * ms, 6000 * ms},
			}
			session := newCurrentPageURLSession(t, client)
			synctest.Test(t, func(t *testing.T) {
				parent, pageBudget := 120*time.Second, 60*time.Second
				var wantErr error
				switch tc.name {
				case "single":
					client.runtimeDelays[5] = 20 * time.Second
				case "wrong second":
					client.runtimeResponses[5] = wrong
				case "blocked":
					client.runtimeDelays[4], client.runtimeDelays[5] = 20*time.Second, 20*time.Second
				case "desc":
					value := `{"url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":0,"state_matched":true,"reject":"desc","desc_mismatch":"plain_mismatch"}`
					client.runtimeResponses[4] = []byte(`{"result":{"type":"string","value":` + strconv.Quote(value) + `}}`)
				case "wrong first":
					client.runtimeResponses[0] = wrong
				case "late match":
					client.runtimeResponses[0], client.runtimeResponses[1] = nil, match
					client.runtimeDelays[0], client.runtimeDelays[1] = 20*time.Second, 310*ms
				case "mixed":
					client.runtimeResponses[1], client.runtimeDelays[1] = wrong, 4900*ms
				case "masked CDP error":
					client.runtimeDeadlineIndex, client.runtimeDeadlineErr = 2, errors.New("CDP failure")
				case "reserve":
					parent = 93 * time.Second
				case "page limit":
					pageBudget = 20 * time.Second
				case "fatal":
					client.runtimeDelays[4] = 20 * time.Second
					client.runtimeDeadlineIndex, client.runtimeDeadlineErr = 4, ErrFatalRendererError
					wantErr = ErrFatalRendererError
				}
				ctx, cancel := context.WithTimeout(t.Context(), parent)
				defer cancel()
				pageCtx, closePage := context.WithTimeout(t.Context(), pageBudget)
				defer closePage()
				if tc.name == "parent cancel" {
					time.AfterFunc(17*time.Second, cancel)
					wantErr = context.Canceled
				} else if tc.name == "page cancel" {
					time.AfterFunc(17*time.Second, closePage)
					wantErr = context.Canceled
				}
				var trace detailWaitTrace
				ctx = context.WithValue(ctx, detailWaitTraceKey{}, &trace)
				a := NewNoteOpenActionWithState(session.page.Context(pageCtx), nil)
				a.slowCardRecovery = tc.name != "disabled"
				clicks := 0
				start := time.Now()
				err := a.openCard(ctx, &evalTimeoutCounter{}, "feed-1", func(context.Context, *hrod.Page, *evalTimeoutCounter, string) (func() error, error) {
					return func() error { clicks++; return nil }, nil
				})
				elapsed := time.Since(start)
				ok := tc.name == "pair"
				if tc.name == "desc" {
					var primary, recovery *DetailVisibilityError
					if trace.RecoveryExitReason != "stop_unmatched" || !errors.As(err, &primary) || !errors.As(a.recoveryProbeErr, &recovery) ||
						strings.Contains(primary.Diagnostic(), "desc_mismatch=") || recovery.phase != "recovery" || !strings.Contains(recovery.Diagnostic(), "desc_mismatch=plain_mismatch") {
						t.Fatal("正文拒绝必须只归属恢复样本")
					}
				}
				if clicks != 1 || (err == nil) != ok || (a.recoveryErr != nil) != ok || wantErr != nil && !errors.Is(err, wantErr) ||
					trace.PrimaryExitReason != "wait_deadline" || len(trace.Primary) != 4 || len(trace.Recovery) != tc.recovery ||
					trace.Recovery[0].slow != tc.slow || client.runtimeCall != 4+tc.recovery || elapsed < tc.min*ms || elapsed > tc.max*ms {
					t.Fatalf("clicks=%d calls=%d elapsed=%v err=%v trace=%+v", clicks, client.runtimeCall, elapsed, err, trace)
				}
			})
		})
	}
}

func TestSlowCardRecovery(t *testing.T) {
	const second = time.Second
	for _, tc := range []struct {
		name     string
		enabled  bool
		parent   time.Duration
		raw      error
		first    time.Duration
		last     time.Duration
		wrong    bool
		wantOK   bool
		calls    int
		elapsed  time.Duration
	}{
		{"slow pair", true, 120, nil, 6, 6, false, true, 5, 0},
		{"ordinary", false, 120, nil, 6, 6, false, false, 4, 18},
		{"primary match", true, 120, nil, 6, 6, false, true, 5, 0},
		{"primary match wrong", true, 120, nil, 6, 6, true, false, 5, 0},
		{"parent cancel", true, 120, nil, 6, 6, false, false, 4, 17},
		{"page limit", true, 120, nil, 6, 6, false, false, 4, 20},
		{"reserve", true, 93, nil, 6, 6, false, false, 4, 18},
		{"clipped", true, 100, nil, 6, 6, false, false, 5, 25},
		{"masked CDP error", true, 120, errors.New("CDP failure"), 6, 6, false, false, 4, 18},
		{"wrong second", true, 120, nil, 6, 6, true, false, 5, 0},
		{"blocked", true, 120, nil, 20, 20, false, false, 5, 29},
		{"late pair", true, 120, nil, 20, 3, false, true, 6, 28},
		{"late wrong", true, 120, nil, 20, 1, true, false, 5, 23},
		{"late wrong second", true, 120, nil, 20, 3, true, false, 6, 28},
		{"late single", true, 120, nil, 20, 6, false, false, 6, 30},
		{"clipped first", true, 96, nil, 20, 6, false, false, 4, 21},
		{"masked recovery", true, 120, errors.New("CDP failure"), 20, 6, false, false, 4, 22},
		{"residual counter", true, 120, nil, 20, 6, false, false, 4, 22},
		{"single match", true, 120, nil, 6, 20, false, false, 5, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match := runtimeFeedDetailResponse(t, "", true, 1, 1)
			client := &currentPageURLCDPClient{
				runtimeResponses:   [][]byte{nil, nil, nil, match, match},
				runtimeDelays:      []time.Duration{20 * second, 20 * second, 20 * second, tc.first * second, tc.last * second},
				runtimeDeadlineErr: tc.raw,
			}
			if tc.name == "primary match" || tc.name == "primary match wrong" {
				client.runtimeDelays[0] = 4900 * time.Millisecond
				client.runtimeResponses[0] = match
			}
			if tc.name == "masked recovery" {
				client.runtimeDeadlineIndex = 3
			}
			if tc.calls == 6 {
				delay := 3 * second
				if tc.name == "late single" {
					delay = 20 * second
				}
				client.runtimeDelays = append(client.runtimeDelays, delay)
				client.runtimeResponses = append(client.runtimeResponses, match)
			}
			if tc.wrong {
				client.runtimeResponses[tc.calls-1] = runtimeFeedDetailResponse(t, "", false, 1, 1)
			}
			session := newCurrentPageURLSession(t, client)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), tc.parent*second)
				defer cancel()
				trace := &detailWaitTrace{}
				ctx = context.WithValue(ctx, detailWaitTraceKey{}, trace)
				if tc.name == "parent cancel" {
					time.AfterFunc(17*second, cancel)
				}
				pageBudget := 60 * second
				if tc.name == "page limit" {
					pageBudget = 20 * second
				}
				page := session.page.Context(ctx).Timeout(pageBudget)
				a := NewNoteOpenActionWithState(page, nil)
				a.slowCardRecovery = tc.enabled
				counter := &evalTimeoutCounter{}
				clicks := 0
				start := time.Now()
				cause, err := clickAndWaitWithRecovery(nil,
					func() error { clicks++; return nil },
					func() error { return waitFeedDetailVisible(ctx, page, counter, "feed-1") },
					func(err error) bool {
						if tc.name == "residual counter" {
							counter.timeouts++
						}
						return a.recoverOpenAttempt(ctx, page, counter, "feed-1", err)
					},
				)
				elapsed := time.Since(start)
				if clicks != 1 || (err == nil) != tc.wantOK || (cause != nil) != tc.wantOK || client.runtimeCall != tc.calls || len(trace.Primary) != 3 {
					t.Fatalf("clicks=%d calls=%d elapsed=%v err=%v trace=%+v", clicks, client.runtimeCall, elapsed, err, trace)
				}
				base := tc.elapsed * second
				var gaps time.Duration
				switch tc.name {
				case "slow pair", "wrong second", "primary match", "primary match wrong":
					base, gaps = 27*second, 1
				case "blocked", "late wrong":
					gaps = 1
				case "late pair", "late wrong second":
					gaps = 2
				case "single match":
					base, gaps = 28*second, 1
				}
				if elapsed < base+gaps*300*time.Millisecond || elapsed > base+gaps*500*time.Millisecond {
					t.Fatalf("elapsed=%v", elapsed)
				}
				if !tc.wantOK && tc.name != "parent cancel" {
					terminal := "transient_error"
					if tc.wrong {
						terminal = "unmatched"
					}
					var failure *DetailVisibilityError
					if !errors.As(a.recoveryProbeErr, &failure) || failure.phase != "recovery" || failure.probeTerminal != terminal {
						t.Fatalf("recovery=%v", a.recoveryProbeErr)
					}
				}
				for _, method := range client.methodHistory {
					if method == "Browser.getVersion" {
						t.Fatal(method)
					}
				}
				samples := append(trace.Primary, trace.Recovery...)
				if len(samples) != tc.calls || len(client.runtimeExpressions) != tc.calls || len(client.runtimeTimeouts) != tc.calls {
					t.Fatalf("samples=%d methods=%v", len(samples), client.methodHistory)
				}
				for i, timeout := range client.runtimeTimeouts {
					if !strings.Contains(client.runtimeExpressions[i], xhsProbeFeedMatchJS) {
						t.Fatalf("unexpected Eval %d", i)
					}
					if timeout <= 0 || timeout > 5000 || timeout > proto.RuntimeTimeDelta(samples[i].CallLeftUS+1)/1000 {
						t.Fatalf("JS timeout=%v", timeout)
					}
				}
			})
		})
	}
}

func TestPollOpenTargetIdentityDeadline(t *testing.T) {
	for _, tc := range []struct {
		name              string
		timeout, interval time.Duration
		wantCalls         int
		wantErr           error
	}{
		{"expired after mismatch", 100 * time.Millisecond, 500 * time.Millisecond, 1, ErrDetailIdentityConflict},
		{"matched before deadline", time.Second, 100 * time.Millisecond, 2, nil},
		{"expired on entry", 0, 500 * time.Millisecond, 0, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &currentPageURLCDPClient{runtimeResponses: [][]byte{
				runtimeFeedDetailResponse(t, "https://www.xiaohongshu.com/explore/feed-2", false, 1, 0),
				runtimeFeedDetailResponse(t, "https://www.xiaohongshu.com/explore/feed-1", true, 1, 1),
			}}
			session := newCurrentPageURLSession(t, client)
			synctest.Test(t, func(t *testing.T) {
				err := pollOpenTargetIdentity(context.Background(), &evalTimeoutCounter{}, session.page, "feed-1", tc.timeout, tc.interval)
				if client.runtimeCall != tc.wantCalls || !errors.Is(err, tc.wantErr) {
					t.Fatalf("calls=%d err=%v, want calls=%d err=%v", client.runtimeCall, err, tc.wantCalls, tc.wantErr)
				}
			})
		})
	}
}

func TestPollOpenTargetIdentityKeepsLateStrictSuccess(t *testing.T) {
	match := runtimeFeedDetailResponse(t, "https://www.xiaohongshu.com/explore/feed-1", true, 1, 1)
	client := &currentPageURLCDPClient{
		runtimeResponses: [][]byte{match},
		runtimeDelays:    []time.Duration{1500 * time.Millisecond},
	}
	session := newCurrentPageURLSession(t, client)
	synctest.Test(t, func(t *testing.T) {
		err := pollOpenTargetIdentity(context.Background(), &evalTimeoutCounter{}, session.page, "feed-1", time.Second, 100*time.Millisecond)
		if err != nil || client.runtimeCall != 1 {
			t.Fatalf("strict success returned after only the local wait deadline must not be discarded: probes=%d err=%v", client.runtimeCall, err)
		}
	})
}

func TestPollOpenTargetIdentityContinuesStrictReadAfterLocalProbeDeadline(t *testing.T) {
	match := runtimeFeedDetailResponse(t, "https://www.xiaohongshu.com/explore/feed-1", true, 1, 1)
	client := &currentPageURLCDPClient{
		runtimeResponses: [][]byte{nil, match, match},
		runtimeDelays:    []time.Duration{6 * time.Second},
	}
	session := newCurrentPageURLSession(t, client)
	synctest.Test(t, func(t *testing.T) {
		err := pollOpenTargetIdentity(context.Background(), &evalTimeoutCounter{}, session.page, "feed-1", time.Second, 100*time.Millisecond)
		if err != nil || client.runtimeCall != 2 {
			t.Fatalf("本地截止后应以一次严格同目标复核恢复，不重放副作用: probes=%d err=%v", client.runtimeCall, err)
		}
	})
}

func TestRecoverOpenedNoteSnapshotAfterLocalTimeoutRequiresStrictMatch(t *testing.T) {
	match := runtimeFeedDetailResponse(t, "https://www.xiaohongshu.com/explore/feed-1", true, 1, 1)
	client := &currentPageURLCDPClient{runtimeResponses: [][]byte{match, match}}
	session := newCurrentPageURLSession(t, client)
	synctest.Test(t, func(t *testing.T) {
		want := &OpenedNoteSnapshot{Note: OpenedNoteContent{NoteID: "feed-1"}}
		extractCalls := 0
		got, recovered, err := recoverOpenedNoteSnapshotAfterLocalTimeout(context.Background(), session.page, &evalTimeoutCounter{}, "feed-1", fmt.Errorf("local eval: %w", context.DeadlineExceeded), func(context.Context) (*OpenedNoteSnapshot, error) {
			extractCalls++
			return want, nil
		})
		if err != nil || !recovered || got != want || extractCalls != 1 || client.runtimeCall != 1 {
			t.Fatalf("snapshot retry must follow one strict same-target probe: got=%+v recovered=%t err=%v extracts=%d probes=%d", got, recovered, err, extractCalls, client.runtimeCall)
		}
	})
}

func TestRecoverOpenedNoteSnapshotAfterLocalTimeoutRejectsMismatchAndCancellation(t *testing.T) {
	mismatch := runtimeFeedDetailResponse(t, "https://www.xiaohongshu.com/explore/feed-2", false, 1, 0)
	client := &currentPageURLCDPClient{runtimeResponses: [][]byte{mismatch, mismatch, mismatch, mismatch, mismatch, mismatch}}
	session := newCurrentPageURLSession(t, client)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		extractCalls := 0
		if _, recovered, err := recoverOpenedNoteSnapshotAfterLocalTimeout(ctx, session.page, &evalTimeoutCounter{}, "feed-1", context.DeadlineExceeded, func(context.Context) (*OpenedNoteSnapshot, error) {
			extractCalls++
			return &OpenedNoteSnapshot{}, nil
		}); err == nil || recovered || extractCalls != 0 || client.runtimeCall == 0 {
			t.Fatalf("mismatched target must not be upgraded to a snapshot: recovered=%t err=%v extracts=%d probes=%d", recovered, err, extractCalls, client.runtimeCall)
		}
	})

	calls := client.runtimeCall
	extractCalls := 0
	if _, recovered, err := recoverOpenedNoteSnapshotAfterLocalTimeout(context.Background(), session.page, &evalTimeoutCounter{}, "feed-1", errors.New("non-timeout failure"), func(context.Context) (*OpenedNoteSnapshot, error) {
		extractCalls++
		return &OpenedNoteSnapshot{}, nil
	}); err != nil || recovered || extractCalls != 0 || client.runtimeCall != calls {
		t.Fatalf("non-timeout failure must not trigger recovery: recovered=%t err=%v extracts=%d probes=%d", recovered, err, extractCalls, client.runtimeCall-calls)
	}

	plainTextProbes := client.runtimeCall
	plainTextExtractCalls := 0
	if _, recovered, err := recoverOpenedNoteSnapshotAfterLocalTimeout(context.Background(), session.page, &evalTimeoutCounter{}, "feed-1", fmt.Errorf("local eval deadline exceeded"), func(context.Context) (*OpenedNoteSnapshot, error) {
		plainTextExtractCalls++
		return &OpenedNoteSnapshot{}, nil
	}); err != nil || recovered || plainTextExtractCalls != 0 || client.runtimeCall != plainTextProbes {
		t.Fatalf("untyped deadline-like text must not trigger recovery: recovered=%t err=%v extracts=%d probes=%d", recovered, err, plainTextExtractCalls, client.runtimeCall-plainTextProbes)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, recovered, err := recoverOpenedNoteSnapshotAfterLocalTimeout(canceled, session.page, &evalTimeoutCounter{}, "feed-1", context.DeadlineExceeded, func(context.Context) (*OpenedNoteSnapshot, error) {
		t.Fatalf("cancelled operation must not extract")
		return nil, nil
	}); !errors.Is(err, context.Canceled) || recovered || client.runtimeCall != calls {
		t.Fatalf("cancelled operation must not probe: recovered=%t err=%v probes=%d", recovered, err, client.runtimeCall-calls)
	}
}

func TestSingleMatchThenRecoveryDeadlineDoesNotConfirmOpen(t *testing.T) {
	client := &currentPageURLCDPClient{runtimeBlockUntilDone: []bool{true}}
	session := newCurrentPageURLSession(t, client)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		action := NewNoteOpenActionWithState(session.page, nil)
		clicks, probes := 0, 0
		matched := currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true, Reject: "none"}
		recovered, err := clickAndWaitWithRecovery(nil,
			func() error { clicks++; return nil },
			func() error {
				return waitFeedDetailVisibleWith(ctx, "feed-1", session.page.Err, func(attempt context.Context) (currentFeedDetailProbe, error) {
					probes++
					if probes == 1 {
						return matched, nil
					}
					<-attempt.Done()
					return currentFeedDetailProbe{}, attempt.Err()
				}, func(context.Context, time.Duration, time.Duration) error { return nil })
			},
			func(cause error) bool {
				return action.recoverOpenAttempt(ctx, session.page, &evalTimeoutCounter{}, "feed-1", cause)
			},
		)
		if err == nil {
			session.seenNotes = make(map[string]bool)
			session.commitOpenedNote(Feed{ID: "feed-1"}, "", "result-1", nil, OpenedNoteContent{NoteID: "feed-1"})
		}
		if info := session.Info(); info.Opened || info.Read || info.CurrentFeedID != "" || len(session.timeline) != 0 {
			t.Fatalf("未确认详情不得提交: %+v", info)
		}
		if err == nil || recovered != nil || clicks != 1 || client.runtimeCall != 1 {
			t.Fatalf("clicks=%d recovery probes=%d recovered=%v err=%v", clicks, client.runtimeCall, recovered, err)
		}
		var primary, recovery *DetailVisibilityError
		if !errors.As(err, &primary) || primary.phase != "primary" || primary.validSamples != 1 || primary.lastValid == nil || *primary.lastValid != matched || !errors.Is(primary, context.DeadlineExceeded) {
			t.Fatalf("主等待必须保留截止前唯一匹配: %v", primary.Diagnostic())
		}
		if !errors.As(action.recoveryProbeErr, &recovery) || recovery.phase != "recovery" || recovery.validSamples != 0 || recovery.lastValid != nil || !errors.Is(recovery, context.DeadlineExceeded) {
			t.Fatalf("恢复截止不得复用主等待样本: %v", recovery.Diagnostic())
		}
	})
}

func TestClickAndWaitWithRecoveryDoesNotRepeatClick(t *testing.T) {
	t.Run("click error never recovers", func(t *testing.T) {
		clickErr := context.DeadlineExceeded
		clicks, waits, recoveries := 0, 0, 0
		recoveredFrom, err := clickAndWaitWithRecovery(nil,
			func() error { clicks++; return clickErr },
			func() error { waits++; return nil },
			func(err error) bool { recoveries++; return true },
		)
		if recoveredFrom != nil || !errors.Is(err, clickErr) {
			t.Fatalf("点击错误应直接失败并保留原错误: (%v,%v)", recoveredFrom, err)
		}
		if !strings.Contains(err.Error(), "Click 返回错误，点击结果未知") {
			t.Fatalf("Click 返回错误必须标明点击结果未知: %v", err)
		}
		if clicks != 1 || waits != 0 || recoveries != 0 {
			t.Fatalf("click/wait/recovery 次数=%d/%d/%d，期望 1/0/0（点击错误不恢复、不重放）", clicks, waits, recoveries)
		}
	})

	t.Run("detail wait failed", func(t *testing.T) {
		waitErr := newDetailVisibilityError("unmatched", nil)
		clicks, waits, recoveries := 0, 0, 0
		recoveredFrom, err := clickAndWaitWithRecovery(nil,
			func() error { clicks++; return nil },
			func() error { waits++; return waitErr },
			func(err error) bool { recoveries++; return err == waitErr },
		)
		if err != nil || recoveredFrom != waitErr {
			t.Fatalf("恢复结果=(%v,%v)，期望原等待错误作为恢复原因", recoveredFrom, err)
		}
		if clicks != 1 || waits != 1 || recoveries != 1 {
			t.Fatalf("click/wait/recovery 次数=%d/%d/%d，期望 1/1/1", clicks, waits, recoveries)
		}
	})

	t.Run("nil click with unconfirmed detail", func(t *testing.T) {
		waitErr := errors.New("detail not confirmed")
		clicks, waits, recoveries := 0, 0, 0
		_, err := clickAndWaitWithRecovery(nil,
			func() error { clicks++; return nil },
			func() error { waits++; return waitErr },
			func(error) bool { recoveries++; return false },
		)
		if !errors.Is(err, waitErr) || !strings.Contains(err.Error(), "Click 返回 nil 后详情确认失败") {
			t.Fatalf("详情确认失败应标明 Click 返回 nil 且保留原错误: %v", err)
		}
		if clicks != 1 || waits != 1 || recoveries != 1 {
			t.Fatalf("click/wait/recovery 次数=%d/%d/%d，期望 1/1/1", clicks, waits, recoveries)
		}
	})

	t.Run("unrecoverable wait error", func(t *testing.T) {
		waitErr := errors.New("wait rejected")
		clicks, waits, recoveries := 0, 0, 0
		recoveredFrom, err := clickAndWaitWithRecovery(nil,
			func() error { clicks++; return nil },
			func() error { waits++; return waitErr },
			func(error) bool { recoveries++; return false },
		)
		if recoveredFrom != nil || !errors.Is(err, waitErr) || !strings.Contains(err.Error(), "Click 返回 nil 后详情确认失败") {
			t.Fatalf("失败结果=(%v,%v)，应标明详情确认阶段并保留原等待错误", recoveredFrom, err)
		}
		if clicks != 1 || waits != 1 || recoveries != 1 {
			t.Fatalf("click/wait/recovery 次数=%d/%d/%d，期望 1/1/1", clicks, waits, recoveries)
		}
	})
}

func TestNoteOpenCentersAnchorAfterWheelMakesNoProgress(t *testing.T) {
	const feedID = "feed-1"
	page := navigateFixturePage(t)
	server := navigateFixtureServer(t, new(atomic.Int32))
	if err := page.Rod.Navigate(server.URL + "/explore/" + feedID); err != nil {
		t.Fatalf("导航滚动回退 fixture: %v", err)
	}
	if err := page.Rod.WaitLoad(); err != nil {
		t.Fatalf("等待滚动回退 fixture 加载: %v", err)
	}
	if err := page.Rod.SetDocumentContent(realCommentPagingHTML); err != nil {
		t.Fatalf("设置滚动回退 fixture DOM: %v", err)
	}
	if _, err := page.Rod.Eval(`(feedID) => {
		const selector = "section.note-item a.cover.mask.ld";
		for (const anchor of document.querySelectorAll(selector)) {
			if ((anchor.getAttribute("href") || "").includes(feedID) || (anchor.dataset.feedId || "").includes(feedID)) {
				anchor.closest("section.note-item")?.remove();
			}
		}
		const state = {nativeCalls: 0, wheelEvents: 0, scrollTop: 0, centered: false, clicks: 0, blockCenter: true};
		const scroller = document.createElement("div");
		scroller.style.cssText = "position:fixed;top:100px;left:10px;width:320px;height:120px;overflow-y:auto;z-index:2147483646";
		const content = document.createElement("div");
		content.style.cssText = "position:relative;height:1000px";
		const section = document.createElement("section");
		section.className = "note-item";
		section.style.cssText = "position:absolute;top:600px;left:0;width:220px;height:100px";
		const anchor = document.createElement("a");
		anchor.className = "cover mask ld";
		anchor.href = "/search_result?feed_id=" + feedID;
		anchor.dataset.feedId = feedID;
		anchor.style.cssText = "display:block;width:200px;height:80px";
		anchor.textContent = "target";
		anchor.addEventListener("click", (event) => {
			event.preventDefault();
			state.clicks++;
		});
		const originalScrollIntoView = anchor.scrollIntoView.bind(anchor);
		anchor.scrollIntoView = (options) => {
			state.nativeCalls++;
			originalScrollIntoView(options);
			state.scrollTop = scroller.scrollTop;
			const rect = anchor.getBoundingClientRect();
			const bounds = scroller.getBoundingClientRect();
			state.centered = Math.abs(rect.top + rect.height / 2 - bounds.top - scroller.clientHeight / 2) < 2;
			if (state.blockCenter) {
				const blocker = document.createElement("div");
				blocker.style.cssText = "position:fixed;left:" + (rect.left + rect.width / 2 - 5) + "px;top:" + (rect.top + rect.height / 2 - 5) + "px;width:10px;height:10px;z-index:2147483647";
				document.body.appendChild(blocker);
				window.__noteOpenScrollFallbackBlocker = blocker;
			}
		};
		scroller.addEventListener("wheel", (event) => {
			state.wheelEvents++;
			event.preventDefault();
		}, {passive: false});
		section.appendChild(anchor);
		content.appendChild(section);
		scroller.appendChild(content);
		document.body.appendChild(scroller);
		state.rectReads = 0;
		const readRect = scroller.getBoundingClientRect.bind(scroller);
		scroller.getBoundingClientRect = () => {
			state.rectReads++;
			return readRect();
		};
		window.__noteOpenScrollFallback = state;
	}`, feedID); err != nil {
		t.Fatalf("安装滚动回退夹具失败: %v", err)
	}

	action := NewNoteOpenActionWithState(page, nil)
	if err := action.OpenFromCards(context.Background(), &evalTimeoutCounter{}, feedID, ""); err == nil || !strings.Contains(err.Error(), "center_miss") {
		t.Fatalf("中心点被遮挡时应明确报告 center_miss: %v", err)
	}

	type scrollFallbackState struct {
		RectReads   int     `json:"rectReads"`
		NativeCalls int     `json:"nativeCalls"`
		WheelEvents int     `json:"wheelEvents"`
		ScrollTop   float64 `json:"scrollTop"`
		Centered    bool    `json:"centered"`
		Clicks      int     `json:"clicks"`
	}
	readState := func() scrollFallbackState {
		t.Helper()
		result, err := page.Rod.Eval(`() => JSON.stringify(window.__noteOpenScrollFallback)`)
		if err != nil || result == nil {
			t.Fatalf("读取滚动回退结果失败: result=%v err=%v", result, err)
		}
		var state scrollFallbackState
		if err := json.Unmarshal([]byte(result.Value.Str()), &state); err != nil {
			t.Fatalf("解析滚动回退结果失败: %v", err)
		}
		return state
	}
	state := readState()
	if state.NativeCalls != 1 || state.WheelEvents == 0 || state.ScrollTop <= 0 || !state.Centered || state.Clicks != 0 {
		t.Fatalf("center_miss 时应已居中且零点击: %+v", state)
	}
	if _, err := page.Rod.Eval(`() => {
		window.__noteOpenScrollFallback.blockCenter = false;
		window.__noteOpenScrollFallbackBlocker?.remove();
		window.__noteOpenScrollFallbackBlocker = null;
	}`); err != nil {
		t.Fatalf("移除中心点遮挡失败: %v", err)
	}
	counter := &evalTimeoutCounter{}
	anchor, err := findFeedCardAnchor(context.Background(), page, counter, feedID)
	if err != nil {
		t.Fatalf("无遮挡时重新查找目标 anchor 失败: %v", err)
	}
	if err := validateFeedCardClickPoint(anchor); err != nil {
		t.Fatalf("无遮挡时中心点应命中目标 anchor: %v", err)
	}
	control := readState()
	if err := anchor.Click(proto.InputMouseButtonLeft, 1); err != nil {
		t.Fatalf("无遮挡时单击目标 anchor 失败: %v", err)
	}
	state = readState()
	if state.Clicks != 1 || state.RectReads <= control.RectReads {
		t.Fatalf("普通点击应探测滚动容器并单击一次: before=%+v after=%+v", control, state)
	}
	op := &NoteOpenAction{slowCardRecovery: true}
	click, err := op.prepareCardClick(context.Background(), page, counter, feedID)
	if err != nil {
		t.Fatal(err)
	}
	before := readState()
	if err := click(); err != nil {
		t.Fatal(err)
	}
	if after := readState(); before.Clicks != 1 || after.Clicks != 2 || after.RectReads != before.RectReads || after.NativeCalls != before.NativeCalls || after.WheelEvents != before.WheelEvents {
		t.Fatalf("低资源模式应只点击一次且不再滚动: before=%+v after=%+v", before, after)
	}
}

func TestDetailURLMatchesFeedIDStrict(t *testing.T) {
	id := "5f4d8e7b00000000010001a2"
	cases := []struct {
		name string
		url  string
		want bool
	}{
		{name: "explore 精确路径", url: "https://www.xiaohongshu.com/explore/" + id, want: true},
		{name: "discovery 精确路径", url: "https://www.xiaohongshu.com/discovery/item/" + id, want: true},
		{name: "query 携带目标不能单独证明", url: "https://www.xiaohongshu.com/search_result?keyword=" + id, want: false},
		{name: "路径其他位置不能单独证明", url: "https://www.xiaohongshu.com/explore/other?from=" + id, want: false},
		{name: "额外路径段拒绝", url: "https://www.xiaohongshu.com/explore/" + id + "/extra", want: false},
		{name: "错误 host 拒绝", url: "https://evil.com/explore/" + id, want: false},
		{name: "错误目标拒绝", url: "https://www.xiaohongshu.com/explore/6a5e9f8c10000000020002b3", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := detailURLMatchesFeedID(tc.url, id); got != tc.want {
				t.Fatalf("detailURLMatchesFeedID(%q) = %v, want %v", tc.url, got, tc.want)
			}
		})
	}
	if detailURLMatchesFeedID("https://www.xiaohongshu.com/explore/"+id, "") {
		t.Fatal("空 feedID 必须 fail-closed")
	}
}

func TestIsRecoverableOpenAttemptErrorClassifies(t *testing.T) {
	fatal := fmt.Errorf("renderer: %w", ErrFatalRendererError)
	if isRecoverableOpenAttemptError(nil) || isRecoverableOpenAttemptError(fatal) {
		t.Fatal("nil 与 fatal renderer 不得恢复")
	}
	if isRecoverableOpenAttemptError(context.Canceled) {
		t.Fatal("parent 取消不得恢复")
	}
	if !isRecoverableOpenAttemptError(context.DeadlineExceeded) {
		t.Fatal("等待超时应可恢复核验")
	}
	unmatched := newDetailVisibilityError("unmatched", nil)
	var asTarget *DetailVisibilityError
	if !isRecoverableOpenAttemptError(unmatched) || !errors.As(unmatched, &asTarget) {
		t.Fatal("unmatched 可见性错误应可恢复且 errors.As 可分类")
	}
	transient := newDetailVisibilityError("transient_error", context.DeadlineExceeded)
	if !isRecoverableOpenAttemptError(transient) {
		t.Fatal("recognized transient cause 应可进入有界只读恢复")
	}
	unrecognized := newDetailVisibilityError("transient_error", errors.New("boom"))
	if isRecoverableOpenAttemptError(unrecognized) {
		t.Fatal("不相关 transient 不得恢复")
	}
	permanent := newDetailVisibilityError("permanent_error", context.DeadlineExceeded)
	if isRecoverableOpenAttemptError(permanent) {
		t.Fatal("永久错误不得恢复")
	}
}

func TestRecoverOpenAttemptPreservesCancelChain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	action := &NoteOpenAction{}
	if action.recoverOpenAttempt(ctx, nil, &evalTimeoutCounter{}, "feed-1", context.DeadlineExceeded) {
		t.Fatal("parent 已取消时不得执行恢复探针")
	}
	if !errors.Is(action.recoveryProbeErr, context.Canceled) || errors.Is(action.recoveryProbeErr, context.DeadlineExceeded) {
		t.Fatalf("恢复错误只应保留新增 cancel cause: %v", action.recoveryProbeErr)
	}
	combined := errors.Join(context.DeadlineExceeded, action.recoveryProbeErr)
	if !errors.Is(combined, context.Canceled) || !errors.Is(combined, context.DeadlineExceeded) {
		t.Fatalf("组合错误仍应保留 original 与 cancel cause: %v", combined)
	}
	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	deadlineAction := &NoteOpenAction{}
	deadlineAction.recoverOpenAttempt(deadlineCtx, nil, &evalTimeoutCounter{}, "feed-1", context.DeadlineExceeded)
	if deadlineAction.recoveryProbeErr != nil {
		t.Fatalf("相同 deadline cause 不应重复 Join: %v", deadlineAction.recoveryProbeErr)
	}
}

func TestRecoverOpenAttemptAvoidsDuplicatePageError(t *testing.T) {
	client := &currentPageURLCDPClient{}
	session := newCurrentPageURLSession(t, client)
	parentCtx := context.Background()
	pageCtx, cancelPage := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelPage()
	page := session.page.Context(pageCtx)
	if parentCtx.Err() != nil {
		t.Fatalf("测试 parent context 应保持有效: %v", parentCtx.Err())
	}
	if !errors.Is(page.Err(), context.DeadlineExceeded) {
		t.Fatalf("测试 page context 应已 DeadlineExceeded: %v", page.Err())
	}

	tests := []struct {
		name         string
		cause        error
		wantProbeErr bool
		wantPageErr  bool
	}{
		{name: "cause contains page error", cause: fmt.Errorf("wait: %w", context.DeadlineExceeded)},
		{name: "distinct cause keeps page error", cause: errCurrentDetailEvalTimeout, wantProbeErr: true, wantPageErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action := &NoteOpenAction{}
			if action.recoverOpenAttempt(parentCtx, page, &evalTimeoutCounter{}, "feed-1", tt.cause) {
				t.Fatal("page context 已结束时不得执行恢复探针")
			}
			if got := action.recoveryProbeErr != nil; got != tt.wantProbeErr {
				t.Fatalf("recoveryProbeErr 是否存在 = %v，期望 %v: %v", got, tt.wantProbeErr, action.recoveryProbeErr)
			}
			if tt.wantPageErr && !errors.Is(action.recoveryProbeErr, context.DeadlineExceeded) {
				t.Fatalf("不同 cause 时应保留 page error: %v", action.recoveryProbeErr)
			}
			if tt.wantPageErr && errors.Is(action.recoveryProbeErr, tt.cause) {
				t.Fatalf("recoveryProbeErr 不应重复保留外层 cause: %v", action.recoveryProbeErr)
			}
			outerErr := errors.Join(tt.cause, action.recoveryProbeErr)
			if !errors.Is(outerErr, tt.cause) || !errors.Is(outerErr, context.DeadlineExceeded) {
				t.Fatalf("外层错误应保留 cause 与 page error: %v", outerErr)
			}
		})
	}
}

func TestRecoveredFeedDetailMatchedRequiresTargetIdentity(t *testing.T) {
	target := currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true}
	tests := []struct {
		name  string
		probe currentFeedDetailProbe
		want  bool
	}{
		{name: "target detail", probe: target, want: true},
		{name: "wrong URL", probe: currentFeedDetailProbe{VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true}},
		{name: "visible detail without target identity", probe: currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 1, StateMatched: true}},
		{name: "target identity without visible detail", probe: currentFeedDetailProbe{URLMatched: true, VisibleMatchedDetailCount: 1, StateMatched: true}},
		{name: "missing page state", probe: currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1}},
		{name: "duplicate visible details", probe: currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 2, VisibleMatchedDetailCount: 1, StateMatched: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recoveredFeedDetailMatched(tt.probe, "feed-1"); got != tt.want {
				t.Fatalf("recoveredFeedDetailMatched() = %v, want %v", got, tt.want)
			}
		})
	}
	if recoveredFeedDetailMatched(target, "") {
		t.Fatal("空 feedID 必须 fail-closed")
	}
}

func TestVerifyCommitTargetJoinsBothErrors(t *testing.T) {
	actionErr := errors.New("sentinel action error")
	client := &currentPageURLCDPClient{
		runtimeResponses: [][]byte{
			runtimeFeedDetailResponse(t, "/explore/other-feed", false, 1, 0),
		},
	}
	session := newCurrentPageURLSession(t, client)
	action := &NoteOpenAction{page: session.page, recoveryErr: actionErr}
	err := action.verifyRecoveredTarget(context.Background(), &evalTimeoutCounter{}, "feed-1")
	if err == nil {
		t.Fatal("错误目标必须复核失败")
	}
	if !errors.Is(err, actionErr) {
		t.Fatalf("应保留原始动作错误 errors.Is: %v", err)
	}
	if !strings.Contains(err.Error(), "目标详情") {
		t.Fatalf("应同时保留核验错误: %v", err)
	}
}

func TestWaitFeedDetailRecoveryRequiresConsecutiveTargetMatches(t *testing.T) {
	target := currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true}
	probes := []currentFeedDetailProbe{
		target,
		{URLMatched: true, VisibleDetailCount: 1, StateMatched: true},
		target,
		target,
	}
	calls, sleeps := 0, 0
	err := waitFeedDetailVisibleWithMatcher(
		context.Background(),
		"feed-1",
		func() error { return nil },
		func(context.Context) (currentFeedDetailProbe, error) {
			probe := probes[calls]
			calls++
			return probe, nil
		},
		func(context.Context, time.Duration, time.Duration) error { sleeps++; return nil },
		recoveredFeedDetailMatched,
	)
	if err != nil {
		t.Fatalf("目标连续两次匹配应通过: %v", err)
	}
	if calls != 4 || sleeps != 3 {
		t.Fatalf("probe/sleep 次数=%d/%d，期望 4/3（中间身份不匹配须清零）", calls, sleeps)
	}
}

func TestFeedDetailRecoveryBudgetAllowsSlowSuccessfulProbes(t *testing.T) {
	if feedDetailRecoveryBudget != 3*time.Second {
		t.Fatalf("recovery budget = %v, want 3s", feedDetailRecoveryBudget)
	}
	target := currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true}
	ctx, cancel := context.WithTimeout(context.Background(), feedDetailRecoveryBudget)
	defer cancel()
	calls := 0
	started := time.Now()
	err := waitFeedDetailVisibleWithMatcher(
		ctx, "feed-1", func() error { return nil },
		func(probeCtx context.Context) (currentFeedDetailProbe, error) {
			calls++
			timer := time.NewTimer(1100 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-probeCtx.Done():
				return currentFeedDetailProbe{}, probeCtx.Err()
			case <-timer.C:
				return target, nil
			}
		},
		func(context.Context, time.Duration, time.Duration) error { return nil },
		recoveredFeedDetailMatched,
	)
	if err != nil {
		t.Fatalf("两次慢但成功的目标 probe 应在 3s 预算内恢复: %v", err)
	}
	if calls != 2 || time.Since(started) >= feedDetailRecoveryBudget {
		t.Fatalf("calls=%d elapsed=%v, want two successful probes within budget", calls, time.Since(started))
	}
}

func TestFeedDetailRecoveryBudgetAllowsDelayedReadiness(t *testing.T) {
	target := currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 1, VisibleMatchedDetailCount: 1, StateMatched: true}
	probes := []currentFeedDetailProbe{{}, {}, target, target}
	calls := 0
	ctx, cancel := context.WithTimeout(context.Background(), feedDetailRecoveryBudget)
	defer cancel()
	err := waitFeedDetailVisibleWithMatcher(
		ctx, "feed-1", func() error { return nil },
		func(context.Context) (currentFeedDetailProbe, error) {
			probe := probes[calls]
			calls++
			return probe, nil
		},
		func(context.Context, time.Duration, time.Duration) error { return nil },
		recoveredFeedDetailMatched,
	)
	if err != nil || calls != len(probes) {
		t.Fatalf("目标延迟就绪后连续匹配应恢复: calls=%d err=%v", calls, err)
	}
}

func TestFeedDetailRecoveryBudgetStopsWhenExhausted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), feedDetailRecoveryBudget)
	defer cancel()
	started := time.Now()
	last := currentFeedDetailProbe{URLMatched: true, VisibleDetailCount: 2, VisibleMatchedDetailCount: 1, Reject: "state_id"}
	sleepCause := errors.New("sleep cause")
	err := waitFeedDetailVisibleWithMatcherPhase(
		ctx, "feed-1", func() error { return nil },
		func(context.Context) (currentFeedDetailProbe, error) { return last, nil },
		func(sleepCtx context.Context, _, _ time.Duration) error {
			<-sleepCtx.Done()
			return errors.Join(sleepCtx.Err(), sleepCause)
		},
		recoveredFeedDetailMatched,
		"recovery",
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exhausted recovery budget should return deadline error: %v", err)
	}
	if !errors.Is(err, sleepCause) {
		t.Fatalf("deadline exit should retain the original sleep error chain: %v", err)
	}
	var visibilityErr *DetailVisibilityError
	if !errors.As(err, &visibilityErr) {
		t.Fatalf("deadline exit should retain visibility summary: %T", err)
	}
	diagnostic := visibilityErr.Diagnostic()
	for _, expected := range []string{
		"phase=recovery", "probe_terminal=transient_error", "probe_error=attempt_context_deadline",
		"probes=1", "valid_samples=1", "url_matched=unknown", "visible_detail_count=unknown",
		"visible_matched_detail_count=unknown", "state_matched=unknown", "last_valid_sample=present",
		"last_valid_url_matched=true", "last_valid_visible_count=many", "last_reject=state_id",
	} {
		if !strings.Contains(diagnostic, expected) {
			t.Fatalf("deadline diagnostic missing %q: %q", expected, diagnostic)
		}
	}
	if elapsed := time.Since(started); elapsed < feedDetailRecoveryBudget || elapsed > feedDetailRecoveryBudget+time.Second {
		t.Fatalf("exhaustion elapsed=%v, expected approximately %v", elapsed, feedDetailRecoveryBudget)
	}
}

func TestFeedDetailRecoveryWaitCancellationRemainsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sleepStarted := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- waitFeedDetailVisibleWithMatcherPhase(
			ctx, "feed-1", func() error { return nil },
			func(context.Context) (currentFeedDetailProbe, error) { return currentFeedDetailProbe{}, nil },
			func(sleepCtx context.Context, _, _ time.Duration) error {
				close(sleepStarted)
				<-sleepCtx.Done()
				return sleepCtx.Err()
			},
			recoveredFeedDetailMatched,
			"recovery",
		)
	}()
	select {
	case <-sleepStarted:
	case <-time.After(time.Second):
		t.Fatal("recovery wait did not reach sleep")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("recovery cancellation should remain Canceled: %v", err)
		}
		var visibilityErr *DetailVisibilityError
		if errors.As(err, &visibilityErr) {
			t.Fatalf("cancellation should not be converted to deadline summary: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("recovery wait did not stop after cancellation")
	}
}

func TestRecoverOpenAttemptStopsWhenParentCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	action := &NoteOpenAction{}
	if action.recoverOpenAttempt(ctx, nil, &evalTimeoutCounter{}, "feed-1", context.DeadlineExceeded) {
		t.Fatal("parent 已取消时不得执行恢复探针")
	}
}

func TestRecoverOpenAttemptAcceptsDelayedTarget(t *testing.T) {
	client := &currentPageURLCDPClient{
		runtimeResponses: [][]byte{
			runtimeFeedDetailResponse(t, "/search_result", false, 0, 0),
			runtimeFeedDetailResponse(t, "/explore/feed-1", true, 1, 1),
			runtimeFeedDetailResponse(t, "/explore/feed-1", true, 1, 1),
		},
	}
	session := newCurrentPageURLSession(t, client)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	action := &NoteOpenAction{page: session.page}
	if !action.recoverOpenAttempt(ctx, session.page, &evalTimeoutCounter{}, "feed-1", context.DeadlineExceeded) {
		t.Fatal("目标详情在短复核窗口内稳定出现时应恢复")
	}
	if client.runtimeCall != 3 {
		t.Fatalf("应重试只读探针直至两次连续目标匹配，不应重放点击: probes=%d", client.runtimeCall)
	}
}

func runtimeFeedDetailResponse(t *testing.T, pageURL string, urlMatched bool, visibleCount, matchedCount int) []byte {
	t.Helper()
	value, err := json.Marshal(map[string]any{
		"url":                          pageURL,
		"url_matched":                  urlMatched,
		"visible_detail_count":         visibleCount,
		"visible_matched_detail_count": matchedCount,
		"state_matched":                matchedCount > 0,
	})
	if err != nil {
		t.Fatalf("序列化详情探针响应: %v", err)
	}
	return []byte(`{"result":{"type":"string","value":` + strconv.Quote(string(value)) + `}}`)
}

func TestDetailIdentityConflictTerminal(t *testing.T) {
	if isRecoverableOpenAttemptError(ErrDetailIdentityConflict) {
		t.Fatal("身份冲突不得恢复")
	}
	wrapped := fmt.Errorf("提交前目标详情未确认: %w", ErrDetailIdentityConflict)
	if isRecoverableOpenAttemptError(wrapped) {
		t.Fatal("包装后的身份冲突不得恢复")
	}
	if !errors.Is(wrapped, ErrDetailIdentityConflict) {
		t.Fatal("身份冲突应通过 errors.Is 传播")
	}
	transient := newDetailVisibilityError("transient_error", context.DeadlineExceeded)
	if !isRecoverableOpenAttemptError(transient) {
		t.Fatal("recognized transient cause 应可进入有界只读恢复")
	}
	unmatched := newDetailVisibilityError("unmatched", nil)
	if !isRecoverableOpenAttemptError(unmatched) {
		t.Fatal("unmatched 应可恢复核验")
	}
	joined := errors.Join(errors.New("recovery"), wrapped)
	if !errors.Is(joined, ErrDetailIdentityConflict) {
		t.Fatal("recovery 与下游错误 Join 后应保留身份冲突")
	}
}

func TestPageStateUsesSuccessfulProbeWithoutRefresh(t *testing.T) {
	client := &currentPageURLCDPClient{runtimeResponses: [][]byte{
		[]byte(`{"result":{"type":"string","value":"{\"url\":\"https://www.xiaohongshu.com/explore\",\"scroll_y\":42}"}}`),
	}}
	pageSession := newCurrentPageURLSession(t, client)
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	session := manager.Create(nil, nil, nil)
	session.page = pageSession.page
	refreshes := 0
	session.evalJS = func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
		refreshes++
		return nil, errors.New("unexpected refresh")
	}
	state, err := session.PageState(context.Background())
	if err != nil || state == nil {
		t.Fatalf("page state failed: %v", err)
	}
	if state.Session.ScrollY != 42 || state.Session.CurrentURL != "https://www.xiaohongshu.com/explore" || refreshes != 0 || client.runtimeCall != 1 || len(session.opToken) != 1 {
		t.Fatalf("snapshot not reused: state=%+v refreshes=%d probes=%d tokens=%d", state.Session, refreshes, client.runtimeCall, len(session.opToken))
	}
}
