package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod/lib/proto"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
	"github.com/xpzouying/xiaohongshu-mcp/cookies"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/downloader"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/ratelimit"
	"github.com/xpzouying/xiaohongshu-mcp/pkg/xhsutil"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

// XiaohongshuService 小红书业务服务
type XiaohongshuService struct {
	browserManager *browser.Manager
	actionState    *xiaohongshu.ActionStateStore
	browseSessions *xiaohongshu.BrowseSessionManager
	rateLimiter    *ratelimit.Limiter

	commentCursors   sync.Map
	commentCursorTTL time.Duration
	commentReplays   sync.Map
	feedCursors      sync.Map
	feedCursorTTL    time.Duration
	commentCursorGen int64
	commentReplayGen int64
	feedCursorGen    int64
	cursorGuardMu    sync.Mutex
	cursorGuardMap   map[string]*cursorGuardEntry

	loginQRMu         sync.Mutex
	loginQR           *loginQrcodeSession
	loginQRGeneration uint64
	loginQRBlocked    bool

	identityMu            sync.Mutex
	identityCheckedAt     time.Time
	identityCheckInterval time.Duration

	createSessionMu        sync.Mutex
	createSessionGate      chan struct{}
	createSessionClosing   bool
	createSessionClosingCh chan struct{}
	createSessionCancel    context.CancelFunc
	loginCookieSave        cookieSaveGate
}

var errBrowseSessionServiceClosing = errors.New("browse session service is closing")

func NewXiaohongshuService() (*XiaohongshuService, error) {
	actionState, err := xiaohongshu.DefaultActionStateStore(
		configs.Username,
		cookies.GetCookiesFilePath(),
	)
	if err != nil {
		return nil, fmt.Errorf("初始化风控状态存储失败: %w", err)
	}
	return &XiaohongshuService{
		browserManager: browser.NewManager(
			newBrowser,
			browser.WithIdleTimeout(configs.GetBrowserIdleTimeout()),
			browser.WithSessionIdleGrace(configs.GetBrowserSessionIdleGrace()),
		),
		actionState:           actionState,
		browseSessions:        xiaohongshu.NewBrowseSessionManager(xiaohongshu.DefaultBrowseSessionTimeout),
		commentCursorTTL:      15 * time.Minute,
		feedCursorTTL:         5 * time.Minute,
		cursorGuardMap:        make(map[string]*cursorGuardEntry),
		identityCheckInterval: configs.IdentityCheckInterval(),
	}, nil
}

func (s *XiaohongshuService) SetRateLimiter(limiter *ratelimit.Limiter) {
	s.rateLimiter = limiter
}

func (s *XiaohongshuService) setCommentCursor(id string, cursor *xiaohongshu.CommentCursor, scope replayScope) {
	id = strings.TrimSpace(id)
	if id == "" || cursor == nil {
		return
	}
	ttl := s.commentCursorTTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	gen := atomic.AddInt64(&s.commentCursorGen, 1)
	entry := &commentCursorEntry{Cursor: cursor, Generation: gen, Scope: scope}
	s.commentCursors.Store(id, entry)
	time.AfterFunc(ttl, func() {
		s.expireCommentCursor(id, gen)
	})
}

func (s *XiaohongshuService) expireCommentCursor(id string, generation int64) {
	value, ok := s.commentCursors.Load(id)
	if !ok {
		return
	}
	entry, ok := value.(*commentCursorEntry)
	if ok && entry != nil && entry.Generation == generation {
		s.commentCursors.CompareAndDelete(id, entry)
	}
}

func normalizeMaxItems(maxItems int) int {
	if maxItems <= 0 {
		return 20
	}
	return maxItems
}

func normalizeScopeSpeed(speed string) string {
	if speed != "slow" && speed != "normal" && speed != "fast" {
		return xiaohongshu.DefaultCommentLoadConfig().ScrollSpeed
	}
	return speed
}

func scopeMatch(a, b replayScope) bool {
	if a.EntryType != b.EntryType {
		return false
	}
	if a.SessionID != b.SessionID {
		return false
	}
	if a.FeedID != b.FeedID {
		return false
	}
	if a.MaxItems != b.MaxItems {
		return false
	}
	if a.ClickMoreReplies != b.ClickMoreReplies {
		return false
	}
	if a.MaxRepliesThreshold != b.MaxRepliesThreshold {
		return false
	}
	if a.ScrollSpeed != b.ScrollSpeed {
		return false
	}
	if a.XsecDigest != b.XsecDigest {
		return false
	}
	return true
}

func (s *XiaohongshuService) getCommentCursor(id string, expected replayScope) (*xiaohongshu.CommentCursor, error) {
	id = strings.TrimSpace(id)
	value, ok := s.commentCursors.Load(id)
	if !ok {
		return nil, fmt.Errorf("cursor expired, please start a new session")
	}
	entry, ok := value.(*commentCursorEntry)
	if !ok || entry == nil || entry.Cursor == nil {
		return nil, fmt.Errorf("cursor expired, please start a new session")
	}
	if !scopeMatch(entry.Scope, expected) {
		return nil, fmt.Errorf("cursor scope mismatch")
	}
	gen := atomic.AddInt64(&s.commentCursorGen, 1)
	newEntry := &commentCursorEntry{Cursor: entry.Cursor, Generation: gen, Scope: entry.Scope}
	if !s.commentCursors.CompareAndSwap(id, entry, newEntry) {
		return nil, fmt.Errorf("cursor consumed or expired")
	}
	ttl := s.commentCursorTTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	time.AfterFunc(ttl, func() {
		s.expireCommentCursor(id, gen)
	})
	return entry.Cursor, nil
}

type cursorGuardEntry struct {
	mu   sync.Mutex
	refs int
}

func (s *XiaohongshuService) withCursorGuard(cursorID string, scope replayScope, fn func(*xiaohongshu.CommentCursor) (*FeedDetailResponse, error)) (*FeedDetailResponse, error) {
	cursorID = strings.TrimSpace(cursorID)
	if cursorID == "" {
		return fn(nil)
	}

	s.cursorGuardMu.Lock()
	entry, ok := s.cursorGuardMap[cursorID]
	if !ok {
		entry = &cursorGuardEntry{}
		s.cursorGuardMap[cursorID] = entry
	}
	entry.refs++
	s.cursorGuardMu.Unlock()

	entry.mu.Lock()
	defer func() {
		entry.mu.Unlock()

		s.cursorGuardMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			if current, ok := s.cursorGuardMap[cursorID]; ok && current == entry {
				delete(s.cursorGuardMap, cursorID)
			}
		}
		s.cursorGuardMu.Unlock()
	}()

	if cached, ok := s.getCommentReplay(cursorID, scope); ok {
		return cached, nil
	}
	cursor, err := s.getCommentCursor(cursorID, scope)
	if err != nil {
		return nil, err
	}
	return fn(cursor)
}

func (s *XiaohongshuService) delCommentCursor(id string) {
	s.commentCursors.Delete(strings.TrimSpace(id))
}

func (s *XiaohongshuService) getCommentReplay(cursorID string, scope replayScope) (*FeedDetailResponse, bool) {
	cursorID = strings.TrimSpace(cursorID)
	if cursorID == "" {
		return nil, false
	}
	value, ok := s.commentReplays.Load(cursorID)
	if !ok {
		return nil, false
	}
	entry, ok := value.(*commentReplayEntry)
	if !ok || entry == nil {
		return nil, false
	}
	if time.Since(entry.CreatedAt) > 2*time.Minute {
		s.commentReplays.CompareAndDelete(cursorID, entry)
		return nil, false
	}
	if entry.Scope.EntryType != scope.EntryType {
		return nil, false
	}
	if scope.SessionID != "" && entry.Scope.SessionID != scope.SessionID {
		return nil, false
	}
	if entry.Scope.FeedID != scope.FeedID || entry.Scope.MaxItems != scope.MaxItems {
		return nil, false
	}
	if entry.Scope.ClickMoreReplies != scope.ClickMoreReplies ||
		entry.Scope.MaxRepliesThreshold != scope.MaxRepliesThreshold ||
		entry.Scope.ScrollSpeed != scope.ScrollSpeed {
		return nil, false
	}
	if entry.Scope.XsecDigest != scope.XsecDigest {
		return nil, false
	}
	return deepCopyFinalResult(entry.Detail), true
}

func (s *XiaohongshuService) commitCommentBatchResult(
	feedID, cursorID string,
	inputCursor *xiaohongshu.CommentCursor,
	detail *xiaohongshu.FeedDetailResponse,
	nextCursor *xiaohongshu.CommentCursor,
	hasMore bool,
	seenCount int,
	network []xiaohongshu.NetworkCaptureEntry,
	scope replayScope,
) (*FeedDetailResponse, error) {
	cursorID = strings.TrimSpace(cursorID)
	if hasMore && (detail == nil || len(detail.Comments.List) == 0) {
		return nil, fmt.Errorf("校验失败: hasMore=true 但评论列表为空")
	}

	if hasMore {
		if nextCursor == nil {
			return nil, fmt.Errorf("校验失败: hasMore=true 但 nextCursor 为空")
		}
		if nextCursor.FeedID != "" && nextCursor.FeedID != feedID {
			return nil, fmt.Errorf("校验失败: nextCursor feed_id 不匹配")
		}
		inputCount := xiaohongshu.CommentCursorEffectiveSeenCount(inputCursor)
		nextCount := xiaohongshu.CommentCursorEffectiveSeenCount(nextCursor)
		if !xiaohongshu.CommentCursorHasProgress(inputCursor, nextCursor) {
			return nil, fmt.Errorf("校验失败: nextCursor.ReturnedIDs 未保留全部输入有效 ID 并严格增长 (input=%d, output=%d)", inputCount, nextCount)
		}
	}

	nextCursorID := ""
	if hasMore && nextCursor != nil {
		nextCursorID = fmt.Sprintf("cc_%s_%d", feedID, time.Now().UnixNano())
	}

	detail.Comments.Cursor = nextCursorID
	detail.Comments.HasMore = hasMore
	if nextCursor != nil {
		detail.Comments.SeenCount = xiaohongshu.CommentCursorEffectiveSeenCount(nextCursor)
	} else if seenCount > 0 {
		detail.Comments.SeenCount = seenCount
	}
	if detail.Comments.List == nil {
		detail.Comments.List = []xiaohongshu.Comment{}
	}

	result := &FeedDetailResponse{FeedID: feedID, Data: detail, Network: network}
	var replaySnapshot *FeedDetailResponse
	if cursorID != "" {
		replaySnapshot = deepCopyFinalResult(result)
	}

	if nextCursorID != "" {
		s.setCommentCursor(nextCursorID, nextCursor, scope)
	}

	if cursorID != "" {
		gen := atomic.AddInt64(&s.commentReplayGen, 1)
		replayEntry := &commentReplayEntry{
			Detail:     replaySnapshot,
			CreatedAt:  time.Now(),
			Generation: gen,
			Scope:      scope,
		}
		s.commentReplays.Store(cursorID, replayEntry)
		time.AfterFunc(2*time.Minute, func() {
			s.expireCommentReplay(cursorID, gen)
		})
		s.delCommentCursor(cursorID)
	}

	return result, nil
}

func (s *XiaohongshuService) expireCommentReplay(id string, generation int64) {
	value, ok := s.commentReplays.Load(id)
	if !ok {
		return
	}
	entry, ok := value.(*commentReplayEntry)
	if ok && entry != nil && entry.Generation == generation {
		s.commentReplays.CompareAndDelete(id, entry)
	}
}

func (s *XiaohongshuService) setFeedCursor(id string, entry feedCursorEntry) {
	if strings.TrimSpace(id) == "" {
		return
	}
	ttl := s.feedCursorTTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	entry.Generation = atomic.AddInt64(&s.feedCursorGen, 1)
	s.feedCursors.Store(id, entry)
	generation := entry.Generation
	time.AfterFunc(ttl, func() {
		if value, ok := s.feedCursors.Load(id); ok {
			if e, ok := value.(feedCursorEntry); ok && e.Generation == generation {
				s.feedCursors.CompareAndDelete(id, value)
			}
		}
	})
}

func (s *XiaohongshuService) getFeedCursor(id string) (feedCursorEntry, bool) {
	value, ok := s.feedCursors.Load(strings.TrimSpace(id))
	if !ok {
		return feedCursorEntry{}, false
	}
	entry, ok := value.(feedCursorEntry)
	return entry, ok
}

func (s *XiaohongshuService) delFeedCursor(id string) {
	s.feedCursors.Delete(strings.TrimSpace(id))
}

// loadFeedCursor 读取并校验 feed cursor；空 cursor 返回 nil，返回 clone 不暴露存储对象。
func (s *XiaohongshuService) loadFeedCursor(cursorID, sessionID, queryKey string) (*xiaohongshu.FeedCursor, error) {
	if cursorID == "" {
		return nil, nil
	}
	entry, ok := s.getFeedCursor(cursorID)
	if !ok {
		return nil, fmt.Errorf("feed cursor 不存在或已过期")
	}
	if err := entry.Validate(sessionID, queryKey); err != nil {
		return nil, err
	}
	return cloneFeedCursor(entry.Cursor), nil
}

// commitFeedCursor 成功完成页面批次后消费旧 cursor 并保存新 cursor。
// 返回新 cursor ID 与已见数量；seenCount 取 next.ReturnedIDs（即使 hasMore=false 也保持现状）。
func (s *XiaohongshuService) commitFeedCursor(oldCursorID, sessionID, queryKey string, next *xiaohongshu.FeedCursor, hasMore bool) (string, int) {
	nextCursorID := ""
	if hasMore && next != nil {
		nextCursorID = fmt.Sprintf("fc_%s_%d", sessionID, time.Now().UnixNano())
		s.setFeedCursor(nextCursorID, feedCursorEntry{SessionID: sessionID, QueryKey: queryKey, Cursor: next})
	}
	if oldCursorID != "" {
		s.delFeedCursor(oldCursorID)
	}
	seenCount := 0
	if next != nil {
		seenCount = len(next.ReturnedIDs)
	}
	return nextCursorID, seenCount
}

func (s *XiaohongshuService) startReadNetworkCapture(page *hrod.Page) *xiaohongshu.NetworkCapture {
	if !configs.UseNetworkCapture() {
		return nil
	}
	return xiaohongshu.StartNetworkCapture(page, xiaohongshu.NetworkCaptureOptions{})
}

func stopReadNetworkCapture(capture *xiaohongshu.NetworkCapture) []xiaohongshu.NetworkCaptureEntry {
	if capture == nil {
		return nil
	}
	return capture.Stop()
}

type PublishRequest struct {
	Title        string   `json:"title" binding:"required"`
	Content      string   `json:"content" binding:"required"`
	Images       []string `json:"images" binding:"required,min=1"`
	Tags         []string `json:"tags,omitempty"`
	ScheduleAt   string   `json:"schedule_at,omitempty"` // 定时发布时间，ISO8601格式，为空则立即发布
	IsOriginal   bool     `json:"is_original,omitempty"` // 是否声明原创
	Visibility   string   `json:"visibility,omitempty"`  // 可见范围: "公开可见"(默认), "仅自己可见", "仅互关好友可见"
	Products     []string `json:"products,omitempty"`    // 商品关键词列表，用于绑定带货商品
	ConfirmToken string   `json:"confirm_token,omitempty"`
}

type LoginStatusResponse struct {
	IsLoggedIn bool   `json:"is_logged_in"`
	Pending    bool   `json:"pending,omitempty"`
	Username   string `json:"username,omitempty"` // 当前登录账号的昵称
	UserID     string `json:"user_id,omitempty"`  // 用户唯一标识（个人主页 URL 中的 ID）
}

type LoginQrcodeResponse struct {
	Timeout    string `json:"timeout"`
	IsLoggedIn bool   `json:"is_logged_in"`
	Img        string `json:"img,omitempty"`
}

type PublishResponse struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Images  int    `json:"images"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type PublishVideoRequest struct {
	Title        string   `json:"title" binding:"required"`
	Content      string   `json:"content" binding:"required"`
	Video        string   `json:"video" binding:"required"`
	Tags         []string `json:"tags,omitempty"`
	ScheduleAt   string   `json:"schedule_at,omitempty"` // 定时发布时间，ISO8601格式，为空则立即发布
	Visibility   string   `json:"visibility,omitempty"`  // 可见范围: "公开可见"(默认), "仅自己可见", "仅互关好友可见"
	Products     []string `json:"products,omitempty"`    // 商品关键词列表，用于绑定带货商品
	ConfirmToken string   `json:"confirm_token,omitempty"`
}

type PublishVideoResponse struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Video   string `json:"video"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

func publishOutcome(err error) (status, message string, failure error) {
	var unconfirmed *xiaohongshu.PublishUnconfirmedError
	if errors.As(err, &unconfirmed) {
		return "unconfirmed", xiaohongshu.PublishUnconfirmedGuidance, nil
	}
	if err != nil {
		return "", "", err
	}
	return "发布完成", "发布成功", nil
}

type FeedsListResponse struct {
	Feeds     []xiaohongshu.Feed                `json:"feeds"`
	AIChat    *xiaohongshu.AIChatReply          `json:"ai_chat,omitempty"`
	Count     int                               `json:"count"`
	Cursor    string                            `json:"cursor,omitempty"`
	HasMore   bool                              `json:"has_more"`
	SeenCount int                               `json:"seen_count"`
	Network   []xiaohongshu.NetworkCaptureEntry `json:"network,omitempty"`
}

type commentCursorEntry struct {
	Cursor     *xiaohongshu.CommentCursor
	Generation int64
	Scope      replayScope
}

type replayScope struct {
	EntryType           string
	SessionID           string
	FeedID              string
	MaxItems            int
	ClickMoreReplies    bool
	MaxRepliesThreshold int
	ScrollSpeed         string
	XsecDigest          string
}

func xsecDigest(token string) string {
	if token == "" {
		return ""
	}
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

type commentReplayEntry struct {
	Detail     *FeedDetailResponse
	CreatedAt  time.Time
	Generation int64
	Scope      replayScope
}

func deepCopyCommentList(src []xiaohongshu.Comment) []xiaohongshu.Comment {
	if src == nil {
		return nil
	}
	dst := make([]xiaohongshu.Comment, len(src))
	for i := range src {
		dst[i] = src[i]
		dst[i].SubComments = deepCopyCommentList(src[i].SubComments)
		if src[i].ShowTags != nil {
			dst[i].ShowTags = make([]string, len(src[i].ShowTags))
			copy(dst[i].ShowTags, src[i].ShowTags)
		}
	}
	return dst
}

func deepCopyFeedDetailResponse(src *xiaohongshu.FeedDetailResponse) *xiaohongshu.FeedDetailResponse {
	if src == nil {
		return nil
	}
	noteCopy := src.Note
	if src.Note.ImageList != nil {
		noteCopy.ImageList = make([]xiaohongshu.DetailImageInfo, len(src.Note.ImageList))
		copy(noteCopy.ImageList, src.Note.ImageList)
	}
	return &xiaohongshu.FeedDetailResponse{
		Note: noteCopy,
		Comments: xiaohongshu.CommentList{
			List:             deepCopyCommentList(src.Comments.List),
			Cursor:           src.Comments.Cursor,
			HasMore:          src.Comments.HasMore,
			TotalItems:       src.Comments.TotalItems,
			SeenCount:        src.Comments.SeenCount,
			Complete:         src.Comments.Complete,
			IncompleteReason: src.Comments.IncompleteReason,
		},
	}
}

func deepCopyFinalResult(src *FeedDetailResponse) *FeedDetailResponse {
	if src == nil {
		return nil
	}
	var dataCopy *xiaohongshu.FeedDetailResponse
	if fdr, ok := src.Data.(*xiaohongshu.FeedDetailResponse); ok {
		dataCopy = deepCopyFeedDetailResponse(fdr)
	}
	network := append([]xiaohongshu.NetworkCaptureEntry(nil), src.Network...)
	return &FeedDetailResponse{
		FeedID:  src.FeedID,
		Data:    dataCopy,
		Network: network,
	}
}

type feedCursorEntry struct {
	SessionID  string
	QueryKey   string
	Cursor     *xiaohongshu.FeedCursor
	Generation int64
}

func cloneFeedCursor(cursor *xiaohongshu.FeedCursor) *xiaohongshu.FeedCursor {
	if cursor == nil {
		return nil
	}
	cloned := *cursor
	cloned.ReturnedIDs = append([]string(nil), cursor.ReturnedIDs...)
	return &cloned
}

func (e feedCursorEntry) Validate(sessionID, queryKey string) error {
	if e.SessionID != sessionID || e.QueryKey != queryKey {
		return fmt.Errorf("feed cursor 与当前 session 或查询不匹配")
	}
	return nil
}

func feedQueryKey(kind, keyword string, filters []xiaohongshu.FilterOption) (string, error) {
	data, err := json.Marshal(filters)
	if err != nil {
		return "", err
	}
	return kind + ":" + strings.TrimSpace(keyword) + ":" + string(data), nil
}

type UserProfileResponse struct {
	UserBasicInfo xiaohongshu.UserBasicInfo      `json:"userBasicInfo"`
	Interactions  []xiaohongshu.UserInteractions `json:"interactions"`
	Feeds         []xiaohongshu.Feed             `json:"feeds"`
}

func (s *XiaohongshuService) DeleteCookies(ctx context.Context) error {
	defer s.resumeLoginQrcode()
	if err := s.stopLoginWork(ctx); err != nil {
		return err
	}
	if err := s.browserManager.Reset(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	cookiePath := cookies.GetCookiesFilePath()
	cookieLoader := cookies.NewLoadCookie(cookiePath)
	if err := cookieLoader.DeleteCookies(); err != nil {
		return err
	}
	s.loginCookieSave.reset()
	if s.actionState != nil {
		if err := s.actionState.ClearIdentity(); err != nil {
			logrus.Warnf("clear browser identity metadata failed: %v", err)
		}
	}
	return nil
}

func (s *XiaohongshuService) CheckLoginStatus(ctx context.Context) (result *LoginStatusResponse, err error) {
	// 待扫码期间二维码 worker 独占浏览器和页面；这里不能导航或读取同一页面。
	// 返回待确认状态，避免 CheckLoginStatus 与扫码轮询竞争页面。
	if s.liveLoginQrcode() != nil {
		return &LoginStatusResponse{Pending: true}, nil
	}

	page, err := s.acquirePageFor(ctx, "check_login_status")
	if err != nil {
		return nil, fmt.Errorf("acquire login page: %w", err)
	}
	defer func() {
		if releaseErr := s.browserManager.ReleaseContext(context.WithoutCancel(ctx), page); releaseErr != nil {
			result, err = nil, errors.Join(err, fmt.Errorf("release login page: %w", releaseErr))
		}
	}()

	if err := prepareLoginPage(ctx, page.Rod.Context(ctx)); err != nil {
		return nil, err
	}
	loginAction := xiaohongshu.NewLogin(page)
	isLoggedIn, user, err := loginAction.LoginStatusWithUser(ctx, true)
	if err != nil {
		return nil, err
	}

	response := &LoginStatusResponse{
		IsLoggedIn: isLoggedIn,
	}

	if isLoggedIn && user != nil {
		response.Username = user.Nickname
		response.UserID = user.UserID
	}

	return response, nil
}

func limitLoginCovers(page proto.Client) error {
	if _, configured := os.LookupEnv("XHS_BROWSER_BLOCK_URLS"); configured {
		return nil
	}
	if err := (proto.NetworkEnable{}).Call(page); err != nil {
		return err
	}
	return (proto.NetworkSetBlockedURLs{Urls: []string{"*://sns-webpic-*.xhscdn.com/*"}}).Call(page)
}

func limitBrowseSessionMedia(ctx context.Context, page proto.Client, sessionID string) (func() error, error) {
	if !configs.LowResourceProfile() {
		return nil, nil
	}
	if _, configured := os.LookupEnv("XHS_BROWSER_BLOCK_URLS"); configured {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	videos, err := configs.BrowseVideoHosts()
	if err != nil {
		return nil, err
	}
	images, err := configs.BrowseImageHosts()
	if err != nil {
		return nil, err
	}
	_, explicitImages := os.LookupEnv("XHS_BROWSE_IMAGE_HOSTS")
	temporary := !explicitImages && os.Getenv("XHS_EXPERIMENT_HOME_COVER_BLOCK") == "1"
	if !temporary && len(videos) == 0 && len(images) == 0 {
		return nil, nil
	}
	urls := make([]string, 0, len(videos)*2+len(images))
	for _, host := range videos {
		urls = append(urls, "https://"+host+"/*.mp4", "https://"+host+"/*.mp4?*")
	}
	for _, host := range images {
		urls = append(urls, "https://"+host+"/*")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := (proto.NetworkEnable{}).Call(page); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !temporary {
		return nil, (proto.NetworkSetBlockedURLs{Urls: urls}).Call(page)
	}
	set := func(params map[string]any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := page.Call(ctx, sessionID, "Network.setBlockedURLs", params)
		return err
	}
	restore := func() error { return set(map[string]any{"urls": urls}) }
	return restore, set(map[string]any{
		"urls": urls,
		"urlPatterns": []map[string]any{{
			"urlPattern": "https://sns-webpic-qc.xhscdn.com/*!nc_n_webp_mw_1",
			"block":      true,
		}},
	})
}

func prepareLoginPage(ctx context.Context, page proto.Client) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := (proto.EmulationSetDeviceMetricsOverride{
		Width:             1280,
		Height:            720,
		DeviceScaleFactor: 1,
		Mobile:            false,
	}).Call(page); err != nil && ctx.Err() == nil {
		logrus.WithError(err).Warn("login viewport setup unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := limitLoginCovers(page); err != nil && ctx.Err() == nil {
		logrus.WithError(err).Warn("login cover filtering unavailable")
	}
	return ctx.Err()
}

type loginQrcodeSession struct {
	img        string
	expiresAt  time.Time
	page       *hrod.Page
	cancel     context.CancelFunc
	done       chan struct{}
	refresh    chan xiaohongshu.LoginQrcodeRefreshRequest
	generation uint64
	cleanupErr error
}

var errCookieSaveInProgress, errCookieSaveFailed = errors.New("cookie save already in progress"), errors.New("cookie save stage failed")
var errLoginQrcodeCleanup = errors.New("login qrcode page cleanup failed")

type cookieSaveGate struct {
	mu        sync.Mutex
	done      chan struct{}
	succeeded bool
}

func (g *cookieSaveGate) run(save func() error) error {
	g.mu.Lock()
	if g.succeeded {
		g.mu.Unlock()
		return nil
	}
	if g.done != nil {
		g.mu.Unlock()
		return errCookieSaveInProgress
	}
	done := make(chan struct{})
	g.done = done
	g.mu.Unlock()
	err := save()
	g.mu.Lock()
	g.done = nil
	if err == nil {
		g.succeeded = true
	}
	close(done)
	g.mu.Unlock()
	if err != nil {
		return errCookieSaveFailed
	}
	return nil
}

func waitDone(ctx context.Context, done <-chan struct{}) error {
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func closeDetachedPage(closePage func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return closePage(ctx)
}

func (s *XiaohongshuService) stopLoginWork(ctx context.Context) error {
	if err := s.cancelPendingLoginQrcode(ctx); err != nil {
		return err
	}
	return s.loginCookieSave.wait(ctx)
}

func (g *cookieSaveGate) wait(ctx context.Context) error {
	g.mu.Lock()
	done := g.done
	g.mu.Unlock()
	return waitDone(ctx, done)
}
func (g *cookieSaveGate) reset() {
	g.mu.Lock()
	g.succeeded = false
	g.mu.Unlock()
}
func (s *XiaohongshuService) saveAuthenticatedCookies(ctx context.Context, session *loginQrcodeSession) error {
	if !s.currentLoginQrcode(session) {
		return errCookieSaveFailed
	}
	if _, err := xiaohongshu.NewLogin(session.page).CurrentUser(ctx); err != nil {
		return errCookieSaveFailed
	}
	return s.loginCookieSave.run(func() error {
		if !s.currentLoginQrcode(session) {
			return errCookieSaveFailed
		}
		return saveCookies(ctx, session.page)
	})
}

const loginQrcodeTimeout = 4 * time.Minute

func (s *XiaohongshuService) liveLoginQrcode() *loginQrcodeSession {
	s.loginQRMu.Lock()
	defer s.loginQRMu.Unlock()
	return s.loginQR
}

func (s *XiaohongshuService) currentLoginQrcode(session *loginQrcodeSession) bool {
	s.loginQRMu.Lock()
	defer s.loginQRMu.Unlock()
	return session != nil && s.loginQR == session && s.loginQRGeneration == session.generation
}

func (s *XiaohongshuService) currentLoginQrcodeGeneration(generation uint64) bool {
	s.loginQRMu.Lock()
	defer s.loginQRMu.Unlock()
	return !s.loginQRBlocked && s.loginQRGeneration == generation
}

func (s *XiaohongshuService) takeLoginQrcode(session *loginQrcodeSession) bool {
	s.loginQRMu.Lock()
	defer s.loginQRMu.Unlock()
	if s.loginQR == nil || (session != nil && s.loginQR != session) {
		return false
	}
	s.loginQR = nil
	s.loginQRGeneration++
	return true
}

func (s *XiaohongshuService) cancelPendingLoginQrcode(ctx context.Context) error {
	s.loginQRMu.Lock()
	s.loginQRGeneration++
	s.loginQRBlocked = true
	session := s.loginQR
	s.loginQR = nil
	s.loginQRMu.Unlock()
	if session == nil {
		return nil
	}
	if session.cancel != nil {
		session.cancel()
	}
	if err := waitDone(ctx, session.done); err != nil {
		return err
	}
	return session.cleanupErr
}

func (s *XiaohongshuService) resumeLoginQrcode() {
	s.loginQRMu.Lock()
	s.loginQRBlocked = false
	s.loginQRMu.Unlock()
}

func (s *XiaohongshuService) reuseLoginQrcode(ctx context.Context, session *loginQrcodeSession) (*LoginQrcodeResponse, error) {
	check := func() (time.Duration, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		remaining := time.Until(session.expiresAt).Round(time.Second)
		if remaining <= 0 {
			if s.takeLoginQrcode(session) && session.cancel != nil {
				session.cancel()
			}
			return 0, errors.New("login qrcode expired; retry")
		}
		if !s.currentLoginQrcode(session) {
			return 0, errors.New("login qrcode session changed; retry")
		}
		return remaining, nil
	}
	remaining, err := check()
	if err != nil {
		return nil, err
	}
	if session.refresh == nil {
		return nil, errors.New("login qrcode refresh unavailable; retry")
	}
	result := make(chan string, 1)
	request := xiaohongshu.LoginQrcodeRefreshRequest{Result: result}
	select {
	case session.refresh <- request:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-session.done:
		return nil, errors.New("login qrcode session ended; retry")
	}
	var image string
	select {
	case image = <-result:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-session.done:
		return nil, errors.New("login qrcode session ended; retry")
	}
	remaining, err = check()
	if err != nil {
		return nil, err
	}
	if image == "" {
		return nil, errors.New("login qrcode not visible; retry")
	}
	return &LoginQrcodeResponse{Timeout: remaining.String(), Img: image, IsLoggedIn: false}, nil
}

func (s *XiaohongshuService) GetLoginQrcode(ctx context.Context) (*LoginQrcodeResponse, error) {
	s.loginQRMu.Lock()
	session := s.loginQR
	if session == nil {
		s.loginQRGeneration++
	}
	generation := s.loginQRGeneration
	blocked := s.loginQRBlocked
	s.loginQRMu.Unlock()
	if blocked {
		return nil, errors.New("login qrcode lifecycle is stopping; retry")
	}
	if session != nil {
		return s.reuseLoginQrcode(ctx, session)
	}

	page, err := s.acquirePageFor(ctx, "login_qrcode")
	if err != nil {
		return nil, err
	}

	if err := prepareLoginPage(ctx, page.Rod.Context(ctx)); err != nil {
		s.browserManager.Release(page)
		return nil, err
	}

	loginAction := xiaohongshu.NewLogin(page)
	img, loggedIn, err := loginAction.FetchQrcodeImageOnPage(ctx, true)
	if err != nil {
		s.browserManager.Release(page)
		return nil, err
	}
	if loggedIn {
		s.browserManager.Release(page)
		if !s.currentLoginQrcodeGeneration(generation) {
			return nil, errors.New("login qrcode session changed; retry")
		}
		return &LoginQrcodeResponse{Timeout: "0s", IsLoggedIn: true}, nil
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), loginQrcodeTimeout)
	session = &loginQrcodeSession{
		img:        img,
		expiresAt:  time.Now().Add(loginQrcodeTimeout),
		page:       page,
		cancel:     cancel,
		done:       make(chan struct{}),
		refresh:    make(chan xiaohongshu.LoginQrcodeRefreshRequest),
		generation: generation,
	}
	s.loginQRMu.Lock()
	if s.loginQRBlocked || s.loginQRGeneration != generation || s.loginQR != nil {
		s.loginQRMu.Unlock()
		cancel()
		s.browserManager.Release(page)
		return nil, errors.New("login qrcode session changed; retry")
	}
	s.loginQR = session
	s.loginQRMu.Unlock()
	go s.waitLoginQrcode(waitCtx, session)

	return &LoginQrcodeResponse{
		Timeout: loginQrcodeTimeout.String(),
		Img:     img,
	}, nil
}

func (s *XiaohongshuService) waitLoginQrcode(ctx context.Context, session *loginQrcodeSession) {
	probeSummary := xiaohongshu.LoginProbeSummary{Signal: "no_signal"}
	exitReason := "worker_exit"
	defer func() {
		logLoginQrcodeExit(exitReason, probeSummary)
	}()
	defer func() {
		if recover() != nil {
			exitReason = "panic"
		}
	}()
	defer func() {
		defer close(session.done)
		s.takeLoginQrcode(session)
		if err := closeDetachedPage(func(cleanupCtx context.Context) error {
			return s.browserManager.ReleaseAndCloseContext(cleanupCtx, session.page)
		}); err != nil {
			session.cleanupErr = errLoginQrcodeCleanup
			logrus.Warn("login qrcode page cleanup failed")
		}
	}()

	loggedIn, probeSummary, err := xiaohongshu.NewLogin(session.page).WaitForLoginWithDiagnosticsAndQrcodeRefresh(ctx, session.refresh)
	if err != nil {
		exitReason = loginQrcodeExitReason(ctx, err, probeSummary)
		return
	}
	if !loggedIn {
		exitReason = "not_confirmed"
		return
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if err := s.saveAuthenticatedCookies(ctx, session); err == nil {
			exitReason = "authenticated"
			logrus.Info("扫码登录成功，已保存 cookies")
			return
		}
		if attempt < 3 {
			if err := session.page.Context(ctx).Sleep(500 * time.Millisecond); err != nil {
				exitReason = "save_interrupted"
				return
			}
		}
	}
	exitReason = "cookie_save_failed"
	logrus.Warn("扫码登录成功，但保存 cookies 阶段失败")
}

func loginQrcodeExitReason(ctx context.Context, err error, summary xiaohongshu.LoginProbeSummary) string {
	switch ctx.Err() {
	case context.DeadlineExceeded:
		return "deadline"
	case context.Canceled:
		return "canceled"
	}
	if err == nil {
		return "not_confirmed"
	}
	switch summary.Failure {
	case "surface_timeout", "risk_signal", "qrcode_expired", "probe_failed":
		return summary.Failure
	default:
		return "probe_failed"
	}
}

func loginQrcodeExitLevel(exitReason string) logrus.Level {
	switch exitReason {
	case "panic":
		return logrus.ErrorLevel
	case "authenticated", "canceled", "not_confirmed", "save_interrupted", "worker_exit":
		return logrus.InfoLevel
	default:
		return logrus.WarnLevel
	}
}

func logLoginQrcodeExit(exitReason string, probeSummary xiaohongshu.LoginProbeSummary) {
	var lastValidProbeAgeMS interface{}
	if !probeSummary.LastValidProbeAt.IsZero() {
		lastValidProbeAgeMS = time.Since(probeSummary.LastValidProbeAt).Milliseconds()
	}
	logger := logrus.WithFields(logrus.Fields{
		"exit_reason":             exitReason,
		"probe_signal":            probeSummary.Signal,
		"eval_timeout":            probeSummary.EvalTimedOut,
		"last_valid_probe_age_ms": lastValidProbeAgeMS,
	})
	switch loginQrcodeExitLevel(exitReason) {
	case logrus.ErrorLevel:
		logger.Error("扫码网页登录探测摘要")
	case logrus.WarnLevel:
		logger.Warn("扫码网页登录探测摘要")
	default:
		logger.Info("扫码网页登录探测摘要")
	}
}

// PublishContent 发布内容
func (s *XiaohongshuService) PublishContent(ctx context.Context, req *PublishRequest) (*PublishResponse, error) {
	// 验证标题长度（小红书限制：最大20个字）
	if xhsutil.CalcTitleLength(req.Title) > 20 {
		return nil, fmt.Errorf("标题长度超过限制")
	}

	// 处理图片：下载URL图片或使用本地路径
	imagePaths, err := s.processImages(req.Images)
	if err != nil {
		return nil, err
	}

	// 解析定时发布时间
	var scheduleTime *time.Time
	if req.ScheduleAt != "" {
		t, err := time.Parse(time.RFC3339, req.ScheduleAt)
		if err != nil {
			return nil, fmt.Errorf("定时发布时间格式错误，请使用 ISO8601 格式: %v", err)
		}

		// 校验定时发布时间范围：1小时至14天
		now := time.Now()
		minTime := now.Add(1 * time.Hour)
		maxTime := now.Add(14 * 24 * time.Hour)

		if t.Before(minTime) {
			return nil, fmt.Errorf("定时发布时间必须至少在1小时后，当前设置: %s，最早可选: %s",
				t.Format("2006-01-02 15:04"), minTime.Format("2006-01-02 15:04"))
		}
		if t.After(maxTime) {
			return nil, fmt.Errorf("定时发布时间不能超过14天，当前设置: %s，最晚可选: %s",
				t.Format("2006-01-02 15:04"), maxTime.Format("2006-01-02 15:04"))
		}

		scheduleTime = &t
		logrus.Infof("设置定时发布时间: %s", t.Format("2006-01-02 15:04"))
	}

	// 构建发布内容
	content := xiaohongshu.PublishImageContent{
		Title:        req.Title,
		Content:      req.Content,
		Tags:         req.Tags,
		ImagePaths:   imagePaths,
		ScheduleTime: scheduleTime,
		IsOriginal:   req.IsOriginal,
		Visibility:   req.Visibility,
		Products:     req.Products,
	}

	// 执行发布
	status, message, err := publishOutcome(s.publishContent(ctx, content))
	if err != nil {
		logrus.Errorf("发布内容失败: title=%s %v", content.Title, err)
		return nil, err
	}

	response := &PublishResponse{
		Title:   req.Title,
		Content: req.Content,
		Images:  len(imagePaths),
		Status:  status,
		Message: message,
	}

	return response, nil
}

// processImages 处理图片列表，支持URL下载和本地路径
func (s *XiaohongshuService) processImages(images []string) ([]string, error) {
	processor := downloader.NewImageProcessor()
	return processor.ProcessImages(images)
}

// publishContent 执行内容发布
func (s *XiaohongshuService) publishContent(ctx context.Context, content xiaohongshu.PublishImageContent) error {
	page, err := s.acquirePageFor(ctx, "publish")
	if err != nil {
		return err
	}
	defer s.browserManager.Release(page)

	action, err := xiaohongshu.NewPublishImageAction(page.Context(ctx))
	if err != nil {
		s.recordRiskFromPage(page, err)
		return err
	}

	// 执行发布
	if err := action.Publish(ctx, content); err != nil {
		s.recordRiskFromPage(page, err)
		return err
	}
	return nil
}

// PublishVideo 发布视频（本地文件）
func (s *XiaohongshuService) PublishVideo(ctx context.Context, req *PublishVideoRequest) (*PublishVideoResponse, error) {
	// 标题长度校验（小红书限制：最大20个字）
	if xhsutil.CalcTitleLength(req.Title) > 20 {
		return nil, fmt.Errorf("标题长度超过限制")
	}

	// 本地视频文件校验
	if req.Video == "" {
		return nil, fmt.Errorf("必须提供本地视频文件")
	}
	if _, err := os.Stat(req.Video); err != nil {
		return nil, fmt.Errorf("视频文件不存在或不可访问: %v", err)
	}

	// 解析定时发布时间
	var scheduleTime *time.Time
	if req.ScheduleAt != "" {
		t, err := time.Parse(time.RFC3339, req.ScheduleAt)
		if err != nil {
			return nil, fmt.Errorf("定时发布时间格式错误，请使用 ISO8601 格式: %v", err)
		}

		// 校验定时发布时间范围：1小时至14天
		now := time.Now()
		minTime := now.Add(1 * time.Hour)
		maxTime := now.Add(14 * 24 * time.Hour)

		if t.Before(minTime) {
			return nil, fmt.Errorf("定时发布时间必须至少在1小时后，当前设置: %s，最早可选: %s",
				t.Format("2006-01-02 15:04"), minTime.Format("2006-01-02 15:04"))
		}
		if t.After(maxTime) {
			return nil, fmt.Errorf("定时发布时间不能超过14天，当前设置: %s，最晚可选: %s",
				t.Format("2006-01-02 15:04"), maxTime.Format("2006-01-02 15:04"))
		}

		scheduleTime = &t
		logrus.Infof("设置定时发布时间: %s", t.Format("2006-01-02 15:04"))
	}

	// 构建发布内容
	content := xiaohongshu.PublishVideoContent{
		Title:        req.Title,
		Content:      req.Content,
		Tags:         req.Tags,
		VideoPath:    req.Video,
		ScheduleTime: scheduleTime,
		Visibility:   req.Visibility,
		Products:     req.Products,
	}

	// 执行发布
	status, message, err := publishOutcome(s.publishVideo(ctx, content))
	if err != nil {
		return nil, err
	}

	resp := &PublishVideoResponse{
		Title:   req.Title,
		Content: req.Content,
		Video:   req.Video,
		Status:  status,
		Message: message,
	}
	return resp, nil
}

// publishVideo 执行视频发布
func (s *XiaohongshuService) publishVideo(ctx context.Context, content xiaohongshu.PublishVideoContent) error {
	page, err := s.acquirePageFor(ctx, "publish")
	if err != nil {
		return err
	}
	defer s.browserManager.Release(page)

	action, err := xiaohongshu.NewPublishVideoAction(page.Context(ctx))
	if err != nil {
		s.recordRiskFromPage(page, err)
		return err
	}

	if err := action.PublishVideo(ctx, content); err != nil {
		s.recordRiskFromPage(page, err)
		return err
	}
	return nil
}

// ListFeeds 获取Feeds列表
func (s *XiaohongshuService) ListFeeds(ctx context.Context) (*FeedsListResponse, error) {
	page, err := s.acquirePageFor(ctx, "list_feeds")
	if err != nil {
		return nil, err
	}
	defer s.browserManager.Release(page)

	// 创建 Feeds 列表 action
	action, err := xiaohongshu.NewFeedsListAction(page.Context(ctx))
	if err != nil {
		s.recordRiskFromPage(page, err)
		return nil, err
	}

	// 获取 Feeds 列表
	feeds, err := action.GetFeedsList(ctx)
	if err != nil {
		s.recordRiskFromPage(page, err)
		logrus.Errorf("获取 Feeds 列表失败: %v", err)
		return nil, err
	}

	response := &FeedsListResponse{
		Feeds: feeds,
		Count: len(feeds),
	}

	return response, nil
}
func (s *XiaohongshuService) GetFeedDetailCommentsBatch(ctx context.Context, feedID, xsecToken, cursorID string, maxItems int, config xiaohongshu.CommentLoadConfig) (*FeedDetailResponse, error) {
	maxItems = normalizeMaxItems(maxItems)
	config.ScrollSpeed = normalizeScopeSpeed(config.ScrollSpeed)

	if sid, ok := s.activeSessionForFeed(feedID); ok {
		scope := replayScope{
			EntryType:           "session",
			SessionID:           sid,
			FeedID:              feedID,
			MaxItems:            maxItems,
			ClickMoreReplies:    config.ClickMoreReplies,
			MaxRepliesThreshold: config.MaxRepliesThreshold,
			ScrollSpeed:         config.ScrollSpeed,
		}
		if cached, ok := s.getCommentReplay(cursorID, scope); ok {
			return cached, nil
		}
		return s.withCursorGuard(cursorID, scope, func(guardCursor *xiaohongshu.CommentCursor) (*FeedDetailResponse, error) {
			detail, nextCursor, hasMore, err := s.SessionDetailCommentsBatch(ctx, sid, feedID, guardCursor, maxItems, config)
			if err != nil {
				return nil, err
			}
			return s.commitCommentBatchResult(feedID, cursorID, guardCursor, detail, nextCursor, hasMore, 0, nil, scope)
		})
	}

	scope := replayScope{
		EntryType:           "standalone",
		FeedID:              feedID,
		MaxItems:            maxItems,
		ClickMoreReplies:    config.ClickMoreReplies,
		MaxRepliesThreshold: config.MaxRepliesThreshold,
		ScrollSpeed:         config.ScrollSpeed,
		XsecDigest:          xsecDigest(xsecToken),
	}
	if cached, ok := s.getCommentReplay(cursorID, scope); ok {
		return cached, nil
	}
	return s.withCursorGuard(cursorID, scope, func(guardCursor *xiaohongshu.CommentCursor) (*FeedDetailResponse, error) {
		detailCtx := ctx
		if detailCtx == nil {
			detailCtx = context.Background()
		}
		page, err := s.acquirePageFor(detailCtx, "feed_detail_comments_batch")
		if err != nil {
			return nil, err
		}
		defer s.browserManager.Release(page)
		action := xiaohongshu.NewFeedDetailActionWithState(page.Context(detailCtx), s.actionState)
		capture := s.startReadNetworkCapture(page)
		captured := false
		// panic 路径也必须停采集，否则 EachEvent goroutine 与 context 会一直泄漏。
		defer func() {
			if !captured {
				stopReadNetworkCapture(capture)
			}
		}()
		detail, nextCursor, hasMore, err := action.GetFeedDetailCommentsBatch(detailCtx, feedID, xsecToken, guardCursor, maxItems, config)
		network := stopReadNetworkCapture(capture)
		captured = true
		if err != nil {
			s.recordRiskFromPage(page, err)
			return nil, err
		}
		return s.commitCommentBatchResult(feedID, cursorID, guardCursor, detail, nextCursor, hasMore, 0, network, scope)
	})
}

// UserProfile 获取用户信息
func (s *XiaohongshuService) UserProfile(ctx context.Context, userID, xsecToken string) (*UserProfileResponse, error) {
	page, err := s.acquirePageFor(ctx, "user_profile")
	if err != nil {
		return nil, err
	}
	defer s.browserManager.Release(page)

	action := xiaohongshu.NewUserProfileAction(page.Context(ctx))

	result, err := action.UserProfile(ctx, userID, xsecToken)
	if err != nil {
		s.recordRiskFromPage(page, err)
		return nil, err
	}
	response := &UserProfileResponse{
		UserBasicInfo: result.UserBasicInfo,
		Interactions:  result.Interactions,
		Feeds:         result.Feeds,
	}

	return response, nil

}

// PostCommentToFeed 发表评论到Feed。当存在活跃 session 且已打开同一笔记时，委托给 session。
func (s *XiaohongshuService) PostCommentToFeed(ctx context.Context, feedID, xsecToken, content string) (*PostCommentResponse, error) {
	if sid, ok := s.activeSessionForFeed(feedID); ok {
		return s.SessionCommentForFeed(ctx, sid, feedID, content)
	}
	page, err := s.acquirePageFor(ctx, "comment")
	if err != nil {
		return nil, err
	}
	defer s.browserManager.Release(page)

	action := xiaohongshu.NewCommentFeedActionWithState(page.Context(ctx), s.actionState)

	if err := action.PostComment(ctx, feedID, xsecToken, content); err != nil {
		s.recordRiskFromPage(page, err)
		return nil, err
	}

	return &PostCommentResponse{FeedID: feedID, Success: true, Message: "评论发表成功"}, nil
}

// ReplyCommentToFeed 回复指定评论。当存在活跃 session 且已打开同一笔记时，委托给 session。
func (s *XiaohongshuService) ReplyCommentToFeed(ctx context.Context, feedID, xsecToken, commentID, userID, content string) (*ReplyCommentResponse, error) {
	if sid, ok := s.activeSessionForFeed(feedID); ok {
		return s.SessionReplyForFeed(ctx, sid, feedID, commentID, userID, content)
	}
	page, err := s.acquirePageFor(ctx, "reply")
	if err != nil {
		return nil, err
	}
	defer s.browserManager.Release(page)

	action := xiaohongshu.NewCommentFeedActionWithState(page.Context(ctx), s.actionState)

	if err := action.ReplyToComment(ctx, feedID, xsecToken, commentID, userID, content); err != nil {
		s.recordRiskFromPage(page, err)
		return nil, err
	}

	return &ReplyCommentResponse{
		FeedID:          feedID,
		TargetCommentID: commentID,
		TargetUserID:    userID,
		Success:         true,
		Message:         "评论回复成功",
	}, nil
}

func (s *XiaohongshuService) initCreateSessionGateLocked() {
	if s.createSessionGate == nil {
		s.createSessionGate = make(chan struct{}, 1)
		s.createSessionGate <- struct{}{}
	}
	if s.createSessionClosingCh == nil {
		s.createSessionClosingCh = make(chan struct{})
		if s.createSessionClosing {
			close(s.createSessionClosingCh)
		}
	}
}

func (s *XiaohongshuService) acquireCreateSessionGate(ctx context.Context, allowClosing bool) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.createSessionMu.Lock()
	s.initCreateSessionGateLocked()
	gate, closingCh, closing := s.createSessionGate, s.createSessionClosingCh, s.createSessionClosing
	s.createSessionMu.Unlock()
	if closing && !allowClosing {
		return nil, errBrowseSessionServiceClosing
	}
	if allowClosing {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-gate:
		}
	} else {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-closingCh:
			return nil, errBrowseSessionServiceClosing
		case <-gate:
		}
	}
	if err := ctx.Err(); err != nil {
		gate <- struct{}{}
		return nil, err
	}
	if !allowClosing {
		s.createSessionMu.Lock()
		closing = s.createSessionClosing
		s.createSessionMu.Unlock()
		if closing {
			gate <- struct{}{}
			return nil, errBrowseSessionServiceClosing
		}
	}
	return func() { gate <- struct{}{} }, nil
}

func (s *XiaohongshuService) beginCreateSession(ctx context.Context) (context.Context, context.CancelFunc, error) {
	s.createSessionMu.Lock()
	defer s.createSessionMu.Unlock()
	if s.createSessionClosing {
		return nil, nil, errBrowseSessionServiceClosing
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	createCtx, cancel := context.WithCancel(ctx)
	s.createSessionCancel = cancel
	return createCtx, cancel, nil
}

func (s *XiaohongshuService) endCreateSession(cancel context.CancelFunc) {
	s.createSessionMu.Lock()
	s.createSessionCancel = nil
	s.createSessionMu.Unlock()
	cancel()
}

func (s *XiaohongshuService) beginCreateSessionClose() {
	s.createSessionMu.Lock()
	s.initCreateSessionGateLocked()
	if !s.createSessionClosing {
		s.createSessionClosing = true
		close(s.createSessionClosingCh)
	}
	if s.createSessionCancel != nil {
		s.createSessionCancel()
	}
	s.createSessionMu.Unlock()
}

func (s *XiaohongshuService) createSessionResultError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.createSessionMu.Lock()
	closing := s.createSessionClosing
	s.createSessionMu.Unlock()
	if closing {
		return errBrowseSessionServiceClosing
	}
	return nil
}

func startPageReturnFields(ctx context.Context, err error) logrus.Fields {
	class := "other"
	switch err {
	case nil:
		class = "none"
	case context.Canceled:
		class = "canceled"
	case context.DeadlineExceeded:
		class = "deadline"
	}
	return logrus.Fields{"return_class": class, "request_done": ctx.Err() != nil}
}

func (s *XiaohongshuService) CreateBrowseSession(ctx context.Context, forceRecreate bool) (result *xiaohongshu.CreateBrowseSessionResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx := ctx
	releaseGate, err := s.acquireCreateSessionGate(ctx, false)
	if err != nil {
		return nil, err
	}
	createCtx, cancelCreate, err := s.beginCreateSession(ctx)
	if err != nil {
		releaseGate()
		return nil, err
	}
	defer func() {
		s.endCreateSession(cancelCreate)
		releaseGate()
	}()
	ctx = createCtx

	if !forceRecreate {
		reuseResult, reuseErr := s.tryReuseSession(ctx)
		if reuseErr != nil {
			return nil, reuseErr
		}
		if reuseResult != nil {
			if err := s.createSessionResultError(ctx); err != nil {
				return nil, err
			}
			sessionID := ""
			if reuseResult.Session != nil {
				sessionID = reuseResult.Session.ID
			}
			logrus.Debugf("start_page phase=reuse end outcome=%s session_id=%s", reuseResult.Outcome, sessionID)
			return reuseResult, nil
		}
		logrus.Debug("start_page phase=reuse end outcome=miss")
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	newPageStart := time.Now()
	phase, started := "", newPageStart
	fields := logrus.Fields{}
	record := func(name string) {
		now := time.Now()
		fields[name+"_ms"] = now.Sub(started).Milliseconds()
		phase, started = name, now
	}
	level := logrus.InfoLevel
	defer func() {
		out := startPageReturnFields(requestCtx, err)
		fields["new_page_ms"] = time.Since(newPageStart).Milliseconds()
		fields["delivered"] = err == nil && result != nil && result.Session != nil
		if err == nil {
			phase = "none"
		} else {
			level = logrus.WarnLevel
		}
		fields["failure_phase"] = phase
		logrus.WithFields(fields).WithFields(out).Log(level, "start_page new_page")
	}()
	closeErr := s.browseSessions.CloseAllContext(ctx)
	record("close_old")
	if closeErr != nil {
		return nil, fmt.Errorf("清理旧浏览会话失败: %w", closeErr)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	page, err := s.acquirePageFor(ctx, "session")
	record("page_acquire")
	if err != nil {
		return nil, err
	}

	restore, filterErr := limitBrowseSessionMedia(ctx, page.Rod.Context(ctx), string(page.Rod.SessionID))
	record("media_setup")
	if filterErr != nil && restore != nil {
		releaseErr := s.browserManager.ReleaseContext(context.WithoutCancel(ctx), page)
		return nil, errors.Join(filterErr, releaseErr)
	}
	if err := filterErr; err != nil && ctx.Err() == nil {
		fields["media_filter_unavailable"] = true
		level = logrus.WarnLevel
	}
	if err := ctx.Err(); err != nil {
		releaseErr := s.browserManager.ReleaseContext(context.WithoutCancel(ctx), page)
		return nil, errors.Join(err, releaseErr)
	}

	evidence, err := xiaohongshu.InitializeNewStartPage(page.Context(ctx))
	record("ensure_ready")
	if err != nil {
		fields["evidence"] = evidence.String()
		releaseErr := s.browserManager.ReleaseContext(context.WithoutCancel(ctx), page)
		return nil, errors.Join(fmt.Errorf("等待探索页就绪失败: %w", err), releaseErr)
	}

	if restore != nil {
		err := errors.Join(restore(), ctx.Err())
		record("media_restore")
		if err != nil {
			releaseErr := s.browserManager.ReleaseContext(context.WithoutCancel(ctx), page)
			return nil, errors.Join(fmt.Errorf("恢复浏览资源规则失败: %w", err), releaseErr)
		}
	}
	result, err = s.registerReadyBrowseSession(ctx, page, s.browserManager.Release, s.browserManager.UpdateOwner)
	record("register")
	if err != nil {
		return result, err
	}
	if resultErr := s.createSessionResultError(ctx); resultErr != nil {
		record("result_check")
		if result != nil && result.Session != nil {
			resultErr = errors.Join(resultErr, s.browseSessions.CloseContext(ctx, result.Session.ID))
		}
		return nil, resultErr
	}
	record("result_check")
	return result, err
}

func (s *XiaohongshuService) registerReadyBrowseSession(ctx context.Context, page *hrod.Page, release func(*hrod.Page), updateOwner func(string)) (*xiaohongshu.CreateBrowseSessionResult, error) {
	// This closure always destroys its target, even for ordinary close. Preserve
	// success if fatal invalidation asks the session to retry after lease return.
	// BrowseSession.closeDone serializes calls to this per-session closure.
	targetClosed := false
	closePage := func(closeCtx context.Context, page *hrod.Page, discard, leaseReleased bool) error {
		if targetClosed {
			return nil
		}
		if s.browserManager != nil {
			var closeErr error
			if leaseReleased {
				closeErr = s.browserManager.ClosePageContext(closeCtx, page)
			} else {
				closeErr = s.browserManager.ReleaseAndCloseContext(closeCtx, page)
			}
			targetClosed = closeErr == nil
			return closeErr
		}
		if !leaseReleased && release != nil {
			release(page)
		}
		targetClosed = true
		return nil
	}
	commit := func(session *xiaohongshu.BrowseSession, insert func()) error {
		s.createSessionMu.Lock()
		defer s.createSessionMu.Unlock()
		if s.createSessionClosing {
			return errBrowseSessionServiceClosing
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if updateOwner != nil {
			updateOwner("session:" + session.ID())
		}
		if err := ctx.Err(); err != nil {
			if updateOwner != nil {
				updateOwner("browser_operation")
			}
			return err
		}
		insert()
		return nil
	}
	session, err := s.browseSessions.CreateContextWithLifecycle(ctx, page, s.actionState, closePage, commit)
	if err != nil {
		return nil, err
	}
	info := session.Info()
	result := &xiaohongshu.CreateBrowseSessionResult{
		Outcome: "created",
		Session: &info,
		Status: xiaohongshu.BrowseSessionStatusInfo{
			Status:  xiaohongshu.SessionReady,
			Session: &info,
			Ready:   true,
		},
	}
	return result, nil
}

func (s *XiaohongshuService) tryReuseSession(ctx context.Context) (*xiaohongshu.CreateBrowseSessionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	session, ok := s.browseSessions.ActiveSessionSnapshot()
	if !ok {
		return nil, nil
	}
	info := session.Info()
	check := session.CheckReusable(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	switch check.Status {
	case xiaohongshu.SessionReady:
		previous := info
		info = session.Renew()
		return buildBrowseSessionReuseResult(previous, info, check.HealthCheckedAt), nil
	case xiaohongshu.SessionUnconfirmed:
		// Retain the candidate without advertising an unchecked session ID.
		// start_page without force_recreate will inspect this same candidate.
		return &xiaohongshu.CreateBrowseSessionResult{
			Outcome: "blocked",
			Status: xiaohongshu.BrowseSessionStatusInfo{
				Status:          check.Status,
				LastError:       check.LastError,
				HealthCheckedAt: check.HealthCheckedAt,
				ReadinessScope:  "page_transport",
			},
		}, nil
	case xiaohongshu.SessionExpired, xiaohongshu.SessionNotReady, xiaohongshu.SessionUnhealthy:
		closed, err := session.TryCloseIdleContext(ctx)
		if err != nil {
			return nil, fmt.Errorf("清理旧浏览会话失败: %w", err)
		}
		if closed {
			return nil, nil
		}
		fallthrough
	case xiaohongshu.SessionBusy:
		return &xiaohongshu.CreateBrowseSessionResult{
			Outcome: "blocked",
			Status: xiaohongshu.BrowseSessionStatusInfo{
				Status:    xiaohongshu.SessionBusy,
				LastError: "session 正在执行操作",
			},
		}, nil
	default:
		return &xiaohongshu.CreateBrowseSessionResult{
			Outcome: "blocked",
			Status: xiaohongshu.BrowseSessionStatusInfo{
				Status:    check.Status,
				LastError: check.LastError,
			},
		}, nil
	}
}

func (s *XiaohongshuService) CloseBrowseSession(ctx context.Context, id string) error {
	releaseGate, err := s.acquireCreateSessionGate(ctx, true)
	if err != nil {
		return err
	}
	defer releaseGate()
	return s.browseSessions.CloseContext(ctx, id)
}

// buildBrowseSessionReuseResult 构造 session 复用结果。
// Renew 未严格延长 TTL（健康检查期间已到期）时返回 expired/blocked，否则返回 reused/ready。
func buildBrowseSessionReuseResult(previous, renewed xiaohongshu.BrowseSessionInfo, healthCheckedAt time.Time) *xiaohongshu.CreateBrowseSessionResult {
	if !renewed.ExpiresAt.After(previous.ExpiresAt) {
		return &xiaohongshu.CreateBrowseSessionResult{
			Outcome: "blocked",
			Status: xiaohongshu.BrowseSessionStatusInfo{
				Status:    xiaohongshu.SessionExpired,
				LastError: "session 已过期",
				Ready:     false,
			},
		}
	}
	return &xiaohongshu.CreateBrowseSessionResult{
		Outcome: "reused",
		Session: &renewed,
		Status: xiaohongshu.BrowseSessionStatusInfo{
			Status:          xiaohongshu.SessionReady,
			Session:         &renewed,
			HealthCheckedAt: healthCheckedAt,
			Ready:           true,
			ReadinessScope:  "page_transport",
		},
	}
}

func (s *XiaohongshuService) ActiveBrowseSessionInfo() (xiaohongshu.BrowseSessionInfo, bool) {
	if s.browseSessions == nil {
		return xiaohongshu.BrowseSessionInfo{}, false
	}
	return s.browseSessions.ActiveInfo()
}

// activeSessionForFeed 检查是否存在活跃 session 且当前已打开同一篇笔记。
// 如果存在则返回 session ID，用于 P2 旧工具委托到 session 式行为链。
func (s *XiaohongshuService) activeSessionForFeed(feedID string) (string, bool) {
	info, ok := s.ActiveBrowseSessionInfo()
	if !ok || info.CurrentFeedID == "" || info.CurrentFeedID != feedID {
		return "", false
	}
	return info.ID, true
}

func (s *XiaohongshuService) SessionState(ctx context.Context, id string) (*xiaohongshu.BrowseSessionPageState, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	state, err := session.PageState(ctx)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	state.Browser = s.browserRuntimeStats()
	return state, nil
}

// browserRuntimeStats 汇总进程内计数，供 get_page_state.browser 暴露。
// 纯内存读取，不做任何页面操作。
func (s *XiaohongshuService) browserRuntimeStats() *xiaohongshu.BrowserRuntimeStats {
	stats := s.browserManager.Stats()
	return &xiaohongshu.BrowserRuntimeStats{
		PagesCreated:       stats.PagesCreated,
		NavigationSkipped:  xiaohongshu.NavigationSkippedCount(),
		BlockedURLPatterns: len(configs.BrowserBlockedURLPatterns()),
		IdleTimeoutSecs:    stats.IdleTimeoutSecs,
		Waits:              xiaohongshu.WaitStatsSnapshot(),
	}
}

// SessionGuidance 只读会话已跟踪的状态给出「下一步该调用哪个工具」，不做页面探测。
// 用于成功响应：操作能返回，就说明页面可用、状态可信；excludeTool 是刚调用过的工具，不再重复推荐。
// cont 非 nil 表示"刚完成的那次分页调用还有下一页"（同一个工具 + 新 cursor），优先于状态推导。
func (s *XiaohongshuService) SessionGuidance(id, excludeTool string, cont *xiaohongshu.NextStep) xiaohongshu.BrowseSessionGuidance {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return xiaohongshu.BrowseSessionGuidance{}
	}
	return session.ResponseGuidance(excludeTool, cont)
}

// SessionListFeeds 在 session 浏览器中获取首页 Feeds 列表
func (s *XiaohongshuService) SessionListFeeds(ctx context.Context, id, cursorID string, maxItems int) (*FeedsListResponse, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}

	queryKey := "home::"
	cursor, err := s.loadFeedCursor(cursorID, id, queryKey)
	if err != nil {
		return nil, err
	}

	feeds, nextCursor, hasMore, err := session.ListFeedsBatch(ctx, cursor, maxItems)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}

	// A successful batch crossed its cancellation boundary while holding the
	// session operation token. Always save/return its successor, even if the
	// caller cancels after that boundary.
	nextCursorID, seenCount := s.commitFeedCursor(cursorID, id, queryKey, nextCursor, hasMore)
	return &FeedsListResponse{
		Feeds:     feeds,
		Count:     len(feeds),
		Cursor:    nextCursorID,
		HasMore:   hasMore,
		SeenCount: seenCount,
	}, nil
}

func (s *XiaohongshuService) SessionSearch(ctx context.Context, id, keyword, cursorID string, maxItems int, filters ...xiaohongshu.FilterOption) (response *FeedsListResponse, err error) {
	started := time.Now()
	var timing *xiaohongshu.SearchTiming
	if cursorID == "" {
		var owner bool
		ctx, timing, owner = xiaohongshu.WithFirstSearchTiming(ctx)
		if owner {
			defer func() { timing.Finish(false, err) }()
		}
	}
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}

	queryKey, err := feedQueryKey("search", keyword, filters)
	if err != nil {
		return nil, fmt.Errorf("计算 query key 失败: %w", err)
	}

	cursor, err := s.loadFeedCursor(cursorID, id, queryKey)
	if err != nil {
		return nil, err
	}

	timing.BeforeBatch(started)
	batch := time.Now()
	searchResult, nextCursor, hasMore, err := session.SearchBatchWithAI(ctx, keyword, filters, cursor, maxItems)
	timing.Batch(batch)
	if err != nil {
		handling := time.Now()
		s.handleSessionOperationError(ctx, id, session, err)
		timing.ErrorHandling(handling)
		return nil, err
	}
	feeds := searchResult.Feeds

	nextCursorID, seenCount := s.commitFeedCursor(cursorID, id, queryKey, nextCursor, hasMore)
	return &FeedsListResponse{
		Feeds:     feeds,
		AIChat:    searchResult.AIChat,
		Count:     len(feeds),
		Cursor:    nextCursorID,
		HasMore:   hasMore,
		SeenCount: seenCount,
	}, nil
}

// SessionAISummary 读取当前搜索页的 AI 总结（问点点 / AI 搜索答案）。
func (s *XiaohongshuService) SessionAISummary(ctx context.Context, id string) (*xiaohongshu.AISummaryResponse, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	result, err := session.AISummary(ctx)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	return result, nil
}

func (s *XiaohongshuService) SessionOpenNote(ctx context.Context, id, resultRef, shareURL, xsecToken string) (*xiaohongshu.SessionOpenNoteResponse, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	result, err := session.OpenNote(ctx, resultRef, shareURL, xsecToken)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	return result, nil
}

func (s *XiaohongshuService) SessionLoadNoteMedia(ctx context.Context, id, noteID string, index int) ([]byte, error) {
	return s.sessionLoadNoteMedia(ctx, id, noteID, index, (*xiaohongshu.BrowseSession).LoadNoteMedia)
}

func (s *XiaohongshuService) sessionLoadNoteMedia(ctx context.Context, id, noteID string, index int, load func(*xiaohongshu.BrowseSession, context.Context, string, int) ([]byte, error)) ([]byte, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	data, err := load(session, ctx, noteID, index)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
	}
	return data, err
}

func (s *XiaohongshuService) SessionDetail(ctx context.Context, id string, loadComments bool, pages int) (*xiaohongshu.SessionDetailResponse, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	detail, err := session.Detail(ctx, loadComments, pages)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	return detail, nil
}

// inheritCommentScope 从已保存的 cursor/replay entry 继承首次请求的 scope 配置，
// 供续页时保持展开参数一致（避免 cursor scope mismatch）。
func (s *XiaohongshuService) inheritCommentScope(cursorID string) (replayScope, bool) {
	cursorID = strings.TrimSpace(cursorID)
	if cursorID == "" {
		return replayScope{}, false
	}
	if value, ok := s.commentCursors.Load(cursorID); ok {
		if entry, ok := value.(*commentCursorEntry); ok && entry != nil && entry.Cursor != nil {
			return entry.Scope, true
		}
	}
	if value, ok := s.commentReplays.Load(cursorID); ok {
		if entry, ok := value.(*commentReplayEntry); ok && entry != nil {
			if time.Since(entry.CreatedAt) <= 2*time.Minute {
				return entry.Scope, true
			}
			s.commentReplays.CompareAndDelete(cursorID, entry)
		}
	}
	return replayScope{}, false
}

func (s *XiaohongshuService) SessionDetailBatch(ctx context.Context, id, cursorID string, maxItems int, config xiaohongshu.CommentLoadConfig) (*FeedDetailResponse, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	info := session.Info()

	maxItems = normalizeMaxItems(maxItems)
	config.ScrollSpeed = normalizeScopeSpeed(config.ScrollSpeed)

	// 续页时继承首次请求的展开配置（max_items/click_more_replies/reply_limit/scroll_speed），
	// 避免本次请求参数与已保存 cursor scope 不一致而触发 scope mismatch。
	if inherited, ok := s.inheritCommentScope(cursorID); ok {
		maxItems = inherited.MaxItems
		config.ClickMoreReplies = inherited.ClickMoreReplies
		config.MaxRepliesThreshold = inherited.MaxRepliesThreshold
		config.ScrollSpeed = inherited.ScrollSpeed
	}

	scope := replayScope{
		EntryType:           "session",
		SessionID:           id,
		FeedID:              info.CurrentFeedID,
		MaxItems:            maxItems,
		ClickMoreReplies:    config.ClickMoreReplies,
		MaxRepliesThreshold: config.MaxRepliesThreshold,
		ScrollSpeed:         config.ScrollSpeed,
	}

	if cached, ok := s.getCommentReplay(cursorID, scope); ok {
		return cached, nil
	}

	return s.withCursorGuard(cursorID, scope, func(guardCursor *xiaohongshu.CommentCursor) (*FeedDetailResponse, error) {
		if guardCursor == nil {
			if ids := session.GetInitialCommentIDs(); len(ids) > 0 {
				guardCursor = &xiaohongshu.CommentCursor{
					FeedID:      info.CurrentFeedID,
					ReturnedIDs: ids,
				}
			}
		}
		detail, nextCursor, hasMore, err := session.DetailCommentsBatch(ctx, info.CurrentFeedID, guardCursor, maxItems, config)
		if err != nil {
			s.handleSessionOperationError(ctx, id, session, err)
			return nil, err
		}
		seenCount := 0
		if nextCursor != nil {
			seenCount = xiaohongshu.CommentCursorEffectiveSeenCount(nextCursor)
		}
		return s.commitCommentBatchResult(info.CurrentFeedID, cursorID, guardCursor, detail, nextCursor, hasMore, seenCount, nil, scope)
	})
}

func (s *XiaohongshuService) SessionDetailCommentsBatch(ctx context.Context, id, feedID string, cursor *xiaohongshu.CommentCursor, maxItems int, config xiaohongshu.CommentLoadConfig) (*xiaohongshu.FeedDetailResponse, *xiaohongshu.CommentCursor, bool, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, nil, false, err
	}
	detail, nextCursor, hasMore, err := session.DetailCommentsBatch(ctx, feedID, cursor, maxItems, config)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, nil, false, err
	}
	return detail, nextCursor, hasMore, nil
}

func (s *XiaohongshuService) SessionLike(ctx context.Context, id string, unlike bool) (*ActionResult, error) {
	return s.sessionLike(ctx, id, "", unlike)
}

func (s *XiaohongshuService) sessionLike(ctx context.Context, id, feedID string, unlike bool) (*ActionResult, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	if err := session.LikeForFeed(ctx, feedID, unlike); err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	info := session.Info()
	action := "点赞成功或已点赞"
	if unlike {
		action = "取消点赞成功或未点赞"
	}
	return &ActionResult{FeedID: info.CurrentFeedID, Success: true, Message: action}, nil
}

func (s *XiaohongshuService) SessionFavorite(ctx context.Context, id string, unfavorite bool) (*ActionResult, error) {
	return s.sessionFavorite(ctx, id, "", unfavorite)
}

func (s *XiaohongshuService) sessionFavorite(ctx context.Context, id, feedID string, unfavorite bool) (*ActionResult, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	if err := session.FavoriteForFeed(ctx, feedID, unfavorite); err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	info := session.Info()
	action := "收藏成功或已收藏"
	if unfavorite {
		action = "取消收藏成功或未收藏"
	}
	return &ActionResult{FeedID: info.CurrentFeedID, Success: true, Message: action}, nil
}

func (s *XiaohongshuService) SessionComment(ctx context.Context, id, content string) (*PostCommentResponse, error) {
	return s.sessionComment(ctx, id, "", content)
}

func (s *XiaohongshuService) SessionCommentForFeed(ctx context.Context, id, feedID, content string) (*PostCommentResponse, error) {
	return s.sessionComment(ctx, id, feedID, content)
}

func (s *XiaohongshuService) sessionComment(ctx context.Context, id, feedID, content string) (*PostCommentResponse, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	if err := session.CommentForFeed(ctx, feedID, content); err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	info := session.Info()
	return &PostCommentResponse{FeedID: info.CurrentFeedID, Success: true, Message: "评论发表成功"}, nil
}

func (s *XiaohongshuService) SessionReply(ctx context.Context, id, commentID, userID, content string) (*ReplyCommentResponse, error) {
	return s.sessionReply(ctx, id, "", commentID, userID, content)
}

func (s *XiaohongshuService) SessionReplyForFeed(ctx context.Context, id, feedID, commentID, userID, content string) (*ReplyCommentResponse, error) {
	return s.sessionReply(ctx, id, feedID, commentID, userID, content)
}

func (s *XiaohongshuService) sessionReply(ctx context.Context, id, feedID, commentID, userID, content string) (*ReplyCommentResponse, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	if err := session.ReplyForFeed(ctx, feedID, commentID, userID, content); err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	info := session.Info()
	return &ReplyCommentResponse{
		FeedID:          info.CurrentFeedID,
		TargetCommentID: commentID,
		TargetUserID:    userID,
		Success:         true,
		Message:         "评论回复成功",
	}, nil
}

func (s *XiaohongshuService) SessionBack(ctx context.Context, id string) (*xiaohongshu.BrowseSessionInfo, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	if err := session.Back(ctx); err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	info := session.Info()
	return &info, nil
}

// SessionUnreadNotificationCount 读取通知未读数，只读不点击入口。
func (s *XiaohongshuService) SessionUnreadNotificationCount(ctx context.Context, id string) (*xiaohongshu.NotificationCount, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	count, err := session.UnreadNotificationCount(ctx)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	return count, nil
}

// SessionListNotifications 在 session 中进入通知页并读取通知列表。
func (s *XiaohongshuService) SessionListNotifications(ctx context.Context, id, tab, cursor string, maxItems int) (*xiaohongshu.NotificationList, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	list, err := session.ListNotifications(ctx, tab, cursor, maxItems)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	return list, nil
}

// SessionLikeNotification 点赞/取消点赞通知中的评论。
func (s *XiaohongshuService) SessionLikeNotification(ctx context.Context, id, notificationRef string, unlike bool) (*xiaohongshu.NotificationLikeResult, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	result, err := session.LikeNotification(ctx, notificationRef, unlike)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	return result, nil
}

// SessionReplyNotification 回复通知中的评论。
func (s *XiaohongshuService) SessionReplyNotification(ctx context.Context, id, notificationRef, content string) (*xiaohongshu.NotificationReplyResult, error) {
	session, err := s.browseSessions.Get(id)
	if err != nil {
		return nil, err
	}
	result, err := session.ReplyNotification(ctx, notificationRef, content)
	if err != nil {
		s.handleSessionOperationError(ctx, id, session, err)
		return nil, err
	}
	return result, nil
}

func newBrowser(ctx context.Context) (*hrod.Browser, error) {
	return browser.NewBrowser(
		ctx,
		configs.IsHeadless(),
		browser.WithBinPath(configs.GetBinPath()),
		browser.WithUserAgent(configs.GetBrowserUserAgent()),
		browser.WithCloakBrowser(configs.UseCloakBrowser()),
		browser.WithCloakLauncherProfile(configs.CloakLauncherProfile()),
		browser.WithExtraArgs(configs.GetBrowserExtraArgs()),
		browser.WithFingerprintSeed(configs.FingerprintSeed()),
		browser.WithLanguage(configs.BrowserLanguage()),
	)
}

func saveCookies(ctx context.Context, page *hrod.Page) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cks, err := page.Context(ctx).Rod.Browser().Context(ctx).GetCookies()
	if err != nil {
		return err
	}

	data, err := json.Marshal(cks)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	cookieLoader := cookies.NewLoadCookie(cookies.GetCookiesFilePath())
	if err := cookieLoader.SaveCookies(data); err != nil {
		return err
	}
	return ctx.Err()
}

func (s *XiaohongshuService) recordRiskFromPage(page *hrod.Page, sourceErr error) {
	if page == nil || sourceErr == nil {
		return
	}
	riskCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	signal, err := xiaohongshu.ClassifyRisk(page.Context(riskCtx))
	if err != nil {
		logrus.Debugf("classify XHS risk after error failed: %v", err)
		return
	}
	if !xiaohongshu.IsRisk(signal) {
		return
	}
	s.recordRiskSignal(signal, sourceErr)
}

func (s *XiaohongshuService) handleSessionOperationError(ctx context.Context, id string, session *xiaohongshu.BrowseSession, operationErr error) {
	if operationErr == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if xiaohongshu.IsFatalRendererError(operationErr) {
		if s.browseSessions != nil {
			s.browseSessions.CloseInvalidatedAsync(id)
		}
		return
	}
	if ctx.Err() != nil || errors.Is(operationErr, context.Canceled) || errors.Is(operationErr, context.DeadlineExceeded) {
		return
	}
	s.recordRiskFromSession(session, operationErr)
}

func (s *XiaohongshuService) recordRiskFromSession(session *xiaohongshu.BrowseSession, sourceErr error) {
	if session == nil || sourceErr == nil {
		return
	}
	riskCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	signal, err := session.ClassifyRiskContext(riskCtx)
	if err != nil {
		logrus.Debugf("classify XHS session risk after error failed: %v", err)
		return
	}
	if !xiaohongshu.IsRisk(signal) {
		return
	}
	s.recordRiskSignal(signal, sourceErr)
}

func (s *XiaohongshuService) recordRiskSignal(signal xiaohongshu.RiskSignal, sourceErr error) {
	reason := formatRiskReason(signal)
	if s.actionState != nil {
		if err := s.actionState.RecordRisk(reason, signal.Cooldown); err != nil {
			logrus.Warnf("record action risk failed: %v", err)
		}
	}
	if s.rateLimiter != nil {
		s.rateLimiter.RecordRisk(reason, signal.Cooldown)
	}
	logrus.Warnf("detected XHS risk kind=%s recoverable=%v cooldown=%s reason=%s op_error=%v",
		signal.Kind, signal.Recoverable, signal.Cooldown, reason, sourceErr)
}

func formatRiskReason(signal xiaohongshu.RiskSignal) string {
	reason := string(signal.Kind)
	if signal.Reason != "" {
		reason = signal.Reason
	}
	if signal.MatchedText != "" {
		reason = fmt.Sprintf("%s: %s", reason, signal.MatchedText)
	}
	return reason
}

func (s *XiaohongshuService) acquirePageFor(ctx context.Context, owner string) (*hrod.Page, error) {
	page, err := s.browserManager.AcquireFor(ctx, owner)
	if err != nil {
		return nil, err
	}
	if err := s.checkFixedIdentity(ctx, page); err != nil {
		logrus.Warnf("browser identity check skipped: %v", err)
	}
	if err := ctx.Err(); err != nil {
		cleanupErr := closeDetachedPage(func(cleanupCtx context.Context) error {
			return s.browserManager.ReleaseContext(cleanupCtx, page)
		})
		return nil, errors.Join(err, cleanupErr)
	}
	return page, nil
}

// identityProbeDue 判断是否该重新采集身份指纹；interval<=0 表示每次都采集。
// 先记录时间戳再采集：采集失败时也不要在每个操作上重复触发同一开销。
func (s *XiaohongshuService) identityProbeDue(now time.Time) bool {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	if s.identityCheckInterval > 0 && !s.identityCheckedAt.IsZero() &&
		now.Sub(s.identityCheckedAt) < s.identityCheckInterval {
		return false
	}
	s.identityCheckedAt = now
	return true
}

func (s *XiaohongshuService) checkFixedIdentity(ctx context.Context, page *hrod.Page) error {
	if !configs.UseFixedIdentity() || s.actionState == nil {
		return nil
	}
	if !s.identityProbeDue(time.Now()) {
		return nil
	}
	current, err := xiaohongshu.CaptureIdentityMetadata(ctx, page)
	if err != nil {
		return fmt.Errorf("browser identity fingerprint check failed: %w", err)
	}
	baseline, drift, err := s.actionState.CheckIdentity(current)
	if err != nil {
		return fmt.Errorf("browser identity state check failed: %w", err)
	}
	if len(drift) == 0 {
		return nil
	}

	reason := formatIdentityDriftReason(baseline, current, drift)
	logrus.Warn(reason)
	return nil
}

func formatIdentityDriftReason(baseline, current xiaohongshu.IdentityMetadata, drift []xiaohongshu.IdentityDrift) string {
	parts := make([]string, 0, len(drift))
	for i, item := range drift {
		if i >= 4 {
			parts = append(parts, fmt.Sprintf("+%d more", len(drift)-i))
			break
		}
		parts = append(parts, fmt.Sprintf("%s %q -> %q", item.Field, capIdentityValue(item.Before), capIdentityValue(item.After)))
	}
	return fmt.Sprintf("browser identity drift detected baseline=%s current=%s: %s",
		shortFingerprint(baseline.Fingerprint), shortFingerprint(current.Fingerprint), strings.Join(parts, "; "))
}

func shortFingerprint(value string) string {
	if len(value) <= 12 {
		return value
	}
	return value[:12]
}

func capIdentityValue(value string) string {
	value = strings.TrimSpace(value)
	if len(value) <= 80 {
		return value
	}
	return value[:77] + "..."
}

func (s *XiaohongshuService) withBrowserPage(ctx context.Context, fn func(*hrod.Page) error) error {
	page, err := s.acquirePageFor(ctx, "my_profile")
	if err != nil {
		return err
	}
	defer s.browserManager.Release(page)

	return fn(page)
}

func (s *XiaohongshuService) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	closeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx = closeCtx
	if s.browseSessions != nil {
		s.browseSessions.StopCleanupWorkers()
	}
	s.beginCreateSessionClose()
	loginErr := s.stopLoginWork(ctx)
	releaseGate, err := s.acquireCreateSessionGate(ctx, true)
	if err != nil {
		return errors.Join(loginErr, fmt.Errorf("等待在途浏览会话创建结束失败；服务已拒绝新创建，可重试 Close 完成清理: %w", err))
	}
	defer releaseGate()
	if err := ctx.Err(); err != nil {
		return errors.Join(loginErr, fmt.Errorf("关闭 deadline 已到；服务已拒绝新创建，可重试 Close 完成清理: %w", err))
	}
	var sessionsErr error
	if s.browseSessions != nil {
		sessionsErr = s.browseSessions.CloseAllContext(ctx)
	}
	var browserErr error
	if s.browserManager != nil {
		browserErr = s.browserManager.Close(ctx)
	}
	return errors.Join(loginErr, sessionsErr, browserErr)
}

// GetMyProfile 获取当前登录用户的个人信息
func (s *XiaohongshuService) GetMyProfile(ctx context.Context) (*UserProfileResponse, error) {
	var result *xiaohongshu.UserProfileResponse
	var err error

	err = s.withBrowserPage(ctx, func(page *hrod.Page) error {
		action := xiaohongshu.NewUserProfileAction(page.Context(ctx))
		result, err = action.GetMyProfileViaSidebar(ctx)
		if err != nil {
			s.recordRiskFromPage(page, err)
		}
		return err
	})

	if err != nil {
		return nil, err
	}

	response := &UserProfileResponse{
		UserBasicInfo: result.UserBasicInfo,
		Interactions:  result.Interactions,
		Feeds:         result.Feeds,
	}

	return response, nil
}
