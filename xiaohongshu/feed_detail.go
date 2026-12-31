package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/sirupsen/logrus"
	xerrors "github.com/xpzouying/xiaohongshu-mcp/errors"
	"github.com/xpzouying/xiaohongshu-mcp/humanize"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
)

// ========== 配置常量 ==========
const (
	commentPollInterval      = 100 * time.Millisecond
	replyExpansionRetryDelay = time.Second
	// The note is available before the asynchronously populated comment ref on
	// some versions of the web client. Keep this short: it is only used when
	// the note reports comments but the state snapshot has none.
	initialCommentStateTimeout = 5 * time.Second
)

const (
	feedDetailPageTimeout = 10 * time.Minute
	commentLoadTimeout    = 9 * time.Minute
)

// ========== 数据结构 ==========

type CommentLoadConfig struct {
	ClickMoreReplies    bool
	MaxRepliesThreshold int
	ScrollSpeed         string
}

type CommentCursor struct {
	FeedID      string    `json:"feed_id"`
	Round       int       `json:"round"`        // 已完成的滚动轮次
	ReturnedIDs []string  `json:"returned_ids"` // 已返回的评论ID
	ExpandRound int       `json:"expand_round"` // 已完成的展开轮次
	CreatedAt   time.Time `json:"created_at"`

	requiredReplies map[string]int
}

func isValidCommentCursorID(id string) bool {
	return strings.TrimSpace(id) != "" && !strings.HasPrefix(id, "idx_")
}

func commentCursorEffectiveIDs(cursor *CommentCursor) map[string]struct{} {
	seen := make(map[string]struct{})
	if cursor == nil {
		return seen
	}
	for _, id := range cursor.ReturnedIDs {
		if isValidCommentCursorID(id) {
			seen[id] = struct{}{}
		}
	}
	return seen
}

func CommentCursorEffectiveSeenCount(cursor *CommentCursor) int {
	return len(commentCursorEffectiveIDs(cursor))
}

func commentCursorHasProgress(input, next *CommentCursor) bool {
	if next == nil {
		return false
	}
	inputIDs := commentCursorEffectiveIDs(input)
	nextIDs := commentCursorEffectiveIDs(next)
	if len(nextIDs) <= len(inputIDs) {
		return false
	}
	for id := range inputIDs {
		if _, ok := nextIDs[id]; !ok {
			return false
		}
	}
	return true
}

func CommentCursorHasProgress(input, next *CommentCursor) bool {
	return commentCursorHasProgress(input, next)
}

func DefaultCommentLoadConfig() CommentLoadConfig {
	return CommentLoadConfig{
		ClickMoreReplies:    false,
		MaxRepliesThreshold: 10,
		ScrollSpeed:         "normal",
	}
}

type FeedDetailAction struct {
	page  *hrod.Page
	state *ActionStateStore
}

func NewFeedDetailActionWithState(page *hrod.Page, state *ActionStateStore) *FeedDetailAction {
	return &FeedDetailAction{page: page, state: state}
}

// ========== 主要业务逻辑 ==========

func (f *FeedDetailAction) GetFeedDetailCommentsBatch(ctx context.Context, feedID, xsecToken string, cursor *CommentCursor, maxItems int, config CommentLoadConfig) (*FeedDetailResponse, *CommentCursor, bool, error) {
	if err := validateFeedAccessArgs(feedID, xsecToken); err != nil {
		return nil, nil, false, err
	}
	if cursor != nil && cursor.FeedID != "" && cursor.FeedID != feedID {
		return nil, nil, false, fmt.Errorf("输入 cursor 与请求笔记不一致: expected=%s actual=%s", feedID, cursor.FeedID)
	}

	config = normalizeCommentLoadConfig(config)
	page := f.page.Context(ctx).Timeout(feedDetailPageTimeout)
	counter := &evalTimeoutCounter{}

	logrus.Infof("从卡片打开 feed 详情页(评论分批): %s", feedID)
	source, err := inferOpenSource(ctx, page, counter)
	if err != nil {
		return nil, nil, false, fmt.Errorf("推断打开来源失败: %w", err)
	}
	opener := NewNoteOpenActionWithState(page, f.state)
	if err := opener.OpenFromCards(ctx, counter, feedID, xsecToken); err != nil {
		return nil, nil, false, fmt.Errorf("从卡片打开笔记失败，请重新搜索或滚动后重试: %w", err)
	}
	if err := opener.verifyRecoveredTarget(ctx, counter, feedID); err != nil {
		return nil, nil, false, fmt.Errorf("恢复后目标详情复核失败: %w", err)
	}
	humanize.Delay(ctx, humanize.AfterNavigate)
	if err := checkPageAccessible(ctx, page, counter); err != nil {
		if opener.recoveryErr != nil {
			return nil, nil, false, errors.Join(opener.recoveryErr, err)
		}
		return nil, nil, false, err
	}

	reader := NewReadStageAction(page, f.state)
	readElapsed, err := reader.readWithoutRecording(ctx, counter, feedID, 5*time.Second)
	if err != nil {
		if opener.recoveryErr != nil {
			return nil, nil, false, errors.Join(opener.recoveryErr, fmt.Errorf("阅读阶段失败: %w", err))
		}
		return nil, nil, false, fmt.Errorf("阅读阶段失败: %w", err)
	}
	if err := assertOpenTargetIdentity(ctx, counter, page, feedID); err != nil {
		if opener.recoveryErr != nil {
			return nil, nil, false, errors.Join(opener.recoveryErr, err)
		}
		return nil, nil, false, err
	}

	detail, err := f.extractFeedDetail(ctx, page, counter, feedID)
	if err != nil {
		if opener.recoveryErr != nil {
			return nil, nil, false, errors.Join(opener.recoveryErr, err)
		}
		return nil, nil, false, err
	}
	if detail.Note.NoteID != "" && detail.Note.NoteID != feedID {
		if opener.recoveryErr != nil {
			return nil, nil, false, errors.Join(opener.recoveryErr, ErrDetailIdentityConflict)
		}
		return nil, nil, false, ErrDetailIdentityConflict
	}
	if err := assertOpenTargetIdentity(ctx, counter, page, feedID); err != nil {
		if opener.recoveryErr != nil {
			return nil, nil, false, errors.Join(opener.recoveryErr, err)
		}
		return nil, nil, false, err
	}

	commentPage := page.Timeout(commentLoadTimeout)
	commentStart := time.Now()
	outcome, err := loadCommentsBatchOutcome(ctx, commentPage, config, cursor, maxItems)
	commentElapsed := time.Since(commentStart)
	if err != nil {
		if opener.recoveryErr != nil {
			return nil, nil, false, errors.Join(opener.recoveryErr, err)
		}
		return nil, nil, false, err
	}
	if err := assertOpenTargetIdentity(ctx, counter, page, feedID); err != nil {
		if opener.recoveryErr != nil {
			return nil, nil, false, errors.Join(opener.recoveryErr, err)
		}
		return nil, nil, false, err
	}
	if outcome.nextCursor != nil {
		if outcome.nextCursor.FeedID == "" {
			outcome.nextCursor.FeedID = feedID
		} else if outcome.nextCursor.FeedID != feedID {
			if opener.recoveryErr != nil {
				return nil, nil, false, errors.Join(opener.recoveryErr, ErrDetailIdentityConflict)
			}
			return nil, nil, false, ErrDetailIdentityConflict
		}
	}
	nextCursor := outcome.nextCursor
	hasMore := outcome.hasMore
	comments := outcome.comments
	progress := outcome.progress
	for _, c := range comments {
		if c.NoteID != "" && c.NoteID != feedID {
			if opener.recoveryErr != nil {
				return nil, nil, false, errors.Join(opener.recoveryErr, ErrDetailIdentityConflict)
			}
			return nil, nil, false, ErrDetailIdentityConflict
		}
		for _, sub := range c.SubComments {
			if sub.NoteID != "" && sub.NoteID != feedID {
				if opener.recoveryErr != nil {
					return nil, nil, false, errors.Join(opener.recoveryErr, ErrDetailIdentityConflict)
				}
				return nil, nil, false, ErrDetailIdentityConflict
			}
		}
	}
	totalItems := 0
	if progress.Total > 0 {
		totalItems = progress.Total
	}
	seenCount := len(comments)
	if nextCursor != nil {
		seenCount = CommentCursorEffectiveSeenCount(nextCursor)
	}
	complete, reason, forceHasMore := decideCommentCompletion(progress, config, totalItems, seenCount, hasMore)
	if forceHasMore {
		if !commentCursorHasProgress(cursor, nextCursor) {
			return nil, nil, false, fmt.Errorf("评论总数未收敛，请重试")
		}
		hasMore = true
	}
	if f.state != nil {
		if err := f.state.update(func(state *ActionState) {
			now := time.Now()
			state.ReadDuration = 0
			state.FeedScrollCount = 0
			state.CommentDwellTime = 0
			state.CommentScrollCount = 0
			state.InteractionsOnFeed = 0
			state.LastAction = "open_note"
			state.LastActionAt = now
			state.LastOpenedFeedID = feedID
			state.LastOpenSource = source
			state.LastOpenAt = now
			state.SessionActions++
			state.ReadDuration += readElapsed
			state.FeedScrollCount++
			state.LastReadAt = now
			state.CommentDwellTime += commentElapsed
			state.CommentScrollCount++
		}); err != nil {
			return nil, nil, false, fmt.Errorf("记录评论停留状态失败: %w", err)
		}
	}

	detail.Comments = CommentList{
		List:              comments,
		HasMore:           hasMore,
		TotalItems:        totalItems,
		SeenCount:         seenCount,
		Complete:          complete,
		IncompleteReason: reason,
	}
	return detail, nextCursor, hasMore, nil
}

func normalizeCommentLoadConfig(config CommentLoadConfig) CommentLoadConfig {
	switch config.ScrollSpeed {
	case "slow", "normal", "fast":
	default:
		config.ScrollSpeed = DefaultCommentLoadConfig().ScrollSpeed
	}
	return config
}

// ========== 评论加载器 ==========

// commentProgress is collected in one browser evaluation. Keeping the check in
// the browser avoids several round trips per scroll on slower devices.
type commentProgress struct {
	Total              int  `json:"total"`
	AtEnd              bool `json:"atEnd"`
	NoComments         bool `json:"noComments"`
	RemainingReplies   bool `json:"remainingReplies"`
	RepliesUnconfirmed bool `json:"-"`
}

type commentBatchOutcome struct {
	comments   []Comment
	nextCursor *CommentCursor
	hasMore    bool
	progress   commentProgress
}

// LoadCommentsBatch 分批加载评论：每轮滚动 + 展开子回复，收集到 maxItems 条或到底返回，
// 携带 cursor 供调用方续页（MCP get_note_detail 分批读取）。
func LoadCommentsBatch(ctx context.Context, page *hrod.Page, config CommentLoadConfig, cursor *CommentCursor, maxItems int) ([]Comment, *CommentCursor, bool, error) {
	return loadCommentsBatch(ctx, page, config, cursor, maxItems)
}

func loadCommentsBatch(ctx context.Context, page *hrod.Page, config CommentLoadConfig, cursor *CommentCursor, maxItems int) ([]Comment, *CommentCursor, bool, error) {
	outcome, err := loadCommentsBatchOutcome(ctx, page, config, cursor, maxItems)
	if err != nil {
		return nil, nil, false, err
	}
	return outcome.comments, outcome.nextCursor, outcome.hasMore, nil
}

func loadCommentsBatchOutcome(ctx context.Context, page *hrod.Page, config CommentLoadConfig, cursor *CommentCursor, maxItems int) (commentBatchOutcome, error) {
	config = normalizeCommentLoadConfig(config)
	if maxItems <= 0 {
		maxItems = 20
	}
	logrus.Infof("开始分批加载评论: maxItems=%d", maxItems)
	await, scrollDelta := commentScrollSettings(config.ScrollSpeed)
	deadline := commentLoadDeadline(ctx)
	extractCtx, cancelExtract := context.WithDeadline(ctx, deadline)
	defer cancelExtract()
	remaining := func() time.Duration { return time.Until(deadline) }

	feedID := ""
	batchCursor := &CommentCursor{CreatedAt: time.Now()}
	returned := make(map[string]struct{})
	if cursor != nil {
		feedID = cursor.FeedID
		batchCursor.FeedID = cursor.FeedID
		batchCursor.Round = cursor.Round
		batchCursor.ExpandRound = cursor.ExpandRound
		batchCursor.CreatedAt = cursor.CreatedAt
		if batchCursor.CreatedAt.IsZero() {
			batchCursor.CreatedAt = time.Now()
		}
		for _, id := range cursor.ReturnedIDs {
			if !isValidCommentCursorID(id) {
				continue
			}
			if _, ok := returned[id]; ok {
				continue
			}
			returned[id] = struct{}{}
			batchCursor.ReturnedIDs = append(batchCursor.ReturnedIDs, id)
		}
	}
	if feedID == "" {
		id, err := currentFeedIDFromPage(ctx, page)
		if IsFatalRendererError(err) {
			return commentBatchOutcome{}, err
		}
		if err == nil {
			feedID = id
			batchCursor.FeedID = id
		}
	}

	if batchCursor.Round == 0 {
		if err := scrollToCommentsArea(ctx, page); err != nil {
			return commentBatchOutcome{}, fmt.Errorf("定位评论区失败: %w", err)
		}
		moved, err := scrollNoteScrollerMoved(ctx, page, 160)
		if err != nil {
			if !isEvalTimeout(err) {
				return commentBatchOutcome{}, fmt.Errorf("初始滚动触发评论懒加载失败: %w", err)
			}
			logrus.Warnf("初始滚动触发评论懒加载超时: %v", err)
			moved = false
			if remaining() >= 20*time.Second {
				logrus.Warnf("初始滚动超时，剩余预算充足，重试一次")
				moved, err = scrollNoteScrollerMoved(ctx, page, 160)
				if err != nil {
					logrus.Warnf("初始滚动重试仍失败(%v)，继续由主循环滚动补偿", err)
					moved = false
				}
			}
		}
		if moved {
			batchCursor.Round++
		}
		if err := page.Sleep(await); err != nil {
			return commentBatchOutcome{}, err
		}
		if err := page.Sleep(time.Second); err != nil {
			return commentBatchOutcome{}, err
		}
	}

	requiredReplies := make(map[string]int)
	if cursor != nil {
		for id, required := range cursor.requiredReplies {
			requiredReplies[id] = required
		}
	}
	batchCursor.requiredReplies = requiredReplies
	collect := func(limit int) ([]Comment, bool, commentProgress, error) {
		if err := ctx.Err(); err != nil {
			return nil, false, commentProgress{}, err
		}
		if err := extractCtx.Err(); err != nil {
			return nil, false, commentProgress{}, err
		}
		snapshot, err := extractCommentsPageWithProgressFromDOM(extractCtx, page, feedID)
		if err != nil {
			return nil, false, commentProgress{}, err
		}

		confirmReplyGrowth(requiredReplies, snapshot.Comments)
		snapshot.Progress.RepliesUnconfirmed = len(requiredReplies) > 0
		comments := flattenComments(snapshot.Comments)
		snapshot.Comments = nil
		batchCapacity := min(max(limit, 0), len(comments))
		batch := make([]Comment, 0, batchCapacity)
		newIDs := make(map[string]struct{}, batchCapacity)
		moreVisible := false
		for _, comment := range comments {
			key := commentBatchKey(len(batch), comment)
			if key == "" {
				continue
			}
			if _, ok := returned[key]; ok {
				continue
			}
			if _, ok := newIDs[key]; ok {
				continue
			}
			if limit <= 0 || len(batch) >= limit {
				moreVisible = true
				break
			}
			newIDs[key] = struct{}{}
			batch = append(batch, comment)
		}
		for _, comment := range batch {
			key := commentBatchKey(len(batchCursor.ReturnedIDs), comment)
			returned[key] = struct{}{}
			batchCursor.ReturnedIDs = append(batchCursor.ReturnedIDs, key)
		}
		return batch, moreVisible, snapshot.Progress, nil
	}

	var batch []Comment
	replyClicksTotal := 0
	stalled := make(map[string]bool)

	inputBase := len(batchCursor.ReturnedIDs)
	var progress commentProgress

	newOutcome := func(comments []Comment, nextCursor *CommentCursor, hasMore bool) commentBatchOutcome {
		return commentBatchOutcome{
			comments:   comments,
			nextCursor: nextCursor,
			hasMore:    hasMore,
			progress:   progress,
		}
	}

	partialOrError := func(err error) (commentBatchOutcome, error) {
		if IsFatalRendererError(err) {
			return commentBatchOutcome{progress: progress}, err
		}
		if errors.Is(err, ErrDetailIdentityConflict) {
			return commentBatchOutcome{progress: progress}, err
		}
		if ctx.Err() != nil {
			return commentBatchOutcome{progress: progress}, err
		}
		if errors.Is(err, context.Canceled) {
			return commentBatchOutcome{progress: progress}, err
		}
		if len(batchCursor.ReturnedIDs) > inputBase && ctx.Err() == nil {
			return newOutcome(batch, batchCursor, true), nil
		}
		return commentBatchOutcome{progress: progress}, err
	}

	more, moreVisible, collectedProgress, collectErr := collect(maxItems)
	if collectErr != nil {
		return partialOrError(collectErr)
	}
	progress = collectedProgress
	batch = append(batch, more...)

	// 无评论（荒地）时直接返回空，避免空转。
	if progress.empty(len(batchCursor.ReturnedIDs)) && !moreVisible {
		logrus.Info("✓ 笔记无评论（荒地），跳过加载")
		return newOutcome(batch, batchCursor, false), nil
	}

	for i := 0; i < 500; i++ {
		if rem := remaining(); rem < 15*time.Second {
			logrus.Warnf("评论分批加载剩余时间不足(%s)，停止新操作", rem.Round(time.Second))
			break
		}

		if moreVisible && len(batch) >= maxItems {
			return newOutcome(batch, batchCursor, true), nil
		}
		if config.ClickMoreReplies {
			button, err := nextShowMoreButton(ctx, page, config.MaxRepliesThreshold, stalled)
			if err != nil {
				if isEvalTimeout(err) {
					logrus.Warnf("查询展开按钮超时，跳过本轮: %v", err)
				} else {
					return partialOrError(fmt.Errorf("查询展开按钮失败: %w", err))
				}
			}
			if button != nil {
				if len(batch) >= maxItems {
					return newOutcome(batch, batchCursor, true), nil
				}
				// 每次只处理一个按钮：点击后 DOM 重排，其余按钮坐标漂移失效；
				// 点完 collect 后 continue 下一轮重新查询，保证坐标最新（对齐 pre 语义）。
				if canClickReplies(stalled[button.ParentID], replyClicksTotal, config.MaxRepliesThreshold) {
					before, countErr := countReplyItems(ctx, page, button.ParentID)
					if countErr != nil {
						if isEvalTimeout(countErr) {
							logrus.Warnf("回复计数超时，继续: %v", countErr)
							before = button.Before
						} else {
							return partialOrError(fmt.Errorf("回复计数失败: %w", countErr))
						}
					}
					button.requireGrowth(requiredReplies, before)
					if err := clickShowMoreButton(page, button); err != nil {
						return partialOrError(fmt.Errorf("回复展开点击失败: %w", err))
					}
					replyClicksTotal++
					batchCursor.ExpandRound++
					if waitErr := waitReplyItemsChanged(ctx, page, button.ParentID, before, 3*time.Second); waitErr != nil {
						logrus.Warnf("等待回复增长: %v", waitErr)
						stalled[button.ParentID] = true
					}
					more, moreVisible, collectedProgress, collectErr = collect(maxItems - len(batch))
					if collectErr != nil {
						return partialOrError(collectErr)
					}
					progress = collectedProgress
					batch = append(batch, more...)
					continue
				}
				if len(batchCursor.ReturnedIDs) > inputBase && ctx.Err() == nil {
					logrus.Infof("子评论展开受限(replyStall=%v, 已展开%d)，返回续页", len(stalled) > 0, replyClicksTotal)
					return newOutcome(batch, batchCursor, true), nil
				}
				logrus.Infof("子评论展开受限(replyStall=%v, 已展开%d)，无新评论返回无进展", len(stalled) > 0, replyClicksTotal)
				return commentBatchOutcome{progress: progress}, fmt.Errorf("评论滚动无进展，请重试")
			}
			// 无更多展开按钮：不报"无进展"，继续滚动加载
			logrus.Infof("子评论展开停止(replyStall=%v, 已展开%d)，继续滚动", len(stalled) > 0, replyClicksTotal)
		}

		// 滚动到底且无更多可见新评论：break 走收尾段（clickMoreReplies 兜底展开剩余按钮），
		// 否则剩余 showMore 按钮会被跳过；batch 已满或仍有可见评论时返回续页。
		if progress.AtEnd && !moreVisible {
			break
		}
		if len(batch) >= maxItems {
			return newOutcome(batch, batchCursor, true), nil
		}
		if progress.AtEnd {
			return newOutcome(batch, batchCursor, true), nil
		}

		moved, scrollErr := scrollNoteScrollerMoved(ctx, page, scrollDelta)
		if scrollErr != nil {
			if IsFatalRendererError(scrollErr) {
				return partialOrError(scrollErr)
			}
			if isEvalTimeout(scrollErr) {
				continue
			}
			return partialOrError(fmt.Errorf("评论容器滚动失败: %w", scrollErr))
		}
		if moved {
			batchCursor.Round++
		}
		if err := page.Sleep(await); err != nil {
			return partialOrError(err)
		}

		more, moreVisible, collectedProgress, collectErr = collect(maxItems - len(batch))
		if collectErr != nil {
			return partialOrError(collectErr)
		}
		progress = collectedProgress
		batch = append(batch, more...)

		if !moved && len(more) == 0 {
			if ctx.Err() != nil {
				return commentBatchOutcome{progress: progress}, ctx.Err()
			}
			if progress.AtEnd {
				if !moreVisible {
					break
				}
				return newOutcome(batch, batchCursor, true), nil
			}
			return partialOrError(fmt.Errorf("评论滚动无进展，请重试"))
		}
	}

	if ctx.Err() != nil {
		return commentBatchOutcome{progress: progress}, ctx.Err()
	}

	m, moreVisible2, collectedProgress, collectErr := collect(maxItems - len(batch))
	if collectErr != nil {
		return partialOrError(collectErr)
	}
	progress = collectedProgress
	batch = append(batch, m...)
	moreVisible = moreVisible || moreVisible2

	idsGrew := len(batchCursor.ReturnedIDs) > inputBase
	if moreVisible && idsGrew {
		return newOutcome(batch, batchCursor, true), nil
	}

	if config.ClickMoreReplies {
		// 主循环可能因 AtEnd/!moreVisible break 提前结束，剩余 showMore 按钮不会被点
		// （idsGrew=false 时旧逻辑还会误报"评论滚动无进展"）。收尾调用 clickMoreReplies
		// 兜底展开剩余按钮，再 collect 收新评论，返回续页或读完——否则大帖子回复
		// （如 434 评帖 144 父+290 子）只能读到滚动碰到的部分，漏掉未展开的子评论。
		// 对齐 pre：无条件兜底（含 stall/受限后走收尾的情况），按钮耗尽或 20 轮上限由
		// clickMoreReplies 内部处理，之后 idsGrew 判定决定续页/读完/无进展。
		if err := clickMoreReplies(ctx, page, config.MaxRepliesThreshold, remaining, requiredReplies, stalled); err != nil {
			return partialOrError(fmt.Errorf("全量展开子评论失败: %w", err))
		}
		m, moreVisible2, collectedProgress, collectErr2 := collect(maxItems - len(batch))
		if collectErr2 != nil {
			return partialOrError(collectErr2)
		}
		progress = collectedProgress
		batch = append(batch, m...)
		moreVisible = moreVisible || moreVisible2
		idsGrew = len(batchCursor.ReturnedIDs) > inputBase

		if moreVisible && len(batch) >= maxItems {
			return newOutcome(batch, batchCursor, true), nil
		}
		button, buttonErr := nextShowMoreButton(ctx, page, config.MaxRepliesThreshold, nil)
		if buttonErr != nil {
			return partialOrError(fmt.Errorf("评论展开按钮复检失败: %w", buttonErr))
		}
		if button != nil {
			if idsGrew && ctx.Err() == nil {
				return newOutcome(batch, batchCursor, true), nil
			}
			return commentBatchOutcome{progress: progress}, fmt.Errorf("评论滚动无进展，请重试")
		}
	}

	if !progress.AtEnd {
		if idsGrew && ctx.Err() == nil {
			return newOutcome(batch, batchCursor, true), nil
		}
		return commentBatchOutcome{progress: progress}, fmt.Errorf("评论滚动无进展，请重试")
	}

	return newOutcome(batch, batchCursor, false), nil
}

func commentBatchKey(_ int, comment Comment) string {
	if isValidCommentCursorID(comment.ID) && (strings.TrimSpace(comment.Content) != "" || comment.HasBodyImage) {
		return comment.ID
	}
	return ""
}

func (p commentProgress) empty(seen int) bool {
	return p.NoComments && p.Total <= 0 && seen == 0 && !p.RemainingReplies && !p.RepliesUnconfirmed
}

func decideCommentCompletion(progress commentProgress, config CommentLoadConfig, totalItems, seenCount int, hasMore bool) (bool, string, bool) {
	if hasMore {
		return false, "more_comments_available", false
	}
	if progress.empty(seenCount) {
		return true, "", false
	}
	if !progress.AtEnd {
		return false, "parent_comments_not_at_end", false
	}
	if !config.ClickMoreReplies || config.MaxRepliesThreshold == -1 {
		return false, "reply_expansion_disabled", false
	}
	if progress.RemainingReplies && config.MaxRepliesThreshold > 0 {
		return false, "reply_limit_excludes_replies", false
	}
	if progress.RemainingReplies || progress.RepliesUnconfirmed {
		return false, "reply_expansion_unconfirmed", false
	}
	if config.MaxRepliesThreshold == 0 {
		if totalItems > 0 && seenCount < totalItems {
			return false, "seen_count_below_total_items", true
		}
		return true, "", false
	}
	if totalItems > seenCount {
		return false, "reply_limit_excludes_replies", false
	}
	return true, "", false
}

func flattenComments(comments []Comment) []Comment {
	flat := make([]Comment, 0, len(comments))
	for _, comment := range comments {
		subComments := comment.SubComments
		comment.SubComments = nil
		flat = append(flat, comment)
		flat = append(flat, subComments...)
	}
	return flat
}

func currentFeedIDFromPage(ctx context.Context, page *hrod.Page) (string, error) {
	result, err := evalQuick(ctx, page, `() => {
		const fromPath = String(location.pathname || "").match(/\/(?:explore|discovery\/item)\/([^/?#]+)/);
		if (fromPath?.[1]) return decodeURIComponent(fromPath[1]);
		return "";
	}`)
	if err != nil {
		return "", err
	}
	if result == nil {
		return "", nil
	}
	return strings.TrimSpace(result.Value.Str()), nil
}

func commentScrollSettings(speed string) (time.Duration, float64) {
	await := map[string]time.Duration{"slow": 1200 * time.Millisecond, "normal": time.Second, "fast": time.Second}[speed]
	scrollDelta := map[string]float64{"slow": 50, "normal": 150, "fast": 250}[speed]
	if await < time.Second {
		await = time.Second
	}
	if scrollDelta == 0 {
		scrollDelta = 100
	}
	return await, scrollDelta
}

func scrollNoteScroller(ctx context.Context, page *hrod.Page, delta float64) error {
	_, err := scrollNoteScrollerMoved(ctx, page, delta)
	return err
}

const commentScrollerJS = xhsVisibleJS + xhsProbeFeedMatchJS + `
		const root = uniqueDetailRoot();
		const commentsEl = root && root.querySelector(".comments-el");
		const container = root && root.querySelector(".comments-container");
		const cc = commentsEl && container && commentsEl.contains(container) ? container : commentsEl || container;
		let node = cc || (root && (root.querySelector(".note-scroller") || root.querySelector(".note-container")));
		let scroller = null;
		while (node) {
			const style = getComputedStyle(node);
			if (node.scrollHeight > node.clientHeight && (style.overflowY === "auto" || style.overflowY === "scroll")) {
				if (!scroller) scroller = node;
				if (node.scrollTop < node.scrollHeight - node.clientHeight) {
					scroller = node;
					break;
				}
			}
			if (node === root) break;
			node = node.parentElement;
		}
`

// scrollNoteScrollerMoved 单次 Eval 滚动评论容器并返回是否发生滚动（moved）。
// 对齐 pre 的单次 Eval（容器查找+祖先遍历+读取 before+scrollBy 一次完成），
// 候选扩展 .comments-container/.note-container 以兼容 AI 搜索模式。
func scrollNoteScrollerMoved(ctx context.Context, page *hrod.Page, delta float64) (bool, error) {
	result, err := evalQuick(ctx, page, `(delta) => {`+commentScrollerJS+`
		if (!scroller) return JSON.stringify({found: false, moved: false});
		const before = scroller.scrollTop;
		scroller.scrollBy(0, delta);
		return JSON.stringify({found: true, moved: scroller.scrollTop > before});
	}`, delta)
	if err != nil {
		return false, err
	}
	if result == nil {
		return false, fmt.Errorf("评论容器滚动未返回结果")
	}
	var state struct {
		Found bool `json:"found"`
		Moved bool `json:"moved"`
	}
	if err := json.Unmarshal([]byte(result.Value.Str()), &state); err != nil {
		return false, fmt.Errorf("解析评论容器滚动状态: %w", err)
	}
	if !state.Found {
		return false, fmt.Errorf("评论容器不存在")
	}
	return state.Moved, nil
}

func countReplyItems(ctx context.Context, page *hrod.Page, parentID string) (int, error) {
	val, err := evalQuick(ctx, page, `(parentID) => {`+xhsVisibleJS+xhsProbeFeedMatchJS+domCleanJS+domReplyJS+`
		const root = uniqueDetailRoot();
		if (!root) return -1;
		const parents = Array.from(root.querySelectorAll(".parent-comment")).filter((el) => commentParentID(el) === parentID);
		return parents.length === 1 ? replyItems(parents[0]).length : -1;
	}`, parentID)
	if err != nil {
		return 0, err
	}
	count := int(val.Value.Int())
	if count < 0 {
		return 0, fmt.Errorf("父评论不存在或不唯一")
	}
	return count, nil
}

func waitReplyItemsChanged(ctx context.Context, page *hrod.Page, parentID string, before int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	var cur int
	for time.Now().Before(deadline) {
		var err error
		cur, err = countReplyItems(ctx, page, parentID)
		if err != nil {
			lastErr = err
		} else if cur > before {
			return nil
		}
		if err := page.Sleep(replyExpansionRetryDelay); err != nil {
			return err
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("子评论数量未增长: before=%d cur=%d", before, cur)
}

type showMoreButtonSnapshot struct {
	Text     string `json:"text"`
	Count    int    `json:"count"`
	ParentID string `json:"parentID"`
	Before   int    `json:"before"`
}

func (b showMoreButtonSnapshot) requireGrowth(required map[string]int, before int) {
	required[b.ParentID] = max(required[b.ParentID], before+max(1, b.Count))
}

func confirmReplyGrowth(required map[string]int, comments []Comment) {
	if len(required) == 0 {
		return
	}
	counts := make(map[string]int, len(required))
	for _, parent := range comments {
		if _, pending := required[parent.ID]; !pending {
			continue
		}
		if _, duplicate := counts[parent.ID]; duplicate {
			counts[parent.ID] = -1
		} else {
			counts[parent.ID] = len(parent.SubComments)
		}
	}
	for id, count := range counts {
		if count >= required[id] {
			delete(required, id)
		}
	}
}

// canClickReplies 判定本轮是否允许继续点击"展开子评论"按钮。
// replyStall（展开停滞）或正数阈值下累计点击已达 8 次上限时返回 false，
// 调用方应转入滚动/收尾路径而非对同一按钮继续空转。
func canClickReplies(replyStall bool, clicked int, maxRepliesThreshold int) bool {
	if replyStall {
		return false
	}
	return clicked < 8 || maxRepliesThreshold == 0
}

func clickMoreReplies(ctx context.Context, page *hrod.Page, maxRepliesThreshold int, remainingDeadline func() time.Duration, requiredReplies map[string]int, stalled map[string]bool) error {
	const maxRounds = 20
	clicked := 0
	for i := 0; i < maxRounds; i++ {
		if remainingDeadline != nil {
			if remaining := remainingDeadline(); remaining < 15*time.Second {
				logrus.Warnf("评论加载剩余时间不足(%s)，停止展开子评论", remaining.Round(time.Second))
				break
			}
		}
		button, err := nextShowMoreButton(ctx, page, maxRepliesThreshold, stalled)
		if err != nil {
			if isEvalTimeout(err) {
				logrus.Warnf("检查子评论展开按钮超时，跳过本轮: %v", err)
				continue
			}
			return err
		}
		if button == nil {
			return nil
		}
		logrus.Infof("点击展开子评论: %s", button.Text)
		before, err := countReplyItems(ctx, page, button.ParentID)
		if err != nil {
			if !isEvalTimeout(err) {
				return err
			}
			logrus.Warnf("获取展开前子评论数量失败: %v", err)
			before = button.Before
		}
		button.requireGrowth(requiredReplies, before)
		if err := clickShowMoreButton(page, button); err != nil {
			return err
		}
		waitErr := waitReplyItemsChanged(ctx, page, button.ParentID, before, 7*time.Second)
		if waitErr != nil {
			stalled[button.ParentID] = true
			logrus.Debugf("等待子评论增长超时，继续下一轮: %v", waitErr)
		}
		if err := page.Sleep(4 * time.Second); err != nil {
			return err
		}
		clicked++
	}
	logrus.Infof("展开子评论达到最大轮数(%d)，停止", maxRounds)
	return nil
}

// nextShowMoreButton 单次 Eval 返回第一个合格"展开子评论"按钮的坐标/父评论索引/文本/数量，
// 并在 Eval 内将按钮滚动到评论区容器可见区域（pre 验证过的定位方式）。
func nextShowMoreButton(ctx context.Context, page *hrod.Page, maxRepliesThreshold int, stalled map[string]bool) (*showMoreButtonSnapshot, error) {
	result, err := evalQuick(ctx, page, `(maxRepliesThreshold, stalled) => {`+xhsVisibleJS+xhsProbeFeedMatchJS+domCleanJS+domReplyJS+`
		// 清除上一轮的标记：点击改用元素级（rod 会按点击当刻的盒子重新定位）。
		document.querySelectorAll('[data-xhs-mcp-show-more]').forEach((el) => el.removeAttribute('data-xhs-mcp-show-more'));
		// reply_limit=-1：一个子评论都不展开（跳过所有展开按钮）。
		if (maxRepliesThreshold === -1) return "";
		const root = uniqueDetailRoot();
		if (!root) return "";
		const scroller = root.querySelector(".note-scroller");
		const parents = Array.from(root.querySelectorAll(".parent-comment"));
		const counts = new Map();
		for (const parent of parents) {
			const id = commentParentID(parent);
			counts.set(id, (counts.get(id) || 0) + 1);
		}
		const buttons = parents.flatMap(replyButtons);
		for (const btn of buttons) {
			const text = clean(btn.innerText || btn.textContent);
			if (!text.includes("展开")) continue;
			const parent = btn.closest(".parent-comment");
			const parentID = commentParentID(parent);
			if (!parentID.trim() || parentID.startsWith("idx_")) continue;
			if (stalled?.[parentID] === true || counts.get(parentID) !== 1 || !visibleWithSize(btn)) continue;
			const match = text.match(/(\d+(?:\.\d+)?)\s*([万千])?/);
			let count = match ? Number(match[1]) : 0;
			if (match?.[2] === "万") count *= 10000;
			if (match?.[2] === "千") count *= 1000;
			count = Math.floor(count);
			if (maxRepliesThreshold > 0 && count > maxRepliesThreshold) continue;
			btn.scrollIntoView({ block: "center", inline: "nearest" });
			if (scroller) {
				const rect = btn.getBoundingClientRect();
				const sRect = scroller.getBoundingClientRect();
				const visibleTop = Math.max(0, sRect.top);
				const visibleBottom = Math.min(window.innerHeight, sRect.bottom);
				if (rect.top < visibleTop || rect.bottom > visibleBottom) {
					scroller.scrollBy(0, rect.top - sRect.top - sRect.height / 2 + rect.height / 2);
				}
			}
			if (!visibleWithSize(btn)) continue;
			if (!/^展开\s*\d+\s*条?\s*(回复|评论)$/.test(text) || !Number.isSafeInteger(count)) count = 0;
			btn.setAttribute("data-xhs-mcp-show-more", "1");
			return JSON.stringify({ text, count, parentID, before: replyItems(parent).length });
		}
		return "";
	}`, maxRepliesThreshold, stalled)
	if err != nil {
		return nil, err
	}
	if result == nil || strings.TrimSpace(result.Value.Str()) == "" {
		return nil, nil
	}
	var button showMoreButtonSnapshot
	if err := json.Unmarshal([]byte(result.Value.Str()), &button); err != nil {
		return nil, fmt.Errorf("解析展开按钮位置失败: %w", err)
	}
	return &button, nil
}

// clickShowMoreButton 元素级点击展开按钮：由 rod 在点击当刻读取元素盒子，
// 不再缓存坐标（视口每次启动都可能不同，缓存坐标会随滚动/懒加载失效）。
func clickShowMoreButton(page *hrod.Page, button *showMoreButtonSnapshot) error {
	if button == nil {
		return fmt.Errorf("展开按钮快照为空")
	}
	el, err := page.Element(`[data-xhs-mcp-show-more="1"]`)
	if err != nil {
		return fmt.Errorf("定位展开按钮失败: %w", err)
	}
	return el.Click(proto.InputMouseButtonLeft, 1)
}

func scrollToCommentsArea(ctx context.Context, page *hrod.Page) error {
	_, err := evalQuick(ctx, page, `() => {`+commentScrollerJS+`
		if (cc && scroller) {
			const top = cc.getBoundingClientRect().top - scroller.getBoundingClientRect().top + scroller.scrollTop;
			scroller.scrollTo(0, Math.max(0, top - 80));
			return;
		}
		if (cc) { cc.scrollIntoView({block:'center'}); }
	}`)
	if err != nil && isEvalTimeout(err) {
		return nil
	}
	return err
}

func isEvalTimeout(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded")
}

var ErrFatalRendererError = errors.New("fatal renderer error: repeated eval timeout")

func IsFatalRendererError(err error) bool {
	return errors.Is(err, ErrFatalRendererError)
}

type evalTimeoutCounter struct {
	timeouts int
}

func (c *evalTimeoutCounter) reset() {
	c.timeouts = 0
}

func (c *evalTimeoutCounter) add(ctx context.Context, err error, probe func() error) error {
	if ctx.Err() != nil {
		c.reset()
		return err
	}
	if err == nil || !isEvalTimeout(err) {
		c.reset()
		return err
	}
	c.timeouts++
	if c.timeouts < 3 {
		return err
	}
	probeErr := probe()
	if probeErr == nil {
		c.reset()
		return err
	}
	if errors.Is(probeErr, ErrFatalRendererError) {
		return probeErr
	}
	c.reset()
	return err
}

// confirmRendererAlive 在业务 Eval 连续 timeout 后做 renderer/browser 二次确认：
// probe 成功或 Health 超时（未确认）返回 nil（慢 renderer，清零容忍）；
// 只有明确 CDP transport/browser closed 类错误才返回 ErrFatalRendererError。
func confirmRendererAlive(ctx context.Context, page *hrod.Page) error {
	probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
	defer probeCancel()
	_, probeErr := evalJSDirect(probeCtx, page, `() => 1`)
	if ctx.Err() != nil {
		return nil
	}
	if err := classifyProbeError(probeErr); err != nil {
		return err
	}
	if probeErr == nil {
		return nil
	}
	if !isEvalTimeout(probeErr) {
		return nil
	}
	healthCtx, healthCancel := context.WithTimeout(ctx, 2*time.Second)
	defer healthCancel()
	if healthErr := page.Browser().Health(healthCtx); healthErr != nil {
		if ctx.Err() != nil || healthCtx.Err() != nil || isEvalTimeout(healthErr) {
			return nil
		}
		if isConfirmedRendererDead(healthErr) {
			return fmt.Errorf("%w: browser health: %v", ErrFatalRendererError, healthErr)
		}
		return nil
	}
	return nil
}

// classifyProbeError 分类 renderer probe 错误：
// 明确断连返回 fatal 哨兵；取消/超时/普通错误返回 nil（容忍，走 Health 或清零）。
func classifyProbeError(probeErr error) error {
	if probeErr == nil {
		return nil
	}
	if isConfirmedRendererDead(probeErr) {
		return fmt.Errorf("%w: renderer probe: %v", ErrFatalRendererError, probeErr)
	}
	return nil
}

// isConfirmedRendererDead 判断 Health 错误是否属于明确断连/浏览器关闭，
// 只有这类错误才升级 fatal；超时、取消、普通 CDP 错误均不算确认。
func isConfirmedRendererDead(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"connection closed", "connection reset", "target closed", "target crashed",
		"session closed", "browser has been closed", "websocket: close", "websocket closed",
		"cdp: closed", "broken pipe",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func evalJS(ctx context.Context, counter *evalTimeoutCounter, page *hrod.Page, fn string, args ...interface{}) (*proto.RuntimeRemoteObject, error) {
	return evalJSWithTimeout(ctx, counter, page, 5*time.Second, fn, args...)
}

func evalJSWithTimeout(ctx context.Context, counter *evalTimeoutCounter, page *hrod.Page, timeout time.Duration, fn string, args ...interface{}) (*proto.RuntimeRemoteObject, error) {
	evalCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := evalJSDirect(evalCtx, page, fn, args...)
	if counter != nil {
		err = counter.add(ctx, err, func() error {
			return confirmRendererAlive(ctx, page)
		})
	}
	return result, err
}

// evalQuick 执行轻量高频 Eval（评论展开/滚动/计数等），独立 2s 边界且不累计
// counter/probe：评论加载是高频小操作，慢 Eval 直接容忍跳过，不应触发 renderer 熔断。
func evalQuick(ctx context.Context, page *hrod.Page, fn string, args ...interface{}) (*proto.RuntimeRemoteObject, error) {
	evalCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return evalJSDirect(evalCtx, page, fn, args...)
}

// evalJSNoCounter 执行重型单次 Eval（如评论全量提取），5s 边界但不累计
// counter/probe：重型提取单次完成，超时返回错误即可，无需 renderer 熔断。
func evalJSNoCounter(ctx context.Context, page *hrod.Page, fn string, args ...interface{}) (*proto.RuntimeRemoteObject, error) {
	evalCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return evalJSDirect(evalCtx, page, fn, args...)
}

func evalElementJS(ctx context.Context, counter *evalTimeoutCounter, element *hrod.Element, fn string, args ...interface{}) (*proto.RuntimeRemoteObject, error) {
	evalCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := element.Context(evalCtx).Eval(fn, args...)
	if counter != nil {
		page := element.Page()
		err = counter.add(ctx, err, func() error {
			return confirmRendererAlive(ctx, page)
		})
	}
	return result, err
}

// ========== DOM 查询 ==========

// ========== 页面检查 ==========

func checkPageAccessible(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter) error {
	result, err := evalJS(ctx, counter, page, `() => {
		const wrapper = document.querySelector(".access-wrapper, .error-wrapper, .not-found-wrapper, .blocked-wrapper");
		const text = (wrapper?.innerText || wrapper?.textContent || "").replace(/\s+/g, " ").trim();
		return JSON.stringify({ found: !!wrapper, text });
	}`)
	if err != nil {
		return fmt.Errorf("检查页面可访问性失败: %w", err)
	}
	if result == nil {
		return fmt.Errorf("检查页面可访问性未返回结果")
	}
	var state struct {
		Found bool   `json:"found"`
		Text  string `json:"text"`
	}
	if err := json.Unmarshal([]byte(result.Value.Str()), &state); err != nil {
		return fmt.Errorf("解析页面可访问性状态失败: %w", err)
	}
	if !state.Found {
		return nil
	}

	// 检查关键词
	keywords := []string{
		"当前笔记暂时无法浏览",
		"该内容因违规已被删除",
		"该笔记已被删除",
		"内容不存在",
		"笔记不存在",
		"已失效",
		"私密笔记",
		"仅作者可见",
		"因用户设置，你无法查看",
		"因违规无法查看",
	}

	for _, kw := range keywords {
		if strings.Contains(state.Text, kw) {
			logrus.Warnf("笔记不可访问: %s", kw)
			return fmt.Errorf("笔记不可访问: %s", kw)
		}
	}

	// 有错误容器但文本非空且无已知关键词，继续 fail-closed 返回未知错误
	if state.Text != "" {
		logrus.Warnf("笔记不可访问（未知原因）: %s", state.Text)
		return fmt.Errorf("笔记不可访问: %s", state.Text)
	}

	return nil
}

// ========== 数据提取 ==========

func (f *FeedDetailAction) extractFeedDetail(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string) (*FeedDetailResponse, error) {
	if err := page.Wait(rod.Eval(`(id, selector, deadline) => {
		const s = window.__INITIAL_STATE__;
		const hasState = s?.note?.noteDetailMap?.[id] != null;
		const hasDOM = document.querySelector(selector) !== null;
		return hasDOM || hasState || Date.now() >= deadline;
	}`, feedID, SelectorFeedDetailReady, time.Now().Add(10*time.Second).UnixMilli())); err != nil {
		return nil, fmt.Errorf("等待笔记详情加载失败: %w", err)
	}

	deadline := time.Now().Add(initialCommentStateTimeout)
	var lastErr error

	for {
		response, err := ExtractFeedDetailFromDOM(ctx, page, counter, feedID)
		if err != nil {
			lastErr = err
			if IsFatalRendererError(err) {
				return nil, err
			}
			if errors.Is(err, ErrDetailIdentityConflict) {
				return nil, err
			}
			response, err = readFeedDetailState(ctx, page, counter, feedID)
			if err != nil {
				if IsFatalRendererError(err) {
					return nil, err
				}
				lastErr = err
			}
		}

		// A non-zero displayed count with an empty list is a transient state while
		// the web client hydrates its comments ref. Do not return that incomplete
		// snapshot as a successful result. A genuinely empty or unavailable list
		// still returns after the short bounded wait.
		if response != nil && (!shouldWaitForInitialComments(response) || time.Now().After(deadline)) {
			if response.Note.NoteID != "" && response.Note.NoteID != feedID {
				return nil, ErrDetailIdentityConflict
			}
			return response, nil
		}
		if time.Now().After(deadline) && lastErr != nil {
			return nil, lastErr
		}

		if response != nil {
			logrus.Debugf("评论 DOM 尚未就绪: note=%s, reported=%s", feedID, response.Note.InteractInfo.CommentCount)
		}
		if err := page.Sleep(commentPollInterval); err != nil {
			return nil, err
		}
	}
}

// readFeedDetailState normalizes Vue refs before serializing the state. The
// site has used both direct values and ref wrappers (value/_value) for
// noteDetailMap and comments. json.Unmarshal silently turns a wrapped comments
// value into an empty CommentList, so unwrapping must happen in the page.
func readFeedDetailState(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string) (*FeedDetailResponse, error) {
	var response *FeedDetailResponse
	err := retry.Do(
		func() error {
			var err error
			response, err = readFeedDetailStateOnce(ctx, page, counter, feedID)
			return err
		},
		retry.Attempts(3),
		retry.Delay(200*time.Millisecond),
		retry.MaxJitter(300*time.Millisecond),
		retry.RetryIf(func(err error) bool { return !IsFatalRendererError(err) }),
	)
	if err != nil {
		return nil, err
	}
	return response, nil
}

func readFeedDetailStateOnce(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string) (*FeedDetailResponse, error) {
	result, err := evalJS(ctx, counter, page, `(feedID) => {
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

		// JSON.stringify invokes getters and proxy traps. Its replacer also sees
		// nested refs which are not covered by unwrapping just note/comments.
		// Parsing the JSON result makes the evaluated value a plain, deep snapshot
		// before it crosses the Go/CDP boundary.
		const snapshot = (value) => {
			const json = JSON.stringify(unwrapRef(value), (_key, nested) => unwrapRef(nested));
			return json === undefined ? undefined : JSON.parse(json);
		};

		const state = window.__INITIAL_STATE__;
		const noteState = unwrapRef(state?.note);
		const noteDetailMap = unwrapRef(noteState?.noteDetailMap);
		const detail = unwrapRef(noteDetailMap?.[feedID]);
		if (!detail) return "";

		// 互动状态必须能被确认为严格 boolean，否则整体 unknown（fail-closed）。
		// 缺失的 interactInfo 若直接落到 Go 端的 bool 零值，会被伪装成"未点赞/未收藏"。
		const interactInfo = unwrapRef(detail.note?.interactInfo);
		if (!interactInfo ||
			typeof interactInfo.liked !== "boolean" ||
			typeof interactInfo.collected !== "boolean") {
			return "";
		}

		return JSON.stringify(snapshot({
			note: detail.note,
			comments: detail.comments,
		}));
	}`, feedID)
	if err != nil {
		return nil, fmt.Errorf("提取Feed详情失败: %w", err)
	}
	if result == nil || result.Value.Str() == "" {
		return nil, xerrors.ErrNoFeedDetail
	}

	var noteDetail struct {
		Note     FeedDetail  `json:"note"`
		Comments CommentList `json:"comments"`
	}
	if err := json.Unmarshal([]byte(result.Value.Str()), &noteDetail); err != nil {
		return nil, fmt.Errorf("failed to unmarshal feed detail: %w", err)
	}

	return &FeedDetailResponse{Note: noteDetail.Note, Comments: noteDetail.Comments}, nil
}

func shouldWaitForInitialComments(response *FeedDetailResponse) bool {
	if len(response.Comments.List) != 0 {
		return false
	}
	commentCount, err := strconv.Atoi(strings.TrimSpace(response.Note.InteractInfo.CommentCount))
	return err == nil && commentCount > 0
}

func makeFeedDetailURL(feedID, xsecToken string) string {
	return fmt.Sprintf("https://www.xiaohongshu.com/explore/%s?xsec_token=%s&xsec_source=pc_feed", feedID, xsecToken)
}

func validateFeedAccessArgs(feedID, xsecToken string) error {
	if strings.TrimSpace(feedID) == "" {
		return fmt.Errorf("缺少feed_id参数")
	}
	if strings.TrimSpace(xsecToken) == "" {
		return fmt.Errorf("缺少xsec_token参数")
	}
	return nil
}
