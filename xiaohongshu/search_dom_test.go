package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
	"github.com/xpzouying/xiaohongshu-mcp/humanize"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
)

func TestSearchClickReuse(t *testing.T) {
	page := navigateFixturePage(t)
	ctx, counter := page.Rod.GetContext(), &evalTimeoutCounter{}
	cfg := humanize.DefaultConfig()
	cfg.Keyboard.TypoProbability = 0
	for _, tc := range []struct {
		name, initial, beforeClear, beforeType string
		clicks                               int
	}{
		{"empty", "", "", "", 1},
		{"clear", "old", "", "", 1},
		{"unfocused", "", "el.blur()", "el.focus()", 2},
		{"other", "", "", `document.querySelector('#other').focus()`, 2},
		{"miss", "", "", `el.style.pointerEvents = 'none'`, 2},
		{"replaced", "", "", `const next = el.cloneNode(); el.replaceWith(next); next.focus()`, 1},
		{"different selector target", "", "", `el.before(el.cloneNode())`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eval := func(js string) string {
				obj, err := evalJS(ctx, counter, page, `() => { const el = document.querySelector('#q'); `+js+` }`)
				if err != nil {
					t.Fatal(err)
				}
				return obj.Value.Str()
			}
			eval(`document.body.innerHTML = '<input id="q" value="` + tc.initial + `"><input id="other">';
				window.pairs = ''; document.onmousedown = () => window.pairs += 'd'; document.onmouseup = () => window.pairs += 'u'; return 'ok';`)
			raw, err := page.Rod.Element("#q")
			if err != nil {
				t.Fatal(err)
			}
			input := hrod.NewElement(raw, humanize.NewWithContext(page.Rod, cfg, ctx))
			if err := input.Click(proto.InputMouseButtonLeft, 1); err != nil {
				t.Fatal(err)
			}
			eval(tc.beforeClear + `; return 'ok';`)
			state, err := ensureSearchInputCleared(ctx, page, counter, "#q")
			if err != nil || !state.Empty || state.Focused != (tc.beforeClear == "") {
				t.Fatalf("state=%+v err=%v", state, err)
			}
			eval(tc.beforeType + `; return 'ok';`)
			err = typeSearchKeyword(input, "a中", "#q", state)
			if tc.name == "replaced" {
				if err == nil || eval(`return el.value`) != "" {
					t.Fatalf("detached input: %v", err)
				}
			} else if err != nil || eval(`return document.activeElement.value`) != "a中" {
				t.Fatalf("typing failed: %v", err)
			}
			if got := eval(`return window.pairs`); got != strings.Repeat("du", tc.clicks) {
				t.Fatalf("mouse events: %q", got)
			}
		})
	}
}

func TestSearchInputProbeSkipsDiagnosticReads(t *testing.T) {
	page := navigateFixturePage(t)
	ctx, counter := page.Rod.GetContext(), &evalTimeoutCounter{}
	if _, err := evalJS(ctx, counter, page, `() => {
		document.body.innerHTML = '<div id="app"><input id="other"><input id="search-input-in-feeds"></div>';
		window.reads = [0, 0];
		Object.defineProperty(document.body, 'innerText', {get() { reads[0]++; return ''; }});
		Object.defineProperty(document.querySelector('#other'), 'tagName', {get() { reads[1]++; return 'INPUT'; }});
	}`); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{SelectorSearchInputInFeeds, ""} {
		hit := want != ""
		if !hit {
			if _, err := evalJS(ctx, counter, page, `() => { document.querySelector('#search-input-in-feeds').style.pointerEvents = 'none'; }`); err != nil {
				t.Fatal(err)
			}
		}
		probe, err := probeSearchInput(ctx, page, counter, SelectorSearchInput, SelectorSearchInput, defaultEvalTimeout)
		if err != nil || !probe.HasApp || probe.HasSearchInput != hit || probe.SearchInputVisible != hit || probe.SelectedSelector != want {
			t.Fatalf("hit=%v probe=%+v err=%v", hit, probe, err)
		}
	}
	got, err := evalJS(ctx, counter, page, `() => JSON.stringify(window.reads)`)
	if err != nil || got == nil || got.Value.Str() != "[0,0]" {
		t.Fatalf("body and label reads: %v err=%v", got, err)
	}
}

func TestOmittedFiltersDoNotInventDefaultSelections(t *testing.T) {
	filtered := []FilterOption{{SortBy: "最新", NoteType: "视频", Location: "同城"}}
	baseline := effectiveSearchFilter(nil)
	want := FilterOption{}
	if baseline != want || effectiveSearchFilter(filtered) == baseline {
		t.Fatalf("omission retained filters: baseline=%+v", baseline)
	}
	if filterKeyFromFilters(nil) == filterKeyFromFilters([]FilterOption{{SortBy: "综合", NoteType: "不限"}}) {
		t.Fatal("omission asserted selected defaults")
	}
	cursor := &FeedCursor{Kind: FeedPageSearch, Keyword: "same", FilterKey: filterKeyFromFilters(filtered)}
	if err := cursor.Validate(FeedPageSearch, "same", filterKeyFromFilters(nil)); err == nil {
		t.Fatal("filtered cursor accepted for omitted filters")
	}
	pfs, err := collectFilters(baseline)
	if err != nil || len(pfs) != 0 {
		t.Fatalf("omission introduced filter clicks: %v %v", pfs, err)
	}
}

func TestSearchFiltersFailClosedBeforePageAccess(t *testing.T) {
	for _, filter := range []FilterOption{{SortBy: "最新"}, {SortBy: "综合"}, {NoteType: "不限"}} {
		feeds, err := NewSearchAction(nil).SearchFeedsOnly(context.Background(), "same", filter)
		if !errors.Is(err, errSearchFiltersUnconfirmed) || feeds != nil {
			t.Fatalf("filter was certified without an apply contract: feeds=%v err=%v", feeds, err)
		}
		result, err := NewSearchAction(nil).Search(context.Background(), "same", filter)
		if !errors.Is(err, errSearchFiltersUnconfirmed) || result.Feeds != nil {
			t.Fatalf("AI search accessed page before rejecting filters: result=%v err=%v", result, err)
		}
	}
}

func TestFilterArrayReplacementDoesNotConfirmAppliedConditions(t *testing.T) {
	page := navigateFixturePage(t)
	ctx := page.Rod.GetContext()
	counter := &evalTimeoutCounter{}
	if _, err := evalJS(ctx, counter, page, `() => { window.__INITIAL_STATE__ = {search: {feeds: [{id: 'same'}]}}; }`); err != nil {
		t.Fatal(err)
	}
	if _, err := evalJS(ctx, counter, page, `() => { window.__INITIAL_STATE__.search.feeds = [{id: 'same'}]; }`); err != nil {
		t.Fatal(err)
	}
	feeds, err := NewSearchAction(page).collectResults(ctx, page, counter, []pendingFilter{{GroupLabel: "排序依据", OptionText: "最新"}}, time.Now())
	if !errors.Is(err, errSearchFiltersUnconfirmed) || feeds != nil {
		t.Fatalf("replacement certified unrelated results: feeds=%v err=%v", feeds, err)
	}
}

// 执行真实搜索探针，验证隐藏卡片、顺序和第六张后的短路。
func TestSearchDOMSignatureVisibleCardLimit(t *testing.T) {
	page := navigateFixturePage(t)
	for _, tc := range []struct {
		name    string
		visible []bool
	}{
		{name: "empty"},
		{name: "hidden", visible: []bool{false, false}},
		{name: "short", visible: []bool{false, true, false, true}},
		{name: "six", visible: []bool{true, true, true, true, true, true}},
		{name: "interleaved", visible: []bool{false, true, false, true, true, false, true, true, true, true, false, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var html strings.Builder
			var expected []string
			for i, visible := range tc.visible {
				style := "display:none"
				if visible {
					style = "width:100px;height:20px"
					if len(expected) < 6 {
						expected = append(expected, fmt.Sprintf("n%d|title%d|https://www.xiaohongshu.com/explore/n%d", i, i, i))
					}
				}
				fmt.Fprintf(&html, `<section class="note-item" data-note-id="n%d" style="%s"><a href="https://www.xiaohongshu.com/explore/n%d"><span class="title">title%d</span></a></section>`, i, style, i, i)
			}
			if err := page.Rod.SetDocumentContent(html.String()); err != nil {
				t.Fatal(err)
			}
			if _, err := page.Rod.Eval(`() => {
				window.cardRectReads = 0;
				for (const card of document.querySelectorAll("section.note-item")) {
					const original = card.getBoundingClientRect.bind(card);
					card.getBoundingClientRect = () => { window.cardRectReads++; return original(); };
				}
			}`); err != nil {
				t.Fatal(err)
			}
			probe, err := probeSearchResultsKeyword(page.Rod.GetContext(), page, &evalTimeoutCounter{}, "")
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if len(expected) > 0 {
				encoded, err := json.Marshal(expected)
				if err != nil {
					t.Fatal(err)
				}
				want = string(encoded)
			}
			if probe.DOMSignature != want || probe.HasVisibleCards != (len(expected) > 0) {
				t.Fatalf("signature=%q visible=%t; want signature=%q", probe.DOMSignature, probe.HasVisibleCards, want)
			}
			reads, err := page.Rod.Eval(`() => window.cardRectReads`)
			if err != nil {
				t.Fatal(err)
			}
			if got := reads.Value.Int(); got != len(expected) {
				t.Fatalf("尺寸读取次数=%d，期望=%d", got, len(expected))
			}
		})
	}
}

func TestExtractSearchFeedsFromDOMSkipsNonNotesBeforeCardReads(t *testing.T) {
	page := navigateFixturePage(t)
	if err := page.Rod.SetDocumentContent(`<section class="note-item" data-model-type="hot_query" data-note-id="hot"><a href="/search_result"><span class="title">热词</span></a></section>
		<section class="note-item" data-model-type="note" data-note-id="image"><a href="https://www.xiaohongshu.com/explore/image"><span class="title">图文</span></a></section>
		<section class="note-item" data-model-type="live_v2" data-note-id="live"><a href="/live"><span class="title">直播</span></a></section>
		<section class="note-item" data-model-type="note" data-note-type="video" data-note-id="video"><a href="https://www.xiaohongshu.com/explore/video"><span class="title">视频</span></a><video></video></section>`); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Rod.Eval(`() => {
		const cards = document.querySelectorAll("section.note-item");
		window.heavyReads = Array.from(cards, () => 0);
		cards.forEach((card, index) => {
			const querySelectorAll = card.querySelectorAll.bind(card);
			card.querySelectorAll = selector => { window.heavyReads[index]++; return querySelectorAll(selector); };
		});
	}`); err != nil {
		t.Fatal(err)
	}

	feeds, err := ExtractSearchFeedsFromDOM(page)
	if err != nil {
		t.Fatal(err)
	}
	if len(feeds) != 2 || feeds[0].ID != "image" || feeds[0].Index != 1 || feeds[1].ID != "video" || feeds[1].Index != 3 || feeds[1].NoteCard.Type != "video" {
		t.Fatalf("提取结果或原始索引不正确: %+v", feeds)
	}
	result, err := page.Rod.Eval(`() => JSON.stringify(window.heavyReads)`)
	if err != nil {
		t.Fatal(err)
	}
	var reads []int
	if err := json.Unmarshal([]byte(result.Value.Str()), &reads); err != nil {
		t.Fatal(err)
	}
	if len(reads) != 4 || reads[0] != 0 || reads[2] != 0 || reads[1] == 0 || reads[3] == 0 {
		t.Fatalf("卡片重型读取次数不正确: %v", reads)
	}
}

func TestExtractSearchFeedCardTextIsReadOnDemand(t *testing.T) {
	page := navigateFixturePage(t)
	for _, tc := range []struct {
		name      string
		html      string
		want      [3]string
		wantReads int
	}{
		{
			name: "all counts direct",
			html: `<section class="note-item" data-model-type="note" data-note-id="direct" data-full-text="赞 91 评论 92 收藏 93"><a href="https://www.xiaohongshu.com/explore/direct"><span class="title">direct</span></a><div class="like-wrapper"><span class="count">1</span></div><div class="comment-wrapper"><span class="count">2</span></div><div class="collect-wrapper"><span class="count">3</span></div></section>`,
			want: [3]string{"1", "2", "3"},
		},
		{
			name: "one count missing",
			html: `<section class="note-item" data-model-type="note" data-note-id="partial" data-full-text="赞 91 评论 22 收藏 93"><a href="https://www.xiaohongshu.com/explore/partial"><span class="title">partial</span></a><div class="like-wrapper"><span class="count">1</span></div><div class="collect-wrapper"><span class="count">3</span></div></section>`,
			want: [3]string{"1", "22", "3"},
			wantReads: 1,
		},
		{
			name: "all counts missing",
			html: `<section class="note-item" data-model-type="note" data-note-id="fallback" data-full-text="赞 11 评论 22 收藏 33"><a href="https://www.xiaohongshu.com/explore/fallback"><span class="title">fallback</span></a></section>`,
			want: [3]string{"11", "22", "33"},
			wantReads: 1,
		},
		{
			name: "empty card text",
			html: `<section class="note-item" data-model-type="note" data-note-id="empty" data-full-text=""></section>`,
			wantReads: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := page.Rod.SetDocumentContent(tc.html); err != nil {
				t.Fatal(err)
			}
			if _, err := page.Rod.Eval(`() => {
				const cards = Array.from(document.querySelectorAll("section.note-item"));
				window.cardTextReads = cards.map(() => 0);
				cards.forEach((card, index) => {
					const original = card.innerText;
					const fullText = card.getAttribute("data-full-text");
					Object.defineProperty(card, "innerText", {
						configurable: true,
						get: () => {
							window.cardTextReads[index]++;
							return fullText === null ? original : fullText;
						},
					});
				});
			}`); err != nil {
				t.Fatal(err)
			}

			sources, err := extractSearchFeedSources(page.Rod.GetContext(), page, nil, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(sources.DOM) != 1 {
				t.Fatalf("DOM 笔记数量=%d，期望=1", len(sources.DOM))
			}
			got := sources.DOM[0].NoteCard.InteractInfo
			if got.LikedCount != tc.want[0] || got.CommentCount != tc.want[1] || got.CollectedCount != tc.want[2] {
				t.Fatalf("计数=(%q,%q,%q)，期望=(%q,%q,%q)", got.LikedCount, got.CommentCount, got.CollectedCount, tc.want[0], tc.want[1], tc.want[2])
			}
			result, err := page.Rod.Eval(`() => JSON.stringify(window.cardTextReads)`)
			if err != nil {
				t.Fatal(err)
			}
			var reads []int
			if err := json.Unmarshal([]byte(result.Value.Str()), &reads); err != nil {
				t.Fatal(err)
			}
			if len(reads) != 1 || reads[0] != tc.wantReads {
				t.Fatalf("整卡文本读取次数=%v，期望=%d", reads, tc.wantReads)
			}
		})
	}
}

func TestExtractSearchFeedSourcesKeepsCompleteStateAndMixedCards(t *testing.T) {
	page := navigateFixturePage(t)
	var html strings.Builder
	for i := 0; i < 12; i++ {
		if i == 1 {
			html.WriteString(`<section class="note-item" data-model-type="hot_query" data-note-id="hot" data-full-text="赞 99 评论 99 收藏 99"></section>`)
		}
		fmt.Fprintf(&html, `<section class="note-item" data-model-type="note" data-note-id="dom-%d"><a href="https://www.xiaohongshu.com/explore/dom-%d"><span class="title">dom-title-%d</span></a><div class="like-wrapper"><span class="count">1</span></div><div class="comment-wrapper"><span class="count">2</span></div><div class="collect-wrapper"><span class="count">3</span></div></section>`, i, i, i)
	}
	if err := page.Rod.SetDocumentContent(html.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := page.Rod.Eval(`() => {
		const cards = Array.from(document.querySelectorAll("section.note-item"));
		window.cardTextReads = cards.map(() => 0);
		cards.forEach((card, index) => {
			const original = card.innerText;
			const fullText = card.getAttribute("data-full-text");
			Object.defineProperty(card, "innerText", {
				configurable: true,
				get: () => {
					window.cardTextReads[index]++;
					return fullText === null ? original : fullText;
				},
			});
		});
		window.__INITIAL_STATE__ = {search: {feeds: {value: [
			{id: "dom-0", modelType: "note", xsecToken: "state-token", noteCard: {displayTitle: "state-title"}},
			{id: "state-only", modelType: "note", noteCard: {displayTitle: "state-only-title"}},
		]}}};
	}`); err != nil {
		t.Fatal(err)
	}

	sources, err := extractSearchFeedSources(page.Rod.GetContext(), page, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources.DOM) != 12 || len(sources.State) != 2 {
		t.Fatalf("来源数量 DOM=%d state=%d，期望=12、2", len(sources.DOM), len(sources.State))
	}
	for i, feed := range sources.DOM {
		wantIndex := i
		if i > 0 {
			wantIndex++
		}
		if feed.ID != fmt.Sprintf("dom-%d", i) || feed.Index != wantIndex {
			t.Fatalf("DOM[%d]=(%q,%d)，期望=(dom-%d,%d)", i, feed.ID, feed.Index, i, wantIndex)
		}
	}
	merged := mergeFeedsByID(sources.DOM, sources.State)
	if len(merged) != 13 {
		t.Fatalf("合并结果数量=%d，期望=13", len(merged))
	}
	if merged[0].XsecToken != "state-token" || merged[0].NoteCard.DisplayTitle != "dom-title-0" || merged[12].ID != "state-only" {
		t.Fatalf("合并结果未保留完整 DOM/state 或同 ID 补字段: len=%d first=%+v last=%+v", len(merged), merged[0], merged[12])
	}
	result, err := page.Rod.Eval(`() => JSON.stringify(window.cardTextReads)`)
	if err != nil {
		t.Fatal(err)
	}
	var reads []int
	if err := json.Unmarshal([]byte(result.Value.Str()), &reads); err != nil {
		t.Fatal(err)
	}
	if len(reads) != 13 {
		t.Fatalf("卡片读取计数长度=%d，期望=13", len(reads))
	}
	for i, count := range reads {
		if count != 0 {
			t.Fatalf("卡片[%d]整卡文本读取次数=%d，期望=0", i, count)
		}
	}
}
