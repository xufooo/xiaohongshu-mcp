package xiaohongshu

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
)

// This same-package expired-active fixture has no TTL timer. It verifies the
// snapshot/close APIs, not the main package's expired CreateBrowseSession chain.
func TestFocusedExpiredActiveSnapshotAndContextClose(t *testing.T) {
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	if session, ok := manager.ActiveSessionSnapshot(); ok || session != nil {
		t.Fatal("empty manager returned a candidate")
	}
	session := manager.Create(nil, nil, nil)
	calls := 0
	sentinel := errors.New("expired cleanup sentinel")
	var seenCtx context.Context
	session.mu.Lock()
	if session.timer != nil {
		session.timer.Stop()
		session.timer = nil
	}
	session.expiresAt = time.Now().Add(-time.Minute)
	session.page = &hrod.Page{}
	session.onCloseContext = func(ctx context.Context, _ *hrod.Page, _, _ bool) error {
		calls++
		seenCtx = ctx
		if calls == 1 {
			return sentinel
		}
		return nil
	}
	session.mu.Unlock()
	candidate, ok := manager.ActiveSessionSnapshot()
	if !ok || candidate != session || calls != 0 || session.timer != nil {
		t.Fatal("snapshot cleaned or hid the expired active candidate")
	}
	if check := candidate.CheckReusable(context.Background()); check.Status != SessionExpired {
		t.Fatalf("expired candidate check: %+v", check)
	}
	<-session.opToken
	if closed, err := candidate.TryCloseIdleContext(context.Background()); closed || err != nil || calls != 0 {
		t.Fatalf("busy candidate must not start cleanup: closed=%t err=%v calls=%d", closed, err, calls)
	}
	session.opToken <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	closed, err := candidate.TryCloseIdleContext(ctx)
	if !closed || !errors.Is(err, sentinel) || seenCtx != ctx || calls != 1 {
		t.Fatalf("cleanup context/error lost: closed=%t err=%v calls=%d", closed, err, calls)
	}
	if len(session.opToken) != 1 || session.page == nil || manager.closing[session.id] != session {
		t.Fatal("failed cleanup must restore the token and retain resource responsibility")
	}
	if active, ok := manager.ActiveSessionSnapshot(); ok || active != nil {
		t.Fatal("closing resource must not be offered as an active candidate")
	}
	if closed, err := candidate.TryCloseIdleContext(ctx); !closed || err != nil {
		t.Fatalf("cleanup retry: closed=%t err=%v", closed, err)
	}
	if len(session.opToken) != 1 || session.page != nil || calls != 2 {
		t.Fatal("successful retry must release the token and retire the page")
	}
}

func TestFocusedCanceledCloseRetainsPageAndLeaseUntilExplicitRetry(t *testing.T) {
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	session := manager.Create(nil, nil, nil)
	calls := 0
	page := &hrod.Page{}
	session.mu.Lock()
	session.page = page
	session.onCloseContext = func(ctx context.Context, got *hrod.Page, discard, leaseReleased bool) error {
		calls++
		if ctx.Err() != nil || got != page || leaseReleased {
			t.Error("first actual cleanup must retain the original page and lease")
		}
		return nil
	}
	session.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := manager.CloseContext(ctx, session.ID()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled close: %v", err)
	}
	if calls != 0 || session.page != page || session.closeLeaseReleased || !session.closed || manager.closing[session.id] != session || len(manager.workers) != 0 {
		t.Fatal("canceled first cleanup must retain closing responsibility without callback or worker")
	}
	if err := manager.CloseContext(context.Background(), session.ID()); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || session.page != nil || len(manager.closing) != 0 {
		t.Fatal("explicit retry must retire the page and release once")
	}
}

func TestFocusedLifecycleCreationJoinsCleanupError(t *testing.T) {
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	createErr := errors.New("commit rejected")
	cleanupErr := errors.New("cleanup failed")
	calls := 0
	var retained *BrowseSession
	ctx := context.Background()
	_, err := manager.CreateContextWithLifecycle(ctx, nil, nil,
		func(got context.Context, _ *hrod.Page, discard, leaseReleased bool) error {
			calls++
			if (calls == 1 && got != ctx) || !discard || (calls == 1 && leaseReleased) {
				t.Error("cleanup lost creation context or lifecycle state")
			}
			if calls == 1 {
				return cleanupErr
			}
			return nil
		}, func(session *BrowseSession, insert func()) error {
			retained = session
			session.page = &hrod.Page{}
			return createErr
		})
	if !errors.Is(err, createErr) || !errors.Is(err, cleanupErr) || retained == nil {
		t.Fatalf("creation and cleanup errors must both survive: %v", err)
	}
	if manager.closing[retained.id] != retained || retained.page == nil || !retained.closeLeaseReleased {
		t.Fatal("failed cleanup lost its retry responsibility")
	}
	if err := manager.CloseContext(ctx, retained.id); err != nil || calls != 2 {
		t.Fatalf("explicit cleanup retry: calls=%d err=%v", calls, err)
	}
}

func TestFocusedCanceledLifecycleCreationDoesNotStartCleanup(t *testing.T) {
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	var retained *BrowseSession
	_, err := manager.CreateContextWithLifecycle(ctx, nil, nil,
		func(context.Context, *hrod.Page, bool, bool) error {
			calls++
			return nil
		}, func(session *BrowseSession, insert func()) error {
			retained = session
			session.page = &hrod.Page{}
			cancel()
			return context.Canceled
		})
	if !errors.Is(err, context.Canceled) || retained == nil || calls != 0 {
		t.Fatalf("canceled creation started cleanup: calls=%d err=%v", calls, err)
	}
	if manager.closing[retained.id] != retained || retained.closeLeaseReleased || len(manager.workers) != 0 {
		t.Fatal("canceled creation must preserve page and lease without background work")
	}
}

func TestFeedCursorRejectsABAAndConsumedClones(t *testing.T) {
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	session := manager.Create(nil, nil, nil)
	filterKey := filterKeyFromFilters(nil)
	start := func(keyword string) *FeedCursor {
		t.Helper()
		if err := session.validateFeedCursor(nil, FeedPageSearch, keyword, filterKey); err != nil {
			t.Fatal(err)
		}
		session.invalidateFeedCursor()
		cursor := &FeedCursor{Kind: FeedPageSearch, Keyword: keyword, FilterKey: filterKey}
		session.advanceFeedCursor(cursor)
		return cursor
	}
	oldA := start("A")
	oldAClone := *oldA
	start("B")
	newA := start("A")
	if err := session.validateFeedCursor(&oldAClone, FeedPageSearch, "A", filterKey); err == nil {
		t.Fatal("A to B to A revived an old cursor")
	}
	clone := *newA
	if err := session.validateFeedCursor(&clone, FeedPageSearch, "A", "wrong-filter"); err == nil {
		t.Fatal("filter mismatch accepted")
	}
	if err := session.validateFeedCursor(&clone, FeedPageSearch, "A", filterKey); err != nil {
		t.Fatal(err)
	}
	if err := session.validateFeedCursor(&clone, FeedPageSearch, "A", filterKey); err != nil {
		t.Fatal("an uncommitted cursor must remain usable after a failed operation")
	}
	session.advanceFeedCursor(&clone)
	if err := session.validateFeedCursor(newA, FeedPageSearch, "A", filterKey); err == nil {
		t.Fatal("copying a cursor duplicated its consumption right")
	}
}

func TestFeedCursorConcurrentClonesConsumeOnceUnderOperationToken(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true}
	rawPage, _ := newSearchP0Element(t, client)
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	session := manager.Create(nil, nil, nil)
	session.page = (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	session.evalJS = nil
	cursor := &FeedCursor{Kind: FeedPageHome}
	session.advanceFeedCursor(cursor)
	first, second := *cursor, *cursor
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := session.beginLockedOperation(ctx, false); err != nil {
		t.Fatal(err)
	}
	type result struct {
		feeds []Feed
		next  *FeedCursor
		err   error
	}
	results := make(chan result, 2)
	for _, clone := range []*FeedCursor{&first, &second} {
		go func(c *FeedCursor) {
			feeds, next, _, err := session.ListFeedsBatch(ctx, c, 1)
			results <- result{feeds: feeds, next: next, err: err}
		}(clone)
	}
	session.releaseOperation()
	successes := 0
	for range 2 {
		select {
		case got := <-results:
			if got.err == nil {
				successes++
				if len(got.feeds) != 1 || got.feeds[0].ID != "a" || got.next == nil {
					t.Fatalf("successful batch lost its result: %+v", got)
				}
			} else if errors.Is(got.err, context.DeadlineExceeded) {
				t.Fatalf("cursor contender did not finish: %v", got.err)
			}
		case <-ctx.Done():
			t.Fatal("cursor contenders failed to join")
		}
	}
	if successes != 1 || client.collections != 1 || len(session.opToken) != 1 {
		t.Fatalf("cursor forked or token leaked: successes=%d collections=%d tokens=%d", successes, client.collections, len(session.opToken))
	}
}

func TestFeedCursorRejectsWrongLivePageBeforeCollect(t *testing.T) {
	client := &currentPageURLCDPClient{response: []byte(`{"targetInfo":{"targetId":"target-1","url":"https://www.xiaohongshu.com/search_result?keyword=B"}}`)}
	pageSession := newCurrentPageURLSession(t, client)
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	session := manager.Create(nil, nil, nil)
	session.page = pageSession.page
	session.evalJS = nil
	cursor := &FeedCursor{Kind: FeedPageHome}
	session.advanceFeedCursor(cursor)
	_, next, _, err := session.ListFeedsBatch(context.Background(), cursor, 1)
	if err == nil || next != nil || client.runtimeCall != 0 || len(session.opToken) != 1 {
		t.Fatalf("wrong live route reached collection: next=%v runtime=%d err=%v", next, client.runtimeCall, err)
	}
}

func TestFeedCursorCancellationDuringFinalRefreshRemainsRetryable(t *testing.T) {
	for _, kind := range []FeedPageKind{FeedPageHome, FeedPageSearch} {
		t.Run(string(kind), func(t *testing.T) {
			client := &searchP0CDPClient{feedBatch: true, searchRoute: kind == FeedPageSearch}
			rawPage, _ := newSearchP0Element(t, client)
			manager := NewBrowseSessionManager(time.Minute)
			t.Cleanup(manager.CloseAll)
			session := manager.Create(nil, nil, nil)
			session.page = (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
			cursor := &FeedCursor{Kind: kind, ReturnedIDs: []string{"previous"}}
			if kind == FeedPageSearch {
				cursor.Keyword = "same"
				cursor.FilterKey = filterKeyFromFilters(nil)
			}
			session.advanceFeedCursor(cursor)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			refreshes := 0
			session.evalJS = func(refreshCtx context.Context, _ *hrod.Page, _ string) (*proto.RuntimeRemoteObject, error) {
				refreshes++
				if refreshes == 1 {
					cancel()
					return nil, refreshCtx.Err()
				}
				return nil, nil
			}
			batch := func(callCtx context.Context, c *FeedCursor) ([]Feed, *FeedCursor, bool, error) {
				if kind == FeedPageSearch {
					return session.SearchBatch(callCtx, "same", nil, c, 1)
				}
				return session.ListFeedsBatch(callCtx, c, 1)
			}
			feeds, next, _, err := batch(ctx, cursor)
			if !errors.Is(err, context.Canceled) || feeds != nil || next != nil || refreshes != 1 {
				t.Fatalf("finalize cancellation returned a batch: feeds=%v next=%v refreshes=%d err=%v", feeds, next, refreshes, err)
			}
			if cursor.position.consumed || len(cursor.ReturnedIDs) != 1 || session.nextResultIndex != 0 || len(session.opToken) != 1 {
				t.Fatal("canceled finalize consumed cursor, registered results, or leaked token")
			}
			feeds, next, more, err := batch(context.Background(), cursor)
			if err != nil || len(feeds) != 1 || feeds[0].ID != "a" || next == nil || !more || refreshes != 2 {
				t.Fatalf("retry lost batch: feeds=%v next=%v more=%t refreshes=%d err=%v", feeds, next, more, refreshes, err)
			}
			if !cursor.position.consumed || len(cursor.ReturnedIDs) != 1 || next.position == cursor.position {
				t.Fatal("commit must consume only the shared position and return a distinct successor")
			}
			if _, _, _, err := batch(context.Background(), cursor); err == nil {
				t.Fatal("committed input replayed")
			}
		})
	}
}

func TestFeedCursorFinalRefreshErrorDoesNotConsumePosition(t *testing.T) {
	for _, kind := range []FeedPageKind{FeedPageHome, FeedPageSearch} {
		for _, failure := range []error{context.DeadlineExceeded, ErrFatalRendererError} {
			t.Run(string(kind)+"/"+failure.Error(), func(t *testing.T) {
				client := &searchP0CDPClient{feedBatch: true, searchRoute: kind == FeedPageSearch}
				rawPage, _ := newSearchP0Element(t, client)
				manager := NewBrowseSessionManager(time.Minute)
				t.Cleanup(manager.CloseAll)
				session := manager.Create(nil, nil, nil)
				session.page = (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
				session.evalJS = func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
					return nil, failure
				}
				cursor := &FeedCursor{Kind: kind}
				if kind == FeedPageSearch {
					cursor.Keyword = "same"
					cursor.FilterKey = filterKeyFromFilters(nil)
				}
				session.advanceFeedCursor(cursor)
				var next *FeedCursor
				var err error
				if kind == FeedPageSearch {
					_, next, _, err = session.SearchBatch(context.Background(), "same", nil, cursor, 1)
				} else {
					_, next, _, err = session.ListFeedsBatch(context.Background(), cursor, 1)
				}
				if !errors.Is(err, failure) || next != nil || cursor.position.consumed || len(cursor.ReturnedIDs) != 0 || session.nextResultIndex != 0 || len(session.opToken) != 1 {
					t.Fatalf("refresh failure committed batch or lost error: next=%v err=%v", next, err)
				}
			})
		}
	}
}

func newFocusedSearchBatchSession(t *testing.T, client *searchP0CDPClient) *BrowseSession {
	t.Helper()
	rawPage, _ := newSearchP0Element(t, client)
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	session := manager.Create(nil, nil, nil)
	session.mu.Lock()
	session.page = (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	session.searchKeyword = "old"
	feeds := make([]Feed, 10)
	for i := range feeds {
		feeds[i].ID = fmt.Sprintf("old-%d", i)
	}
	session.results, session.nextResultIndex = replaceSessionResults(feeds)
	session.mu.Unlock()
	return session
}

func assertFocusedSearchResults(t *testing.T, session *BrowseSession, wantOld bool) {
	t.Helper()
	session.mu.Lock()
	count := len(session.semanticResultsLocked())
	index := session.nextResultIndex
	keyword := session.searchKeyword
	resultCount := len(session.results)
	session.mu.Unlock()
	if wantOld {
		if count != 10 || index != 10 || resultCount != 20 || keyword != "old" {
			t.Fatalf("previous search changed: count=%d index=%d refs=%d keyword=%q", count, index, resultCount, keyword)
		}
	} else if count != 0 || index != 0 || resultCount != 0 || keyword != "" {
		t.Fatalf("stale search results remain: count=%d index=%d refs=%d keyword=%q", count, index, resultCount, keyword)
	}
	for _, ref := range []string{"0", "9", "old-0", "old-9"} {
		_, err := session.resolveResult(ref)
		if wantOld && err != nil {
			t.Errorf("old result %q stopped resolving: %v", ref, err)
		}
		if !wantOld && err == nil {
			t.Errorf("stale result %q still resolves", ref)
		}
	}
	if !wantOld {
		guidance := session.Guidance("", nil)
		if guidance.NextStep != nil && guidance.NextStep.Tool == "open_note" {
			t.Fatal("empty results still recommend open_note")
		}
		for _, ref := range []string{"0", "9", "old-0"} {
			if _, err := session.OpenNote(context.Background(), ref, "", ""); err == nil {
				t.Errorf("OpenNote accepted stale result %q", ref)
			}
		}
	}
}

func TestSearchBatchFailedKeywordReplacementInvalidatesPreviousResults(t *testing.T) {
	cases := []struct {
		name        string
		pageKeyword string
		includeAI   bool
		failure     error
	}{
		{name: "collection deadline", pageKeyword: "new", failure: context.DeadlineExceeded},
		{name: "collection error", pageKeyword: "new", failure: errors.New("collection failed")},
		{name: "AI preflight deadline", pageKeyword: "old", includeAI: true, failure: context.DeadlineExceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: tc.pageKeyword}
			if tc.includeAI {
				client.aiProbeErr = tc.failure
			} else {
				client.collectionErr = tc.failure
			}
			session := newFocusedSearchBatchSession(t, client)
			var err error
			if tc.includeAI {
				result, next, more, searchErr := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
				err = searchErr
				if result.Feeds != nil || result.AIChat != nil || next != nil || more {
					t.Fatalf("failed AI search returned a batch: result=%+v next=%v more=%t", result, next, more)
				}
			} else {
				feeds, next, more, searchErr := session.SearchBatch(context.Background(), "new", nil, nil, 1)
				err = searchErr
				if feeds != nil || next != nil || more {
					t.Fatalf("failed search returned a batch: feeds=%v next=%v more=%t", feeds, next, more)
				}
			}
			if !errors.Is(err, tc.failure) {
				t.Fatalf("search error was not preserved: got=%v want=%v", err, tc.failure)
			}
			assertFocusedSearchResults(t, session, false)
			if len(session.opToken) != 1 {
				t.Fatal("failed search did not release the operation token")
			}
		})
	}
}

func TestSearchBatchWithAIStageFailuresUseRealCallChain(t *testing.T) {
	cases := []struct {
		name           string
		targetErrAt    int
		targetErr      error
		collectionErr  error
		stage          string
		targetCalls    int
		collections    int
		aiProbes       int
	}{
		{name: "preflight route", targetErrAt: 1, targetErr: context.DeadlineExceeded, stage: "search.preflight_route", targetCalls: 1},
		{name: "route", targetErrAt: 2, targetErr: context.DeadlineExceeded, stage: "search.route", targetCalls: 2},
		{name: "collect", collectionErr: context.DeadlineExceeded, stage: "search.collect", targetCalls: 2, collections: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &searchP0CDPClient{
				feedBatch:     true,
				searchRoute:   true,
				searchKeyword: "new",
			}
			session := newFocusedSearchBatchSession(t, client)
			client.targetCalls = 0
			client.collections = 0
			client.aiProbes = 0
			client.targetErrAt = tc.targetErrAt
			client.targetErr = tc.targetErr
			client.collectionErr = tc.collectionErr
			result, next, more, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
			if err == nil || err.Error() != tc.stage+": context deadline exceeded" || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("real search call returned wrong stage: result=%+v next=%v more=%t err=%v", result, next, more, err)
			}
			if result.Feeds != nil || result.AIChat != nil || next != nil || more {
				t.Fatalf("failed AI search returned partial results: result=%+v next=%v more=%t", result, next, more)
			}
			if client.targetCalls != tc.targetCalls || client.collections != tc.collections || client.aiProbes != tc.aiProbes {
				t.Fatalf("wrong call path: targets=%d collections=%d AI probes=%d", client.targetCalls, client.collections, client.aiProbes)
			}
			assertFocusedSearchResults(t, session, false)
			if len(session.opToken) != 1 {
				t.Fatal("failed staged search did not release the operation token")
			}
		})
	}
}

func TestSearchBatchWithAIPostCollectDeadline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active bool
		parent error
		inject error
		want   error
	}{
		{name: "inactive local timeout"},
		{name: "active without reply", active: true, inject: context.DeadlineExceeded},
		{name: "parent deadline", parent: context.DeadlineExceeded, want: context.DeadlineExceeded},
		{name: "parent canceled", parent: context.Canceled, want: context.Canceled},
		{name: "independent cancel", inject: context.Canceled, want: context.Canceled},
		{name: "fatal deadline", inject: fatalWait(context.DeadlineExceeded), want: context.DeadlineExceeded},
		{name: "renderer fatal", inject: ErrFatalRendererError, want: ErrFatalRendererError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
			session := newFocusedSearchBatchSession(t, client)
			client.targetCalls, client.collections, client.aiProbes = 0, 0, 0
			client.aiProbeExpressions = nil
			limit := 15 * time.Second
			if tc.parent == context.DeadlineExceeded {
				limit = time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			client.aiProbeHook = func(eval context.Context, n int) ([]byte, error) {
				if n == 1 {
					client.searchKeyword = "new"
					return []byte(fmt.Sprintf(`{"result":{"type":"string","value":"{\"active\":%t}"}}`, tc.active)), nil
				}
				if tc.inject != nil {
					return nil, tc.inject
				}
				if tc.parent == context.Canceled {
					cancel()
				}
				select {
				case <-eval.Done():
					return nil, eval.Err()
				case <-time.After(8 * time.Second):
					t.Error("AI evaluation context did not end")
					return nil, context.Canceled
				}
			}
			result, next, more, err := session.SearchBatchWithAI(ctx, "new", nil, nil, 1)
			exprs := client.aiProbeExpressions
			if client.targetCalls != 2 || client.collections != 1 || client.aiProbes != 2 || len(exprs) != 2 ||
				!strings.HasSuffix(exprs[0], "true)") || !strings.HasSuffix(exprs[1], "false)") {
				t.Fatalf("wrong path: targets=%d collections=%d probes=%d err=%v", client.targetCalls, client.collections, client.aiProbes, err)
			}
			if len(session.opToken) != 1 || ctx.Err() != tc.parent || result.AIChat != nil || !errors.Is(err, tc.want) {
				t.Fatalf("token=%d parent=%v AI=%v err=%v", len(session.opToken), ctx.Err(), result.AIChat, err)
			}
			if tc.want != nil {
				if result.Feeds != nil || next != nil || more || isFatalWaitError(err) != isFatalWaitError(tc.inject) {
					t.Fatalf("unexpected failure: result=%+v next=%v more=%t err=%v", result, next, more, err)
				}
				if tc.parent == context.DeadlineExceeded && err.Error() != "search.ai_read: context deadline exceeded" {
					t.Fatalf("wrong deadline stage: %v", err)
				}
				assertFocusedSearchResults(t, session, false)
				return
			}
			if len(result.Feeds) != 1 || result.Feeds[0].ID != "a" || !more || next == nil || !reflect.DeepEqual(next.ReturnedIDs, []string{"a"}) {
				t.Fatalf("unexpected batch: result=%+v next=%v more=%t", result, next, more)
			}
			if got, err := session.resolveResult("0"); err != nil || got.ID != "a" {
				t.Fatalf("new index: feed=%+v err=%v", got, err)
			}
			if _, err := session.resolveResult("old-0"); err == nil {
				t.Fatal("old ID still resolves")
			}
		})
	}
}

func TestSearchBatchWithAILocalProbeTimeoutCommitsResults(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "new"}
	session := newFocusedSearchBatchSession(t, client)
	client.targetCalls = 0
	client.collections = 0
	client.aiProbes = 0
	client.aiProbeErr = context.DeadlineExceeded
	result, next, more, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	if err != nil || len(result.Feeds) != 1 || result.Feeds[0].ID != "a" || result.AIChat != nil || next == nil || !more {
		t.Fatalf("local AI timeout did not return the collected batch: result=%+v next=%v more=%t err=%v", result, next, more, err)
	}
	if client.targetCalls != 2 || client.collections != 1 || client.aiProbes != 1 {
		t.Fatalf("wrong call path: targets=%d collections=%d AI probes=%d", client.targetCalls, client.collections, client.aiProbes)
	}
	session.mu.Lock()
	keyword := session.searchKeyword
	resultCount := len(session.semanticResultsLocked())
	nextResultIndex := session.nextResultIndex
	session.mu.Unlock()
	if keyword != "new" || resultCount != 1 || nextResultIndex != 1 {
		t.Fatalf("new search was not committed: keyword=%q results=%d nextResultIndex=%d", keyword, resultCount, nextResultIndex)
	}
	if got, err := session.resolveResult("0"); err != nil || got.ID != "a" {
		t.Fatalf("new result index was not committed: feed=%+v err=%v", got, err)
	}
	if _, err := session.resolveResult("old-0"); err == nil {
		t.Fatal("successful replacement retained an old note ID reference")
	}
	if len(session.opToken) != 1 {
		t.Fatal("successful search did not release the operation token")
	}
}

func TestSearchBatchWithAITimeoutStages(t *testing.T) {
	deadlineContext := func() (context.Context, context.CancelFunc) {
		return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	}

	t.Run("begin", func(t *testing.T) {
		session := newFocusedSearchBatchSession(t, &searchP0CDPClient{})
		ctx, cancel := deadlineContext()
		defer cancel()
		_, _, _, err := session.SearchBatchWithAI(ctx, "new", nil, nil, 1)
		if err == nil || err.Error() != "search.begin: context deadline exceeded" || !errors.Is(err, context.DeadlineExceeded) || len(session.opToken) != 1 {
			t.Fatalf("begin deadline stage mismatch: err=%v token=%d", err, len(session.opToken))
		}
	})

	t.Run("AI read parent deadline", func(t *testing.T) {
		session := newFocusedSearchBatchSession(t, &searchP0CDPClient{})
		ctx, cancel := deadlineContext()
		defer cancel()
		reply, err := readAIResponseFromState(ctx, session.page.Context(ctx), &evalTimeoutCounter{}, nil)
		if reply != nil || err != context.DeadlineExceeded {
			t.Fatalf("AI read did not propagate parent deadline: reply=%+v err=%v", reply, err)
		}
	})

	for _, tc := range []struct {
		name               string
		markTimeoutStages  bool
		wantStage          bool
	}{
		{name: "UI entry marked", markTimeoutStages: true, wantStage: true},
		{name: "UI entry unmarked", markTimeoutStages: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := deadlineContext()
			defer cancel()
			err := NewSearchAction(nil).searchByUI(ctx, nil, &evalTimeoutCounter{}, "new", "about:blank", tc.markTimeoutStages)
			if tc.wantStage {
				if err == nil || err.Error() != "search.ui_entry: context deadline exceeded" || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("marked UI entry deadline mismatch: %v", err)
				}
			} else if err != context.DeadlineExceeded {
				t.Fatalf("unmarked UI entry changed deadline error: %v", err)
			}
		})
	}

	t.Run("end signal", func(t *testing.T) {
		client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "new"}
		session := newFocusedSearchBatchSession(t, client)
		client.targetCalls = 0
		client.collections = 0
		client.endSignalErr = context.DeadlineExceeded
		result, next, more, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 5)
		if err == nil || err.Error() != "search.end_signal: context deadline exceeded" || !errors.Is(err, context.DeadlineExceeded) || result.Feeds != nil || next != nil || more || len(session.opToken) != 1 {
			t.Fatalf("end-signal deadline stage mismatch: result=%+v next=%v more=%t err=%v", result, next, more, err)
		}
		if result.AIChat != nil || client.targetCalls != 2 || client.collections != 1 {
			t.Fatalf("end-signal failure returned AI or skipped real collection: result=%+v targets=%d collections=%d", result, client.targetCalls, client.collections)
		}
		assertFocusedSearchResults(t, session, false)
	})

	t.Run("finalize", func(t *testing.T) {
		client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "new"}
		session := newFocusedSearchBatchSession(t, client)
		session.evalJS = func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
			return nil, context.DeadlineExceeded
		}
		result, next, more, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
		if err == nil || err.Error() != "search.finalize: context deadline exceeded" || !errors.Is(err, context.DeadlineExceeded) || result.Feeds != nil || next != nil || more || len(session.opToken) != 1 {
			t.Fatalf("finalize deadline stage mismatch: result=%+v next=%v more=%t err=%v", result, next, more, err)
		}
		if result.AIChat != nil {
			t.Fatalf("finalize failure returned AI chat: %+v", result.AIChat)
		}
		assertFocusedSearchResults(t, session, false)
	})

	t.Run("non-AI first page", func(t *testing.T) {
		session := newFocusedSearchBatchSession(t, &searchP0CDPClient{})
		ctx, cancel := deadlineContext()
		defer cancel()
		_, _, _, err := session.SearchBatch(ctx, "new", nil, nil, 1)
		if err != context.DeadlineExceeded {
			t.Fatalf("non-AI first page was stage-marked: %v", err)
		}
	})

	t.Run("AI continuation", func(t *testing.T) {
		session := newFocusedSearchBatchSession(t, &searchP0CDPClient{})
		ctx, cancel := deadlineContext()
		defer cancel()
		_, _, _, err := session.SearchBatchWithAI(ctx, "new", nil, &FeedCursor{}, 1)
		if err != context.DeadlineExceeded {
			t.Fatalf("AI continuation was stage-marked: %v", err)
		}
	})
}

func TestSearchBatchFailurePreservesResultsOutsideKeywordReplacement(t *testing.T) {
	t.Run("same keyword", func(t *testing.T) {
		failure := errors.New("same-keyword refresh failed")
		client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old", collectionErr: failure}
		session := newFocusedSearchBatchSession(t, client)
		_, _, _, err := session.SearchBatch(context.Background(), "old", nil, nil, 1)
		if !errors.Is(err, failure) {
			t.Fatalf("same-keyword error was not preserved: %v", err)
		}
		assertFocusedSearchResults(t, session, true)
	})

	t.Run("invalid filters", func(t *testing.T) {
		client := &searchP0CDPClient{searchRoute: true, searchKeyword: "new"}
		session := newFocusedSearchBatchSession(t, client)
		targetCalls := client.targetCalls
		_, _, _, err := session.SearchBatch(context.Background(), "new", []FilterOption{{SortBy: "invalid-sort"}}, nil, 1)
		if err == nil {
			t.Fatal("invalid filter was accepted")
		}
		if client.targetCalls != targetCalls {
			t.Fatalf("invalid filters triggered Target query: before=%d after=%d", targetCalls, client.targetCalls)
		}
		assertFocusedSearchResults(t, session, true)
		if len(session.opToken) != 1 {
			t.Fatal("invalid filters did not release the operation token")
		}
	})

	t.Run("canceled before operation", func(t *testing.T) {
		client := &searchP0CDPClient{searchRoute: true, searchKeyword: "new"}
		session := newFocusedSearchBatchSession(t, client)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, _, err := session.SearchBatch(ctx, "new", nil, nil, 1)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-operation cancellation was not preserved: %v", err)
		}
		assertFocusedSearchResults(t, session, true)
	})
}

func TestSearchBatchFailedFinalRefreshInvalidatesPreviousResults(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "new"}
	session := newFocusedSearchBatchSession(t, client)
	failure := errors.New("final refresh failed")
	session.evalJS = func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
		return nil, failure
	}
	feeds, next, more, err := session.SearchBatch(context.Background(), "new", nil, nil, 1)
	if !errors.Is(err, failure) || feeds != nil || next != nil || more {
		t.Fatalf("final refresh failure changed its return: feeds=%v next=%v more=%t err=%v", feeds, next, more, err)
	}
	assertFocusedSearchResults(t, session, false)
	if len(session.opToken) != 1 {
		t.Fatal("final refresh failure did not release the operation token")
	}
}

func TestSearchBatchSuccessfulKeywordReplacementCommitsNewResults(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "new"}
	session := newFocusedSearchBatchSession(t, client)
	feeds, next, more, err := session.SearchBatch(context.Background(), "new", nil, nil, 1)
	if err != nil || len(feeds) != 1 || feeds[0].ID != "a" || next == nil || !more {
		t.Fatalf("successful replacement returned an unexpected batch: feeds=%v next=%v more=%t err=%v", feeds, next, more, err)
	}
	session.mu.Lock()
	keyword := session.searchKeyword
	results := len(session.semanticResultsLocked())
	session.mu.Unlock()
	if keyword != "new" || results != 1 {
		t.Fatalf("new search was not committed: keyword=%q results=%d", keyword, results)
	}
	if got, err := session.resolveResult("0"); err != nil || got.ID != "a" {
		t.Fatalf("new result index was not committed: feed=%+v err=%v", got, err)
	}
	if _, err := session.resolveResult("old-0"); err == nil {
		t.Fatal("successful replacement retained an old note ID reference")
	}
}

func TestSearchBatchFailedPreflightAfterHomePreservesHomeResults(t *testing.T) {
	client := &searchP0CDPClient{
		feedBatch:            true,
		searchRoute:          true,
		searchKeyword:        "A",
		homeCollectionResult: `{"dom":[{"id":"home-a","modelType":"note"},{"id":"home-b","modelType":"note"}],"state":[]}`,
	}
	session := newFocusedSearchBatchSession(t, client)
	if feeds, _, _, err := session.SearchBatch(context.Background(), "A", nil, nil, 1); err != nil || len(feeds) != 1 || feeds[0].ID != "a" {
		t.Fatalf("search A failed: feeds=%v err=%v", feeds, err)
	}
	client.searchRoute = false
	if feeds, _, _, err := session.ListFeedsBatch(context.Background(), nil, 1); err != nil || len(feeds) != 1 || feeds[0].ID != "home-a" {
		t.Fatalf("home list failed: feeds=%v err=%v", feeds, err)
	}
	client.aiProbeErr = context.DeadlineExceeded
	result, next, more, err := session.SearchBatchWithAI(context.Background(), "B", nil, nil, 1)
	if !errors.Is(err, context.DeadlineExceeded) || result.Feeds != nil || result.AIChat != nil || next != nil || more || client.aiProbes != 1 || client.collections != 2 {
		t.Fatalf("search B preflight did not fail as expected: result=%+v next=%v more=%t probes=%d collections=%d err=%v", result, next, more, client.aiProbes, client.collections, err)
	}
	session.mu.Lock()
	keyword, count, refs := session.searchKeyword, session.nextResultIndex, len(session.results)
	session.mu.Unlock()
	if keyword != "" || count != 1 || refs != 2 {
		t.Fatalf("failed search changed home results: keyword=%q count=%d refs=%d", keyword, count, refs)
	}
	for _, tc := range []struct{ ref, id string }{{"0", "home-a"}, {"home-a", "home-a"}} {
		feed, err := session.resolveResult(tc.ref)
		if err != nil || feed.ID != tc.id {
			t.Errorf("home result %q: feed=%+v err=%v", tc.ref, feed, err)
		}
	}
	if _, err := session.resolveResult("a"); err == nil {
		t.Fatal("home results retained the previous search ID")
	}
}

func TestResponseGuidanceMatchesSerializedFullGuidance(t *testing.T) {
	results, n := replaceSessionResults([]Feed{{ID: "seen"}, {ID: "seen"}, {}, {ID: "unseen"}})
	for _, variant := range []struct {
		name string
		s    *BrowseSession
	}{
		{"empty", &BrowseSession{}},
		{"first unseen missing ID", &BrowseSession{results: results, nextResultIndex: n, seenNotes: map[string]bool{"seen": true}}},
		{"all seen", &BrowseSession{results: map[string]Feed{"0": {ID: "a"}, "1": {ID: "b"}}, nextResultIndex: 2, seenNotes: map[string]bool{"a": true, "b": true}}},
		{"open note", &BrowseSession{results: results, nextResultIndex: n, opened: true, read: true}},
		{"notifications", &BrowseSession{notification: browseNotificationState{
			active: true,
			items:  []NotificationItem{{NotificationRef: "ignored"}, {NotificationRef: "first", Actionable: true}, {NotificationRef: "second", Actionable: true}},
		}}},
	} {
		t.Run(variant.name, func(t *testing.T) {
			for _, exclude := range []string{"", "open_note", "reply_notification", "get_note_detail"} {
				for _, cont := range []*NextStep{nil, {Tool: "next_page", Args: map[string]any{"cursor": "continuation"}}} {
					full := variant.s.Guidance(exclude, cont)
					got := variant.s.ResponseGuidance(exclude, cont)
					if !reflect.DeepEqual(got.AvailableTools, full.AvailableTools) || !reflect.DeepEqual(got.NextStep, full.NextStep) {
						t.Fatalf("changed wire metadata: want %+v, got %+v", full, got)
					}
				}
			}
		})
	}
}
