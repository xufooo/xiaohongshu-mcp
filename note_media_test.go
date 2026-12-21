package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

func TestNoteImageContent(t *testing.T) {
	images := make([][]byte, 2)
	for i, width := range []int{64, 80} {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, width, 64)), nil); err != nil {
			t.Fatal(err)
		}
		images[i] = append([]byte(nil), buf.Bytes()...)
	}
	text := &MCPToolResult{Content: []MCPContent{{Type: "text", Text: "{}"}}}
	result := convertToMCPResult(noteImageResult(text, images[1]))
	if result.IsError || len(result.Content) != 2 {
		t.Fatal("missing content")
	}
	block, ok := result.Content[1].(*mcp.ImageContent)
	if !ok || block.MIMEType != "image/jpeg" || !bytes.Equal(block.Data, images[1]) || bytes.Equal(block.Data, images[0]) {
		t.Fatal("expected the second JPEG image content")
	}
	decoded, err := jpeg.Decode(bytes.NewReader(block.Data))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Bounds().Dx() != 80 || decoded.Bounds().Dy() != 64 {
		t.Fatalf("unexpected JPEG dimensions: %v", decoded.Bounds())
	}
}

func TestNoteMediaKeepsOriginalCommentCursor(t *testing.T) {
	profileDir := t.TempDir()
	detailHTML := `<!doctype html><meta charset="utf-8"><style>.note-container{height:80px;overflow-y:auto}</style><div class="note-detail-mask"><div class="note-container"><div class="note-content"><div id="detail-title">Test Note Title</div><div class="author-wrapper"><span class="name">note author</span><a href="/user/profile/user-1">author</a></div><div id="detail-desc">state description text</div><div class="swiper"><img src="data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="><img src="data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="></div></div><div class="interact-container"></div><div class="comments-container"><span class="total">共 8 条评论</span></div><div class="parent-comment" data-id="parent-1"><div class="comment-item" id="parent-1"><div class="content">parent content</div><div class="author-wrapper"><span class="name">parent user</span></div><div class="interactions"><span class="like">1</span></div></div><div class="reply-container"><div class="list-container"><div class="comment-item" id="reply-1"><div class="content">reply one</div></div><div class="comment-item" id="reply-2"><div class="content">reply two</div></div><div class="comment-item" id="reply-3"><div class="content">reply three</div></div></div></div></div><div class="end-container">THE END</div></div></div><script>window.__INITIAL_STATE__={note:{currentNoteId:"{{feedID}}",noteDetailMap:{"{{feedID}}":{note:{noteId:"{{feedID}}",type:"normal",title:"Test Note Title",desc:"state description text",user:{userId:"user-1",nickname:"note author"},interactInfo:{liked:false,collected:false,commentCount:"8"},imageList:[{urlDefault:"https://sns-webpic-qc.xhscdn.com/a"},{urlDefault:"https://sns-webpic-qc.xhscdn.com/b"}]}}}}};</script>`
	factory := newServiceBrowserFactoryFixtureWithDetailHTML(t, nil, nil, nil, nil, false, detailHTML, profileDir)
	page := newServiceCommentPage(t, factory, "https://www.xiaohongshu.com/explore/"+serviceCommentFeedID+"?xsec_token=token", profileDir)
	state, err := xiaohongshu.NewActionStateStore(t.TempDir(), serviceCommentStateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.RecordOpen(serviceCommentFeedID, xiaohongshu.OpenSourceSearch); err != nil {
		t.Fatal(err)
	}
	sessions := xiaohongshu.NewBrowseSessionManager(time.Minute)
	t.Cleanup(sessions.CloseAll)
	session := sessions.Create(page, state, nil)
	if _, err := session.OpenNote(context.Background(), "", "https://www.xiaohongshu.com/explore/"+serviceCommentFeedID+"?xsec_token=token", ""); err != nil {
		t.Fatalf("OpenNote failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if _, err := page.Context(ctx).Eval(`(feedID) => {
		const root = document.querySelector(".note-detail-mask .note-container");
		const end = root?.querySelector(".end-container");
		if (!root || !end) return false;
		for (let i = 2; i <= 5; i++) {
			const parent = document.createElement("div");
			parent.className = "parent-comment";
			parent.dataset.id = "parent-" + i;
			parent.innerHTML = '<div class="comment-item" id="parent-' + i + '"><div class="content">parent ' + i + '</div><div class="author-wrapper"><span class="name">parent user</span></div><div class="interactions"><span class="like">1</span></div></div>';
			root.insertBefore(parent, end);
		}
		root.querySelector(".comments-container .total").textContent = "共 8 条评论";
		window.__INITIAL_STATE__.note.noteDetailMap[feedID].note.interactInfo.commentCount = "8";
		return true;
	}`, serviceCommentFeedID); err != nil {
		t.Fatalf("追加续页评论失败: %v", err)
	}
	initialIDsAtOpen := session.GetInitialCommentIDs()
	if len(initialIDsAtOpen) != 4 {
		t.Fatalf("OpenNote 应只记住首屏父评和回复: %v", initialIDsAtOpen)
	}
	initialSet := make(map[string]bool, len(initialIDsAtOpen))
	for _, id := range initialIDsAtOpen {
		initialSet[id] = true
	}
	for _, id := range []string{"parent-1", "reply-1", "reply-2", "reply-3"} {
		if !initialSet[id] {
			t.Fatalf("OpenNote 首屏评论缺少 %q: %v", id, initialIDsAtOpen)
		}
	}
	service := &XiaohongshuService{
		browseSessions:   sessions,
		actionState:      state,
		commentCursorTTL: time.Minute,
		cursorGuardMap:   make(map[string]*cursorGuardEntry),
	}
	config := xiaohongshu.DefaultCommentLoadConfig()
	first, err := service.SessionDetailBatch(ctx, session.ID(), "", 2, config)
	if err != nil {
		t.Fatalf("首次真实评论批次失败: %v", err)
	}
	if first == nil {
		t.Fatal("首次真实评论批次返回空结果")
	}
	firstDetail, ok := first.Data.(*xiaohongshu.FeedDetailResponse)
	if !ok || firstDetail == nil || firstDetail.Comments.Cursor == "" || !firstDetail.Comments.HasMore {
		t.Fatalf("首次真实批次未建立续页 cursor: %+v", first)
	}
	if len(firstDetail.Comments.List) != 2 || firstDetail.Comments.List[0].ID != "parent-2" || firstDetail.Comments.List[1].ID != "parent-3" {
		t.Fatalf("首次批次评论错误: %+v", firstDetail.Comments.List)
	}
	cursorID := firstDetail.Comments.Cursor
	value, ok := service.commentCursors.Load(cursorID)
	entry, entryOK := value.(*commentCursorEntry)
	if !ok || !entryOK || entry == nil || entry.Cursor == nil {
		t.Fatalf("首次 cursor 未保存在真实 service 中: %q %+v", cursorID, value)
	}
	cursorSnapshot := *entry.Cursor
	cursorSnapshot.ReturnedIDs = append([]string(nil), entry.Cursor.ReturnedIDs...)
	returnedSnapshot := append([]string(nil), entry.Cursor.ReturnedIDs...)
	scopeSnapshot := entry.Scope
	generationSnapshot := entry.Generation
	initialIDs := session.GetInitialCommentIDs()
	if _, ok := service.commentReplays.Load(cursorID); ok {
		t.Fatal("媒体读取前 cursor 不应已有 replay")
	}

	var jpegBuffer bytes.Buffer
	blue := image.NewRGBA(image.Rect(0, 0, 80, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 80; x++ {
			blue.SetRGBA(x, y, color.RGBA{B: 230, A: 255})
		}
	}
	if err := jpeg.Encode(&jpegBuffer, blue, nil); err != nil {
		t.Fatal(err)
	}
	secondJPEG := append([]byte(nil), jpegBuffer.Bytes()...)
	loader := func(ctx context.Context, id, noteID string, index int) ([]byte, error) {
		return service.sessionLoadNoteMedia(ctx, id, noteID, index, func(got *xiaohongshu.BrowseSession, _ context.Context, gotNoteID string, gotIndex int) ([]byte, error) {
			if got != session || gotNoteID != serviceCommentFeedID || gotIndex != 2 {
				return nil, errors.New("media service received a different session or target")
			}
			return append([]byte(nil), secondJPEG...), nil
		})
	}
	app := &AppServer{xiaohongshuService: service}
	media := convertToMCPResult(app.handleLoadNoteMediaWith(ctx, LoadNoteMediaArgs{SessionID: session.ID(), NoteID: serviceCommentFeedID, ImageIndex: 2}, loader))
	if media.IsError || len(media.Content) != 2 {
		t.Fatalf("handler did not return one text and one image: %+v", media)
	}
	text, textOK := media.Content[0].(*mcp.TextContent)
	picture, imageOK := media.Content[1].(*mcp.ImageContent)
	if !textOK || !imageOK || picture.MIMEType != "image/jpeg" {
		t.Fatalf("unexpected MCP content types: %#v", media.Content)
	}
	var payload struct {
		Data struct {
			NoteID     string `json:"note_id"`
			ImageIndex int    `json:"image_index"`
			Type       string `json:"type"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(text.Text), &payload); err != nil || payload.Data.NoteID != serviceCommentFeedID || payload.Data.ImageIndex != 2 || payload.Data.Type != "normal" {
		t.Fatalf("MCP text metadata mismatch: text=%s err=%v", text.Text, err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(picture.Data))
	if err != nil {
		t.Fatalf("MCP JPEG invalid: %v", err)
	}
	r, _, b, _ := decoded.At(decoded.Bounds().Dx()/2, decoded.Bounds().Dy()/2).RGBA()
	if b <= r || !bytes.Equal(picture.Data, secondJPEG) {
		t.Fatal("MCP image is not the second blue JPEG")
	}
	value, ok = service.commentCursors.Load(cursorID)
	entry, entryOK = value.(*commentCursorEntry)
	if !ok || !entryOK || entry == nil || entry.Generation != generationSnapshot || entry.Scope != scopeSnapshot || !reflect.DeepEqual(entry.Cursor, &cursorSnapshot) || !reflect.DeepEqual(entry.Cursor.ReturnedIDs, returnedSnapshot) {
		t.Fatalf("媒体成功期间原 cursor 状态发生变化: %+v", value)
	}
	if !reflect.DeepEqual(session.GetInitialCommentIDs(), initialIDs) {
		t.Fatal("媒体成功期间首屏评论去重状态发生变化")
	}
	if _, ok := service.commentReplays.Load(cursorID); ok {
		t.Fatal("媒体成功期间不得提前消费原 cursor")
	}

	continued, err := service.SessionDetailBatch(ctx, session.ID(), cursorID, 2, config)
	if err != nil {
		t.Fatalf("原 cursor 续页失败: %v", err)
	}
	if continued == nil {
		t.Fatal("原 cursor 续页返回空结果")
	}
	continuedDetail, ok := continued.Data.(*xiaohongshu.FeedDetailResponse)
	if !ok || continuedDetail == nil || len(continuedDetail.Comments.List) != 2 || continuedDetail.Comments.List[0].ID != "parent-4" || continuedDetail.Comments.List[1].ID != "parent-5" || continuedDetail.Comments.HasMore {
		t.Fatalf("原 cursor 续页内容或 HasMore 错误: %+v", continued)
	}
	priorIDs := make(map[string]struct{})
	for _, id := range initialIDs {
		priorIDs[id] = struct{}{}
	}
	for _, prior := range firstDetail.Comments.List {
		priorIDs[prior.ID] = struct{}{}
		for _, reply := range prior.SubComments {
			priorIDs[reply.ID] = struct{}{}
		}
	}
	for _, got := range continuedDetail.Comments.List {
		if _, exists := priorIDs[got.ID]; exists {
			t.Fatalf("续页与之前评论重复: %s", got.ID)
		}
	}
	if _, ok := service.commentCursors.Load(cursorID); ok {
		t.Fatal("续页成功后原 cursor 应被消费")
	}
	replayValue, ok := service.commentReplays.Load(cursorID)
	replayEntry, replayOK := replayValue.(*commentReplayEntry)
	if !ok || !replayOK || replayEntry == nil || replayEntry.Scope != scopeSnapshot {
		t.Fatalf("续页成功后缺少匹配 scope 的 replay: %+v", replayValue)
	}
	replay, err := service.SessionDetailBatch(ctx, session.ID(), cursorID, 2, config)
	if err != nil || !reflect.DeepEqual(continued, replay) {
		t.Fatalf("原 cursor replay 不稳定: equal=%t err=%v", reflect.DeepEqual(continued, replay), err)
	}
}
