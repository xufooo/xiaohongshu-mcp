package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-rod/rod"
	rodinput "github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
	"github.com/sirupsen/logrus"
	xerrors "github.com/xpzouying/xiaohongshu-mcp/errors"
	"github.com/xpzouying/xiaohongshu-mcp/humanize"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
)

const (
	searchInputWaitTimeout       = 60 * time.Second
	searchInputProbeMode         = "xhs-search-input-probe"
	searchInputElementMode       = "xhs-search-input-element"
	aiResponseWaitTimeout        = 3 * time.Second
	aiResponsePollInterval       = 500 * time.Millisecond
	aiResponseTextLimit          = 3_000
	searchFirstBatchEvalTimeout  = 10 * time.Second
)

const aiIdentityProjectionJS = `((state, href, includeHistory) => {
	const own = (value, key) => value != null && Object.prototype.hasOwnProperty.call(value, key);
	const isObject = (value) => value !== null && typeof value === "object";
	const unwrap = (value) => {
		const seen = new Set();
		let current = value;
		while (isObject(current) && !seen.has(current)) {
			seen.add(current);
			if ((current.__v_isReactive || current.__v_isReadonly) && isObject(current.__v_raw) && current.__v_raw !== current) {
				current = current.__v_raw;
				continue;
			}
			if (current.__v_isRef === true && own(current, "value")) {
				current = current.value;
				continue;
			}
			if (own(current, "_value")) {
				current = current._value;
				continue;
			}
			if (own(current, "value")) {
				current = current.value;
				continue;
			}
			break;
		}
		return current;
	};
	const asID = (value) => {
		value = unwrap(value);
		return typeof value === "string" || typeof value === "number" ? String(value).trim() : "";
	};
	state = unwrap(state);
	const search = unwrap(state?.search);
	const roots = search ? [search, unwrap(search.aiSearch), unwrap(search.aiWendian), unwrap(search.wendian), unwrap(search.aiChat)].filter(isObject) : [];
	const roundIDs = new Set();
	const messageIDs = new Set();
	const conversationIDs = new Set();
	let complete = isObject(unwrap(state));
	const collect = (target, object, names) => {
		for (const name of names) {
			if (!own(object, name)) continue;
			const value = unwrap(object[name]);
			if (value == null || value === "") continue;
			const id = asID(value);
			if (id) target.add(id);
			else complete = false;
		}
	};
	for (const root of roots) {
		collect(roundIDs, root, ["currentSearchRoundId", "searchRoundId"]);
		collect(messageIDs, root, ["currentUserMessageId", "userMessageId"]);
	}
	const conversation = unwrap(unwrap(state?.conversation)?.activeConversation);
	collect(conversationIDs, conversation, ["conversationId"]);
	const rounds = unwrap(conversation?.rounds);
	const lastRound = Array.isArray(rounds) && rounds.length > 0 ? unwrap(rounds[rounds.length - 1]) : null;
	const lastUser = unwrap(lastRound?.userMessage);
	const lastAI = unwrap(lastRound?.aiMessage);
	let hasConversationHistory = false;
	if (rounds != null) {
		if (!Array.isArray(rounds)) complete = false;
		else if (rounds.length > 0) {
			hasConversationHistory = true;
			if (!isObject(lastRound) || !isObject(lastUser) || !isObject(lastAI)) complete = false;
			collect(roundIDs, lastRound, ["roundId", "id"]);
			collect(roundIDs, lastUser, ["roundId"]);
			collect(roundIDs, lastAI, ["roundId"]);
			collect(messageIDs, lastUser, ["msgId"]);
			collect(messageIDs, lastRound, ["userMessageId"]);
			collect(conversationIDs, conversation, ["conversationId"]);
			collect(conversationIDs, lastUser, ["conversationId"]);
			collect(conversationIDs, lastAI, ["conversationId"]);
		}
	}
	const meaningful = (value) => {
		value = unwrap(value);
		if (value == null || value === "") return false;
		if (typeof value === "boolean") return value;
		if (Array.isArray(value)) return value.length > 0;
		if (isObject(value)) return Object.keys(value).length > 0;
		return true;
	};
	const hasAIState = roots.some((root) =>
		["currentSearchRoundId", "searchRoundId", "currentUserMessageId", "userMessageId"].some((name) => own(root, name) && unwrap(root[name]) != null) ||
		["aiWendianActive", "wendianActive", "aiActive"].some((name) => unwrap(root[name]) === true) ||
		["oneboxInfo", "oneBoxInfo", "dqaInstantElements", "dqaElements"].some((name) => meaningful(root[name]))
	);
	const distinctConflict = (values) => values.size > 1;
	const conflict = distinctConflict(roundIDs) || distinctConflict(messageIDs) || distinctConflict(conversationIDs);
	const searchRoundIDs = new Set();
	const searchMessageIDs = new Set();
	for (const root of roots) {
		collect(searchRoundIDs, root, ["currentSearchRoundId", "searchRoundId"]);
		collect(searchMessageIDs, root, ["currentUserMessageId", "userMessageId"]);
	}
	const conversationRoundIDs = new Set([...roundIDs].filter((id) => ![...searchRoundIDs].includes(id)));
	const conversationMessageIDs = new Set([...messageIDs].filter((id) => ![...searchMessageIDs].includes(id)));
	const crossConflict = (left, right) => left.size > 0 && right.size > 0 && [...left].some((id) => !right.has(id));
	let route = {url: "", trustedSearch: false, trustedExplore: false, trustedAI: false};
	try {
		const current = new URL(href);
		const trustedHost = current.protocol === "https:" && current.host === "www.xiaohongshu.com";
		route = {
			url: current.href,
			trustedSearch: trustedHost && (current.pathname === "/search_result" || current.pathname === "/search_result_ai"),
			trustedExplore: trustedHost && current.pathname === "/explore",
			trustedAI: trustedHost && current.pathname === "/search_result_ai",
		};
	} catch (_) {}
	const keyword = unwrap(search?.searchKeyword);
	const feeds = unwrap(search?.feeds);
	const aliases = [...[...roundIDs].map((id) => "r" + id), ...[...messageIDs].map((id) => "m" + id)];
	if (includeHistory && Array.isArray(rounds)) {
		for (const item of rounds.slice(0, -1)) {
			const r = unwrap(item);
			const u = unwrap(r?.userMessage);
			const a = unwrap(r?.aiMessage);
			const rs = new Set();
			const ms = new Set();

			collect(rs, r, ["roundId", "id"]);
			collect(rs, u, ["roundId"]);
			collect(rs, a, ["roundId"]);
			collect(ms, u, ["msgId"]);
			collect(ms, r, ["userMessageId"]);

			if (!rs.size && !ms.size) complete = false;

			for (const id of rs) aliases.push("r" + id);
			for (const id of ms) aliases.push("m" + id);
		}
	}
	return {
		search_keyword: typeof keyword === "string" ? keyword : "",
		has_state_feeds: Array.isArray(feeds) && feeds.length > 0,
		search_url: route.url,
		has_url_keyword: (() => {
			try {
				const params = new URL(route.url).searchParams;
				return ["keyword", "search_key", "query", "q"].some((name) => params.getAll(name).length > 0);
			} catch (_) { return false; }
		})(),
		trusted_search_route: route.trustedSearch,
		trusted_explore_page: route.trustedExplore,
		trusted_ai_route: route.trustedAI,
		conversation_question: typeof unwrap(lastUser?.text) === "string" ? unwrap(lastUser.text) : "",
		conversation_round_id: asID(lastRound?.roundId) || asID(lastRound?.id),
		user_round_id: asID(lastUser?.roundId),
		ai_round_id: asID(lastAI?.roundId),
		conversation_id: asID(conversation?.conversationId),
		user_conversation_id: asID(lastUser?.conversationId),
		ai_conversation_id: asID(lastAI?.conversationId),
		search_round_id: [...searchRoundIDs][0] || null,
		user_message_id: [...searchMessageIDs][0] || null,
		identity_aliases: aliases,
		identity_conflict: conflict || crossConflict(searchRoundIDs, conversationRoundIDs) || crossConflict(searchMessageIDs, conversationMessageIDs),
		identity_projection_complete: complete,
		has_initial_state: isObject(unwrap(state)),
		has_search_state: isObject(search),
		has_ai_history: hasAIState || hasConversationHistory,
		active: roots.some((root) => ["aiWendianActive", "wendianActive", "aiActive"].some((name) => unwrap(root[name]) === true)),
	};
})`

type searchTimingKey struct{}

type SearchTiming struct {
	now      func() time.Time
	started  time.Time
	deadline time.Time
	fields   logrus.Fields
}

func searchTiming(ctx context.Context) *SearchTiming {
	timing, _ := ctx.Value(searchTimingKey{}).(*SearchTiming)
	return timing
}

func WithFirstSearchTiming(ctx context.Context) (context.Context, *SearchTiming, bool) {
	if timing := searchTiming(ctx); timing != nil {
		return ctx, timing, false
	}
	timing := &SearchTiming{now: time.Now, started: time.Now(), fields: logrus.Fields{}}
	return context.WithValue(ctx, searchTimingKey{}, timing), timing, true
}

func (t *SearchTiming) start() time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.now()
}

func (t *SearchTiming) elapsed(key string, start time.Time) {
	if t != nil {
		t.fields[key] = t.now().Sub(start).Milliseconds()
	}
}

func (t *SearchTiming) BeforeBatch(start time.Time) {
	t.elapsed("before_batch_ms", start)
}

func (t *SearchTiming) Batch(start time.Time) {
	t.elapsed("batch_ms", start)
}

func (t *SearchTiming) ErrorHandling(start time.Time) {
	t.elapsed("error_handling_ms", start)
}

func (t *SearchTiming) finishOperation(start time.Time) {
	now := t.now()
	t.fields["operation_ms"] = now.Sub(start).Milliseconds()
	t.fields["deadline_overrun_ms"] = max(int64(0), now.Sub(t.deadline).Milliseconds())
}

func (t *SearchTiming) Finish(handler bool, err error) {
	if handler {
		t.elapsed("handler_ms", t.started)
	}
	switch {
	case err == nil:
		t.fields["outcome"] = "ok"
	case errors.Is(err, context.DeadlineExceeded):
		t.fields["outcome"] = "deadline"
	case errors.Is(err, context.Canceled):
		t.fields["outcome"] = "canceled"
	default:
		t.fields["outcome"] = "error"
	}
	logrus.WithFields(t.fields).Info("search.first_batch")
}

type searchStage struct {
	timing *SearchTiming
	key    string
	start  time.Time
}

func (s *searchStage) enter(key string) {
	if s.timing == nil {
		return
	}
	now := s.timing.now()
	if s.key != "" {
		s.timing.fields[s.key] = now.Sub(s.start).Milliseconds()
	}
	s.key, s.start = key, now
}

// FilterOption 筛选选项结构体
type FilterOption struct {
	SortBy      string `json:"sort_by,omitempty" jsonschema:"排序依据: 综合|最新|最多点赞|最多评论|最多收藏；当前无法确认筛选应用，显式传值将报错，省略保留页面当前条件"`
	NoteType    string `json:"note_type,omitempty" jsonschema:"笔记类型: 不限|视频|图文；当前无法确认筛选应用，显式传值将报错，省略保留页面当前条件"`
	PublishTime string `json:"publish_time,omitempty" jsonschema:"发布时间: 不限|一天内|一周内|半年内；当前无法确认筛选应用，显式传值将报错，省略保留页面当前条件"`
	SearchScope string `json:"search_scope,omitempty" jsonschema:"搜索范围: 不限|已看过|未看过|已关注；当前无法确认筛选应用，显式传值将报错，省略保留页面当前条件"`
	Location    string `json:"location,omitempty" jsonschema:"位置距离: 不限|同城|附近；当前无法确认筛选应用，显式传值将报错，省略保留页面当前条件"`
}

// filterGroup 筛选项分组
type filterGroup struct {
	Label   string
	Options []string
}

// pendingFilter 待定位的筛选项
type pendingFilter struct {
	GroupLabel string
	OptionText string
}

var (
	errFilterMisdirectedNavigation = errors.New("filter_misdirected_navigation")
	errSnapshotDeadline            = errors.New("AI snapshot deadline")
	errSearchInputWaitTimeout      = errors.New("search input wait timeout")
)

// filterGroups 筛选选项分组定义，按标签组织
var filterGroups = []filterGroup{
	{Label: "排序依据", Options: []string{"综合", "最新", "最多点赞", "最多评论", "最多收藏"}},
	{Label: "笔记类型", Options: []string{"不限", "视频", "图文"}},
	{Label: "发布时间", Options: []string{"不限", "一天内", "一周内", "半年内"}},
	{Label: "搜索范围", Options: []string{"不限", "已看过", "未看过", "已关注"}},
	{Label: "位置距离", Options: []string{"不限", "同城", "附近"}},
}

// Normalize only supplied conditions; omission does not assert site defaults.
// Multiple options retain the existing last-value-wins order.
func effectiveSearchFilter(filters []FilterOption) FilterOption {
	result := FilterOption{}
	for _, f := range filters {
		if f.SortBy != "" {
			result.SortBy = f.SortBy
		}
		if f.NoteType != "" {
			result.NoteType = f.NoteType
		}
		if f.PublishTime != "" {
			result.PublishTime = f.PublishTime
		}
		if f.SearchScope != "" {
			result.SearchScope = f.SearchScope
		}
		if f.Location != "" {
			result.Location = f.Location
		}
	}
	return result
}

// collectFilters 校验并展开 FilterOption 为 pendingFilter 列表
func collectFilters(filter FilterOption) ([]pendingFilter, error) {
	var pfs []pendingFilter

	add := func(groupLabel, value string) error {
		if err := validateFilterValue(groupLabel, value); err != nil {
			return fmt.Errorf("%s错误: %w", groupLabel, err)
		}
		pfs = append(pfs, pendingFilter{GroupLabel: groupLabel, OptionText: value})
		return nil
	}

	if filter.SortBy != "" {
		if err := add("排序依据", filter.SortBy); err != nil {
			return nil, err
		}
	}
	if filter.NoteType != "" {
		if err := add("笔记类型", filter.NoteType); err != nil {
			return nil, err
		}
	}
	if filter.PublishTime != "" {
		if err := add("发布时间", filter.PublishTime); err != nil {
			return nil, err
		}
	}
	if filter.SearchScope != "" {
		if err := add("搜索范围", filter.SearchScope); err != nil {
			return nil, err
		}
	}
	if filter.Location != "" {
		if err := add("位置距离", filter.Location); err != nil {
			return nil, err
		}
	}
	return pfs, nil
}

// validateFilterValue 校验取值是否在 filterGroups 中
func validateFilterValue(groupLabel, value string) error {
	for _, g := range filterGroups {
		if g.Label == groupLabel {
			for _, opt := range g.Options {
				if opt == value {
					return nil
				}
			}
			return fmt.Errorf("「%s」不是有效的 %s 取值（有效: %v）", value, groupLabel, g.Options)
		}
	}
	return fmt.Errorf("未知的筛选组: %s", groupLabel)
}

var errSearchFiltersUnconfirmed = errors.New("筛选应用状态及对应结果完成状态无法确认，不执行筛选或返回筛选结果；省略筛选仅读取页面当前条件，不保证重置为默认条件")

func validateSearchFilterRequest(filters []FilterOption) error {
	for _, f := range filters {
		pfs, err := collectFilters(f)
		if err != nil {
			return err
		}
		if len(pfs) > 0 {
			return errSearchFiltersUnconfirmed
		}
	}
	return nil
}

type SearchAction struct {
	page *hrod.Page
}

func NewSearchAction(page *hrod.Page) *SearchAction {
	return &SearchAction{page: page}
}

func searchDeadlineStage(stage string, err error) error {
	if err == context.DeadlineExceeded {
		return fmt.Errorf("%s: %w", stage, err)
	}
	return err
}

func (s *SearchAction) Search(ctx context.Context, keyword string, filters ...FilterOption) (SearchPageResult, error) {
	return s.search(ctx, keyword, "", false, &searchAIBlock{}, true, filters...)
}

func (s *SearchAction) search(ctx context.Context, keyword, committedKeyword string, markTimeoutStages bool, block *searchAIBlock, allowCleanFirstSearch bool, filters ...FilterOption) (SearchPageResult, error) {
	started := time.Now()
	cleanFirstSearch := allowCleanFirstSearch && block.keyword == "" && !block.disabled && block.identity == "" && len(block.excluded) == 0
	block.keyword = keyword
	if err := validateSearchFilterRequest(filters); err != nil {
		return SearchPageResult{}, err
	}
	var previousAIState *aiStateProbe
	snapshotTimedOut := false
	pageBeforeSearch := s.page.Context(ctx)
	timing := searchTiming(ctx)
	phase := timing.start()
	currentSearch, err := isCurrentSearchPage(pageBeforeSearch, keyword)
	timing.elapsed("preflight_route_ms", phase)
	if err != nil {
		if markTimeoutStages {
			err = searchDeadlineStage("search.preflight_route", err)
		}
		return SearchPageResult{}, err
	}
	if !currentSearch {
		if block.excluded == nil {
			block.excluded = make(map[string]bool, 2)
		}
		excluded := block.excluded
		if block.identity != "" {
			excluded[block.identity] = true
		}
		phase = timing.start()
		probe, err := probeAIResponseStateForSearch(ctx, pageBeforeSearch, nil, "", -1, committedKeyword)
		timing.elapsed("ai_snapshot_ms", phase)
		if ctx.Err() != nil && !isFatalWaitError(err) {
			return SearchPageResult{}, ctx.Err()
		}
		if errors.Unwrap(err) == errSnapshotDeadline {
			if timing != nil {
				timing.fields["ai_snapshot_deadlines"] = 1
			}
			block.disabled, block.identity = true, ""
			snapshotTimedOut = true
		} else if err != nil {
			return SearchPageResult{}, err
		} else {
			previousAIState = &probe
			hasSearchRoundID := probe.SearchRoundID != nil && strings.TrimSpace(string(probe.SearchRoundID)) != "null"
			hasUserMessageID := probe.UserMessageID != nil && strings.TrimSpace(string(probe.UserMessageID)) != "null"
			for i, raw := range []json.RawMessage{probe.SearchRoundID, probe.UserMessageID} {
				if id, ok := decodeAIStateValue(raw).(string); ok && strings.TrimSpace(id) != "" {
					prefix := "r"
					if i == 1 {
						prefix = "m"
					}
					excluded[prefix+strings.TrimSpace(id)] = true
				}
			}
			for _, id := range probe.IdentityAliases {
				if id != "" {
					excluded[id] = true
				}
			}
			if probe.ConversationIdentity != "" {
				excluded[probe.ConversationIdentity] = true
			}
			if mid := strings.TrimSpace(probe.ConversationUserMessageID); mid != "" {
				excluded["m"+mid] = true
			}
			snapshotKeyword := committedKeyword
			if snapshotKeyword == "" {
				snapshotKeyword = probe.SearchKeyword
			}
			id := probe.verifiedIdentity(snapshotKeyword)
			if id != "" {
				excluded[id] = true
				block.disabled, block.identity = true, id
			} else if block.disabled || block.identity != "" || probe.ConversationActive ||
				probe.ConversationIdentity != "" || probe.DomAIMessageID != "" || probe.DomAITextLength > 0 ||
				hasSearchRoundID || hasUserMessageID {
				block.disabled, block.identity = true, ""
			}
		}
	}

	searchCounter := &evalTimeoutCounter{}
	var baseline searchResultsBaseline
	page, feeds, err := s.searchFeeds(ctx, searchCounter, keyword, markTimeoutStages, started, &baseline, committedKeyword, filters...)
	if err != nil {
		return SearchPageResult{}, err
	}
	excludeVerifiedSearchBaseline(block, baseline)
	verifiedReplacement := !currentSearch && baseline.VerifiedSearchIdentity &&
		baseline.VerifiedKeyword != "" && baseline.VerifiedKeyword != keyword
	oldIdentityVerified := false
	for _, alias := range baseline.IdentityAliases {
		if alias == block.identity && alias != "" {
			oldIdentityVerified = true
		}
	}
	if canRecoverCleanFirstSearch(cleanFirstSearch, block, baseline) ||
		(verifiedReplacement &&
			((snapshotTimedOut && canRecoverVerifiedSearchBaseline(block, baseline)) ||
				(block.disabled && oldIdentityVerified && previousAIState != nil && !previousAIState.IdentityConflict))) {
		block.disabled = false
		block.identity = ""
		block.requireIdentity = true
	}

	result := SearchPageResult{Feeds: feeds}
	if block.disabled && (previousAIState == nil || block.identity == "") {
		return result, nil
	}
	ctx = context.WithValue(ctx, searchAIKey{}, block)
	postSearchCounter := &evalTimeoutCounter{}
	aiChat, err := readAIResponseFromState(ctx, page, postSearchCounter, previousAIState)
	if err != nil {
		fatal := isFatalWaitError(err)
		ctxErr := ctx.Err()
		if !fatal && ctxErr != nil {
			err = ctxErr
		}
		if fatal || ctxErr != nil || errors.Is(err, context.Canceled) {
			if markTimeoutStages {
				err = searchDeadlineStage("search.ai_read", err)
			}
			return SearchPageResult{}, err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return result, nil
		}
		logrus.WithError(err).Warn("读取搜索页 AI 回复失败")
		return result, nil
	}
	result.AIChat = aiChat
	return result, nil
}

func (s *SearchAction) searchFeeds(ctx context.Context, counter *evalTimeoutCounter, keyword string, markTimeoutStages bool, started time.Time, baselineOut *searchResultsBaseline, committedKeyword string, filters ...FilterOption) (*hrod.Page, []Feed, error) {
	// Validate before navigation. The tracked integration has no applied-filter
	// or response-completion contract. Do not click or certify a filtered batch.
	if err := validateSearchFilterRequest(filters); err != nil {
		return nil, nil, err
	}
	page := s.page.Context(ctx)

	// 检查当前页面是否已在该关键词搜索结果上，是则跳过搜索
	timing := searchTiming(ctx)
	phase := timing.start()
	info, err := pageTargetInfo(ctx, page)
	timing.elapsed("route_ms", phase)
	if err != nil {
		if markTimeoutStages {
			err = searchDeadlineStage("search.route", err)
		}
		return nil, nil, err
	}
	if !matchesSearchURL(info.URL, keyword) {
		if err := s.searchByUI(ctx, page, counter, keyword, info.URL, markTimeoutStages, baselineOut, committedKeyword); err != nil {
			return nil, nil, err
		}
		humanize.Delay(ctx, humanize.AfterNavigate)
	}

	phase = timing.start()
	feeds, err := s.collectResults(ctx, page, counter, nil, started)
	timing.elapsed("collect_ms", phase)
	if err != nil {
		if markTimeoutStages {
			err = searchDeadlineStage("search.collect", err)
		}
		return nil, nil, err
	}
	return page, feeds, nil
}

// SearchFeedsOnly 仅返回笔记列表（不附带 AI 回复），供无需 AI 的搜索路径使用。
func (s *SearchAction) SearchFeedsOnly(ctx context.Context, keyword string, filters ...FilterOption) ([]Feed, error) {
	counter := &evalTimeoutCounter{}
	_, feeds, err := s.searchFeeds(ctx, counter, keyword, false, time.Now(), nil, "", filters...)
	if err != nil {
		return nil, err
	}
	return feeds, nil
}

func (s *SearchAction) searchByUI(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, keyword, pageURL string, markTimeoutStages bool, baselineOut *searchResultsBaseline, committedKeyword string) error {
	if err := ctx.Err(); err != nil {
		if markTimeoutStages {
			return searchDeadlineStage("search.ui_entry", err)
		}
		return err
	}
	timing := searchTiming(ctx)
	stage := searchStage{timing: timing}
	defer stage.enter("")
	searchSelector, err := prepareSearchPage(func() string { return pageURL }, func(url string) error {
		defer timing.elapsed("navigate_ms", timing.start())
		return page.Navigate(url)
	})
	if err != nil {
		return err
	}

	// 等搜索框出现，不使用WaitLoad因为小红书是SPA。
	stage.enter("input_wait_ms")
	input, err := waitForSearchInputWithProbeBudget(ctx, page, counter, searchInputWaitTimeout, searchSelector, timing, defaultEvalTimeout)
	if err != nil {
		return fmt.Errorf("未找到搜索框: %w", err)
	}

	stage.enter("click_ms")
	if err := input.Click(proto.InputMouseButtonLeft, 1); err != nil {
		if strings.Contains(err.Error(), "no content quads") {
			// SPA 重挂载可能导致句柄失效，等待后重取句柄重试一次。
			if err := page.SleepRandom(200*time.Millisecond, 300*time.Millisecond); err != nil {
				return fmt.Errorf("点击搜索框失败: %w", err)
			}
			input, err = waitForSearchInput(ctx, page, counter, searchInputWaitTimeout, searchSelector, nil)
			if err == nil {
				err = input.Click(proto.InputMouseButtonLeft, 1)
			}
			if err != nil {
				return fmt.Errorf("点击搜索框失败: %w", err)
			}
		} else {
			return fmt.Errorf("点击搜索框失败: %w", err)
		}
	}
	stage.enter("")
	baseline, err := captureSearchResultsBaseline(ctx, page, counter, committedKeyword)
	if err != nil {
		return fmt.Errorf("捕获搜索结果基线失败: %w", err)
	}
	if baselineOut != nil {
		*baselineOut = baseline
	}
	stage.enter("clear_ms")
	cleared, err := ensureSearchInputCleared(ctx, page, counter, searchSelector)
	if err != nil {
		return fmt.Errorf("清空搜索框失败: %w", err)
	}
	stage.enter("input_ms")
	if err := typeSearchKeyword(input, keyword, searchSelector, cleared); err != nil {
		return fmt.Errorf("输入关键词失败: %w", err)
	}
	stage.enter("confirm_ms")
	if _, err := waitForSearchInputState(ctx, page, counter, searchSelector, keyword, false, true, false); err != nil {
		return fmt.Errorf("确认搜索关键词失败: %w", err)
	}
	stage.enter("reacquire_ms")
	input, err = waitForSearchInput(ctx, page, counter, searchInputWaitTimeout, searchSelector, nil)
	if err != nil {
		return fmt.Errorf("重新获取搜索框失败: %w", err)
	}
	stage.enter("focus_ms")
	if err := input.Rod.Focus(); err != nil {
		return fmt.Errorf("聚焦搜索框失败: %w", err)
	}

	stage.enter("submit_ms")
	if err := page.Actor().Keyboard.Press(rodinput.Enter); err != nil {
		return fmt.Errorf("提交搜索失败: %w", err)
	}

	// 只走真实 UI 搜索路径：未就绪就显式报错，不再直接跳搜索 URL（那会绕过防封禁设计）。
	stage.enter("")
	if err := waitForSearchResults(ctx, page, counter, keyword, baseline); err != nil {
		return fmt.Errorf("等待搜索结果失败: %w", err)
	}
	return nil
}

func typeSearchKeyword(input *hrod.Element, keyword, selector string, cleared searchInputState) error {
	if cleared.Found && cleared.Focused && cleared.Empty {
		return input.Actor().Keyboard.TypeAfterClick(input.Rod, keyword, selector)
	}
	return input.Input(keyword)
}

type searchInputState struct {
	Found   bool   `json:"found"`
	Focused bool   `json:"focused"`
	Empty   bool   `json:"empty"`
	Value   string `json:"value"`
}

type searchResultsBaseline struct {
	StateSignature          string
	DOMSignature            string
	StateKeyword            string
	VerifiedKeyword         string
	CleanFirstSearch        bool
	VerifiedSearchIdentity bool
	IdentityAliases         []string
}

func isCleanFirstSearchBaseline(probe searchResultsKeywordProbe) bool {
	return probe.TrustedExplorePage && probe.HasInitialState && probe.HasSearchInput &&
		probe.IdentityProjectionComplete && !probe.IdentityConflict && len(probe.IdentityAliases) == 0 &&
		probe.ProjectedSearchKeyword == "" && !probe.HasStateKeyword && !probe.HasURLKeyword && probe.InputKeyword == "" &&
		!probe.HasStateFeeds && !probe.HasAIHistory
}

func canRecoverCleanFirstSearch(firstSearch bool, block *searchAIBlock, baseline searchResultsBaseline) bool {
	return firstSearch && block != nil && block.disabled && block.identity == "" && len(block.excluded) == 0 && baseline.CleanFirstSearch
}

func canRecoverVerifiedSearchBaseline(block *searchAIBlock, baseline searchResultsBaseline) bool {
	return block != nil && block.disabled && block.identity == "" && baseline.VerifiedSearchIdentity
}

func excludeVerifiedSearchBaseline(block *searchAIBlock, baseline searchResultsBaseline) {
	if block == nil || !baseline.VerifiedSearchIdentity {
		return
	}
	if block.excluded == nil {
		block.excluded = make(map[string]bool, len(baseline.IdentityAliases))
	}
	for _, id := range baseline.IdentityAliases {
		if id != "" {
			block.excluded[id] = true
		}
	}
}

func isVerifiedSearchIdentityBaseline(probe searchResultsKeywordProbe) bool {
	return probe.TrustedSearchPage && probe.HasInitialState && probe.HasSearchState && probe.HasSearchInput &&
		probe.HasStateKeyword && probe.ProjectedSearchKeyword == probe.StateKeyword &&
		probe.StateKeyword == probe.URLKeyword && probe.InputMatchesState &&
		matchesSearchCursorURL(probe.SearchURL, probe.StateKeyword) && probe.IdentityProjectionComplete &&
		!probe.IdentityConflict && (!probe.HasAIHistory || len(probe.IdentityAliases) > 0)
}

func isVerifiedCommittedSearchIdentityBaseline(probe searchResultsKeywordProbe, committedKeyword string) bool {
	return committedKeyword != "" && !probe.HasStateKeyword && probe.ProjectedSearchKeyword == "" &&
		probe.TrustedSearchPage && probe.TrustedAIRoute && probe.HasInitialState && probe.HasSearchState &&
		probe.HasSearchInput && probe.SelectedSearchInput && probe.HasURLKeyword &&
		probe.URLKeyword == committedKeyword && probe.InputMatchesExpected &&
		probe.ConversationQuestion == committedKeyword && matchesSearchCursorURL(probe.SearchURL, committedKeyword) &&
		probe.ConversationRoundID != "" && probe.ConversationRoundID == probe.UserRoundID &&
		probe.ConversationRoundID == probe.AIRoundID && probe.ConversationID != "" &&
		probe.ConversationID == probe.UserConversationID && probe.ConversationID == probe.AIConversationID &&
		probe.IdentityProjectionComplete && !probe.IdentityConflict && probe.HasAIHistory && len(probe.IdentityAliases) > 0
}

func verifiedSearchBaselineKeyword(probe searchResultsKeywordProbe, committedKeyword string) string {
	if isVerifiedSearchIdentityBaseline(probe) {
		return probe.StateKeyword
	}
	if isVerifiedCommittedSearchIdentityBaseline(probe, committedKeyword) {
		return committedKeyword
	}
	return ""
}

func waitForSearchInputState(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, selector, expectedValue string, requireEmpty, checkValue, returnOnFocusedNonEmpty bool) (searchInputState, error) {
	var last searchInputState
	var lastErr error
	err := waitForCondition(waitRound{
		Kind:    "search_input",
		Page:    page,
		Ceiling: searchInputWaitTimeout,
		Probe: func() (string, bool, error) {
			state, err := probeSearchInputState(ctx, page, counter, selector)
			if err != nil {
				lastErr = err
				if isEvalTimeout(err) && !IsFatalRendererError(err) {
					return "", false, err
				}
				return "", false, fatalWait(err)
			}
			lastErr = nil
			last = state
			ready := state.Found && state.Focused
			if checkValue {
				ready = state.Found && state.Value == expectedValue
			} else {
				if requireEmpty {
					ready = ready && state.Empty
				} else if state.Empty {
					ready = state.Found
				}
			}
			if returnOnFocusedNonEmpty && state.Found && state.Focused && !state.Empty {
				ready = true
			}
			return fmt.Sprintf("%t|%t|%t|%d", state.Found, state.Focused, state.Empty, len(state.Value)), ready, nil
		},
		OnExhausted: func() error {
			if lastErr != nil {
				return lastErr
			}
			return fmt.Errorf("搜索框状态未满足: selector=%q found=%v focused=%v empty=%v", selector, last.Found, last.Focused, last.Empty)
		},
	})
	return last, err
}

func probeSearchInputState(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, selector string) (searchInputState, error) {
	obj, err := evalJS(ctx, counter, page, `(selector) => {
		const el = document.querySelector(selector);
		if (!el || !el.isConnected) return JSON.stringify({found: false});
		const value = "value" in el ? String(el.value ?? "") : String(el.textContent ?? "");
		return JSON.stringify({
			found: true,
			focused: el === document.activeElement,
			empty: value === "",
			value,
		});
	}`, selector)
	if err != nil {
		return searchInputState{}, err
	}
	if obj == nil {
		return searchInputState{}, fmt.Errorf("搜索框状态探测无返回")
	}
	var state searchInputState
	if err := json.Unmarshal([]byte(obj.Value.Str()), &state); err != nil {
		return searchInputState{}, fmt.Errorf("解析搜索框状态失败: %w", err)
	}
	return state, nil
}

func clearSearchInput(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, selector string) error {
	_, err := evalJS(ctx, counter, page, `(selector) => {
		const el = document.querySelector(selector);
		if (!el || !el.isConnected || el !== document.activeElement) return false;
		const value = "value" in el ? String(el.value ?? "") : String(el.textContent ?? "");
		if (value === "") return true;
		el.select();
		document.execCommand("delete", false);
		return true;
	}`, selector)
	return err
}

func ensureSearchInputCleared(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, selector string) (searchInputState, error) {
	state, err := waitForSearchInputState(ctx, page, counter, selector, "", false, false, false)
	if err != nil {
		return state, err
	}
	if state.Empty {
		return state, nil
	}

	for attempt := 0; attempt < 2; attempt++ {
		clearErr := clearSearchInput(ctx, page, counter, selector)
		if clearErr != nil && !isEvalTimeout(clearErr) {
			return state, clearErr
		}
		state, confirmErr := waitForSearchInputState(ctx, page, counter, selector, "", true, false, true)
		if confirmErr == nil && state.Empty {
			return state, nil
		}
		if !state.Found || !state.Focused || state.Empty || attempt == 1 {
			if confirmErr != nil {
				return state, confirmErr
			}
			return state, fmt.Errorf("搜索框清空未生效: selector=%q", selector)
		}
	}
	return state, fmt.Errorf("搜索框清空未生效: selector=%q", selector)
}

func captureSearchResultsBaseline(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, committedKeyword string) (searchResultsBaseline, error) {
	timing := searchTiming(ctx)
	start := timing.start()
	defer timing.elapsed("baseline_ms", start)
	var baseline searchResultsBaseline
	var lastErr error
	err := waitForCondition(waitRound{
		Kind:    "search_results",
		Page:    page,
		Ceiling: func() time.Duration { ceiling, _ := waitCeilingForKind("search_results"); return ceiling }(),
		Probe: func() (string, bool, error) {
			probe, err := probeSearchResultsKeyword(ctx, page, counter, "", committedKeyword)
			if err != nil {
				lastErr = err
				if isEvalTimeout(err) && !IsFatalRendererError(err) {
					return "", false, err
				}
				return "", false, fatalWait(err)
			}
			lastErr = nil
			verifiedKeyword := verifiedSearchBaselineKeyword(probe, committedKeyword)
			baseline = searchResultsBaseline{
				StateSignature:          probe.StateSignature,
				DOMSignature:            probe.DOMSignature,
				StateKeyword:            probe.StateKeyword,
				VerifiedKeyword:         verifiedKeyword,
				CleanFirstSearch:        isCleanFirstSearchBaseline(probe),
				VerifiedSearchIdentity: verifiedKeyword != "",
				IdentityAliases:         append([]string(nil), probe.IdentityAliases...),
			}
			return probe.StateSignature + "|" + probe.DOMSignature, true, nil
		},
		OnExhausted: func() error {
			if lastErr != nil {
				return lastErr
			}
			return fmt.Errorf("搜索结果基线未就绪")
		},
	})
	return baseline, err
}

// waitForSearchResults 等搜索结果真正落到「关键词对应的那批数据」。
// 用统一机制（等事件 + 无进展才报错），不再固定 300ms 轮询 + 预测超时。
func waitForSearchResults(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, keyword string, baseline searchResultsBaseline) error {
	timing := searchTiming(ctx)
	start := timing.start()
	defer timing.elapsed("results_wait_ms", start)
	if timing != nil {
		timing.fields["results_wait_enter_remaining_ms"] = max(int64(0), timing.deadline.Sub(start).Milliseconds())
	}
	var last searchResultsKeywordProbe
	var lastErr error

	return waitForCondition(waitRound{
		Kind: "search_results",
		Page: page,
		Probe: func() (string, bool, error) {
			probe, err := probeSearchResultsKeyword(ctx, page, counter, keyword)
			if err != nil {
				lastErr = err
				return "", false, err
			}
			lastErr = nil
			last = probe
			return probe.StateSignature + "|" + probe.DOMSignature, searchResultsReady(probe, baseline), nil
		},
		OnExhausted: func() error {
			ceiling, _ := waitCeilingForKind("search_results")
			if lastErr != nil {
				return fmt.Errorf("等待搜索结果超时(%s): %w", ceiling, lastErr)
			}
			if last.HasStateKeyword && !last.KeywordMatched {
				return fmt.Errorf("搜索结果关键词不匹配: expected=%q state_keyword=%q url_keyword=%q input_keyword=%q visible_cards=%v",
					keyword, last.StateKeyword, last.URLKeyword, last.InputKeyword, last.HasVisibleCards)
			}
			if last.HasStateKeyword && !last.HasStateFeeds {
				return fmt.Errorf("搜索状态结果未加载: keyword=%q state_keyword=%q", keyword, last.StateKeyword)
			}
			return fmt.Errorf("搜索结果未加载: keyword=%q state_keyword=%q url_keyword=%q input_keyword=%q visible_cards=%v",
				keyword, last.StateKeyword, last.URLKeyword, last.InputKeyword, last.HasVisibleCards)
		},
	})
}

type searchResultsKeywordProbe struct {
	StateKeyword               string   `json:"state_keyword"`
	HasStateKeyword            bool     `json:"has_state_keyword"`
	KeywordMatched             bool     `json:"keyword_matched"`
	URLKeyword                 string   `json:"url_keyword"`
	HasURLKeyword              bool     `json:"has_url_keyword"`
	URLKeywordMatched          bool     `json:"url_keyword_matched"`
	InputKeyword               string   `json:"input_keyword"`
	InputMatched               bool     `json:"input_matched"`
	InputMatchesExpected       bool     `json:"input_matches_expected"`
	InputMatchesState          bool     `json:"input_matches_state"`
	SelectedSearchInput        bool     `json:"selected_search_input"`
	OnSearchPage               bool     `json:"on_search_page"`
	TrustedExplorePage         bool     `json:"trusted_explore_page"`
	TrustedSearchPage          bool     `json:"trusted_search_route"`
	TrustedAIRoute             bool     `json:"trusted_ai_route"`
	ConversationQuestion       string   `json:"conversation_question"`
	ConversationRoundID        string   `json:"conversation_round_id"`
	UserRoundID                string   `json:"user_round_id"`
	AIRoundID                  string   `json:"ai_round_id"`
	ConversationID             string   `json:"conversation_id"`
	UserConversationID         string   `json:"user_conversation_id"`
	AIConversationID           string   `json:"ai_conversation_id"`
	SearchURL                  string   `json:"search_url"`
	ProjectedSearchKeyword     string   `json:"projected_search_keyword"`
	HasInitialState            bool     `json:"has_initial_state"`
	HasSearchState             bool     `json:"has_search_state"`
	HasSearchInput             bool     `json:"has_search_input"`
	IdentityAliases            []string `json:"identity_aliases"`
	IdentityConflict           bool     `json:"identity_conflict"`
	IdentityProjectionComplete bool     `json:"identity_projection_complete"`
	HasAIHistory                bool     `json:"has_ai_history"`
	HasStateFeeds               bool     `json:"has_state_feeds"`
	HasVisibleCards             bool     `json:"has_visible_cards"`
	StateSignature              string   `json:"state_signature"`
	DOMSignature                string   `json:"dom_signature"`
}

func probeSearchResultsKeyword(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, keyword string, expectedInputKeyword ...string) (searchResultsKeywordProbe, error) {
	expectedInput := ""
	if len(expectedInputKeyword) > 0 {
		expectedInput = expectedInputKeyword[0]
	}
	obj, err := evalJS(ctx, counter, page, `(keyword, expectedInputKeyword, feedCardSelector, searchInputSelector, markedSearchInputSelector) => {`+xhsVisibleJS+`
		const identityProjection = `+aiIdentityProjectionJS+`(window.__INITIAL_STATE__, location.href, keyword === "");
		const unwrap = (value) => {
			if (value && typeof value === "object") {
				if ("value" in value) return value.value;
				if ("_value" in value) return value._value;
			}
			return value;
		};
		const normalize = (value) => String(value ?? "").trim();
		const noteIDFromHref = (href) => {
			const match = String(href || "").match(/\/(?:explore|discovery\/item)\/([^/?#]+)/);
			return match ? decodeURIComponent(match[1]) : "";
		};
		const inputValue = (el) => normalize("value" in el ? el.value : (el.innerText || el.textContent));
		const stateSignature = (items) => {
			if (!Array.isArray(items) || items.length === 0) return "";
			return JSON.stringify(items.slice(0, 6).map((item) => {
				item = unwrap(item) || {};
				const noteCard = unwrap(item.noteCard) || {};
				return [
					item.id || item.noteId || item.note_id || noteCard.noteId || "",
					noteCard.displayTitle || item.title || item.desc || "",
				].join("|");
			}));
		};
		const domSignature = () => {
			const cards = [];
			for (const el of document.querySelectorAll(feedCardSelector)) {
				if (visibleWithSize(el, 1)) {
					cards.push(el);
					if (cards.length === 6) break;
				}
			}
			if (cards.length === 0) return "";
			return JSON.stringify(cards.map((card) => {
				const link = Array.from(card.querySelectorAll("a[href]"))
					.find((a) => /\/(?:explore|discovery\/item)\//.test(a.href));
				const href = link?.href || "";
				const title = normalize(card.querySelector(".title, .note-title, [class*='title']")?.textContent || link?.textContent || "");
				return [
					card.dataset?.noteId || card.dataset?.id || noteIDFromHref(href),
					title,
					href,
				].join("|");
			}));
		};
		const urlKeyword = () => {
			try {
				const params = new URL(location.href).searchParams;
				for (const name of ["keyword", "search_key", "query", "q"]) {
					const raw = params.get(name);
					if (raw) {
						const decoded = raw.includes("%") ? (() => { try { return decodeURIComponent(raw); } catch (_) { return raw; } })() : raw;
						return normalize(decoded);
					}
				}
			} catch (_) {}
			return "";
		};
		const state = unwrap(window.__INITIAL_STATE__ || {});
		const search = unwrap(state.search);
		const stateKeyword = unwrap(search?.searchKeyword);
		const stateKeywordText = normalize(stateKeyword);
		const urlKeywordText = urlKeyword();
		const trustedExplorePage = identityProjection.trusted_explore_page;
		const roots = search ? [search, unwrap(search.aiSearch), unwrap(search.aiWendian), unwrap(search.wendian), unwrap(search.aiChat)].filter((value) => value && typeof value === "object") : [];
		const hasValue = (value) => {
			value = unwrap(value);
			if (value == null) return false;
			if (typeof value === "string") return value.trim() !== "";
			if (typeof value === "boolean") return value;
			if (typeof value === "number") return true;
			if (Array.isArray(value)) return value.length > 0;
			return typeof value === "object" && Object.keys(value).length > 0;
		};
		const hasAIState = roots.some((root) => {
			const hasIdentity = ["currentSearchRoundId", "searchRoundId", "currentUserMessageId", "userMessageId"].some((name) =>
				Object.prototype.hasOwnProperty.call(root, name) && unwrap(root[name]) != null);
			const active = ["aiWendianActive", "wendianActive", "aiActive"].some((name) => unwrap(root[name]) === true);
			const content = ["oneboxInfo", "oneBoxInfo", "dqaInstantElements", "dqaElements"].some((name) => hasValue(root[name]));
			return hasIdentity || active || content;
		});
		const conversation = unwrap(state.conversation?.activeConversation);
		const rounds = unwrap(conversation?.rounds);
		const hasAIHistory = identityProjection.has_ai_history || hasAIState || (Array.isArray(rounds) && rounds.length > 0) || document.querySelector(".ai-message-finished") !== null;
		const markedInput = document.querySelector(markedSearchInputSelector);
		const searchInput = markedInput || Array.from(document.querySelectorAll(searchInputSelector)).find((el) => visibleWithSize(el, 1));
		const inputKeyword = searchInput ? inputValue(searchInput) : "";
		const feeds = unwrap(search?.feeds);
		const hasStateFeeds = Array.isArray(feeds) && feeds.length > 0;
		const domSig = domSignature();
		return JSON.stringify({
			state_keyword: stateKeywordText.slice(0, 120),
			has_state_keyword: stateKeywordText !== "",
			keyword_matched: stateKeywordText === "" || stateKeywordText === normalize(keyword),
			url_keyword: urlKeywordText.slice(0, 120),
			has_url_keyword: identityProjection.has_url_keyword || urlKeywordText !== "",
			url_keyword_matched: urlKeywordText !== "" && urlKeywordText === normalize(keyword),
			input_keyword: inputKeyword.slice(0, 120),
			input_matched: inputKeyword !== "" && inputKeyword === normalize(keyword),
			input_matches_expected: expectedInputKeyword !== "" && inputKeyword === expectedInputKeyword,
			input_matches_state: stateKeywordText !== "" && inputKeyword === stateKeywordText,
			selected_search_input: !!markedInput,
			on_search_page: /\/search/i.test(location.pathname),
			trusted_explore_page: trustedExplorePage,
			trusted_search_route: identityProjection.trusted_search_route,
			trusted_ai_route: identityProjection.trusted_ai_route,
			conversation_question: identityProjection.conversation_question,
			conversation_round_id: identityProjection.conversation_round_id,
			user_round_id: identityProjection.user_round_id,
			ai_round_id: identityProjection.ai_round_id,
			conversation_id: identityProjection.conversation_id,
			user_conversation_id: identityProjection.user_conversation_id,
			ai_conversation_id: identityProjection.ai_conversation_id,
			search_url: identityProjection.search_url,
			projected_search_keyword: identityProjection.search_keyword,
			has_initial_state: identityProjection.has_initial_state,
			has_search_state: identityProjection.has_search_state,
			has_search_input: !!searchInput,
			identity_aliases: identityProjection.identity_aliases,
			identity_conflict: identityProjection.identity_conflict,
			identity_projection_complete: identityProjection.identity_projection_complete,
			has_ai_history: hasAIHistory,
			has_state_feeds: identityProjection.has_state_feeds || hasStateFeeds,
			has_visible_cards: domSig !== "",
			state_signature: stateSignature(feeds).slice(0, 500),
			dom_signature: domSig.slice(0, 500),
		});
	}`, keyword, expectedInput, SelectorFeedCard, SelectorSearchInput, SelectorSelectedSearchInput)
	if err != nil {
		return searchResultsKeywordProbe{}, err
	}
	if obj == nil {
		return searchResultsKeywordProbe{}, fmt.Errorf("搜索结果关键词探测无返回")
	}

	var probe searchResultsKeywordProbe
	if err := json.Unmarshal([]byte(obj.Value.Str()), &probe); err != nil {
		return searchResultsKeywordProbe{}, err
	}
	return probe, nil
}

func searchResultsReady(probe searchResultsKeywordProbe, baseline searchResultsBaseline) bool {
	stateReady := probe.HasStateKeyword &&
		probe.KeywordMatched &&
		probe.HasStateFeeds &&
		signatureChanged(probe.StateSignature, baseline.StateSignature)
	domReady := probe.URLKeywordMatched &&
		probe.HasVisibleCards &&
		signatureChanged(probe.DOMSignature, baseline.DOMSignature)
	inputReady := probe.InputMatched &&
		probe.HasVisibleCards &&
		(probe.OnSearchPage || baseline.StateSignature != "" || baseline.DOMSignature != "") &&
		searchResultsChanged(probe, baseline)
	return stateReady || domReady || inputReady
}

func signatureChanged(current, baseline string) bool {
	return baseline == "" || (current != "" && current != baseline)
}

func searchResultsChanged(probe searchResultsKeywordProbe, baseline searchResultsBaseline) bool {
	if baseline.StateSignature == "" && baseline.DOMSignature == "" {
		return true
	}
	if baseline.StateSignature != "" && probe.StateSignature != "" && probe.StateSignature != baseline.StateSignature {
		return true
	}
	if baseline.DOMSignature != "" && probe.DOMSignature != "" && probe.DOMSignature != baseline.DOMSignature {
		return true
	}
	return false
}

// findFilterOption 按组标签+选项文本定位筛选项，返回 hrod 元素。
func findFilterOption(page *hrod.Page, pf pendingFilter) (*hrod.Element, error) {
	groups, err := page.Elements("div.filter-panel div.filters")
	if err != nil {
		return nil, fmt.Errorf("查找筛选组失败: %w", err)
	}
	for _, group := range groups {
		label, err := group.Element(":scope > span")
		if err != nil {
			continue
		}
		text, err := label.Text()
		if err != nil {
			continue
		}
		if strings.TrimSpace(text) != pf.GroupLabel {
			continue
		}
		tags, err := group.Elements("div.tags")
		if err != nil || len(tags) == 0 {
			return nil, fmt.Errorf("「%s」没有选项", pf.GroupLabel)
		}
		matched := false
		ctx := page.Rod.GetContext()
		for _, tag := range tags {
			t, err := tag.Text()
			if err != nil {
				continue
			}
			if strings.TrimSpace(t) != pf.OptionText {
				continue
			}
			matched = true
			hit, err := evalElementJS(ctx, nil, tag, `() => {
				if (!this.isConnected) {
					return false;
				}
				const style = getComputedStyle(this);
				if (style.display === "none" || style.visibility === "hidden" || !(parseFloat(style.opacity) > 0)) {
					return false;
				}
				const rect = this.getBoundingClientRect();
				if (rect.width <= 0 || rect.height <= 0) {
					return false;
				}
				const hit = document.elementFromPoint(rect.left + rect.width / 2, rect.top + rect.height / 2);
				return this.closest("div.filter-panel") !== null && (hit === this || this.contains(hit));
			}`)
			if err == nil && hit != nil && hit.Value.Bool() {
				return tag, nil
			}
		}
		if matched {
			return nil, fmt.Errorf("筛选选项「%s」当前不可命中", pf.OptionText)
		}
		return nil, fmt.Errorf("「%s」里没有「%s」", pf.GroupLabel, pf.OptionText)
	}
	return nil, fmt.Errorf("筛选面板里没有「%s」组", pf.GroupLabel)
}

func ensureFilterPanelOpen(ctx context.Context, counter *evalTimeoutCounter, page *hrod.Page, filterButton *hrod.Element) (string, error) {
	panel, err := evalJS(ctx, counter, page, `() => document.querySelector(".filter-panel") !== null`)
	if err != nil {
		return "filter_panel_probe", err
	}
	if panel == nil || panel.Type != proto.RuntimeRemoteObjectTypeBoolean {
		return "filter_panel_probe", errors.New("筛选面板状态探针无有效返回")
	}
	if panel.Value.Bool() {
		return "", nil
	}
	if err := humanize.ClickDirect(filterButton.Rod); err != nil {
		return "filter_button_click", err
	}
	return "", nil
}

func ensureFilterSearchRoute(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter) error {
	obj, err := evalJS(ctx, counter, page, `() => location.origin + location.pathname`)
	if err != nil {
		return fmt.Errorf("读取筛选路由失败: %w", err)
	}
	if obj == nil {
		return fmt.Errorf("读取筛选路由无返回")
	}
	route := obj.Value.Str()
	if !isSearchResultPage(route) {
		return fmt.Errorf("%w: route=%s", errFilterMisdirectedNavigation, route)
	}
	return nil
}

type searchInputProbe struct {
	URL                string `json:"url"`
	Title              string `json:"title"`
	ReadyState         string `json:"readyState"`
	HasApp             bool   `json:"hasApp"`
	HasSearchInput     bool   `json:"hasSearchInput"`
	SearchInputVisible bool   `json:"searchInputVisible"`
	SelectedSelector   string `json:"selectedSelector"`
}

func waitForSearchInput(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, timeout time.Duration, searchSelector string, timing *SearchTiming) (*hrod.Element, error) {
	return waitForSearchInputWithProbeBudget(ctx, page, counter, timeout, searchSelector, timing, 5*time.Second)
}

func waitForSearchInputWithProbeBudget(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, timeout time.Duration, searchSelector string, timing *SearchTiming, probeBudget time.Duration) (*hrod.Element, error) {
	started := time.Now()
	probes := 0
	defer func() { observeWaitWithProbes("search_input", time.Since(started), probes) }()

	deadline := time.Now().Add(timeout)
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	stopPageCancel := context.AfterFunc(page.Rod.GetContext(), cancel)
	defer func() {
		stopPageCancel()
		cancel()
	}()
	waitPage := page.Context(waitCtx)
	var totals map[string]time.Duration
	var probeDeadlines, misses, probeErrors int
	if timing != nil {
		totals = make(map[string]time.Duration, 3)
		defer func() {
			timing.fields["input_overrun_ms"] = max(int64(0), time.Since(deadline).Milliseconds())
			timing.fields["input_probes"] = probes
			timing.fields["input_probe_deadlines"] = probeDeadlines
			timing.fields["input_probe_misses"] = misses
			timing.fields["input_probe_errors"] = probeErrors
			for key, elapsed := range totals {
				timing.fields[key] = elapsed.Milliseconds()
			}
		}()
	}
	record := func(key string, start time.Time) {
		if timing != nil {
			totals[key] += timing.now().Sub(start)
		}
	}
	var last searchInputProbe
	var lastErr error
	timeoutError := func() error {
		if timing != nil {
			timing.fields["input_wait_deadlines"] = 1
		}
		if lastErr != nil {
			return fmt.Errorf("等待搜索框超时(%s): %w; %v; %s", timeout, errSearchInputWaitTimeout, lastErr, formatSearchInputProbe(last))
		}
		return fmt.Errorf("等待搜索框超时(%s): %w; %s", timeout, errSearchInputWaitTimeout, formatSearchInputProbe(last))
	}
	checkContext := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := page.Err(); err != nil {
			return err
		}
		if err := waitCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return timeoutError()
			}
			return err
		}
		if !time.Now().Before(deadline) {
			return timeoutError()
		}
		return nil
	}

	for time.Now().Before(deadline) {
		if err := checkContext(); err != nil {
			return nil, err
		}

		probes++
		start := timing.start()
		obj, probe, found, err := evaluateSearchInputElement(waitCtx, waitPage, counter, searchSelector, SelectorSearchInput, probeBudget)
		record("input_js_ms", start)
		if err == nil {
			last = probe
			if timing != nil && !found {
				misses++
			}
		} else if timing != nil {
			switch {
			case isFatalWaitError(err):
				probeErrors++
			case waitCtx.Err() != nil || page.Err() != nil || !time.Now().Before(deadline):
			case errors.Is(err, context.DeadlineExceeded):
				probeDeadlines++
			default:
				probeErrors++
			}
		}
		if err != nil && isFatalWaitError(err) {
			return nil, err
		}
		if waitErr := checkContext(); waitErr != nil {
			return nil, waitErr
		}
		if err == nil && found {
			start = timing.start()
			input, elementErr := waitPage.ElementFromObject(obj)
			record("input_element_ms", start)
			if elementErr != nil && isFatalWaitError(elementErr) {
				return nil, elementErr
			}
			if waitErr := checkContext(); waitErr != nil {
				return nil, waitErr
			}
			if elementErr != nil {
				lastErr = elementErr
			} else if input == nil {
				lastErr = fmt.Errorf("搜索框节点转换无返回")
			} else {
				input = input.Context(ctx)
				if waitErr := checkContext(); waitErr != nil {
					return nil, waitErr
				}
				return input, nil
			}
		} else if err != nil {
			lastErr = err
		}

		start = timing.start()
		sleepFor := min(300*time.Millisecond, time.Until(deadline))
		if sleepFor <= 0 {
			return nil, timeoutError()
		}
		err = waitPage.Sleep(sleepFor)
		record("input_sleep_ms", start)
		if waitErr := checkContext(); waitErr != nil {
			return nil, waitErr
		}
		if err != nil {
			return nil, err
		}
	}

	if err := checkContext(); err != nil {
		return nil, err
	}
	if lastErr != nil {
		return nil, fmt.Errorf("等待搜索框超时(%s): %w; %s", timeout, lastErr, formatSearchInputProbe(last))
	}
	return nil, timeoutError()
}

func evaluateSearchInputElement(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, searchSelector, primarySelector string, budget time.Duration) (*proto.RuntimeRemoteObject, searchInputProbe, bool, error) {
	evalCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	result, err := page.Rod.Context(evalCtx).Evaluate(rod.Eval(searchInputProbeJS, searchSelector, primarySelector, searchInputElementMode).ByObject())
	if counter != nil {
		err = counter.add(ctx, err, func() error {
			return confirmRendererAlive(ctx, page)
		})
	}
	if err != nil {
		return nil, searchInputProbe{}, false, err
	}
	if result == nil {
		return nil, searchInputProbe{}, false, fmt.Errorf("搜索框探测无返回")
	}
	if result.Subtype == "node" {
		return result, searchInputProbe{HasSearchInput: true, SearchInputVisible: true}, true, nil
	}
	if result.Type != "string" {
		return nil, searchInputProbe{}, false, fmt.Errorf("搜索框探测返回未知类型: %s/%s", result.Type, result.Subtype)
	}
	var probe searchInputProbe
	if err := json.Unmarshal([]byte(result.Value.Str()), &probe); err != nil {
		return nil, searchInputProbe{}, false, err
	}
	return nil, probe, false, nil
}

const searchInputProbeJS = `(searchSelector, primarySelector, mode) => {` + xhsVisibleJS + `
		document.querySelectorAll('[data-xhs-mcp-search-input="1"], [data-xhs-mcp-search-input="selected"]').forEach((el) => {
			el.removeAttribute("data-xhs-mcp-search-input");
		});
		// 优先查稳定 ID 选择器，查不到再查 placeholder 兜底
		const clickHit = (el) => {
			const rect = el.getBoundingClientRect();
			const x = Math.min(Math.max(rect.left + rect.width / 2, 1), window.innerWidth - 1);
			const y = Math.min(Math.max(rect.top + rect.height / 2, 1), window.innerHeight - 1);
			const hit = document.elementFromPoint(x, y);
			return !!hit && (hit === el || el.contains(hit));
		};
		let searchInput = null;
		const navSearchInput = document.querySelector("#search-input");
		if (navSearchInput && visibleOnScreen(navSearchInput, 1)) {
			searchInput = navSearchInput;
		}
		if (!searchInput) {
			searchInput = Array.from(document.querySelectorAll(primarySelector)).find((el) => visibleOnScreen(el, 1) && clickHit(el));
		}
		if (!searchInput) {
			searchInput = Array.from(document.querySelectorAll(searchSelector)).find((el) => visibleOnScreen(el, 1) && clickHit(el));
		}
		if (searchInput) {
			searchInput.setAttribute("data-xhs-mcp-search-input", "selected");
		}
		const selectedSelector = searchInput && searchInput.id &&
			(searchInput.id === "search-input" || searchInput.id === "search-input-in-feeds" || searchInput.id === "search-input-ai")
			? "#" + searchInput.id
			: "";
		const probe = {
			url: location.href,
			title: document.title,
			readyState: document.readyState,
			hasApp: !!document.querySelector("#app"),
			hasSearchInput: !!searchInput,
			searchInputVisible: !!searchInput && visibleOnScreen(searchInput, 1),
			selectedSelector: selectedSelector,
		};
		if (mode === "` + searchInputElementMode + `") {
			return searchInput && probe.searchInputVisible ? searchInput : JSON.stringify(probe);
		}
		return JSON.stringify(probe);
	}`

func probeSearchInput(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, searchSelector, primarySelector string, budget time.Duration) (searchInputProbe, error) {
	obj, err := evalJSWithTimeout(ctx, counter, page, budget, searchInputProbeJS, searchSelector, primarySelector, searchInputProbeMode)
	if err != nil {
		return searchInputProbe{}, err
	}
	if obj == nil {
		return searchInputProbe{}, fmt.Errorf("搜索框探测无返回")
	}

	var probe searchInputProbe
	if err := json.Unmarshal([]byte(obj.Value.Str()), &probe); err != nil {
		return searchInputProbe{}, err
	}
	return probe, nil
}

func formatSearchInputProbe(probe searchInputProbe) string {
	data, err := json.Marshal(probe)
	if err != nil {
		return fmt.Sprintf("url=%s title=%s readyState=%s hasApp=%v hasSearchInput=%v",
			probe.URL, probe.Title, probe.ReadyState, probe.HasApp, probe.HasSearchInput)
	}
	return string(data)
}

func (s *SearchAction) collectResults(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, pfs []pendingFilter, started time.Time) ([]Feed, error) {
	if len(pfs) > 0 {
		return nil, errSearchFiltersUnconfirmed
	}
	beforeMS := time.Since(started).Milliseconds()
	var attempts []searchCollectAttempt
	feeds, err := collectSearchFeedsFirstBatchTimed(ctx, page, counter, &attempts)
	logrus.Infof("search.collect before_ms=%d attempts=%+v retried=%t final=%s", beforeMS, attempts, len(attempts) > 1, searchCollectClass(err))
	return feeds, err
}

func collectSearchFeeds(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter) ([]Feed, error) {
	return collectSearchFeedsTimed(ctx, page, counter, nil)
}

func collectSearchFeedsTimed(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, attempts *[]searchCollectAttempt) ([]Feed, error) {
	sources, sourceErr := extractSearchFeedSourcesWithRetry(ctx, page, counter, true, attempts)
	return mergeCollectedSearchFeedSources(sources, sourceErr)
}

func collectSearchFeedsFirstBatchTimed(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, attempts *[]searchCollectAttempt) ([]Feed, error) {
	sources, sourceErr := extractSearchFeedSourcesTimed(ctx, page, counter, true, searchFirstBatchEvalTimeout, attempts)
	return mergeCollectedSearchFeedSources(sources, sourceErr)
}

func mergeCollectedSearchFeedSources(sources searchFeedSources, sourceErr error) ([]Feed, error) {
	domFeeds, stateFeeds := sources.DOM, sources.State
	domErr, stateErr := sourceErr, sourceErr
	if sourceErr == nil && len(domFeeds) == 0 {
		domErr = xerrors.ErrNoFeeds
	}
	if sourceErr == nil && len(stateFeeds) == 0 {
		stateErr = xerrors.ErrNoFeeds
	}
	if domErr == nil && len(domFeeds) > 0 {
		return mergeFeedsByID(domFeeds, stateFeeds), nil
	}
	if stateErr == nil && len(stateFeeds) > 0 {
		return stateFeeds, nil
	}
	if domErr != nil {
		return nil, domErr
	}
	return nil, stateErr
}

type aiStateProbe struct {
	OneboxInfo                json.RawMessage `json:"onebox_info"`
	DQAInstantElements        json.RawMessage `json:"dqa_instant_elements"`
	Active                    bool            `json:"active"`
	SearchRoundID             json.RawMessage `json:"search_round_id"`
	UserMessageID             json.RawMessage `json:"user_message_id"`
	DomAIMessageID            string          `json:"dom_ai_message_id"`
	DomAITextLength           int             `json:"dom_ai_text_length"`
	DomAIText                 string          `json:"dom_ai_text"`
	SearchKeyword             string          `json:"search_keyword"`
	HasStateKeyword           bool            `json:"has_state_keyword"`
	SearchURL                 string          `json:"search_url"`
	URLKeyword                string          `json:"url_keyword"`
	HasURLKeyword             bool            `json:"has_url_keyword"`
	TrustedSearchRoute        bool            `json:"trusted_search_route"`
	TrustedAIRoute            bool            `json:"trusted_ai_route"`
	HasInitialState           bool            `json:"has_initial_state"`
	HasSearchState            bool            `json:"has_search_state"`
	HasSearchInput            bool            `json:"has_search_input"`
	SelectedSearchInput       bool            `json:"selected_search_input"`
	InputKeyword              string          `json:"input_keyword"`
	InputMatchesExpected      bool            `json:"input_matches_expected"`
	IdentityConflict          bool            `json:"identity_conflict"`
	IdentityAliases           []string        `json:"identity_aliases"`
	IdentityProjectionComplete bool           `json:"identity_projection_complete"`
	HasAIHistory              bool            `json:"has_ai_history"`
	// 页面真正在用的 AI 会话（实测 search_result_ai）：答案与完成标志都在这里。
	ConversationActive        bool   `json:"conversation_active"`
	ConversationIdentity      string `json:"conversation_identity"`
	ConversationQuestion      string `json:"conversation_question"`
	ConversationRoundID       string `json:"conversation_round_id"`
	UserRoundID               string `json:"user_round_id"`
	AIRoundID                 string `json:"ai_round_id"`
	ConversationUserMessageID string `json:"conversation_user_message_id"`
	ConversationID            string `json:"conversation_id"`
	UserConversationID        string `json:"user_conversation_id"`
	AIConversationID          string `json:"ai_conversation_id"`
	ConversationText          string `json:"conversation_text"`
	ConversationComplete      bool   `json:"conversation_complete"`
	ConversationFinished      bool   `json:"conversation_finished"`
	ConversationTimeout       bool   `json:"conversation_timeout"`
	AgentMarkdownText         string `json:"agent_markdown_text"`
}

func (p aiStateProbe) identity(expectedKeyword string) string {
	for i, raw := range []json.RawMessage{p.SearchRoundID, p.UserMessageID} {
		if id, ok := decodeAIStateValue(raw).(string); ok && strings.TrimSpace(id) != "" {
			return []string{"r", "m"}[i] + strings.TrimSpace(id)
		}
	}
	if strings.TrimSpace(string(p.SearchRoundID)) != "null" || strings.TrimSpace(string(p.UserMessageID)) != "null" ||
		!p.matchesSearchRequest(expectedKeyword, true) {
		return ""
	}
	roundID := strings.TrimSpace(p.ConversationRoundID)
	if roundID == "" || roundID != strings.TrimSpace(p.UserRoundID) || roundID != strings.TrimSpace(p.AIRoundID) {
		return ""
	}
	conversationID := strings.TrimSpace(p.ConversationID)
	if conversationID == "" || conversationID != strings.TrimSpace(p.UserConversationID) ||
		conversationID != strings.TrimSpace(p.AIConversationID) {
		return ""
	}
	return "r" + roundID
}

func (p aiStateProbe) verifiedIdentity(expectedKeyword string) string {
	if id := p.identity(expectedKeyword); id != "" {
		return id
	}
	if strings.TrimSpace(string(p.SearchRoundID)) != "null" || strings.TrimSpace(string(p.UserMessageID)) != "null" {
		return ""
	}
	baseline := searchResultsKeywordProbe{
		TrustedSearchPage:          p.TrustedSearchRoute,
		TrustedAIRoute:             p.TrustedAIRoute,
		SearchURL:                  p.SearchURL,
		HasInitialState:            p.HasInitialState,
		HasSearchState:             p.HasSearchState,
		HasSearchInput:             p.HasSearchInput,
		SelectedSearchInput:        p.SelectedSearchInput,
		HasStateKeyword:            p.HasStateKeyword,
		ProjectedSearchKeyword:     p.SearchKeyword,
		HasURLKeyword:              p.HasURLKeyword,
		URLKeyword:                 p.URLKeyword,
		InputKeyword:               p.InputKeyword,
		InputMatchesExpected:       p.InputMatchesExpected,
		ConversationQuestion:       p.ConversationQuestion,
		ConversationRoundID:        p.ConversationRoundID,
		UserRoundID:                p.UserRoundID,
		AIRoundID:                  p.AIRoundID,
		ConversationID:             p.ConversationID,
		UserConversationID:         p.UserConversationID,
		AIConversationID:           p.AIConversationID,
		IdentityProjectionComplete: p.IdentityProjectionComplete,
		IdentityConflict:           p.IdentityConflict,
		HasAIHistory:               p.HasAIHistory,
		IdentityAliases:            p.IdentityAliases,
	}
	if !isVerifiedCommittedSearchIdentityBaseline(baseline, expectedKeyword) {
		return ""
	}
	return "r" + strings.TrimSpace(p.ConversationRoundID)
}

func (p aiStateProbe) matchesSearchRequest(keyword string, strict bool) bool {
	if keyword == "" {
		return false
	}
	if strict {
		return p.TrustedAIRoute && p.SearchKeyword == keyword && matchesSearchCursorURL(p.SearchURL, keyword) &&
			p.ConversationQuestion == keyword
	}
	return (p.SearchKeyword == "" || p.SearchKeyword == keyword) &&
		(p.SearchURL == "" || p.TrustedAIRoute && matchesSearchCursorURL(p.SearchURL, keyword)) &&
		(p.ConversationQuestion == "" || p.ConversationQuestion == keyword)
}

func (p aiStateProbe) matchesConversationIdentity(identity string) bool {
	if !p.ConversationActive || len(identity) < 2 {
		return false
	}
	prefix, value := identity[:1], identity[1:]
	var roundID, conversationID string
	for _, id := range []string{p.ConversationRoundID, p.UserRoundID, p.AIRoundID} {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if roundID != "" && roundID != id || prefix == "r" && id != value {
			return false
		}
		roundID = id
	}
	for _, id := range []string{p.ConversationID, p.UserConversationID, p.AIConversationID} {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if conversationID != "" && conversationID != id {
			return false
		}
		conversationID = id
	}
	msgID := strings.TrimSpace(p.ConversationUserMessageID)
	if c := strings.TrimSpace(p.ConversationIdentity); c != "" {
		if len(c) < 2 {
			return false
		}
		switch c[0] {
		case 'r':
			if roundID != "" && roundID != c[1:] {
				return false
			}
			roundID = c[1:]
		case 'm':
			if msgID != "" && msgID != c[1:] {
				return false
			}
			msgID = c[1:]
		default:
			return false
		}
	}
	searchMsg, _ := decodeAIStateValue(p.UserMessageID).(string)
	if m := strings.TrimSpace(searchMsg); m != "" && msgID != "" && m != msgID {
		return false
	}
	return prefix == "r" && roundID == value ||
		prefix == "m" && msgID == value
}

func readAIResponseFromState(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, previousState *aiStateProbe) (*AIChatReply, error) {
	if previousState == nil {
		deadline := time.Now().Add(aiResponseWaitTimeout)
		var lastReply *AIChatReply
		previousDOMMessageID := ""
		previousDOMTextLength := -1
		for {
			if !time.Now().Before(deadline) {
				return lastReply, nil
			}
			probe, err := probeAIResponseState(ctx, page, counter, previousDOMMessageID, previousDOMTextLength)
			if err != nil {
				if isFatalWaitError(err) || errors.Is(err, context.Canceled) {
					return nil, err
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return lastReply, nil
			}
			previousDOMMessageID = probe.DomAIMessageID
			previousDOMTextLength = probe.DomAITextLength
			if probe.IdentityConflict || probe.ConversationTimeout {
				return nil, nil
			}
			reply, pending := normalizeAIResponse(probe)
			if reply != nil {
				lastReply = reply
			}
			if !pending {
				return lastReply, nil
			}
			sleepFor := min(aiResponsePollInterval, time.Until(deadline))
			if err := page.Sleep(sleepFor); err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, context.Canceled) {
					return nil, err
				}
				return lastReply, nil
			}
		}
	}

	// 非 AI 激活搜索 → 读一次即可（没有 AI 内容）
	if !previousState.Active {
		probe, err := probeAIResponseState(ctx, page, counter, previousState.DomAIMessageID, previousState.DomAITextLength)
		if err != nil {
			return nil, err
		}
		reply, _ := normalizeAIResponse(probe)
		return reply, nil
	}

	// AI 激活状态 → 有界轮询等待回复
	deadline := time.Now().Add(aiResponseWaitTimeout)
	var lastReply *AIChatReply
	previousDOMMessageID := previousState.DomAIMessageID
	previousDOMTextLength := previousState.DomAITextLength
	var prevRoundID, prevMsgID string
	if previousState.SearchRoundID != nil {
		_ = json.Unmarshal(previousState.SearchRoundID, &prevRoundID)
	}
	if previousState.UserMessageID != nil {
		_ = json.Unmarshal(previousState.UserMessageID, &prevMsgID)
	}
	block, _ := ctx.Value(searchAIKey{}).(*searchAIBlock)
	expectedKeyword := previousState.SearchKeyword
	if block != nil && block.keyword != "" {
		expectedKeyword = block.keyword
	}
	prevAIIdentity := previousState.verifiedIdentity(expectedKeyword)

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return lastReply, nil
		}
		probe, err := probeAIResponseState(ctx, page, counter, previousDOMMessageID, previousDOMTextLength)
		if err != nil {
			if isFatalWaitError(err) || errors.Is(err, context.Canceled) {
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if lastReply != nil {
				return lastReply, nil
			}
			return nil, err
		}
		domChanged := probe.DomAIMessageID != previousDOMMessageID || probe.DomAITextLength != previousDOMTextLength
		previousDOMMessageID = probe.DomAIMessageID
		previousDOMTextLength = probe.DomAITextLength

		var curRoundID, curMsgID string
		if probe.SearchRoundID != nil {
			_ = json.Unmarshal(probe.SearchRoundID, &curRoundID)
		}
		if probe.UserMessageID != nil {
			_ = json.Unmarshal(probe.UserMessageID, &curMsgID)
		}
		curAIIdentity := probe.verifiedIdentity(expectedKeyword)
		idsChanged := curRoundID != prevRoundID || curMsgID != prevMsgID
		if prevRoundID == "" && prevMsgID == "" && curRoundID == "" && curMsgID == "" {
			idsChanged = curAIIdentity != prevAIIdentity
		}
		if probe.IdentityConflict || probe.ConversationTimeout {
			return nil, nil
		}
		reply, pending := normalizeAIResponse(probe)
		if (idsChanged || domChanged) && reply != nil {
			lastReply = reply
		}
		if !pending {
			return lastReply, nil
		}
		if !time.Now().Before(deadline) {
			return lastReply, nil
		}
		sleepFor := min(aiResponsePollInterval, time.Until(deadline))
		if err := page.Sleep(sleepFor); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, context.Canceled) {
				return nil, err
			}
			if lastReply != nil {
				return lastReply, nil
			}
			return nil, err
		}
	}
}

func probeAIResponseState(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, previousDOMMessageID string, previousDOMTextLength int) (aiStateProbe, error) {
	return probeAIResponseStateMode(ctx, page, counter, previousDOMMessageID, previousDOMTextLength, false, "")
}

func probeAIResponseStateForSearch(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, previousDOMMessageID string, previousDOMTextLength int, committedKeyword string) (aiStateProbe, error) {
	return probeAIResponseStateMode(ctx, page, counter, previousDOMMessageID, previousDOMTextLength, true, committedKeyword)
}

func probeAIResponseStateMode(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, previousDOMMessageID string, previousDOMTextLength int, preSearch bool, committedKeyword string) (aiStateProbe, error) {
	block, _ := ctx.Value(searchAIKey{}).(*searchAIBlock)
	expectedKeyword := ""
	if preSearch {
		expectedKeyword = committedKeyword
	} else if block != nil {
		expectedKeyword = block.keyword
	}
	evaluate := evalJS
	if preSearch {
		evaluate = evalSnapshot
	}
	result, err := evaluate(ctx, counter, page, `(previousDOMMessageID, previousDOMTextLength, textLimit, expectedKeyword, selectedSearchInputSelector, preSearch) => {
		const hasOwn = (value, key) => Object.prototype.hasOwnProperty.call(value, key);
		const isObject = (value) => value !== null && typeof value === "object";

		const unwrapRef = (value) => {
			const seen = new Set();
			let current = value;
			while (isObject(current) && !seen.has(current)) {
				seen.add(current);
				if ((current.__v_isReactive || current.__v_isReadonly) &&
					isObject(current.__v_raw) && current.__v_raw !== current) {
					current = current.__v_raw;
					continue;
				}
				if (current.__v_isRef === true) {
					const next = current.value;
					if (next === current) break;
					current = next;
					continue;
				}
				if (hasOwn(current, "_value")) {
					const next = current._value;
					if (next === current) break;
					current = next;
					continue;
				}
				if (hasOwn(current, "value")) {
					const next = current.value;
					if (next === current) break;
					current = next;
					continue;
				}
				break;
			}
			return current;
		};

		const WHITELIST = new Set([
			"content", "answer", "summary", "text", "markdown", "desc", "elements", "items", "list",
			"children", "data", "result", "response", "message", "onebox", "dqa", "hasmore",
			"isgenerating", "generating", "loading", "streaming", "isend", "finished", "completed", "done", "status",
		]);
		const MAX_DEPTH = 4;
		const MAX_NODES = 64;
		const MAX_ARRAY = 8;

		const project = (value, depth = 0, budget = {nodes: 0}) => {
			value = unwrapRef(value);
			if (typeof value === "string") return value.slice(0, textLimit);
			if (typeof value === "boolean" || typeof value === "number" || value == null) return value;
			if (!isObject(value)) return undefined;
			budget.nodes++;
			if (budget.nodes > MAX_NODES || depth > MAX_DEPTH) return undefined;
			if (Array.isArray(value)) {
				const items = [];
				for (let i = 0; i < value.length && items.length < MAX_ARRAY; i++) {
					const nested = project(value[i], depth + 1, budget);
					if (nested !== undefined) items.push(nested);
				}
				return items;
			}
			const projected = {};
			for (const [key, child] of Object.entries(value)) {
				if (budget.nodes > MAX_NODES) break;
				const normalized = key.toLowerCase().replaceAll("_", "");
				if (!WHITELIST.has(normalized) &&
					!["content", "answer", "summary", "element", "message"].some((part) => normalized.includes(part))) continue;
				const nested = project(child, depth + 1, budget);
				if (nested !== undefined) projected[key] = nested;
			}
			return projected;
		};

		const rootState = unwrapRef(window.__INITIAL_STATE__);
		const search = unwrapRef(rootState?.search);
		const identityProjection = `+aiIdentityProjectionJS+`(window.__INITIAL_STATE__, location.href, preSearch);
		const routeInfo = (() => {
			try {
				const current = new URL(location.href);
				return {
					trusted: identityProjection.trusted_ai_route,
					url: identityProjection.search_url,
				};
			} catch (_) { return {trusted: false, url: ""}; }
		})();
		const searchKeywordValue = unwrapRef(search?.searchKeyword);
		const searchKeyword = typeof searchKeywordValue === "string" ? searchKeywordValue : "";
		const hasSearchKeyword = isObject(search) && hasOwn(search, "searchKeyword");
		const urlKeyword = (() => {
			try {
				const values = new URL(routeInfo.url).searchParams.getAll("keyword");
				if (values.length === 0) return {has: false, value: ""};
				let value = values[0];
				if (value.includes("%")) {
					try { value = decodeURIComponent(value); } catch (_) {}
				}
				return {has: true, value: value.trim()};
			} catch (_) { return {has: false, value: ""}; }
		})();
		const selectedSearchInput = document.querySelector(selectedSearchInputSelector);
		const aiSearchTextarea = (() => {
			if (selectedSearchInput || !routeInfo.trusted || hasSearchKeyword || expectedKeyword === "") return null;
			try {
				if (document.querySelector('[data-xhs-mcp-search-input="selected"]') ||
					document.querySelector("#search-input") || document.querySelector("#search-input-in-feeds")) return null;
				const candidates = document.querySelectorAll("#search-input-ai");
				if (candidates.length !== 1) return null;
				const candidate = candidates[0];
				if (candidate.tagName !== "TEXTAREA" || candidate.hidden || candidate.readOnly ||
					candidate.matches(":disabled") || candidate.closest('[aria-hidden="true"], [hidden], [inert], [aria-disabled="true"]') ||
					candidate.getAttribute("aria-disabled") === "true") return null;
				if (String(candidate.value ?? "") !== expectedKeyword) return null;
				if (typeof candidate.checkVisibility !== "function" ||
					!candidate.checkVisibility({checkOpacity: true, checkVisibilityCSS: true})) return null;
				const rect = candidate.getBoundingClientRect();
				if (rect.width <= 0 || rect.height <= 0) return null;
				const hit = document.elementFromPoint(rect.left + rect.width / 2, rect.top + rect.height / 2);
				if (!hit || (hit !== candidate && !candidate.contains(hit))) return null;
				return candidate;
			} catch (_) { return null; }
		})();
		const currentSearchInput = selectedSearchInput || aiSearchTextarea;
		const inputKeyword = currentSearchInput
			? String("value" in currentSearchInput ? currentSearchInput.value ?? "" : (currentSearchInput.innerText || currentSearchInput.textContent || "")).trim()
			: "";
		const limitText = (text) => {
			let end = Math.min(text.length, textLimit);
			if (end < text.length) {
				const last = text.charCodeAt(end - 1);
				const next = text.charCodeAt(end);
				if (last >= 0xD800 && last <= 0xDBFF && next >= 0xDC00 && next <= 0xDFFF) end--;
			}
			return text.slice(0, end);
		};

		// 页面版本不同，AI 字段可能位于 search 或其 AI 子状态中。
		const roots = search ? [
			search,
			unwrapRef(search.aiSearch),
			unwrapRef(search.aiWendian),
			unwrapRef(search.wendian),
			unwrapRef(search.aiChat),
		].filter(isObject) : [];
		const pick = (...names) => {
			for (const root of roots) {
				for (const name of names) {
					if (hasOwn(root, name)) return unwrapRef(root[name]);
				}
			}
			return undefined;
		};

		const domAI = (() => {
			try {
				const finished = document.querySelectorAll('.ai-message-finished');
				const aiMsg = finished.length > 0 ? finished[finished.length - 1] : null;
				if (aiMsg) {
					const text = aiMsg.textContent.trim();
					if (text.length > 50) {
						const messageID = aiMsg.getAttribute("data-message-id") || aiMsg.getAttribute("data-msg-id") || aiMsg.id || "";
						const clipped = limitText(text);
						return {
							messageID,
							textLength: clipped.length,
							text: !preSearch && (messageID !== previousDOMMessageID || clipped.length !== previousDOMTextLength) ? clipped : "",
						};
					}
				}
				return {messageID: "", textLength: 0, text: ""};
			} catch (e) { return {messageID: "", textLength: 0, text: ""}; }
		})();

		const conversation = (() => {
			const conv = unwrapRef(
				unwrapRef(rootState?.conversation)?.activeConversation
			);
			const rounds = unwrapRef(conv?.rounds);
			if (!Array.isArray(rounds) || rounds.length === 0) {
				return {active: false, text: "", complete: false, finished: false, timeout: false, identity: "", markdownText: ""};
			}
			const round = unwrapRef(rounds[rounds.length - 1]);
			const ai = unwrapRef(round?.aiMessage);
			const user = unwrapRef(round?.userMessage);
			const stringID = (value) => {
				value = unwrapRef(value);
				return typeof value === "string" || typeof value === "number" ? String(value).trim() : "";
			};
			const rid = stringID(round?.roundId) || stringID(round?.id);
			const text = preSearch ? "" : (typeof ai?.text === "string" ? limitText(ai.text) : "");
			const questionValue = unwrapRef(user?.text);
			const question = typeof questionValue === "string" ? questionValue : "";
			const userMessageID = stringID(user?.msgId) || stringID(round?.userMessageId);
			const markdownText = (() => {
				if (preSearch) return "";
				const source = unwrapRef(ai?.agentElements);
				if (!Array.isArray(source)) return "";
				const parts = [];
				for (const rawElement of source) {
					const element = unwrapRef(rawElement);
					if (unwrapRef(element?.type) !== "markdown" || unwrapRef(element?.elementType) !== "markdown" || typeof element?.content !== "string") continue;
					parts.push(element.content);
				}
				return limitText(parts.join(""));
			})();
			return {
				identity: rid ? "r" + rid : userMessageID ? "m" + userMessageID : "",
				active: true,
				text,
				complete: unwrapRef(round?.isComplete) === true,
				finished: unwrapRef(ai?.isFinished) === true,
				timeout: unwrapRef(ai?.isTimeout) === true,
				question,
				roundID: rid,
				userRoundID: stringID(user?.roundId),
				aiRoundID: stringID(ai?.roundId),
				userMessageID,
				conversationID: stringID(conv?.conversationId),
				userConversationID: stringID(user?.conversationId),
				aiConversationID: stringID(ai?.conversationId),
				markdownText,
			};
		})();
		const identityFields = {
			search_keyword: searchKeyword,
			has_state_keyword: hasSearchKeyword,
			search_url: routeInfo.url,
			url_keyword: urlKeyword.value,
			has_url_keyword: urlKeyword.has,
			trusted_search_route: identityProjection.trusted_search_route,
			trusted_ai_route: routeInfo.trusted,
			has_initial_state: identityProjection.has_initial_state,
			has_search_state: identityProjection.has_search_state,
			has_search_input: !!currentSearchInput,
			selected_search_input: !!currentSearchInput,
			input_keyword: inputKeyword,
			input_matches_expected: expectedKeyword !== "" && inputKeyword === expectedKeyword,
			conversation_active: conversation.active,
			conversation_identity: conversation.identity,
			conversation_question: conversation.question || "",
			conversation_round_id: conversation.roundID || "",
			user_round_id: conversation.userRoundID || "",
			ai_round_id: conversation.aiRoundID || "",
			conversation_user_message_id: conversation.userMessageID || "",
			conversation_id: conversation.conversationID || "",
			user_conversation_id: conversation.userConversationID || "",
			ai_conversation_id: conversation.aiConversationID || "",
			identity_aliases: identityProjection.identity_aliases,
			identity_conflict: identityProjection.identity_conflict,
			identity_projection_complete: identityProjection.identity_projection_complete,
			has_ai_history: identityProjection.has_ai_history,
		};

		if (preSearch) {
			if (roots.length === 0 && domAI.textLength === 0 && !conversation.active) return JSON.stringify(identityFields);
			return JSON.stringify({
				...identityFields,
				active: Boolean(pick("aiWendianActive", "wendianActive", "aiActive")),
				search_round_id: project(pick("currentSearchRoundId", "searchRoundId")),
				user_message_id: project(pick("currentUserMessageId", "userMessageId")),
				dom_ai_message_id: domAI.messageID,
				dom_ai_text_length: domAI.textLength,
			});
		}

		return JSON.stringify({
			...identityFields,
			conversation_text: conversation.text,
			conversation_complete: conversation.complete,
			conversation_finished: conversation.finished,
			conversation_timeout: conversation.timeout,
			agent_markdown_text: conversation.markdownText,
			onebox_info: project(pick("oneboxInfo", "oneBoxInfo")),
			dqa_instant_elements: project(pick("dqaInstantElements", "dqaElements")),
			active: Boolean(pick("aiWendianActive", "wendianActive", "aiActive")),
			search_round_id: project(pick("currentSearchRoundId", "searchRoundId")),
			user_message_id: project(pick("currentUserMessageId", "userMessageId")),
			dom_ai_message_id: domAI.messageID,
			dom_ai_text_length: domAI.textLength,
			dom_ai_text: domAI.text,
		});
	}`, previousDOMMessageID, previousDOMTextLength, aiResponseTextLimit, expectedKeyword, SelectorSelectedSearchInput, preSearch)
	if err != nil {
		return aiStateProbe{}, fmt.Errorf("提取搜索页 AI 状态失败: %w", err)
	}
	if result == nil || result.Value.Str() == "" {
		return aiStateProbe{}, nil
	}

	var probe aiStateProbe
	if err := json.Unmarshal([]byte(result.Value.Str()), &probe); err != nil {
		return aiStateProbe{}, fmt.Errorf("解析搜索页 AI 状态失败: %w", err)
	}
	if preSearch {
		return probe, nil
	}
	expectedKeyword = probe.SearchKeyword
	if block != nil {
		expectedKeyword = block.keyword
	}
	id := probe.verifiedIdentity(expectedKeyword)
	requestMatches := block == nil || block.keyword == "" || probe.matchesSearchRequest(block.keyword, false)
	if block != nil {
		if probe.IdentityConflict {
			return aiStateProbe{IdentityConflict: true}, nil
		}
		for _, alias := range probe.IdentityAliases {
			if block.excluded[alias] {
				return aiStateProbe{IdentityConflict: true}, nil
			}
		}
		if !requestMatches {
			return aiStateProbe{IdentityConflict: true}, nil
		}
		if id == "" {
			if block.disabled || block.requireIdentity || block.identity != "" || len(probe.IdentityAliases) > 0 ||
				probe.ConversationActive || probe.ConversationIdentity != "" {
				return aiStateProbe{IdentityConflict: true}, nil
			}
			if block.keyword != "" &&
				(probe.SearchKeyword != block.keyword ||
					!probe.TrustedAIRoute ||
					!matchesSearchCursorURL(probe.SearchURL, block.keyword)) {
				return aiStateProbe{IdentityConflict: true}, nil
			}
			probe.AgentMarkdownText = ""
			return probe, nil
		}
		if !block.accept(id) {
			return aiStateProbe{IdentityConflict: true}, nil
		}
		if !probe.matchesConversationIdentity(id) {
			if other := probe.ConversationIdentity; other != "" && other != block.identity {
				if block.excluded == nil {
					block.excluded = make(map[string]bool, 2)
				}
				block.excluded[other] = true
			}
			return aiStateProbe{IdentityConflict: true}, nil
		}
	} else if id != "" && !probe.matchesConversationIdentity(id) {
		return aiStateProbe{IdentityConflict: true}, nil
	}
	return probe, nil
}

func normalizeAIResponse(probe aiStateProbe) (*AIChatReply, bool) {
	if probe.IdentityConflict || probe.ConversationTimeout {
		return nil, false
	}
	// conversation（页面正在使用的 AI 会话）优先：它是流式答案本体，完成标志也在同一处。
	if probe.ConversationActive {
		pending := !probe.ConversationComplete || !probe.ConversationFinished
		if strings.TrimSpace(probe.ConversationText) != "" {
			return &AIChatReply{Content: probe.ConversationText, HasMore: pending}, pending
		}
		if !pending {
			if strings.TrimSpace(probe.AgentMarkdownText) != "" {
				return &AIChatReply{Content: probe.AgentMarkdownText}, false
			}
		}
		return nil, pending
	}

	dqa := decodeAIStateValue(probe.DQAInstantElements)
	onebox := decodeAIStateValue(probe.OneboxInfo)
	// 正文按优先级惰性提取；状态仍从两个来源读取，保留 HasMore 判据。
	content := probe.DomAIText
	if content == "" {
		content = extractAIText(dqa)
	}
	if content == "" {
		content = extractAIText(onebox)
	}
	hasMore := aiStateHasMore(dqa) || aiStateHasMore(onebox)
	if content == "" {
		return nil, probe.Active || hasMore
	}
	return &AIChatReply{Content: content, HasMore: hasMore}, hasMore
}

func decodeAIStateValue(raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return value
}

func extractAIText(value any) string {
	parts := extractAITextParts(value)
	seen := make(map[string]bool, len(parts))
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || seen[part] {
			continue
		}
		seen[part] = true
		result = append(result, part)
	}
	return strings.Join(result, "\n")
}

func extractAITextParts(value any) []string {
	switch typed := value.(type) {
	case string:
		return []string{typed}
	case []any:
		var parts []string
		for _, item := range typed {
			parts = append(parts, extractAITextParts(item)...)
		}
		return parts
	case map[string]any:
		textKeys := []string{"content", "answer", "summary", "text", "markdown", "desc"}
		if parts := extractAIMapKeys(typed, textKeys); hasAIText(parts) {
			return parts
		}
		containerKeys := []string{
			"elements", "items", "list", "children", "data", "result",
			"response", "message", "onebox", "dqa",
		}
		if parts := extractAIMapKeys(typed, containerKeys); hasAIText(parts) {
			return parts
		}

		keys := make([]string, 0, len(typed))
		for key := range typed {
			lower := strings.ToLower(key)
			if strings.Contains(lower, "content") ||
				strings.Contains(lower, "answer") ||
				strings.Contains(lower, "summary") ||
				strings.Contains(lower, "element") ||
				strings.Contains(lower, "message") {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		return extractAIMapKeys(typed, keys)
	default:
		return nil
	}
}

func hasAIText(parts []string) bool {
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			return true
		}
	}
	return false
}

func extractAIMapKeys(value map[string]any, keys []string) []string {
	var parts []string
	for _, wanted := range keys {
		for key, nested := range value {
			if strings.EqualFold(key, wanted) {
				parts = append(parts, extractAITextParts(nested)...)
				break
			}
		}
	}
	return parts
}

func aiStateHasMore(value any) bool {
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			if aiStateHasMore(item) {
				return true
			}
		}
	case map[string]any:
		for key, nested := range typed {
			normalizedKey := strings.ToLower(strings.ReplaceAll(key, "_", ""))
			switch normalizedKey {
			case "hasmore", "isgenerating", "generating", "loading", "streaming":
				if flag, ok := nested.(bool); ok && flag {
					return true
				}
			case "isend", "finished", "completed", "done":
				if flag, ok := nested.(bool); ok && !flag {
					return true
				}
			case "status":
				if status, ok := nested.(string); ok {
					switch strings.ToLower(status) {
					case "pending", "generating", "streaming", "loading":
						return true
					}
				}
			}
			if aiStateHasMore(nested) {
				return true
			}
		}
	}
	return false
}

func mergeFeedsByID(primary, fallback []Feed) []Feed {
	// 只存索引，避免复制完整 Feed；重复 ID 仍取最后一条补字段。
	byID := make(map[string]int, len(fallback))
	for i := range fallback {
		if id := fallback[i].ID; id != "" {
			byID[id] = i
		}
	}
	result := make([]Feed, 0, len(primary)+len(fallback))
	seen := make(map[string]bool, len(primary))
	for _, feed := range primary {
		if i, ok := byID[feed.ID]; ok {
			fillMissingFeedFields(&feed, &fallback[i])
		}
		result = append(result, feed)
		if feed.ID != "" {
			seen[feed.ID] = true
		}
	}
	for i := range fallback {
		id := fallback[i].ID
		if id == "" || seen[id] {
			continue
		}
		result = append(result, fallback[i])
		seen[id] = true
	}
	return result
}

func fillMissingFeedFields(dst, src *Feed) {
	if dst.ID == "" {
		dst.ID = src.ID
	}
	if dst.XsecToken == "" {
		dst.XsecToken = src.XsecToken
	}
	if dst.ModelType == "" {
		dst.ModelType = src.ModelType
	}
	if dst.NoteCard.Type == "" {
		dst.NoteCard.Type = src.NoteCard.Type
	}
	if dst.NoteCard.DisplayTitle == "" {
		dst.NoteCard.DisplayTitle = src.NoteCard.DisplayTitle
	}
	if dst.NoteCard.User.UserID == "" {
		dst.NoteCard.User.UserID = src.NoteCard.User.UserID
	}
	if dst.NoteCard.User.Nickname == "" {
		dst.NoteCard.User.Nickname = src.NoteCard.User.Nickname
	}
	if dst.NoteCard.User.NickName == "" {
		dst.NoteCard.User.NickName = src.NoteCard.User.NickName
	}
	if dst.NoteCard.User.Avatar == "" {
		dst.NoteCard.User.Avatar = src.NoteCard.User.Avatar
	}
	if dst.NoteCard.User.XsecToken == "" {
		dst.NoteCard.User.XsecToken = src.NoteCard.User.XsecToken
	}
	if dst.NoteCard.InteractInfo.LikedCount == "" {
		dst.NoteCard.InteractInfo.LikedCount = src.NoteCard.InteractInfo.LikedCount
	}
	if dst.NoteCard.InteractInfo.SharedCount == "" {
		dst.NoteCard.InteractInfo.SharedCount = src.NoteCard.InteractInfo.SharedCount
	}
	if dst.NoteCard.InteractInfo.CommentCount == "" {
		dst.NoteCard.InteractInfo.CommentCount = src.NoteCard.InteractInfo.CommentCount
	}
	if dst.NoteCard.InteractInfo.CollectedCount == "" {
		dst.NoteCard.InteractInfo.CollectedCount = src.NoteCard.InteractInfo.CollectedCount
	}
	dst.NoteCard.InteractInfo.Liked = dst.NoteCard.InteractInfo.Liked || src.NoteCard.InteractInfo.Liked
	dst.NoteCard.InteractInfo.Collected = dst.NoteCard.InteractInfo.Collected || src.NoteCard.InteractInfo.Collected
	if dst.NoteCard.Cover.Width == 0 {
		dst.NoteCard.Cover.Width = src.NoteCard.Cover.Width
	}
	if dst.NoteCard.Cover.Height == 0 {
		dst.NoteCard.Cover.Height = src.NoteCard.Cover.Height
	}
	if dst.NoteCard.Cover.URL == "" {
		dst.NoteCard.Cover.URL = src.NoteCard.Cover.URL
	}
	if dst.NoteCard.Cover.FileID == "" {
		dst.NoteCard.Cover.FileID = src.NoteCard.Cover.FileID
	}
	if dst.NoteCard.Cover.URLPre == "" {
		dst.NoteCard.Cover.URLPre = src.NoteCard.Cover.URLPre
	}
	if dst.NoteCard.Cover.URLDefault == "" {
		dst.NoteCard.Cover.URLDefault = src.NoteCard.Cover.URLDefault
	}
	if len(dst.NoteCard.Cover.InfoList) == 0 {
		dst.NoteCard.Cover.InfoList = src.NoteCard.Cover.InfoList
	}
	if dst.NoteCard.Video == nil {
		dst.NoteCard.Video = src.NoteCard.Video
	}
}

type searchPageDecision struct {
	NavigateExplore bool
	SearchSelector  string
}

// decideSearchPage 按路由给出该页面上**唯一精确**的搜索框选择器（2026-09 实测）：
// /explore → #search-input-in-feeds；/search-result → #search-input；/search-result-ai → #search-input-ai。
// 未知页面先导航到发现页，用发现页的搜索框。
func decideSearchPage(pageURL string) searchPageDecision {
	parsed, err := url.Parse(pageURL)
	if err == nil && parsed.Host == "www.xiaohongshu.com" {
		switch parsed.Path {
		case "/search_result":
			return searchPageDecision{SearchSelector: SelectorSearchInputInSearchResult}
		case "/search_result_ai":
			return searchPageDecision{SearchSelector: SelectorSearchInputInAISearchResult}
		case "/explore":
			return searchPageDecision{SearchSelector: SelectorSearchInputInFeeds}
		}
	}
	return searchPageDecision{
		NavigateExplore: true,
		SearchSelector:  SelectorSearchInputInFeeds,
	}
}

func isSearchResultPage(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return parsed.Scheme == "https" && parsed.Host == "www.xiaohongshu.com" && (parsed.Path == "/search_result" || parsed.Path == "/search_result_ai") && parsed.Fragment == ""
}

// prepareSearchPage 供 searchByUI 和测试同时使用
func prepareSearchPage(infoFn func() string, navigateFn func(string) error) (string, error) {
	pageURL := infoFn()
	decision := decideSearchPage(pageURL)
	if decision.NavigateExplore {
		if err := navigateFn("https://www.xiaohongshu.com/explore"); err != nil {
			return "", fmt.Errorf("导航探索页失败: %w", err)
		}
	}
	return decision.SearchSelector, nil
}

// isCurrentSearchPage 检查页面 URL 是否已在指定关键词搜索结果上
func isCurrentSearchPage(page *hrod.Page, keyword string) (bool, error) {
	info, err := pageTargetInfo(page.Rod.GetContext(), page)
	if err != nil {
		return false, err
	}
	return matchesSearchURL(info.URL, keyword), nil
}

func matchesSearchCursorURL(pageURL, keyword string) bool {
	if keyword == "" || !isSearchResultPage(pageURL) {
		return false
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query["keyword"]) != 1 {
		return false
	}
	value := query.Get("keyword")
	if value == keyword {
		return true
	}
	if u.Path != "/search_result_ai" || strings.Contains(keyword, "%") {
		return false
	}
	decoded, err := url.PathUnescape(value)
	return err == nil && decoded == keyword
}

func matchesSearchURL(pageURL, keyword string) bool {
	if !isSearchResultPage(pageURL) {
		return false
	}
	u, err := url.Parse(pageURL)
	return err == nil && u.Query().Get("keyword") == keyword
}

type searchCollectAttempt struct {
	Number, Bytes, DOM, State int
	BudgetMS, ElapsedUS, ParseUS int64
	Parent, Result string
}

func searchCollectClass(err error) string {
	switch {
	case err == nil:
		return "ok"
	case IsFatalRendererError(err):
		return "fatal_renderer"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, xerrors.ErrNoFeeds):
		return "no_feeds"
	case isEvalTimeout(err):
		return "timeout"
	default:
		return "other"
	}
}

func extractSearchFeedSourcesWithRetry(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, includeState bool, attempts *[]searchCollectAttempt) (searchFeedSources, error) {
	collect := func() (searchFeedSources, error) {
		return extractSearchFeedSourcesTimed(ctx, page, counter, includeState, 5*time.Second, attempts)
	}
	sources, err := collect()
	if err != nil && isEvalTimeout(err) && !IsFatalRendererError(err) && ctx.Err() == nil {
		sources, err = collect()
	}
	return sources, err
}

func extractSearchFeedSourcesTimed(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, includeState bool, timeout time.Duration, attempts *[]searchCollectAttempt) (searchFeedSources, error) {
	if attempts == nil {
		return extractSearchFeedSourcesWithTimeout(ctx, page, counter, includeState, nil, timeout)
	}
	start := time.Now()
	a := searchCollectAttempt{Number: len(*attempts) + 1, BudgetMS: -1}
	if deadline, ok := ctx.Deadline(); ok {
		a.BudgetMS = max(0, deadline.Sub(start).Milliseconds())
	}
	sources, err := extractSearchFeedSourcesWithTimeout(ctx, page, counter, includeState, &a, timeout)
	a.ElapsedUS = time.Since(start).Microseconds()
	a.Parent = searchCollectClass(ctx.Err())
	a.Result = searchCollectClass(err)
	a.DOM, a.State = len(sources.DOM), len(sources.State)
	*attempts = append(*attempts, a)
	return sources, err
}
