package xiaohongshu

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

func TestStartPageLastSample(t *testing.T) {
	e := StartPageEvidence{step: "wait_navigated", navigateCalled: true}
	if e.String() != "step=wait_navigated navigate_called=true last_sample=unknown stable_passed=false" {
		t.Fatal(e)
	}
	e.observeLast(xhsReadyProbe{URL: ExploreURL + "?private", Title: "private", FeedCardCount: 1})
	e.observeLast(xhsReadyProbe{})
	if e.lastSample != "home last_feed=true last_input=false last_risk=false" {
		t.Fatal(e)
	}
	e.observeLast(xhsReadyProbe{URL: "https://example.org/?xiaohongshu.com", RiskText: "private"})
	if e.lastSample != "unconfirmed last_feed=false last_input=false last_risk=true" {
		t.Fatal(e)
	}
}

func TestHomeSearchReadyRequiresInputSignal(t *testing.T) {
	probe := xhsReadyProbe{
		URL:                     "https://www.xiaohongshu.com/explore",
		HomeFeedCount:           10,
		FeedCardCount:           5,
		SearchInputInFeedsReady: false,
	}
	if isXHSReady(probe, XHSReadyHomeSearch, "", false) {
		t.Fatalf("SearchInputInFeedsReady=false 时不应判定 XHSReadyHomeSearch ready")
	}
	probe.SearchInputInFeedsReady = true
	if !isXHSReady(probe, XHSReadyHomeSearch, "", false) {
		t.Fatalf("SearchInputInFeedsReady=true 且 feed 存在时应判定 ready")
	}
}

func TestXHSReadyScopedProbeUsesProductionJS(t *testing.T) {
	page := newOfficialURLCommentPagingPage(t, "")
	if _, err := page.Rod.Eval(`() => {
		document.body.innerHTML = '<div id="app"><section class="note-item"></section><input id="search-input-in-feeds" type="text" style="position:fixed;left:10px;top:10px;width:200px;height:30px"></div>';
		window.__INITIAL_STATE__ = {feed: {feeds: {__v_isRef: true, value: [{id: "feed-1"}]}}};
	}`); err != nil {
		t.Fatalf("准备首页 fixture: %v", err)
	}

	if _, err := page.Rod.Eval(`() => {
		const input = document.querySelector("#search-input-in-feeds");
		window.searchInputRectReads = 0;
		const getRect = input.getBoundingClientRect.bind(input);
		input.getBoundingClientRect = () => { window.searchInputRectReads++; return getRect(); };
	}`); err != nil {
		t.Fatalf("准备搜索框布局读取计数: %v", err)
	}
	probe, err := probeXHSReady(page, XHSReadyHomeSearch, "")
	if err != nil {
		t.Fatalf("执行首页生产 probe: %v", err)
	}
	reads, err := page.Rod.Eval(`() => String(window.searchInputRectReads)`)
	if err != nil {
		t.Fatalf("读取搜索框布局读取次数: %v", err)
	}
	if probe.HomeFeedCount != 1 || probe.FeedCardCount != 1 || !probe.SearchInputInFeedsReady || probe.RiskText != "" || !isXHSReady(probe, XHSReadyHomeSearch, "", false) || reads.Value.Str() != "1" {
		t.Fatalf("首页生产 probe 未就绪或重复读取搜索框布局: probe=%+v rect_reads=%s", probe, reads.Value.Str())
	}

	if _, err := page.Rod.Eval(`() => {
		window.readyRiskReads = 0;
		Object.defineProperty(document.body, "innerText", {
			configurable: true,
			get() { window.readyRiskReads++; return "首页 请先登录"; }
		});
	}`); err != nil {
		t.Fatalf("准备风险文本 fixture: %v", err)
	}
	probe, err = probeXHSReady(page, XHSReadyHomeSearch, "")
	if err != nil {
		t.Fatalf("执行风险生产 probe: %v", err)
	}
	reads, err := page.Rod.Eval(`() => String(window.readyRiskReads)`)
	if err != nil {
		t.Fatalf("读取风险文本访问次数: %v", err)
	}
	if !strings.Contains(probe.RiskText, "请先登录") || reads.Value.Str() != "1" {
		t.Fatalf("风险文本应从一次 innerText 读取中检测: risk=%q reads=%s", probe.RiskText, reads.Value.Str())
	}

	if _, err := page.Rod.Eval(`() => document.querySelector("#search-input-in-feeds").remove()`); err != nil {
		t.Fatalf("移除搜索框 fixture: %v", err)
	}
	probe, err = probeXHSReady(page, XHSReadyHomeSearch, "")
	if err != nil {
		t.Fatalf("执行缺框生产 probe: %v", err)
	}
	if probe.HomeFeedCount != 1 || probe.FeedCardCount != 1 || probe.SearchInputInFeedsReady || isXHSReady(probe, XHSReadyHomeSearch, "", false) {
		t.Fatalf("缺少搜索框时不得就绪: %+v", probe)
	}
}

func TestXHSReadyDetailScopedProbeKeepsIdentityDependencies(t *testing.T) {
	page := newOfficialURLCommentPagingPage(t, "feed-1")
	probe, err := probeXHSReady(page, XHSReadyDetail, "feed-1")
	if err != nil {
		t.Fatalf("执行详情生产 probe: %v", err)
	}
	if !probe.DetailURLMatched || !probe.DetailState || !probe.DetailFeedMatched || !isXHSReady(probe, XHSReadyDetail, "feed-1", false) {
		t.Fatalf("详情身份依赖未保留: %+v", probe)
	}
}

func TestXHSReadyProbeSelectorArgsWiring(t *testing.T) {
	args := xhsReadyProbeSelectorArgs()
	if len(args) != 9 {
		t.Fatalf("selector args 长度应为 9，实际 %d", len(args))
	}
	if args[0] != SelectorSearchInput {
		t.Fatalf("args[0] searchInputSelector 应为 SelectorSearchInput，实际 %v", args[0])
	}
	if args[6] != SelectorSearchInput {
		t.Fatalf("args[6] searchInputInFeedsSelector 应为 SelectorSearchInput，实际 %v", args[6])
	}
	if args[0].(string) == SelectorSearchInputInFeeds {
		t.Fatalf("searchInputSelector 不得为 SelectorSearchInputInFeeds")
	}
	if args[6].(string) == SelectorSearchInputInFeeds {
		t.Fatalf("searchInputInFeedsSelector 不得为 SelectorSearchInputInFeeds")
	}
	if args[1] != SelectorSearchResult {
		t.Fatalf("args[1] 应为 SelectorSearchResult，实际 %v", args[1])
	}
	if args[2] != SelectorFeedCard {
		t.Fatalf("args[2] 应为 SelectorFeedCard，实际 %v", args[2])
	}
	if args[3] != SelectorFeedDetailReady {
		t.Fatalf("args[3] 应为 SelectorFeedDetailReady，实际 %v", args[3])
	}
	if args[4] != SelectorCommentBox {
		t.Fatalf("args[4] 应为 SelectorCommentBox，实际 %v", args[4])
	}
	if args[5] != SelectorLikeButton {
		t.Fatalf("args[5] 应为 SelectorLikeButton，实际 %v", args[5])
	}
	if args[7] != SelectorNotificationPage {
		t.Fatalf("args[7] 应为 SelectorNotificationPage，实际 %v", args[7])
	}
	if args[8] != SelectorNotificationTab {
		t.Fatalf("args[8] 应为 SelectorNotificationTab，实际 %v", args[8])
	}
}

func TestHomeSearchReadyRequiresThreeSecondStableWindow(t *testing.T) {
	var st xhsReadyStability
	base := time.Now()
	if st.Observe(base, true) {
		t.Fatalf("首次 true 不应立即成功")
	}
	if st.Observe(base.Add(2999*time.Millisecond), true) {
		t.Fatalf("2.999s 仍不应成功")
	}
	if !st.Observe(base.Add(3*time.Second), true) {
		t.Fatalf("连续满 3s 应成功")
	}
}

func TestHomeSearchStableWindowResetsOnFalse(t *testing.T) {
	var st xhsReadyStability
	base := time.Now()
	st.Observe(base, true)
	st.Observe(base.Add(2*time.Second), true)
	if st.Observe(base.Add(3*time.Second), false) {
		t.Fatalf("false 后不应成功")
	}
	if st.Observe(base.Add(4*time.Second), true) {
		t.Fatalf("false 后重新起算，3s 内不应成功")
	}
	if !st.Observe(base.Add(7*time.Second), true) {
		t.Fatalf("false 后重新满 3s 应成功")
	}
}

func TestHomeSearchStableWindowResetsOnProbeError(t *testing.T) {
	var st xhsReadyStability
	base := time.Now()
	st.Observe(base, true)
	st.Observe(base.Add(2*time.Second), true)
	if st.Observe(base.Add(3*time.Second), false) {
		t.Fatalf("probe error 后不应成功")
	}
	if st.Observe(base.Add(4*time.Second), true) {
		t.Fatalf("error 重置后 3s 内不应成功")
	}
}

func TestOtherReadyKindsDoNotRequireStableWindow(t *testing.T) {
	for _, kind := range []XHSReadyKind{XHSReadyHome, XHSReadySearch, XHSReadyDetail} {
		var st xhsReadyStability
		if !xhsReadyDecision(kind, &st, time.Now(), true) {
			t.Fatalf("kind=%s 单次就绪应立即成功（不得走稳定窗）", kind)
		}
	}
	var st xhsReadyStability
	if xhsReadyDecision(XHSReadyHomeSearch, &st, time.Now(), true) {
		t.Fatalf("home_search 首次 true 不应立即成功（必须走稳定窗）")
	}
}

func TestXHSReadyPollRange(t *testing.T) {
	min, max := waitPollRange("ready:" + string(XHSReadyHomeSearch))
	if min != homeSearchPollMin || max != homeSearchPollMax {
		t.Fatalf("home_search 轮询应为 800-1200ms，得到 %v-%v", min, max)
	}
	min, max = waitPollRange("ready:" + string(XHSReadyHome))
	if min != defaultReadyPollMin || max != defaultReadyPollMax {
		t.Fatalf("普通 kind 轮询应为 300-500ms，得到 %v-%v", min, max)
	}
}

func TestDetailReadyRequiresAuthoritativeMatchFlag(t *testing.T) {
	matched := xhsReadyProbe{DetailFeedMatched: true}
	if !isXHSReady(matched, XHSReadyDetail, "feed-1", true) {
		t.Fatal("detail kind 在 authoritative 匹配成立时应就绪")
	}
	unmatched := xhsReadyProbe{
		URL:                "https://www.xiaohongshu.com/explore/feed-1",
		DetailState:        true,
		DetailURLMatched:   true,
		VisibleDetailCount: 1,
	}
	if isXHSReady(unmatched, XHSReadyDetail, "feed-1", true) {
		t.Fatal("仅 URL 与 state 命中、authoritative 匹配未成立时不得就绪")
	}
	if detailReady(unmatched, "feed-1") {
		t.Fatal("detailReady 不得绕过 DetailFeedMatched")
	}
	if !detailReady(xhsReadyProbe{DetailState: true}, "") {
		t.Fatal("无 feedID 时应保留原有宽松语义")
	}
}

func TestWaitForXHSReadySummarySeparatesProbeAndWaitDeadlines(t *testing.T) {
	logger := logrus.StandardLogger()
	oldLevel, oldOut := logger.GetLevel(), logger.Out
	var output bytes.Buffer
	logger.SetLevel(logrus.DebugLevel)
	logger.SetOutput(&output)
	t.Cleanup(func() {
		logger.SetLevel(oldLevel)
		logger.SetOutput(oldOut)
	})

	client := &currentPageURLCDPClient{}
	session := newCurrentPageURLSession(t, client)
	client.forceErr = true
	client.err = context.DeadlineExceeded
	err := WaitForXHSReady(session.page.Context(context.Background()), XHSReadyOptions{
		Kind: XHSReadyHome, Timeout: time.Nanosecond,
	})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probe deadline 应保留在等待错误链中，得到 %v", err)
	}
	if !strings.Contains(output.String(), "probe_deadlines=1 wait_deadlines=1") {
		t.Fatalf("实际 wait 路径应分别报告 probe 与总体 deadline，日志为 %q", output.String())
	}
}
