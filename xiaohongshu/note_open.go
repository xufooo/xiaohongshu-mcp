package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
)

type NoteOpenAction struct {
	page             *hrod.Page
	state            *ActionStateStore
	recoveryErr      error
	recoveryProbeErr error
	slowCardRecovery bool
}

func NewNoteOpenActionWithState(page *hrod.Page, state *ActionStateStore) *NoteOpenAction {
	return &NoteOpenAction{page: page, state: state}
}

func (a *NoteOpenAction) OpenFromCards(ctx context.Context, counter *evalTimeoutCounter, feedID, xsecToken string) error {
	return a.openCard(ctx, counter, feedID, a.prepareCardClick)
}

func (a *NoteOpenAction) prepareCardClick(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string) (func() error, error) {
	anchor, err := findFeedCardAnchor(ctx, page, counter, feedID)
	if err != nil {
		return nil, fmt.Errorf("点击前查找目标卡片失败: %w", err)
	}
	if err := anchor.ScrollIntoView(); err != nil {
		if strings.Contains(err.Error(), "scroll made no progress") {
			// SPA 列表重挂载可能导致 anchor 失效，等待后重取 anchor 重试一次。
			if err := page.SleepRandom(300*time.Millisecond, 800*time.Millisecond); err != nil {
				return nil, fmt.Errorf("点击前滚动等待失败: %w", err)
			}
			anchor, err = findFeedCardAnchor(ctx, page, counter, feedID)
			if err == nil {
				_, err = anchor.Eval(`() => {
					this.scrollIntoView({
						block: "center",
						inline: "nearest",
						behavior: "instant"
					})
				}`)
			}
			if err != nil {
				return nil, fmt.Errorf("点击前滚动到目标 anchor 失败: %w", err)
			}
		} else {
			return nil, fmt.Errorf("点击前滚动到目标 anchor 失败: %w", err)
		}
	}
	if err := page.SleepRandom(600*time.Millisecond, 1800*time.Millisecond); err != nil {
		return nil, fmt.Errorf("点击前等待目标 anchor 稳定失败: %w", err)
	}
	// 命中校验仍在 JS 里做（elementFromPoint 必须命中 anchor 或其子节点），
	// 但点击交给元素级点击：rod 在点击当刻重新读取元素盒子，不再按坐标点。
	if err := validateFeedCardClickPoint(anchor); err != nil {
		return nil, fmt.Errorf("点击前目标 anchor 校验失败: %w", err)
	}
	if a.slowCardRecovery {
		return anchor.ClickNoScroll, nil
	}
	return func() error { return anchor.Click(proto.InputMouseButtonLeft, 1) }, nil
}

func (a *NoteOpenAction) openCard(ctx context.Context, counter *evalTimeoutCounter, feedID string,
	prepare func(context.Context, *hrod.Page, *evalTimeoutCounter, string) (func() error, error),
) error {
	a.recoveryErr = nil
	a.recoveryProbeErr = nil
	trace, _ := ctx.Value(detailWaitTraceKey{}).(*detailWaitTrace)
	if a.slowCardRecovery {
		original := a.page.Rod.GetContext()
		if trace == nil {
			trace = &detailWaitTrace{}
			ctx = context.WithValue(ctx, detailWaitTraceKey{}, trace)
		}
		trace.parent, trace.page, trace.split = ctx, original, true
		var cancel context.CancelFunc
		if end, ok := original.Deadline(); ok {
			ctx, cancel = context.WithDeadline(ctx, end)
		} else {
			ctx, cancel = context.WithCancel(ctx)
		}
		defer cancel()
		stop := context.AfterFunc(original, cancel)
		defer stop()
		if err := original.Err(); err != nil {
			return err
		}
	}
	base := a.page.Context(ctx)
	clickPage := base.Timeout(60 * time.Second)
	scan, page := ctx, clickPage
	if a.slowCardRecovery {
		scan, page = clickPage.Rod.GetContext(), base
	}
	click, err := prepare(scan, clickPage, counter, feedID)
	if err != nil {
		return err
	}
	if a.slowCardRecovery {
		if _, err := trace.contextErr(scan); err != nil {
			return err
		}
	} else {
		scan = nil
	}
	recoveredFrom, err := clickAndWaitWithRecovery(
		scan, click,
		func() error { return waitFeedDetailVisible(ctx, page, counter, feedID) },
		func(err error) bool { return a.recoverOpenAttempt(ctx, page, counter, feedID, err) },
	)
	if err != nil {
		if a.recoveryProbeErr != nil {
			return errors.Join(err, a.recoveryProbeErr)
		}
		return err
	}
	a.recoveryErr = recoveredFrom
	return nil
}

func clickAndWaitWithRecovery(scan context.Context, click, wait func() error, recover func(error) bool) (recoveredFrom, err error) {
	// hrod Element.Click 先做等待可交互等点击前准备，再派发真实点击；仅凭返回 error
	// 无法可靠区分准备失败与已派发后的不确定错误，故点击错误一律 fail-closed，不做恢复。
	if clickErr := click(); clickErr != nil {
		return nil, fmt.Errorf("Click 返回错误，点击结果未知: %w", clickErr)
	}
	if scan != nil {
		trace, _ := scan.Value(detailWaitTraceKey{}).(*detailWaitTrace)
		if _, err := trace.contextErr(scan); err != nil {
			return nil, fmt.Errorf("点击阶段已到期或取消: %w", err)
		}
	}
	if waitErr := wait(); waitErr != nil {
		if recover != nil && recover(waitErr) {
			return waitErr, nil
		}
		return nil, fmt.Errorf("Click 返回 nil 后详情确认失败: %w", waitErr)
	}
	return nil, nil
}

// 只接受已连接且有尺寸的候选；零匹配报未找到，多匹配报歧义；Go 侧只调用一次 Elements 按索引取 anchor。
func findFeedCardAnchor(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string) (*hrod.Element, error) {
	result, err := evalJS(ctx, counter, page, `(feedID) => {
		const anchors = Array.from(document.querySelectorAll("section.note-item a.cover.mask.ld"));
		const matches = [];
		anchors.forEach((a, index) => {
			const href = a.getAttribute("href") || "";
			const dataFeedID = a.dataset?.feedId || "";
			if (!(href.includes(feedID) || dataFeedID.includes(feedID))) return;
			if (!a.isConnected) return;
			const rect = a.getBoundingClientRect();
			if (rect.width <= 0 || rect.height <= 0) return;
			matches.push(index);
		});
		return JSON.stringify({ matches });
	}`, feedID)
	if err != nil {
		return nil, fmt.Errorf("扫描卡片 anchor 失败: %w", err)
	}
	if result == nil || strings.TrimSpace(result.Value.Str()) == "" {
		return nil, fmt.Errorf("当前列表中没有 feed_id=%s 的搜索结果 anchor", feedID)
	}
	var scan struct {
		Matches []int `json:"matches"`
	}
	if err := json.Unmarshal([]byte(result.Value.Str()), &scan); err != nil {
		return nil, fmt.Errorf("解析卡片 anchor 扫描结果失败: %w", err)
	}
	if len(scan.Matches) == 0 {
		return nil, fmt.Errorf("当前列表中没有 feed_id=%s 的搜索结果 anchor", feedID)
	}
	if len(scan.Matches) > 1 {
		return nil, fmt.Errorf("feed_id=%s 在列表中出现 %d 个匹配 anchor，拒绝歧义点击", feedID, len(scan.Matches))
	}

	anchors, err := page.Elements("section.note-item a.cover.mask.ld")
	if err != nil {
		return nil, fmt.Errorf("读取搜索结果 anchor 失败: %w", err)
	}
	index := scan.Matches[0]
	if index >= len(anchors) {
		return nil, fmt.Errorf("feed_id=%s anchor 索引越界: %d>=%d", feedID, index, len(anchors))
	}
	return anchors[index], nil
}

// validateFeedCardClickPoint 在点击前确认 anchor 可见且其中心点真的命中自己（或其子节点）。
func validateFeedCardClickPoint(anchor *hrod.Element) error {
	result, err := anchor.Eval(`() => {
		const a = this, r = a.getBoundingClientRect(), s = getComputedStyle(a);
		const c = a.isConnected;
		const v = c && s.display !== "none" && s.visibility !== "hidden" && +s.opacity > 0 && r.width > 1 && r.height > 1 && r.bottom > 0 && r.right > 0 && r.top < window.innerHeight && r.left < window.innerWidth;
		const x = Math.min(Math.max(r.left + r.width / 2, 1), window.innerWidth - 1);
		const y = Math.min(Math.max(r.top + r.height / 2, 1), window.innerHeight - 1);
		const d = (fr, hit) => JSON.stringify({
			target_connected: c, visible: v,
			rect: {left: r.left, top: r.top, width: r.width, height: r.height, bottom: r.bottom, right: r.right},
			viewport: {width: window.innerWidth, height: window.innerHeight},
			center_x: x, center_y: y,
			hit_tag: hit ? (hit.tagName || "").toLowerCase() : "",
			target_contains_hit: hit ? a.contains(hit) : false,
			failure_reason: fr
		});
		if (!v) return d("not_visible", null);
		const hit = document.elementFromPoint(x, y);
		if (!hit) return d("no_hit_element", null);
		if (!a.contains(hit)) return d("center_miss", hit);
		return JSON.stringify({x, y});
	}`)
	if err != nil {
		return fmt.Errorf("校验目标 anchor 可点击性失败: %w", err)
	}
	if result == nil || result.Value.Str() == "" {
		return fmt.Errorf("目标 anchor 当前不可点击")
	}

	var diag struct {
		FailureReason string `json:"failure_reason"`
	}
	if err := json.Unmarshal([]byte(result.Value.Str()), &diag); err == nil && diag.FailureReason != "" {
		return fmt.Errorf("目标 anchor 当前不可点击: %s", result.Value.Str())
	}
	return nil
}

const (
	feedDetailVisibleWaitBudget = 15 * time.Second
	feedDetailRecoveryBudget    = 3 * time.Second
)

func waitFeedDetailVisible(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string) error {
	if trace, _ := ctx.Value(detailWaitTraceKey{}).(*detailWaitTrace); trace != nil && !trace.split {
		trace.parent, trace.page = ctx, page.Rod.GetContext()
	}
	return waitFeedDetailVisibleWith(ctx, feedID, page.Err,
		func(probeCtx context.Context) (currentFeedDetailProbe, error) {
			return probeCurrentFeedDetailWithCounter(probeCtx, counter, page, feedID)
		}, func(sleepCtx context.Context, min, max time.Duration) error {
			return page.Context(sleepCtx).SleepRandom(min, max)
		})
}

type detailWaitTraceKey struct{}
type detailProbeTraceKey struct{}

type detailWaitTrace struct {
	Primary  []detailProbeTrace `json:"primary"`
	Recovery []detailProbeTrace `json:"recovery"`
	PrimaryExitReason  string `json:"primary_exit_reason"`
	RecoveryExitReason string `json:"recovery_exit_reason,omitempty"`
	parent, page context.Context
	split    bool
	slow     bool
}

func (trace *detailWaitTrace) contextErr(ctx context.Context) (string, error) {
	err := ctx.Err()
	if trace != nil && (trace.split || err != nil) {
		if trace.parent != nil {
			if parentErr := trace.parent.Err(); parentErr != nil {
				return "parent", parentErr
			}
		}
		if trace.split || trace.slow && trace.page != nil {
			if pageErr := trace.page.Err(); pageErr != nil {
				return "page", pageErr
			}
			if end, ok := trace.page.Deadline(); trace.split && ok && !time.Now().Before(end) {
				return "page", context.DeadlineExceeded
			}
		}
	}
	return "", err
}

func detailLeftUS(ctx context.Context, now time.Time) *int64 {
	if ctx != nil {
		if end, ok := ctx.Deadline(); ok {
			left := end.Sub(now).Microseconds()
			return &left
		}
	}
	return nil
}

type detailProbeTrace struct {
	Probe      int
	WaitLeftUS int64
	PageLeftUS   *int64
	ParentLeftUS *int64
	StrictMatched *bool
	EvalUS     int64
	CounterUS  int64
	CallLeftUS int64
	CallUS     int64
	RawType    string
	Context    string
	Exception  bool
	localDeadline bool
	fullBudget    bool
	firstTimeout  bool
	slow          bool
}

func probeCurrentFeedDetailWithCounter(ctx context.Context, counter *evalTimeoutCounter, page *hrod.Page, feedID string) (currentFeedDetailProbe, error) {
	sample, _ := ctx.Value(detailProbeTraceKey{}).(*detailProbeTrace)
	budget := 5 * time.Second
	if sample != nil && sample.slow {
		budget = 7 * time.Second
	}
	end := time.Now().Add(budget)
	evalCtx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	var start time.Time
	if sample != nil {
		actual, _ := evalCtx.Deadline()
		sample.fullBudget = actual.Equal(end)
		start = time.Now()
	}
	probe, err := probeCurrentFeedDetail(evalCtx, page, feedID)
	if sample != nil && sample.slow && err == nil && !time.Now().Before(end) {
		err = context.DeadlineExceeded
	}
	if sample != nil {
		sample.EvalUS = time.Since(start).Microseconds()
	}
	if counter != nil {
		if sample != nil {
			start = time.Now()
		}
		err = counter.add(ctx, err, func() error {
			return confirmRendererAlive(ctx, page)
		})
		if sample != nil {
			sample.CounterUS = time.Since(start).Microseconds()
			sample.firstTimeout = counter.timeouts == 1
		}
	}
	return probe, normalizeCurrentDetailProbeError(ctx, err)
}

func waitFeedDetailVisibleWith(
	ctx context.Context,
	feedID string,
	pageErr func() error,
	probe func(context.Context) (currentFeedDetailProbe, error),
	sleep func(context.Context, time.Duration, time.Duration) error,
) error {
	return waitFeedDetailVisibleWithMatcher(ctx, feedID, pageErr, probe, sleep, currentFeedDetailMatched)
}

func waitFeedDetailVisibleWithMatcher(
	ctx context.Context,
	feedID string,
	pageErr func() error,
	probe func(context.Context) (currentFeedDetailProbe, error),
	sleep func(context.Context, time.Duration, time.Duration) error,
	matched func(currentFeedDetailProbe, string) bool,
) error {
	return waitFeedDetailVisibleWithMatcherPhase(ctx, feedID, pageErr, probe, sleep, matched, "primary")
}

func waitFeedDetailVisibleWithMatcherPhase(
	ctx context.Context,
	feedID string,
	pageErr func() error,
	probe func(context.Context) (currentFeedDetailProbe, error),
	sleep func(context.Context, time.Duration, time.Duration) error,
	matched func(currentFeedDetailProbe, string) bool,
	phase string,
) error {
	started := time.Now()
	probes := 0
	defer func() { observeWaitWithProbes("feed_detail_visible", time.Since(started), probes) }()

	deadline := time.Now().Add(feedDetailVisibleWaitBudget)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var samples *[]detailProbeTrace
	slow := false
	exit := "probe_error"
	trace, _ := ctx.Value(detailWaitTraceKey{}).(*detailWaitTrace)
	if trace != nil {
		reason := &trace.PrimaryExitReason
		samples = &trace.Primary
		if phase == "recovery" {
			reason = &trace.RecoveryExitReason
			samples = &trace.Recovery
			slow = trace.slow
			if slow {
				deadline, _ = waitCtx.Deadline()
			}
		}
		*samples = []detailProbeTrace{}
		defer func() { *reason = exit }()
	}
	var last *currentFeedDetailProbe
	validSamples := 0
	var lastErr error
	matchedSamples := 0
	stopUnmatched := func() bool {
		if !slow || matchedSamples != 0 || time.Since(started) < feedDetailRecoveryBudget {
			return false
		}
		if phase != "recovery" || probes != 1 || validSamples != 0 || !errors.Is(lastErr, errCurrentDetailEvalTimeout) {
			return true
		}
		first := (*samples)[0]
		return !first.fullBudget || !first.localDeadline || !first.firstTimeout
	}
	contextExit := func(source string, err error) string {
		if errors.Is(err, context.Canceled) {
			return source + "_canceled"
		}
		return source + "_deadline"
	}
	waitContextError := func(source string, ctxErr, probeErr error) error {
		exit = "wait_deadline"
		if source != "" {
			exit = contextExit(source, ctxErr)
		} else if phase == "primary" {
			exit = contextExit("parent", ctxErr)
		}
		if probeErr != nil && IsFatalRendererError(probeErr) {
			return errors.Join(ctxErr, probeErr)
		}
		if phase != "recovery" || !errors.Is(ctxErr, context.DeadlineExceeded) {
			return ctxErr
		}
		cause := ctxErr
		if probeErr != nil && !errors.Is(cause, probeErr) {
			cause = errors.Join(cause, probeErr)
		}
		if lastErr != nil && !errors.Is(cause, lastErr) {
			cause = errors.Join(cause, lastErr)
		}
		return newDetailVisibilityWaitError(phase, "transient_error", cause, probes, validSamples, last)
	}

	waitPageError := func(err error) error {
		if trace != nil && trace.split {
			if source, ctxErr := trace.contextErr(ctx); ctxErr != nil {
				return waitContextError(source, ctxErr, nil)
			}
			return waitContextError("", err, nil)
		}
		exit = contextExit("page", err)
		return err
	}

	for time.Now().Before(deadline) {
		if stopUnmatched() {
			break
		}
		if source, err := trace.contextErr(ctx); err != nil {
			return waitContextError(source, err, nil)
		}
		if err := pageErr(); err != nil {
			return waitPageError(err)
		}
		probes++
		probeCtx := waitCtx
		if samples != nil {
			end, _ := waitCtx.Deadline()
			now := time.Now()
			*samples = append(*samples, detailProbeTrace{
				slow: slow,
				Probe: probes, WaitLeftUS: end.Sub(now).Microseconds(),
				PageLeftUS: detailLeftUS(trace.page, now), ParentLeftUS: detailLeftUS(trace.parent, now),
				EvalUS: -1, CounterUS: -1, CallUS: -1, CallLeftUS: -1,
			})
			probeCtx = context.WithValue(waitCtx, detailProbeTraceKey{}, &(*samples)[probes-1])
		}
		probeResult, err := probe(probeCtx)
		if source, ctxErr := trace.contextErr(ctx); ctxErr != nil {
			return waitContextError(source, ctxErr, err)
		}
		if slow && !time.Now().Before(deadline) {
			if source, ctxErr := trace.contextErr(ctx); ctxErr != nil {
				return waitContextError(source, ctxErr, err)
			}
			return waitContextError("", context.DeadlineExceeded, err)
		}
		if slow && err == nil {
			if pageFailure := pageErr(); pageFailure != nil {
				return waitPageError(pageFailure)
			}
		}
		if err != nil {
			matchedSamples = 0
			if IsFatalRendererError(err) {
				return err
			}
			if !isTransientCurrentDetailProbeError(err) {
				return newDetailVisibilityWaitError(phase, "permanent_error", err, probes, validSamples, last)
			}
			lastErr = err
		} else {
			last = &probeResult
			validSamples++
			lastErr = nil
			if samples != nil {
				hit := strictFeedDetailMatched(probeResult, feedID)
				(*samples)[probes-1].StrictMatched = &hit
			}
			if matched(probeResult, feedID) {
				matchedSamples++
				if matchedSamples >= 2 {
					if trace != nil && trace.split {
						if source, err := trace.contextErr(ctx); err != nil {
							return waitContextError(source, err, nil)
						}
					}
					exit = "matched"
					return nil
				}
			} else {
				matchedSamples = 0
			}
		}
		if !time.Now().Before(deadline) || stopUnmatched() {
			break
		}
		if err := sleep(waitCtx, 300*time.Millisecond, 500*time.Millisecond); err != nil {
			if source, ctxErr := trace.contextErr(ctx); ctxErr != nil {
				return waitContextError(source, ctxErr, err)
			}
			if errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(deadline) {
				break
			}
			exit = "sleep_error"
			return err
		}
	}
	exit = "wait_deadline"
	if time.Now().Before(deadline) {
		exit = "stop_unmatched"
	}
	if lastErr != nil {
		return newDetailVisibilityWaitError(phase, "transient_error", lastErr, probes, validSamples, last)
	}
	return newDetailVisibilityWaitError(phase, "unmatched", nil, probes, validSamples, last)
}

func eligibleForSlowDetailRecovery(trace *detailWaitTrace, cause error) bool {
	var failure *DetailVisibilityError
	if trace == nil || !errors.As(cause, &failure) || failure.phase != "primary" ||
		failure.probeTerminal != "transient_error" ||
		failure.probes == 0 || failure.probes != len(trace.Primary) || !trace.Primary[0].fullBudget {
		return false
	}
	if failure.validSamples != 0 {
		first := trace.Primary[0].StrictMatched
		if failure.validSamples != 1 || failure.probes < 3 || failure.probes > 4 || trace.PrimaryExitReason != "wait_deadline" || first == nil || !*first {
			return false
		}
		for i, sample := range trace.Primary[1:] {
			if sample.StrictMatched != nil || !sample.localDeadline || sample.fullBudget != (i < failure.probes-2) {
				return false
			}
		}
		return true
	}
	for i, sample := range trace.Primary {
		if !sample.localDeadline || !sample.fullBudget && i != len(trace.Primary)-1 {
			return false
		}
	}
	return true
}

func (a *NoteOpenAction) recoverOpenAttempt(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string, cause error) bool {
	if !isRecoverableOpenAttemptError(cause) {
		return false
	}
	trace, _ := ctx.Value(detailWaitTraceKey{}).(*detailWaitTrace)
	if _, ctxErr := trace.contextErr(ctx); ctxErr != nil {
		if a != nil && !errors.Is(cause, ctxErr) {
			a.recoveryProbeErr = ctxErr
		}
		return false
	}
	if page == nil || page.Err() != nil {
		if a != nil {
			if page == nil {
				a.recoveryProbeErr = cause
			} else if pageErr := page.Err(); pageErr != nil && !errors.Is(cause, pageErr) {
				a.recoveryProbeErr = pageErr
			} else {
				a.recoveryProbeErr = nil
			}
		}
		return false
	}
	now := time.Now()
	deadline := now.Add(feedDetailRecoveryBudget)
	if a != nil && a.slowCardRecovery && eligibleForSlowDetailRecovery(trace, cause) {
		pageCtx := page.Rod.GetContext()
		parent := ctx
		if trace.split {
			parent = trace.parent
		}
		limit := now.Add(15 * time.Second)
		if end, ok := parent.Deadline(); ok && end.Add(-75*time.Second).Before(limit) {
			limit = end.Add(-75 * time.Second)
		}
		if end, ok := pageCtx.Deadline(); ok && end.Before(limit) {
			limit = end
		}
		if limit.After(deadline) {
			deadline = limit
			ctx = pageCtx
			trace.slow = true
			defer func() { trace.slow = false }()
		}
	}
	recoveryCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	err := waitFeedDetailVisibleWithMatcherPhase(
		recoveryCtx,
		feedID,
		page.Err,
		func(probeCtx context.Context) (currentFeedDetailProbe, error) {
			return probeCurrentFeedDetailWithCounter(probeCtx, counter, page, feedID)
		},
		func(sleepCtx context.Context, min, max time.Duration) error {
			return page.Context(sleepCtx).SleepRandom(min, max)
		},
		recoveredFeedDetailMatched,
		"recovery",
	)
	if err != nil {
		if a != nil {
			a.recoveryProbeErr = err
		}
		return false
	}
	return true
}

func isRecoverableOpenAttemptError(err error) bool {
	if err == nil || IsFatalRendererError(err) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, ErrDetailIdentityConflict) {
		return false
	}
	var visibilityErr *DetailVisibilityError
	if errors.As(err, &visibilityErr) {
		if visibilityErr.probeTerminal == "unmatched" {
			return true
		}
		if visibilityErr.probeTerminal == "transient_error" {
			cause := visibilityErr.cause
			if cause == nil {
				return false
			}
			if IsFatalRendererError(cause) || errors.Is(cause, context.Canceled) || errors.Is(cause, ErrDetailIdentityConflict) {
				return false
			}
			if errors.Is(cause, context.DeadlineExceeded) ||
				errors.Is(cause, errCurrentDetailEvalTimeout) ||
				isEvalTimeout(cause) ||
				errors.Is(cause, cdp.ErrCtxDestroyed) ||
				errors.Is(cause, cdp.ErrCtxNotFound) {
				return true
			}
			message := strings.ToLower(cause.Error())
			if strings.Contains(message, "execution context was destroyed") ||
				strings.Contains(message, "cannot find context with specified id") {
				return true
			}
			return false
		}
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		isEvalTimeout(err) ||
		errors.Is(err, cdp.ErrCtxDestroyed) ||
		errors.Is(err, cdp.ErrCtxNotFound) {
		return true
	}
	return false
}

func recoveredFeedDetailMatched(probe currentFeedDetailProbe, feedID string) bool {
	return strictFeedDetailMatched(probe, feedID)
}

// assertOpenTargetIdentity 在快照读取前与状态提交前确认当前详情属于请求的 feedID。
func pollOpenTargetIdentity(ctx context.Context, counter *evalTimeoutCounter, page *hrod.Page, feedID string, timeout, interval time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	finishLocalDeadline := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if lastErr == nil {
			return context.DeadlineExceeded
		}
		if IsFatalRendererError(lastErr) || errors.Is(lastErr, context.Canceled) {
			return lastErr
		}
		if !errors.Is(lastErr, context.DeadlineExceeded) && !errors.Is(lastErr, errCurrentDetailEvalTimeout) {
			return lastErr
		}
		if page == nil {
			return lastErr
		}
		if err := page.Err(); err != nil {
			return err
		}
		if err := assertOpenTargetIdentity(ctx, counter, page, feedID); err != nil {
			return errors.Join(lastErr, fmt.Errorf("局部截止后同目标复核失败: %w", err))
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := page.Err(); err != nil {
			return err
		}
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return finishLocalDeadline()
		}
		if err := assertOpenTargetIdentity(ctx, counter, page, feedID); err == nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			if page != nil {
				if err := page.Err(); err != nil {
					return err
				}
			}
			return nil
		} else if IsFatalRendererError(err) || errors.Is(err, context.Canceled) {
			return err
		} else {
			lastErr = err
		}
		if !time.Now().Before(deadline) {
			return finishLocalDeadline()
		}
		timer := time.NewTimer(min(interval, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
func assertOpenTargetIdentity(ctx context.Context, counter *evalTimeoutCounter, page *hrod.Page, feedID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if page == nil {
		return fmt.Errorf("目标详情复核页面不存在")
	}
	if err := page.Err(); err != nil {
		return fmt.Errorf("目标详情复核页面不可用: %w", err)
	}
	probe, err := probeCurrentFeedDetailWithCounter(ctx, counter, page, feedID)
	if err != nil {
		return fmt.Errorf("目标详情复核探测失败: %w", err)
	}
	if !strictFeedDetailMatched(probe, feedID) {
		return fmt.Errorf("提交前目标详情未确认: %w", ErrDetailIdentityConflict)
	}
	return nil
}

func (a *NoteOpenAction) verifyRecoveredTarget(ctx context.Context, counter *evalTimeoutCounter, feedID string) error {
	var page *hrod.Page
	var recoveryErr error
	if a != nil {
		page = a.page
		recoveryErr = a.recoveryErr
	}
	if err := assertOpenTargetIdentity(ctx, counter, page, feedID); err != nil {
		if recoveryErr != nil {
			return errors.Join(recoveryErr, err)
		}
		return err
	}
	return nil
}

type DetailVisibilityError struct {
	phase                     string
	probeTerminal             string
	probes                    int
	validSamples              int
	lastValid                 *currentFeedDetailProbe
	urlMatched                string
	visibleDetailCount        string
	visibleMatchedDetailCount string
	stateMatched              string
	probeError                string
	cause                     error
}

func (e *DetailVisibilityError) Error() string {
	return "等待笔记详情可见失败"
}

func (e *DetailVisibilityError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *DetailVisibilityError) Diagnostic() string {
	if e == nil || e.probeTerminal == "" || e.urlMatched == "" || e.visibleDetailCount == "" || e.visibleMatchedDetailCount == "" || e.stateMatched == "" || e.probeError == "" {
		return ""
	}
	phase := ""
	if e.phase != "" {
		phase = "phase=" + e.phase + " "
	}
	lastSample := "last_valid_sample=none"
	if e.lastValid != nil {
		last := e.lastValid
		lastSample = fmt.Sprintf("last_valid_sample=present last_valid_url_matched=%s last_valid_visible_count=%s last_valid_root_matched=%s last_valid_state_matched=%s last_reject=%s media_mismatch=%s",
			boolCategory(last.URLMatched), countCategory(last.VisibleDetailCount), boolCategory(last.VisibleMatchedDetailCount == 1), boolCategory(last.StateMatched), detailRejectCategory(last.Reject), detailMediaMismatchCategory(last.MediaMismatch))
		if last.Reject == "desc" {
			reason := last.DescMismatch
			switch reason {
			case "dom_empty", "plain_mismatch", "topic_source", "topic_links", "topic_range", "topic_boundary", "topic_rebuild":
			default:
				reason = "unknown"
			}
			lastSample += " desc_mismatch=" + reason
		}
	}
	return fmt.Sprintf("%sprobe_terminal=%s probe_error=%s probes=%d valid_samples=%d url_matched=%s visible_detail_count=%s visible_matched_detail_count=%s state_matched=%s %s",
		phase, e.probeTerminal, e.probeError, e.probes, e.validSamples, e.urlMatched, e.visibleDetailCount, e.visibleMatchedDetailCount, e.stateMatched, lastSample)
}

func newDetailVisibilityError(terminal string, cause error, probes ...currentFeedDetailProbe) error {
	visibility := &DetailVisibilityError{
		probeTerminal:             terminal,
		urlMatched:                "unknown",
		visibleDetailCount:        "unknown",
		visibleMatchedDetailCount: "unknown",
		stateMatched:              "unknown",
		probeError:                detailProbeErrorCategory(terminal, cause),
		cause:                     cause,
	}
	if len(probes) == 1 {
		probe := probes[0]
		visibility.lastValid = &probe
		if terminal == "unmatched" {
			visibility.urlMatched = boolCategory(probe.URLMatched)
			visibility.visibleDetailCount = countCategory(probe.VisibleDetailCount)
			visibility.visibleMatchedDetailCount = countCategory(probe.VisibleMatchedDetailCount)
			visibility.stateMatched = boolCategory(probe.StateMatched)
		}
	}
	return visibility
}

func newDetailVisibilityWaitError(phase, terminal string, cause error, probes, validSamples int, last *currentFeedDetailProbe) error {
	var samples []currentFeedDetailProbe
	if last != nil {
		samples = []currentFeedDetailProbe{*last}
	}
	result := newDetailVisibilityError(terminal, cause, samples...).(*DetailVisibilityError)
	result.phase = phase
	result.probes = probes
	result.validSamples = validSamples
	return result
}

func detailRejectCategory(value string) string {
	switch value {
	case "root", "url", "active_id", "state_id", "title", "author", "desc", "media", "exception", "none":
		return value
	default:
		return "unknown"
	}
}

func detailMediaMismatchCategory(value string) string {
	switch value {
	case "scheme_only", "other":
		return value
	default:
		return "unknown"
	}
}

func detailProbeErrorCategory(terminal string, err error) string {
	if terminal != "transient_error" {
		return "unknown"
	}
	if err == nil {
		return "unknown"
	}
	switch {
	case errors.Is(err, cdp.ErrCtxDestroyed):
		return currentDetailProbeCategoryExecutionContextDestroyed
	case errors.Is(err, context.Canceled):
		return currentDetailProbeCategoryContextCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return currentDetailProbeCategoryAttemptContextDeadline
	case errors.Is(err, errCurrentDetailEvalTimeout):
		return currentDetailProbeCategoryEvalTimeout
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "execution context was destroyed"), strings.Contains(message, "cannot find context with specified id"):
		return currentDetailProbeCategoryExecutionContextDestroyed
	case strings.Contains(message, "context canceled"):
		return currentDetailProbeCategoryContextCanceled
	case isEvalTimeout(err):
		return currentDetailProbeCategoryEvalTimeout
	default:
		return currentDetailProbeCategoryOtherCDPError
	}
}

func boolCategory(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func countCategory(value int) string {
	switch {
	case value <= 0:
		return "0"
	case value == 1:
		return "1"
	default:
		return "many"
	}
}

func inferOpenSource(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter) (string, error) {
	result, err := evalJS(ctx, counter, page, `() => location.href`)
	if err != nil {
		return "", err
	}
	if result == nil {
		return "", fmt.Errorf("location.href 未返回结果")
	}
	u := result.Value.Str()
	switch {
	case strings.Contains(u, "search"):
		return OpenSourceSearch, nil
	case strings.Contains(u, "explore"):
		return OpenSourceHome, nil
	default:
		return OpenSourceRecommend, nil
	}
}
