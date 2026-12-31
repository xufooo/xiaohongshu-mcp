package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
	"github.com/xpzouying/xiaohongshu-mcp/humanize"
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
	rawPage, rawElement := newSearchP0Element(t, client)
	manager := NewBrowseSessionManager(time.Minute)
	t.Cleanup(manager.CloseAll)
	session := manager.Create(nil, nil, nil)
	session.mu.Lock()
	cfg := humanize.DefaultConfig()
	cfg.Keyboard.TypoProbability = 0
	actor := humanize.New(rawPage, cfg)
	session.page = hrod.NewElement(rawElement, actor).Page().Context(context.Background())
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
		{name: "collect", collectionErr: context.DeadlineExceeded, stage: "search.collect", targetCalls: 2, collections: 1},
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
				if tc.name == "independent cancel" {
					session.mu.Lock()
					block := session.aiBlock
					session.mu.Unlock()
					if block.disabled || block.identity != "" || block.keyword != "" || block.requireIdentity {
						t.Fatalf("independent cancellation committed AI state: %+v", block)
					}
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

func TestSearchBatchNormalSnapshotIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, before, after, conversation, text, want string
		active                                       bool
		length                                       int
	}{
		{"DOM removed", "rold", "rold", "rold", "old", "blocked", true, 100},
		{"ID removed", "rold", "", "rold", "old", "blocked", true, 0},
		{"inactive", "rold", "rold", "rold", "old", "blocked", false, 0},
		{"different kind", "rold", "mnew", "mnew", "new", "blocked", true, 0},
		{"new round", "rold", "rnew", "rnew", "new", "reply", true, 0},
		{"new message", "mold", "mnew", "mnew", "new", "reply", true, 0},
		{"first reply", "", "", "", "new", "reply", false, 0},
		{"first bound reply", "", "rnew", "rnew", "new", "reply", false, 0},
		{"first conflicting reply", "", "rnew", "rold", "old", "late", false, 0},
		{"first delayed conversation", "", "rnew", "", "", "late", false, 0},
		{"first empty", "", "", "", "", "empty", false, 0},
		{"late stale", "rold", "rnew", "rold", "old", "late", true, 0},
		{"late absent", "rold", "rnew", "", "", "late", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
			s := newFocusedSearchBatchSession(t, client)
			if tc.before == "" {
				s.mu.Lock()
				s.searchKeyword, s.results, s.nextResultIndex = "", nil, 0
				s.mu.Unlock()
			}
			client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
				switch n {
				case 1:
					client.searchKeyword = "new"
					return aiProbeResult(tc.before, "", "", tc.active, tc.length)
				case 2:
					return aiProbeResult(tc.after, tc.conversation, tc.text, false, 0, "new")
				case 3, 4:
					return aiProbeResult("rold", "rold", "old", false, 0, "new")
				}
				return aiProbeResult("rnew", "rnew", "new", false, 0, "new")
			}
			got, _, _, err := s.SearchBatchWithAI(ctx, "new", nil, nil, 1)
			s.mu.Lock()
			block, word := s.aiBlock, s.searchKeyword
			s.mu.Unlock()
			if err != nil || len(got.Feeds) != 1 || got.Feeds[0].ID != "a" || client.aiProbes != 2 || len(s.opToken) != 1 ||
				word != "new" || block.disabled != (tc.want == "blocked") || (!block.disabled && block.identity != tc.after) ||
				(got.AIChat != nil) != (tc.want == "reply") || (got.AIChat != nil && got.AIChat.Content != "new") ||
				slices.Contains(s.Guidance("", nil).AvailableTools, "get_ai_summary") == (tc.want == "blocked") {
				t.Fatalf("result=%v err=%v probes=%d block=%+v", got, err, client.aiProbes, block)
			}
			if tc.want == "blocked" || tc.want == "late" || (tc.before == "" && tc.after != "" && tc.want == "reply") {
				probes := client.aiProbes
				if summary, err := s.AISummary(ctx); err == nil || summary != nil || len(s.opToken) != 1 {
					t.Fatalf("stale summary=%v err=%v probes=%d", summary, err, client.aiProbes)
				}
				if tc.want == "blocked" && client.aiProbes != probes {
					t.Fatalf("disabled summary probed again: before=%d after=%d", probes, client.aiProbes)
				}
			}
			if tc.want == "late" {
				if got, _, _, err := s.SearchBatchWithAI(ctx, "new", nil, nil, 1); err != nil || got.AIChat != nil || client.aiProbes != 4 || len(s.opToken) != 1 {
					t.Fatalf("stale same-word reply=%v err=%v", got, err)
				}
				if summary, err := s.AISummary(ctx); err != nil || summary == nil || summary.Keyword != "new" || summary.Content != "new" || len(s.opToken) != 1 {
					t.Fatalf("late summary=%v err=%v", summary, err)
				}
			}
		})
	}
}

func TestSearchBatchVerifiedNormalSnapshotReplacementRebindsIdentity(t *testing.T) {
	newState := searchIdentityFixture(t, "new", "round-new", "round-new", "message-new", "message-new")
	newState = json.RawMessage(strings.Replace(string(newState), `"id":"old"`, `"id":"new"`, 1))
	client := &searchP0CDPClient{
		feedBatch: true, searchRoute: true, searchAIRoute: true, searchKeyword: "old", searchKeywordOnInput: "new",
		inputProbe: `,"focusedTarget":true`,
		searchStateFixture:  searchIdentityFixture(t, "old", "round-old", "round-old", "message-old", "message-old"),
		searchFixtureHref:   "https://www.xiaohongshu.com/search_result_ai?keyword=old",
		searchFixtureInput:  "old",
		searchResultFixture: newState,
		searchResultHref:    "https://www.xiaohongshu.com/search_result_ai?keyword=new",
		searchResultInput:   "new",
	}
	session := newFocusedSearchBatchSession(t, client)
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		if n == 1 {
			return aiProbeResult("rround-old", "rround-old", "old", true, 3, "old")
		}
		return aiProbeResult("rround-new", "rround-new", "new", false, 3, "new")
	}
	result, _, _, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	session.mu.Lock()
	block := session.aiBlock
	session.mu.Unlock()
	if err != nil || len(result.Feeds) != 1 || result.AIChat == nil || result.AIChat.Content != "new" ||
		client.aiProbes != 2 || block.disabled || block.identity != "rround-new" {
		t.Fatalf("normal snapshot replacement failed to rebind: result=%+v err=%v probes=%d block=%+v", result, err, client.aiProbes, block)
	}
}

func TestSearchBatchVerifiedCommittedBaselineRebindsIdentity(t *testing.T) {
	newState := searchIdentityFixture(t, "new", "round-new", "round-new", "message-new", "message-new")
	newState = json.RawMessage(strings.Replace(string(newState), `"id":"old"`, `"id":"new"`, 1))
	client := &searchP0CDPClient{
		feedBatch: true, searchRoute: true, searchAIRoute: true, searchKeyword: "old", searchKeywordOnInput: "new",
		inputProbe: `,"focusedTarget":true`,
		searchStateFixture: searchCommittedIdentityFixture(t, "old", "round-old", "message-old", "conversation-old"),
		searchFixtureHref: "https://www.xiaohongshu.com/search_result_ai?keyword=old", searchFixtureInput: "old",
		searchResultFixture: newState,
		searchResultHref: "https://www.xiaohongshu.com/search_result_ai?keyword=new", searchResultInput: "new",
	}
	session := newFocusedSearchBatchSession(t, client)
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		if n == 1 {
			return aiProbeResult("rround-old", "rround-old", "old", true, 3, "old")
		}
		return aiProbeResult("rround-new", "rround-new", "new", false, 3, "new")
	}
	result, _, _, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	session.mu.Lock()
	block := session.aiBlock
	session.mu.Unlock()
	if err != nil || len(result.Feeds) != 1 || result.AIChat == nil || result.AIChat.Content != "new" ||
		client.aiProbes != 2 || client.searchBaselineProbes != 2 || block.disabled || block.identity != "rround-new" ||
		!block.excluded["rround-old"] || !block.excluded["mmessage-old"] {
		t.Fatalf("committed baseline failed to rebind: result=%+v err=%v probes=%d baseline=%d block=%+v", result, err, client.aiProbes, client.searchBaselineProbes, block)
	}
}

func TestSearchBatchCommittedMissingStateSupportsContinuousKeywordSwitches(t *testing.T) {
	newState := searchIdentityFixture(t, "new", "round-new", "round-new", "message-new", "message-new")
	newState = json.RawMessage(strings.Replace(string(newState), `"id":"old"`, `"id":"new"`, 1))
	nextState := searchIdentityFixture(t, "next", "round-next", "round-next", "message-next", "message-next")
	nextState = json.RawMessage(strings.Replace(string(nextState), `"id":"old"`, `"id":"next"`, 1))
	client := &searchP0CDPClient{
		feedBatch: true, searchRoute: true, searchAIRoute: true, searchKeyword: "old", searchKeywordOnInput: "new",
		inputProbe: `,"focusedTarget":true`,
		searchStateFixture: searchCommittedIdentityFixture(t, "old", "round-old", "message-old", "conversation-old"),
		searchFixtureHref: "https://www.xiaohongshu.com/search_result_ai?keyword=old", searchFixtureInput: "old",
		searchResultFixture: newState,
		searchResultHref: "https://www.xiaohongshu.com/search_result_ai?keyword=new", searchResultInput: "new",
	}
	session := newFocusedSearchBatchSession(t, client)
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		switch n {
		case 1:
			return aiProbeMissingStateResult("old", "round-old", "message-old", "conversation-old", "cached old")
		case 2:
			return aiProbeMissingStateResult("new", "round-new", "message-new", "conversation-new", "new answer")
		case 3:
			return aiProbeMissingStateResult("new", "round-new", "message-new", "conversation-new", "cached new")
		default:
			return aiProbeMissingStateResult("next", "round-next", "message-next", "conversation-next", "next answer")
		}
	}
	first, _, _, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	if err != nil || len(first.Feeds) != 1 || first.AIChat == nil || first.AIChat.Content != "new answer" ||
		client.aiProbes != 2 || client.searchBaselineProbes != 2 {
		t.Fatalf("first replacement failed: result=%+v err=%v probes=%d baseline=%d", first, err, client.aiProbes, client.searchBaselineProbes)
	}

	client.searchKeywordOnInput = "next"
	client.searchStateFixture = searchCommittedIdentityFixture(t, "new", "round-new", "message-new", "conversation-new")
	client.searchFixtureHref = "https://www.xiaohongshu.com/search_result_ai?keyword=new"
	client.searchFixtureInput = "new"
	client.searchResultFixture = nextState
	client.searchResultHref = "https://www.xiaohongshu.com/search_result_ai?keyword=next"
	client.searchResultInput = "next"
	client.searchBaselineProbes = 0
	second, _, _, err := session.SearchBatchWithAI(context.Background(), "next", nil, nil, 1)
	session.mu.Lock()
	block := session.aiBlock
	session.mu.Unlock()
	if err != nil || len(second.Feeds) != 1 || second.AIChat == nil || second.AIChat.Content != "next answer" ||
		client.aiProbes != 4 || client.searchBaselineProbes != 2 || block.disabled || block.identity != "rround-next" ||
		!block.excluded["rround-old"] || !block.excluded["mmessage-old"] ||
		!block.excluded["rround-new"] || !block.excluded["mmessage-new"] {
		t.Fatalf("continuous replacement lost identity isolation: result=%+v err=%v probes=%d baseline=%d block=%+v", second, err, client.aiProbes, client.searchBaselineProbes, block)
	}
}

func TestSearchBatchVerifiedCommittedBaselineAllowsDelayedAISummary(t *testing.T) {
	newState := searchIdentityFixture(t, "new", "round-new", "round-new", "message-new", "message-new")
	newState = json.RawMessage(strings.Replace(string(newState), `"id":"old"`, `"id":"new"`, 1))
	client := &searchP0CDPClient{
		feedBatch: true, searchRoute: true, searchAIRoute: true, searchKeyword: "old", searchKeywordOnInput: "new",
		inputProbe: `,"focusedTarget":true`,
		searchStateFixture: searchCommittedIdentityFixture(t, "old", "round-old", "message-old", "conversation-old"),
		searchFixtureHref: "https://www.xiaohongshu.com/search_result_ai?keyword=old", searchFixtureInput: "old",
		searchResultFixture: newState,
		searchResultHref: "https://www.xiaohongshu.com/search_result_ai?keyword=new", searchResultInput: "new",
	}
	session := newFocusedSearchBatchSession(t, client)
	client.aiProbeHook = func(eval context.Context, n int) ([]byte, error) {
		switch n {
		case 1:
			<-eval.Done()
			return nil, eval.Err()
		case 2:
			return aiProbeResult("", "", "", false, 0, "new")
		default:
			return aiProbeResult("rround-new", "rround-new", "delayed answer", false, 0, "new")
		}
	}
	result, _, _, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	if err != nil || len(result.Feeds) != 1 || result.AIChat != nil {
		t.Fatalf("search did not preserve a pending summary: result=%+v err=%v", result, err)
	}
	summary, err := session.AISummary(context.Background())
	if err != nil || summary == nil || summary.Keyword != "new" || summary.Content != "delayed answer" {
		t.Fatalf("verified delayed summary was not readable: summary=%+v err=%v", summary, err)
	}
	session.mu.Lock()
	block := session.aiBlock
	session.mu.Unlock()
	if block.disabled || block.identity != "rround-new" || !block.excluded["rround-old"] || !block.excluded["mmessage-old"] {
		t.Fatalf("delayed summary lost the verified identity boundary: %+v", block)
	}
}

func TestSearchBatchMissingStateIdentityAllowsDelayedSummaryAndRejectsReplay(t *testing.T) {
	newState := searchIdentityFixture(t, "new", "round-new", "round-new", "message-new", "message-new")
	newState = json.RawMessage(strings.Replace(string(newState), `"id":"old"`, `"id":"new"`, 1))
	client := &searchP0CDPClient{
		feedBatch: true, searchRoute: true, searchAIRoute: true, searchKeyword: "old", searchKeywordOnInput: "new",
		inputProbe: `,"focusedTarget":true`,
		searchStateFixture: searchCommittedIdentityFixture(t, "old", "round-old", "message-old", "conversation-old"),
		searchFixtureHref: "https://www.xiaohongshu.com/search_result_ai?keyword=old", searchFixtureInput: "old",
		searchResultFixture: newState,
		searchResultHref: "https://www.xiaohongshu.com/search_result_ai?keyword=new", searchResultInput: "new",
	}
	session := newFocusedSearchBatchSession(t, client)
	client.aiProbeHook = func(eval context.Context, n int) ([]byte, error) {
		switch n {
		case 1:
			return aiProbeResult("rround-old", "rround-old", "old", true, 3, "old")
		case 2:
			return aiProbeMissingStateResult("new", "round-new", "message-new", "conversation-new", "")
		default:
			return aiProbeMissingStateResult("new", "round-new", "message-new", "conversation-new", "delayed answer")
		}
	}
	result, _, _, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	if err != nil || len(result.Feeds) != 1 || result.AIChat != nil {
		t.Fatalf("search did not preserve the pending summary: result=%+v err=%v", result, err)
	}
	summary, err := session.AISummary(context.Background())
	if err != nil || summary == nil || summary.Keyword != "new" || summary.Content != "delayed answer" {
		t.Fatalf("missing-state delayed summary was not readable: summary=%+v err=%v", summary, err)
	}
	session.mu.Lock()
	block := session.aiBlock
	session.mu.Unlock()
	if block.disabled || block.identity != "rround-new" || !block.excluded["rround-old"] || !block.excluded["mmessage-old"] {
		t.Fatalf("missing-state summary lost its identity boundary: %+v", block)
	}
	client.aiProbeHook = func(context.Context, int) ([]byte, error) {
		return aiProbeMissingStateResult("new", "round-new", "message-new", "conversation-new", "replayed", "rround-new", "mmessage-new", "rround-old")
	}
	probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, &block), session.page, nil, "", -1)
	if err != nil || !probe.IdentityConflict || probe.ConversationText != "" {
		t.Fatalf("old alias replay escaped missing-state identity binding: probe=%+v err=%v", probe, err)
	}
}

func TestSearchBatchVerifiedBaselineExcludesAliasesWithoutAuthorizingRecovery(t *testing.T) {
	ref := func(value any) any { return map[string]any{"__v_isRef": true, "value": value} }
	makeRound := func(messageID string) any {
		return ref(map[string]any{
			"userMessage": ref(map[string]any{"msgId": ref(messageID), "text": "old"}),
			"aiMessage":   ref(map[string]any{"text": "cached", "isFinished": true}),
		})
	}
	oldState, err := json.Marshal(map[string]any{
		"search": ref(map[string]any{
			"searchKeyword":         ref("old"),
			"currentUserMessageId": ref("2"),
			"userMessageId":        ref("2"),
			"feeds":                ref([]any{map[string]any{"id": "old", "title": "old result"}}),
		}),
		"conversation": ref(map[string]any{"activeConversation": ref(map[string]any{
			"conversationId": ref("conversation-old"),
			"rounds":         ref([]any{makeRound("3"), makeRound("2")}),
		})}),
	})
	if err != nil {
		t.Fatal(err)
	}
	newState := searchIdentityFixture(t, "new", "round-new", "round-new", "message-new", "message-new")
	newState = json.RawMessage(strings.Replace(string(newState), `"id":"old"`, `"id":"new"`, 1))
	client := &searchP0CDPClient{
		feedBatch: true, searchRoute: true, searchAIRoute: true, searchKeyword: "old", searchKeywordOnInput: "new",
		inputProbe: `,"focusedTarget":true`,
		searchStateFixture: oldState,
		searchFixtureHref: "https://www.xiaohongshu.com/search_result_ai?keyword=old", searchFixtureInput: "old",
		searchResultFixture: newState,
		searchResultHref: "https://www.xiaohongshu.com/search_result_ai?keyword=new", searchResultInput: "new",
	}
	session := newFocusedSearchBatchSession(t, client)
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		if n == 1 {
			return aiProbeResult("m1", "", "", true, 0, "old")
		}
		return aiProbeResult("m3", "m3", "historical answer", false, 0, "new")
	}
	result, _, _, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	if err != nil || len(result.Feeds) != 1 || result.AIChat != nil || client.aiProbes != 2 || client.searchBaselineProbes != 2 {
		t.Fatalf("historical answer escaped baseline isolation: result=%+v err=%v probes=%d baseline=%d", result, err, client.aiProbes, client.searchBaselineProbes)
	}
	session.mu.Lock()
	block := session.aiBlock
	session.mu.Unlock()
	if !block.disabled || block.identity != "m1" || !block.excluded["m2"] || !block.excluded["m3"] {
		t.Fatalf("baseline aliases were not excluded independently of recovery: %+v", block)
	}
}

func TestAISummaryDisabledBlockCannotRebind(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchAIRoute: true, searchKeyword: "new"}
	session := newFocusedSearchBatchSession(t, client)
	session.mu.Lock()
	session.searchKeyword = "new"
	session.aiBlock = searchAIBlock{disabled: true, identity: "rround-old", excluded: map[string]bool{"rround-old": true}}
	before := session.aiBlock
	session.mu.Unlock()
	summary, err := session.AISummary(context.Background())
	if err == nil || summary != nil || client.aiProbes != 0 || len(session.opToken) != 1 {
		t.Fatalf("disabled summary reached the probe: summary=%+v err=%v probes=%d", summary, err, client.aiProbes)
	}
	session.mu.Lock()
	block := session.aiBlock
	session.mu.Unlock()
	if !reflect.DeepEqual(block, before) || slices.Contains(session.Guidance("", nil).AvailableTools, "get_ai_summary") {
		t.Fatalf("disabled block changed or remained advertised: before=%+v after=%+v", before, block)
	}
}

func TestSearchPreflightConflictExcludesSearchAndConversationIdentity(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
	session := newFocusedSearchBatchSession(t, client)
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		if n == 1 {
			client.searchKeyword = "new"
			data, err := aiProbeResult("rB", "rA", "stale", true, 0)
			return []byte(strings.Replace(string(data), `\"conversation_identity\":\"rA\"`, `\"conversation_identity\":\"rA\",\"conversation_user_message_id\":\"old\"`, 1)), err
		}
		return aiProbeResult("rA", "rA", "replayed", false, 0, "new")
	}
	result, _, _, err := session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	if err != nil || len(result.Feeds) != 1 || result.AIChat != nil || client.aiProbes != 2 {
		t.Fatalf("preflight-conflicting reply escaped: result=%+v err=%v probes=%d", result, err, client.aiProbes)
	}
	session.mu.Lock()
	block := session.aiBlock
	session.mu.Unlock()
	if !block.disabled || block.identity != "rB" || !block.excluded["rA"] || !block.excluded["rB"] || !block.excluded["mold"] {
		t.Fatalf("preflight identities were not isolated: %+v", block)
	}
	for _, id := range []string{"rA", "rB"} {
		client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
			return aiProbeResult(id, id, "replayed", false, 0, "new")
		}
		probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, &block), session.page, nil, "", -1)
		reply, _ := normalizeAIResponse(probe)
		if err != nil || !probe.IdentityConflict || reply != nil {
			t.Fatalf("excluded preflight identity %s escaped: probe=%+v reply=%+v err=%v", id, probe, reply, err)
		}
	}

	client = &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
	session = newFocusedSearchBatchSession(t, client)
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		client.searchKeyword = "new"
		return aiProbeResult("", "rlegacy", "old", false, 0)
	}
	result, _, _, err = session.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	if err != nil || result.AIChat != nil || client.aiProbes != 1 {
		t.Fatalf("unverifiable preflight conversation was not isolated: result=%+v err=%v probes=%d", result, err, client.aiProbes)
	}
	session.mu.Lock()
	block = session.aiBlock
	session.mu.Unlock()
	if !block.disabled || block.identity != "" || !block.excluded["rlegacy"] {
		t.Fatalf("unverifiable preflight identity was not retained: %+v", block)
	}
	client.aiProbeHook = func(context.Context, int) ([]byte, error) {
		return aiProbeFallbackResult("new", "legacy", "conv", "old")
	}
	probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, &block), session.page, nil, "", -1)
	reply, _ := normalizeAIResponse(probe)
	if err != nil || !probe.IdentityConflict || reply != nil {
		t.Fatalf("completed fallback fields revived the preflight body: probe=%+v reply=%+v err=%v", probe, reply, err)
	}
}

func TestAISummaryPendingThenComplete(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
	s := newFocusedSearchBatchSession(t, client)
	s.mu.Lock()
	s.searchKeyword, s.results, s.nextResultIndex = "", nil, 0
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		client.searchKeyword = "new"
		return aiProbeResult("", "", "", false, 0)
	}
	if _, _, _, err := s.SearchBatchWithAI(ctx, "new", nil, nil, 1); err != nil {
		t.Fatal(err)
	}
	refresh, cancelRefresh := context.WithCancel(ctx)
	defer cancelRefresh()
	previous := s.evalJS
	s.evalJS = func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
		cancelRefresh()
		return nil, context.Canceled
	}
	s.mu.Lock()
	blockBefore := s.aiBlock
	blockBefore.excluded = maps.Clone(blockBefore.excluded)
	s.mu.Unlock()
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		return aiProbeResult("rdiscard", "rdiscard", "discard", false, 0, "new")
	}
	if discarded, err := s.AISummary(refresh); !errors.Is(err, context.Canceled) || discarded != nil || len(s.opToken) != 1 {
		t.Fatalf("discarded=%+v err=%v", discarded, err)
	}
	s.evalJS = previous
	s.mu.Lock()
	blockAfter := s.aiBlock
	s.mu.Unlock()
	if !reflect.DeepEqual(blockAfter, blockBefore) {
		t.Fatalf("canceled refresh committed block changes: before=%+v after=%+v", blockBefore, blockAfter)
	}
	first := true
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		if first {
			first = false
			data, err := aiProbeResult("rnew", "rnew", "未完", false, 0, "new")
			return []byte(strings.Replace(string(data), `conversation_finished\":true`, `conversation_finished\":false`, 1)), err
		}
		return aiProbeResult("rold", "rold", "old", false, 0, "new")
	}
	if got, err := s.AISummary(ctx); !errors.Is(err, errAIUnconfirmed) || got != nil {
		t.Fatalf("changed round=%+v err=%v", got, err)
	}
	if got, err := s.AISummary(ctx); err == nil || got != nil {
		t.Fatalf("replayed round=%+v err=%v", got, err)
	}
	s.mu.Lock()
	s.aiBlock = searchAIBlock{}
	s.mu.Unlock()
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		return aiProbeResult("rnew", "", "", false, 0)
	}
	if got, err := s.AISummary(ctx); !errors.Is(err, errAIUnconfirmed) || got != nil {
		t.Fatalf("unconfirmed=%+v err=%v", got, err)
	}
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		return aiProbeResult("rold", "rold", "old", false, 0, "new")
	}
	if got, err := s.AISummary(ctx); err == nil || got != nil {
		t.Fatalf("unexpected old round=%+v err=%v", got, err)
	}
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		data, err := aiProbeResult("rnew", "rnew", "未完", false, 0, "new")
		return []byte(strings.Replace(string(data), `conversation_finished\":true`, `conversation_finished\":false`, 1)), err
	}
	got, err := s.AISummary(ctx)
	if err != nil || got == nil || !got.Pending || got.Received != 2 || got.Content != "" || got.Length != 0 || len(s.opToken) != 1 {
		t.Fatalf("pending=%+v err=%v", got, err)
	}
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		return aiProbeResult("rold", "rold", "旧", false, 0, "new")
	}
	if stale, err := s.AISummary(ctx); err == nil || stale != nil || len(s.opToken) != 1 {
		t.Fatalf("stale=%+v err=%v", stale, err)
	}
	child, stop := context.WithCancel(ctx)
	defer stop()
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		stop()
		return nil, context.Canceled
	}
	if canceled, err := s.AISummary(child); !errors.Is(err, context.Canceled) || canceled != nil || len(s.opToken) != 1 {
		t.Fatalf("canceled=%+v err=%v", canceled, err)
	}
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		return aiProbeResult("rnew", "rnew", "完成", false, 0, "new")
	}
	got, err = s.AISummary(ctx)
	if err != nil || got == nil || got.Pending || got.Content != "完成" || got.Length != 2 || len(s.opToken) != 1 {
		t.Fatalf("complete=%+v err=%v", got, err)
	}
}

func TestAITimeoutDropsPollingReplyAndSummaryBinding(t *testing.T) {
	client := &searchP0CDPClient{}
	rawPage, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	for _, prev := range []*aiStateProbe{nil, {Active: true}} {
		start := client.aiProbes
		client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
			if n == start+1 {
				data, err := aiProbeResult("rnew", "rnew", "未完", false, 0, "new")
				return []byte(strings.Replace(string(data),
					`conversation_finished\":true`,
					`conversation_finished\":false`, 1)), err
			}
			return aiProbeTimeoutResult("rnew", "new")
		}
		ctx := context.WithValue(context.Background(), searchAIKey{},
			&searchAIBlock{keyword: "new"})
		reply, err := readAIResponseFromState(ctx, page, nil, prev)
		if err != nil || reply != nil || client.aiProbes != start+2 {
			t.Fatalf("timeout leaked: reply=%+v err=%v probes=%d",
				reply, err, client.aiProbes-start)
		}
	}

	client = &searchP0CDPClient{feedBatch: true, searchRoute: true, searchAIRoute: true, searchKeyword: "new"}
	session := newFocusedSearchBatchSession(t, client)
	session.mu.Lock()
	session.searchKeyword = "new"
	session.mu.Unlock()
	client.aiProbeHook = func(context.Context, int) ([]byte, error) {
		return aiProbeTimeoutResult("rnew", "new")
	}
	if summary, err := session.AISummary(context.Background()); !errors.Is(err, errAITimeout) || errors.Is(err, errAIEmpty) || summary != nil {
		t.Fatalf("timeout summary classification changed: summary=%+v err=%v", summary, err)
	}
	session.mu.Lock()
	block := session.aiBlock
	session.mu.Unlock()
	if block.identity != "" || block.disabled {
		t.Fatalf("timed-out summary committed identity: %+v", block)
	}
}

func TestAISummaryEmptyCompletionRetainsRound(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
	s := newFocusedSearchBatchSession(t, client)
	s.mu.Lock()
	s.searchKeyword = "old"
	s.mu.Unlock()
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		switch n {
		case 1:
			return aiProbeResult("rnew", "rnew", " ", false, 0, "old")
		case 2:
			return aiProbeResult("rold", "rold", "old", false, 0)
		}
		return aiProbeResult("rnew", "rnew", "new", false, 0, "old")
	}
	for i := 0; i < 2; i++ {
		if got, err := s.AISummary(context.Background()); err == nil || got != nil {
			t.Fatalf("probe=%d got=%v err=%v", i, got, err)
		}
	}
	s.mu.Lock()
	block := s.aiBlock
	s.mu.Unlock()
	if block.disabled || block.identity != "rnew" {
		t.Fatalf("empty completion did not retain the verified round: %+v", block)
	}
	if got, err := s.AISummary(context.Background()); err != nil || got == nil || got.Content != "new" {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestAISearchExcludesEarlierSnapshot(t *testing.T) {
	for _, tc := range []struct {
		final string
		fail  bool
	}{{"rB", false}, {"rD", false}, {"rB", true}, {"rD", true}} {
		final := tc.final
		client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
		s := newFocusedSearchBatchSession(t, client)
		s.mu.Lock()
		s.aiBlock = searchAIBlock{identity: "rA"}
		s.mu.Unlock()
		client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
			switch n {
			case 1:
				client.searchKeyword = "new"
				return aiProbeResult("rB", "", "", true, 0)
			case 2:
				return aiProbeResult("rC", "rC", "C", false, 0, "new")
			case 3:
				client.searchKeyword = "next"
				return aiProbeResult("rC", "", "", true, 0)
			}
			return aiProbeResult(final, final, final, false, 0, "next")
		}
		if tc.fail {
			client.endSignalErr = context.DeadlineExceeded
		}
		got, cursor, more, err := s.SearchBatchWithAI(context.Background(), "new", nil, nil, 50)
		if tc.fail {
			if !errors.Is(err, context.DeadlineExceeded) || got.AIChat != nil || got.Feeds != nil || cursor != nil || more || client.aiProbes != 2 {
				t.Fatalf("failed search=%v cursor=%v err=%v", got, cursor, err)
			}
			client.endSignalErr = nil
		} else if err != nil || got.AIChat == nil || got.AIChat.Content != "C" {
			t.Fatalf("first=%v err=%v", got, err)
		}
		got, _, _, err = s.SearchBatchWithAI(context.Background(), "next", nil, nil, 1)
		if err != nil || client.aiProbes != 4 || (got.AIChat != nil) != (final == "rD") || (got.AIChat != nil && got.AIChat.Content != final) {
			t.Fatalf("final=%s got=%v err=%v", final, got, err)
		}
	}
}

func TestAISearchRejectsPreviouslyBoundRound(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
	s := newFocusedSearchBatchSession(t, client)
	s.mu.Lock()
	s.aiBlock = searchAIBlock{identity: "rA"}
	s.mu.Unlock()
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		if n == 1 || n == 3 {
			client.searchKeyword = map[int]string{1: "new", 3: "next"}[n]
			return aiProbeResult("rB", "", "", true, 0)
		}
		if n == 2 {
			return aiProbeResult("rB", "rB", "stale", false, 0)
		}
		return aiProbeResult("rA", "rA", "stale", false, 0)
	}
	got, _, _, err := s.SearchBatchWithAI(context.Background(), "new", nil, nil, 1)
	if err != nil || got.AIChat != nil || len(got.Feeds) != 1 || client.aiProbes != 2 {
		t.Fatalf("result=%v err=%v probes=%d", got, err, client.aiProbes)
	}
	got, _, _, err = s.SearchBatchWithAI(context.Background(), "next", nil, nil, 1)
	if err != nil || got.AIChat != nil || len(got.Feeds) != 1 || client.aiProbes != 4 {
		t.Fatalf("repeated switch result=%v err=%v probes=%d", got, err, client.aiProbes)
	}
}

func TestSearchBatchSnapshotIsolation(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
	session := newFocusedSearchBatchSession(t, client)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client.aiProbeHook = func(eval context.Context, n int) ([]byte, error) {
		if n == 1 {
			return client.expireSnapshot(eval, n)
		}
		return aiProbeResult("rold", "rold", "old", false, 0)
	}
	probes := 1
	checkBlocked := func() {
		t.Helper()
		session.mu.Lock()
		disabled := session.aiBlock.disabled
		session.mu.Unlock()
		if !disabled || len(session.opToken) != 1 || slices.Contains(session.Guidance("", nil).AvailableTools, "get_ai_summary") {
			t.Fatal("isolation lost, operation token missing or summary advertised")
		}
		if summary, err := session.AISummary(ctx); err == nil || summary != nil || client.aiProbes != probes || len(session.opToken) != 1 {
			t.Fatalf("summary=%v err=%v probes=%d", summary, err, client.aiProbes)
		}
	}
	first, cursor, more, err := session.SearchBatchWithAI(ctx, "new", nil, nil, 1)
	if err != nil || ctx.Err() != nil || len(first.Feeds) != 1 || first.Feeds[0].ID != "a" || first.AIChat != nil || !more || cursor == nil ||
		!slices.Equal(cursor.ReturnedIDs, []string{"a"}) || client.aiProbes != 1 || !strings.HasSuffix(client.aiProbeExpressions[0], ", true)") {
		t.Fatalf("first=%v cursor=%v more=%t err=%v probes=%d", first, cursor, more, err, client.aiProbes)
	}
	if got, err := session.resolveResult("0"); err != nil || got.ID != "a" {
		t.Fatalf("index zero=%v err=%v", got, err)
	}
	if _, err := session.resolveResult("old-0"); err == nil {
		t.Fatal("old result retained")
	}
	checkBlocked()
	client.endSignalErr = context.DeadlineExceeded
	failed, next, more, err := session.SearchBatchWithAI(ctx, "new", nil, cursor, 1)
	if !errors.Is(err, context.DeadlineExceeded) || failed.Feeds != nil || next != nil || more || !slices.Equal(cursor.ReturnedIDs, []string{"a"}) {
		t.Fatalf("failed continuation=%v cursor=%v err=%v", failed, cursor, err)
	}
	checkBlocked()
	client.endSignalErr = nil
	second, _, _, err := session.SearchBatchWithAI(ctx, "new", nil, cursor, 1)
	if err != nil || len(second.Feeds) != 1 || second.Feeds[0].ID != "b" || second.AIChat != nil {
		t.Fatalf("second=%v err=%v", second, err)
	}
	checkBlocked()
	again, _, _, err := session.SearchBatchWithAI(ctx, "new", nil, nil, 1)
	if err != nil || len(again.Feeds) != 1 || again.AIChat != nil {
		t.Fatalf("same keyword=%v err=%v", again, err)
	}
	checkBlocked()
	failure := errors.New("B collection failed")
	for _, tc := range []struct {
		word, before, after string
		fail, restore       bool
	}{
		{"B", "rA1", "", true, false},
		{"new", "rB", "rA2", false, true},
		{"B", "rA2", "", true, false},
		{"new", "rB", "rB", false, false},
		{"empty", "", "", false, false},
		{"empty", "rB", "rA3", false, true},
	} {
		if tc.word == client.searchKeyword {
			client.searchRoute = false
			if _, _, _, err := session.ListFeedsBatch(ctx, nil, 1); err != nil || len(session.opToken) != 1 {
				t.Fatalf("home: %v", err)
			}
		}
		pre := probes + 1
		probes = pre
		client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
			if n == pre {
				client.searchRoute, client.searchKeyword = true, tc.word
				return aiProbeResult(tc.before, "", "", true, 0)
			}
			return aiProbeResult(tc.after, tc.after, tc.after, false, 0, tc.word)
		}
		if tc.fail {
			client.collectionErr = failure
		}
		got, next, _, err := session.SearchBatchWithAI(ctx, tc.word, nil, nil, 1)
		client.collectionErr = nil
		if tc.fail {
			if !errors.Is(err, failure) || got.Feeds != nil || next != nil {
				t.Fatalf("B=%v cursor=%v err=%v", got, next, err)
			}
			assertFocusedSearchResults(t, session, false)
			checkBlocked()
			continue
		}
		if tc.before != "" {
			probes++
		}
		if err != nil || len(got.Feeds) != 1 || client.aiProbes != probes || len(session.opToken) != 1 || (got.AIChat != nil) != tc.restore {
			t.Fatalf("%+v result=%v err=%v probes=%d", tc, got, err, client.aiProbes)
		}
		if !tc.restore {
			checkBlocked()
			continue
		}
		if feed, err := session.resolveResult("0"); err != nil || feed.ID != "a" || got.AIChat.Content != tc.after || !slices.Contains(session.Guidance("", nil).AvailableTools, "get_ai_summary") {
			t.Fatalf("recovery=%v index=%v err=%v", got, feed, err)
		}
		probes++
		if summary, err := session.AISummary(ctx); err != nil || summary == nil || summary.Keyword != tc.word || summary.Content != tc.after || client.aiProbes != probes || len(session.opToken) != 1 {
			t.Fatalf("restored summary=%v err=%v", summary, err)
		}
	}
}

func TestSearchBatchSnapshotFailureDoesNotCommit(t *testing.T) {
	for _, stage := range []string{"route", "collect", "end_signal", "finalize"} {
		t.Run(stage, func(t *testing.T) {
			client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
			session := newFocusedSearchBatchSession(t, client)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			client.aiProbeHook = client.expireSnapshot
			switch stage {
			case "route":
				client.targetErrAt, client.targetErr = client.targetCalls+2, context.DeadlineExceeded
			case "collect":
				client.collectionErr = context.DeadlineExceeded
			case "end_signal":
				client.endSignalErr = context.DeadlineExceeded
			case "finalize":
				session.evalJS = func(context.Context, *hrod.Page, string) (*proto.RuntimeRemoteObject, error) {
					return nil, context.DeadlineExceeded
				}
			}
			result, next, more, err := session.SearchBatchWithAI(ctx, "new", nil, nil, 5)
			if err == nil || err.Error() != "search."+stage+": context deadline exceeded" || result.Feeds != nil || result.AIChat != nil || next != nil || more || client.aiProbes != 1 || len(session.opToken) != 1 {
				t.Fatalf("result=%v cursor=%v err=%v probes=%d", result, next, err, client.aiProbes)
			}
			assertFocusedSearchResults(t, session, false)
			session.mu.Lock()
			defer session.mu.Unlock()
			if !session.aiBlock.disabled {
				t.Fatal("failed search lost snapshot isolation")
			}
		})
	}
}

func TestSearchBatchSnapshotParentDone(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: "old"}
		session := newFocusedSearchBatchSession(t, client)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		client.aiProbeHook = func(eval context.Context, n int) ([]byte, error) {
			if want == context.Canceled {
				cancel()
			}
			<-eval.Done()
			return nil, context.DeadlineExceeded
		}
		result, cursor, more, err := session.SearchBatchWithAI(ctx, "new", nil, nil, 1)
		cancel()
		if !errors.Is(err, want) || result.Feeds != nil || cursor != nil || more || client.aiProbes != 1 || client.collections != 0 || len(session.opToken) != 1 {
			t.Fatalf("want=%v err=%v result=%v cursor=%v probes=%d", want, err, result, cursor, client.aiProbes)
		}
		assertFocusedSearchResults(t, session, false)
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
			err := NewSearchAction(nil).searchByUI(ctx, nil, &evalTimeoutCounter{}, "new", "about:blank", tc.markTimeoutStages, nil, "")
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
	hasSearched := session.hasSearched
	session.mu.Unlock()
	if keyword != "new" || results != 1 || !hasSearched {
		t.Fatalf("new search was not committed: keyword=%q results=%d hasSearched=%t", keyword, results, hasSearched)
	}
	if got, err := session.resolveResult("0"); err != nil || got.ID != "a" {
		t.Fatalf("new result index was not committed: feed=%+v err=%v", got, err)
	}
	if _, err := session.resolveResult("old-0"); err == nil {
		t.Fatal("successful replacement retained an old note ID reference")
	}
	client.searchRoute = false
	if feeds, _, _, err := session.ListFeedsBatch(context.Background(), nil, 1); err != nil || len(feeds) != 1 {
		t.Fatalf("home feed after search failed: feeds=%v err=%v", feeds, err)
	}
	session.mu.Lock()
	keyword, hasSearched = session.searchKeyword, session.hasSearched
	session.mu.Unlock()
	if keyword != "" || !hasSearched {
		t.Fatalf("home navigation erased search history: keyword=%q hasSearched=%t", keyword, hasSearched)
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

func TestSearchBatchSnapshotTimeoutUsesOnlyVerifiedBaseline(t *testing.T) {
	cleanState := json.RawMessage(`{"search":{"searchKeyword":"","feeds":[]}}`)
	resultState := json.RawMessage(`{"search":{"searchKeyword":"new","feeds":[{"id":"new","title":"new result"}]}}`)
	unknownState := json.RawMessage(`{"search":{"searchKeyword":"old","aiActive":true,"feeds":[{"id":"old","title":"old result"}]}}`)
	for _, tc := range []struct {
		name        string
		initial     json.RawMessage
		firstSearch bool
		wantAI      bool
	}{
		{"clean first search", cleanState, true, true},
		{"verified identity", searchIdentityFixture(t, "old", "round-old", "round-old", "message-old", "message-old"), false, true},
		{"verified committed keyword without state keyword", searchCommittedIdentityFixture(t, "old", "round-old", "message-old", "conversation-old"), false, true},
		{"conflicting aliases", searchIdentityFixture(t, "old", "round-old", "round-other", "message-old", "message-old"), false, false},
		{"history without identity", unknownState, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &searchP0CDPClient{
				feedBatch: true, searchRoute: !tc.firstSearch, searchAIRoute: true, searchKeyword: "old",
				inputProbe: `,"focusedTarget":true`,
				searchStateFixture: tc.initial, searchResultFixture: resultState,
				searchFixtureHref: "https://www.xiaohongshu.com/search_result_ai?keyword=old",
				searchResultHref: "https://www.xiaohongshu.com/search_result_ai?keyword=new",
				searchFixtureInput: "old", searchResultInput: "new", searchKeywordOnInput: "new",
			}
			if tc.firstSearch {
				client.searchKeyword = ""
				client.searchFixtureHref = "https://www.xiaohongshu.com/explore"
				client.searchFixtureInput = ""
			}
			session := newFocusedSearchBatchSession(t, client)
			if tc.firstSearch {
				session.mu.Lock()
				session.searchKeyword = ""
				session.hasSearched = false
				session.results = nil
				session.nextResultIndex = 0
				session.aiBlock = searchAIBlock{}
				session.mu.Unlock()
			}
			client.aiProbeHook = func(eval context.Context, n int) ([]byte, error) {
				if n == 1 {
					<-eval.Done()
					return nil, eval.Err()
				}
				return aiProbeResult("rround-new", "rround-new", "fresh answer", false, 0, "new")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			result, next, more, err := session.SearchBatchWithAI(ctx, "new", nil, nil, 1)
			if err != nil || len(result.Feeds) != 1 || result.Feeds[0].ID != "a" || next == nil || !more {
				t.Fatalf("search result chain failed: result=%+v next=%v more=%t probes=%d baseline=%d err=%v", result, next, more, client.aiProbes, client.searchBaselineProbes, err)
			}
			if client.aiProbes != map[bool]int{true: 2, false: 1}[tc.wantAI] || client.searchBaselineProbes != 2 {
				t.Fatalf("wrong verified recovery path: AI probes=%d baseline probes=%d", client.aiProbes, client.searchBaselineProbes)
			}
			if (result.AIChat != nil) != tc.wantAI || (result.AIChat != nil && result.AIChat.Content != "fresh answer") {
				t.Fatalf("AI recovery mismatch: result=%+v", result)
			}
			session.mu.Lock()
			block := session.aiBlock
			session.mu.Unlock()
			if tc.wantAI {
				if block.disabled || block.requireIdentity || block.identity != "rround-new" {
					t.Fatalf("verified baseline failed to exclude every old identity: %+v", block)
				}
				if tc.firstSearch && len(block.excluded) != 0 || !tc.firstSearch &&
					(!block.excluded["rround-old"] || !block.excluded["mmessage-old"]) {
					t.Fatalf("verified baseline failed to exclude every old identity: %+v", block)
				}
			} else if !block.disabled || block.identity != "" {
				t.Fatalf("unverified baseline lifted AI isolation: %+v", block)
			}
		})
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
