package xiaohongshu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xpzouying/xiaohongshu-mcp/configs"
)

func TestNoteImageLaunchProxy(t *testing.T) {
	defer configs.SetBrowserExtraArgs(configs.GetBrowserExtraArgs())
	t.Setenv("XHS_BROWSER_BLOCK_URLS", "-")
	for _, arg := range []string{"--proxy-server=local", "--proxy-pac-url=file:///local", " --proxy-auto-detect "} {
		configs.SetBrowserExtraArgs([]string{"--lang=zh", arg})
		if _, err := downloadNoteImage(context.Background(), "invalid"); err == nil || err.Error() != "浏览器启动参数配置了代理，禁止独立直连读取图片" {
			t.Fatal(arg, err)
		}
	}
}

func TestNoteImageRecheck(t *testing.T) {
	for _, after := range []string{"B", "A", ""} {
		live := "B"
		data, err := checkedNoteImage("B", func() (string, error) {
			return live, nil
		}, func() ([]byte, error) {
			live = after
			return []byte("image"), nil
		})
		if after == "B" {
			if err != nil || string(data) != "image" {
				t.Fatal(err)
			}
		} else if err == nil || data != nil {
			t.Fatal("stale image returned", after)
		}
	}
}

func TestLoadNoteMediaSecondImageSuccess(t *testing.T) {
	setNoteImageTestEnvironment(t)
	const feedID = "feed-1"
	const imageA = "https://sns-webpic-qc.xhscdn.com/a"
	const imageB = "https://sns-webpic-qc.xhscdn.com/b"
	identity := runtimeEvaluateStringResponse(t, `{"url":"https://www.xiaohongshu.com/explore/feed-1","url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":1,"state_matched":true}`)
	client := &currentPageURLCDPClient{runtimeResponses: [][]byte{
		identity,
		runtimeEvaluateStringResponse(t, imageB),
		identity,
		runtimeEvaluateStringResponse(t, imageB),
	}}
	session := newReadyMediaSession(t, client, feedID)
	webp := noteImageWebPFixture(t)
	webpConfig, _, err := image.DecodeConfig(bytes.NewReader(webp))
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string][]byte{
		imageA: noteImagePNG(t, 64, 64, color.RGBA{R: 230, A: 255}),
		imageB: webp,
	}
	var requested []string
	bodyClosed := make(chan struct{})
	roundTrip := func(req *http.Request) (*http.Response, error) {
		requested = append(requested, req.URL.String())
		body, ok := inputs[req.URL.String()]
		if !ok {
			return nil, errors.New("unexpected image URL")
		}
		if req.Header.Get("Accept") != "image/jpeg, image/png, image/webp" {
			return nil, errors.New("WebP is missing from the Accept header")
		}
		return noteImageResponseWithType(body, "image/webp", bodyClosed), nil
	}
	data, err := session.loadNoteMedia(context.Background(), feedID, 2, func(ctx context.Context, raw string) ([]byte, error) {
		return downloadNoteImageWith(ctx, raw, roundTrip)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(requested) != 1 || requested[0] != imageB {
		t.Fatalf("应只请求第二张图: %v", requested)
	}
	if len(client.runtimeExpressions) != 4 || !strings.HasSuffix(client.runtimeExpressions[1], ", 1)") || !strings.HasSuffix(client.runtimeExpressions[3], ", 1)") {
		t.Fatalf("两次实时校验都必须选择零基索引 1: %v", client.runtimeExpressions)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("第二图 JPEG 解码失败: %v", err)
	}
	if decoded.Bounds().Dx() != webpConfig.Width || decoded.Bounds().Dy() != webpConfig.Height {
		t.Fatalf("第二图 JPEG 尺寸错误: bounds=%v err=%v", decoded.Bounds(), err)
	}
	if len(session.opToken) != 1 || !session.commentsComplete || len(session.initialCommentIDs) != 1 || session.initialCommentIDs[0] != "parent-old" {
		t.Fatalf("第二图会话评论状态错误: tokens=%d comments=%v complete=%t", len(session.opToken), session.initialCommentIDs, session.commentsComplete)
	}
	select {
	case <-bodyClosed:
	case <-time.After(time.Second):
		t.Fatal("成功响应 Body 未关闭")
	}
}

func TestLoadNoteMediaHTTPStateURLUpgrade(t *testing.T) {
	const feedID = "feed-1"
	const rawURL = "http://sns-webpic-qc.xhscdn.com/b?token=two"
	const secureURL = "https://sns-webpic-qc.xhscdn.com/b?token=two"
	identity := runtimeEvaluateStringResponse(t, `{"url":"https://www.xiaohongshu.com/explore/feed-1","url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":1,"state_matched":true}`)
	valid := noteImagePNG(t, 80, 64, color.RGBA{B: 220, A: 255})
	for _, tc := range []struct {
		name       string
		before     string
		after      string
		wantCalls  int
		wantResult bool
	}{
		{name: "原始地址前后复核", before: rawURL, after: rawURL, wantCalls: 1, wantResult: true},
		{name: "下载前协议变化", before: secureURL, after: secureURL},
		{name: "下载后协议变化", before: rawURL, after: secureURL, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setNoteImageTestEnvironment(t)
			client := &currentPageURLCDPClient{runtimeResponses: [][]byte{
				identity,
				runtimeEvaluateStringResponse(t, tc.before),
				identity,
				runtimeEvaluateStringResponse(t, tc.after),
			}}
			session := newReadyMediaSession(t, client, feedID)
			session.openedNoteContent.ImageList[1].URLDefault = rawURL
			var requested []string
			bodyClosed := make(chan struct{})
			data, err := session.loadNoteMedia(context.Background(), feedID, 2, func(ctx context.Context, raw string) ([]byte, error) {
				return downloadNoteImageWith(ctx, raw, func(req *http.Request) (*http.Response, error) {
					requested = append(requested, req.URL.String())
					if req.URL.String() != secureURL {
						return nil, errors.New("unexpected image URL")
					}
					return noteImageResponse(valid, bodyClosed), nil
				})
			})
			if len(requested) != tc.wantCalls {
				t.Fatalf("下载请求次数错误: got=%v want=%d", requested, tc.wantCalls)
			}
			if tc.wantCalls == 1 && (len(requested) != 1 || requested[0] != secureURL) {
				t.Fatalf("只能请求对应 HTTPS 原串: %v", requested)
			}
			if tc.wantResult {
				if err != nil || len(data) == 0 {
					t.Fatalf("原始 state URL 前后不变时应返回图片: bytes=%d err=%v", len(data), err)
				}
				select {
				case <-bodyClosed:
				case <-time.After(time.Second):
					t.Fatal("成功响应 Body 未关闭")
				}
			} else if err == nil || data != nil {
				t.Fatalf("原始 state URL 改变时不得返回图片: bytes=%d err=%v", len(data), err)
			}
		})
	}
}

func TestLoadNoteMediaCancellationAndRecheckClose(t *testing.T) {
	const feedID = "feed-1"
	const imageB = "https://sns-webpic-qc.xhscdn.com/b"
	identity := runtimeEvaluateStringResponse(t, `{"url":"https://www.xiaohongshu.com/explore/feed-1","url_matched":true,"visible_detail_count":1,"visible_matched_detail_count":1,"state_matched":true}`)
	valid := noteImagePNG(t, 80, 64, color.RGBA{B: 220, A: 255})
	for _, tc := range []struct {
		name        string
		blocks      []bool
		close       bool
		blockBody   bool
		postCheck   bool
		preDownload bool
	}{
		{name: "close during pre-download URL check", blocks: []bool{false, true}, close: true, preDownload: true},
		{name: "cancel during HTTP body", blocks: []bool{false, false}, blockBody: true},
		{name: "close during HTTP body", blocks: []bool{false, false}, close: true, blockBody: true},
		{name: "close during post-download identity check", blocks: []bool{false, false, true}, close: true, postCheck: true},
		{name: "close during post-download URL check", blocks: []bool{false, false, false, true}, close: true, postCheck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setNoteImageTestEnvironment(t)
			client := &currentPageURLCDPClient{
				runtimeResponses: [][]byte{identity, runtimeEvaluateStringResponse(t, imageB), identity, runtimeEvaluateStringResponse(t, imageB), identity, runtimeEvaluateStringResponse(t, imageB)},
				runtimeBlockUntilDone: tc.blocks,
				runtimeStarted:        make(chan struct{}, 1),
			}
			session := newReadyMediaSession(t, client, feedID)
			var roundTrip func(*http.Request) (*http.Response, error)
			var bodyBlocked, bodyClosed <-chan struct{}
			var cleanupRoundTrip func()
			responseClosed := make(chan struct{})
			if tc.blockBody {
				roundTrip, bodyBlocked, bodyClosed, cleanupRoundTrip = newBlockedNoteImageRoundTrip(t, valid)
				defer cleanupRoundTrip()
			} else {
				roundTrip = func(req *http.Request) (*http.Response, error) {
					return noteImageResponse(valid, responseClosed), nil
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type result struct {
				data []byte
				err  error
			}
			done := make(chan result, 1)
			downloadDone := make(chan struct{})
			var downloads int
			go func() {
				data, err := session.loadNoteMedia(ctx, feedID, 2, func(op context.Context, raw string) ([]byte, error) {
					downloads++
					data, err := downloadNoteImageWith(op, raw, roundTrip)
					if err == nil {
						close(downloadDone)
					}
					return data, err
				})
				done <- result{data: data, err: err}
			}()
			if tc.blockBody {
				select {
				case <-bodyBlocked:
				case <-time.After(3 * time.Second):
					cancel()
					session.Close()
					t.Fatal("HTTP response body did not block")
				}
			} else {
				select {
				case <-client.runtimeStarted:
				case <-time.After(3 * time.Second):
					session.Close()
					t.Fatal("media operation did not reach the configured verification")
				}
				if tc.postCheck {
					select {
					case <-downloadDone:
					case <-time.After(3 * time.Second):
						session.Close()
						t.Fatal("download did not succeed before the post-download check")
					}
				}
			}
			if tc.close {
				session.Close()
			} else {
				cancel()
			}
			select {
			case got := <-done:
				if !errors.Is(got.err, context.Canceled) || got.data != nil {
					t.Fatalf("取消或关闭后不得返回图片: data=%v err=%v", got.data, got.err)
				}
			case <-time.After(3 * time.Second):
				session.Close()
				t.Fatal("取消或关闭后媒体操作未退出")
			}
			if len(session.opToken) != 1 {
				t.Fatalf("操作令牌未归还: %d", len(session.opToken))
			}
			if tc.close && (!session.closed || session.page != nil) {
				t.Fatalf("关闭后会话状态错误: closed=%t page=%v", session.closed, session.page)
			}
			if tc.blockBody {
				select {
				case <-bodyClosed:
				case <-time.After(time.Second):
					t.Fatal("阻塞响应 Body 未关闭")
				}
				if client.runtimeCall != 2 {
					t.Fatalf("下载中取消不得进入后置 Eval: %d", client.runtimeCall)
				}
			}
			if tc.preDownload && downloads != 0 {
				t.Fatalf("下载前校验失败不得发出 HTTP 请求: downloads=%d", downloads)
			}
			if tc.postCheck {
				select {
				case <-responseClosed:
				case <-time.After(time.Second):
					t.Fatal("已成功读取的响应 Body 未关闭")
				}
			}
			if !tc.close {
				if session.closed || session.page == nil {
					t.Fatal("单纯调用方取消不应关闭会话")
				}
				retryCtx, retryCancel := context.WithCancel(context.Background())
				retryClosed := make(chan struct{})
				retryData, retryErr := session.loadNoteMedia(retryCtx, feedID, 2, func(op context.Context, raw string) ([]byte, error) {
					return downloadNoteImageWith(op, raw, func(req *http.Request) (*http.Response, error) {
						return noteImageResponse(valid, retryClosed), nil
					})
				})
				retryCancel()
				if retryErr != nil || len(retryData) == 0 || len(session.opToken) != 1 {
					t.Fatalf("取消后会话应可再次成功读取: bytes=%d err=%v tokens=%d", len(retryData), retryErr, len(session.opToken))
				}
			}
		})
	}
}

func setNoteImageTestEnvironment(t *testing.T) {
	t.Helper()
	args := configs.GetBrowserExtraArgs()
	configs.SetBrowserExtraArgs([]string{})
	t.Cleanup(func() { configs.SetBrowserExtraArgs(args) })
	t.Setenv("XHS_BROWSER_BLOCK_URLS", "-")
	for _, key := range []string{"XHS_PROXY", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(key, "")
	}
}

func noteImagePNG(t *testing.T, width, height int, fill color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, fill)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return append([]byte(nil), buf.Bytes()...)
}

func noteImageVP8Payload(t *testing.T) ([]byte, int, int) {
	t.Helper()
	encoded, err := os.ReadFile("testdata/note_image_vp8.base64")
	if err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(encoded)), ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 30 || string(data[:4]) != "RIFF" || string(data[8:16]) != "WEBPVP8 " || uint64(binary.LittleEndian.Uint32(data[4:8])) != uint64(len(data)-8) {
		t.Fatal("invalid VP8 test fixture")
	}
	chunkSize := uint64(binary.LittleEndian.Uint32(data[16:20]))
	if chunkSize < 10 || chunkSize+20+(chunkSize&1) != uint64(len(data)) {
		t.Fatal("invalid VP8 test fixture length")
	}
	payload := append([]byte(nil), data[20:20+int(chunkSize)]...)
	width := int(binary.LittleEndian.Uint16(payload[6:8]) & 0x3fff)
	height := int(binary.LittleEndian.Uint16(payload[8:10]) & 0x3fff)
	return payload, width, height
}

func noteImageWebPChunk(kind string, payload []byte) []byte {
	chunk := append([]byte(kind), make([]byte, 4)...)
	binary.LittleEndian.PutUint32(chunk[4:8], uint32(len(payload)))
	chunk = append(chunk, payload...)
	if len(payload)&1 != 0 {
		chunk = append(chunk, 0)
	}
	return chunk
}

func noteImageWebPFile(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, chunk := range chunks {
		body = append(body, chunk...)
	}
	data := append([]byte("RIFF"), make([]byte, 4)...)
	binary.LittleEndian.PutUint32(data[4:8], uint32(len(body)))
	return append(data, body...)
}

func noteImageWebPFixture(t *testing.T) []byte {
	t.Helper()
	payload, width, height := noteImageVP8Payload(t)
	vp8x := make([]byte, 10)
	vp8x[0] = 0x28
	vp8x[4] = byte(width - 1)
	vp8x[5] = byte((width - 1) >> 8)
	vp8x[6] = byte((width - 1) >> 16)
	vp8x[7] = byte(height - 1)
	vp8x[8] = byte((height - 1) >> 8)
	vp8x[9] = byte((height - 1) >> 16)
	return noteImageWebPFile(
		noteImageWebPChunk("VP8X", vp8x),
		noteImageWebPChunk("ICCP", bytes.Repeat([]byte{1}, 456)),
		noteImageWebPChunk("VP8 ", payload),
		noteImageWebPChunk("EXIF", bytes.Repeat([]byte{1}, 68)),
	)
}

func TestNoteImageWebP(t *testing.T) {
	payload, width, height := noteImageVP8Payload(t)
	static := noteImageWebPFile(noteImageWebPChunk("VP8 ", payload))
	extended := noteImageWebPFixture(t)
	for name, data := range map[string][]byte{"VP8": static, "VP8X with ICCP and EXIF": extended} {
		t.Run(name, func(t *testing.T) {
			jpegData, err := decodeNoteImage(context.Background(), bytes.NewReader(data), "image/webp")
			if err != nil {
				t.Fatal(err)
			}
			img, err := jpeg.Decode(bytes.NewReader(jpegData))
			if err != nil {
				t.Fatal(err)
			}
			if img.Bounds() != image.Rect(0, 0, width, height) {
				t.Fatalf("invalid JPEG output: bounds=%v", img.Bounds())
			}
		})
	}
	if _, err := decodeNoteImage(context.Background(), bytes.NewReader(extended), "image/png"); err == nil {
		t.Fatal("WebP MIME spoof accepted as PNG")
	}
	bad := map[string][]byte{}
	bad["RIFF size mismatch"] = append([]byte(nil), extended...)
	bad["RIFF size mismatch"][4]++
	bad["truncated chunk"] = append([]byte(nil), extended[:len(extended)-1]...)
	binary.LittleEndian.PutUint32(bad["truncated chunk"][4:8], uint32(len(bad["truncated chunk"])-8))
	bad["oversized chunk length"] = append([]byte(nil), extended...)
	for i := 16; i < 20; i++ {
		bad["oversized chunk length"][i] = 0xff
	}
	bad["animation flag"] = append([]byte(nil), extended...)
	bad["animation flag"][20] |= 0x02
	bad["canvas mismatch"] = append([]byte(nil), extended...)
	bad["canvas mismatch"][24]++
	bad["oversized canvas"] = append([]byte(nil), extended...)
	copy(bad["oversized canvas"][24:27], []byte{0xff, 0x1f, 0})
	copy(bad["oversized canvas"][27:30], []byte{0xff, 0x1f, 0})
	bad["unsupported VP8L"] = append([]byte(nil), extended...)
	vp8Offset := bytes.Index(bad["unsupported VP8L"], []byte("VP8 "))
	copy(bad["unsupported VP8L"][vp8Offset:vp8Offset+4], []byte("VP8L"))
	bad["animation chunk"] = append([]byte(nil), extended...)
	bad["animation chunk"] = append(bad["animation chunk"], noteImageWebPChunk("ANIM", make([]byte, 6))...)
	binary.LittleEndian.PutUint32(bad["animation chunk"][4:8], uint32(len(bad["animation chunk"])-8))
	bad["duplicate image chunk"] = append([]byte(nil), extended...)
	bad["duplicate image chunk"] = append(bad["duplicate image chunk"], noteImageWebPChunk("VP8 ", payload)...)
	binary.LittleEndian.PutUint32(bad["duplicate image chunk"][4:8], uint32(len(bad["duplicate image chunk"])-8))
	bad["missing odd padding"] = append([]byte(nil), extended...)
	bad["missing odd padding"][20] |= 0x04
	bad["missing odd padding"] = append(bad["missing odd padding"], noteImageWebPChunk("XMP ", []byte{1})...)
	bad["missing odd padding"] = bad["missing odd padding"][:len(bad["missing odd padding"])-1]
	binary.LittleEndian.PutUint32(bad["missing odd padding"][4:8], uint32(len(bad["missing odd padding"])-8))
	for name, data := range bad {
		t.Run(name, func(t *testing.T) {
			if _, _, ok := staticNoteWebPSize(data); ok {
				t.Fatal("invalid WebP accepted")
			}
		})
	}
}

type noteImageTestBody struct {
	reader io.Reader
	closed chan struct{}
	once   sync.Once
}

func (b *noteImageTestBody) Read(p []byte) (int, error) { return b.reader.Read(p) }

func (b *noteImageTestBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func noteImageResponse(data []byte, closed chan struct{}) *http.Response {
	return noteImageResponseWithType(data, "image/png", closed)
}

func noteImageResponseWithType(data []byte, contentType string, closed chan struct{}) *http.Response {
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{contentType}},
		Body:          &noteImageTestBody{reader: bytes.NewReader(data), closed: closed},
		ContentLength: int64(len(data)),
	}
}

func newReadyMediaSession(t *testing.T, client *currentPageURLCDPClient, feedID string) *BrowseSession {
	t.Helper()
	session := newCurrentPageURLSession(t, client)
	session.id = "media-session"
	session.opToken = make(chan struct{}, 1)
	session.opToken <- struct{}{}
	session.closedCh = make(chan struct{})
	session.timeout = time.Minute
	session.expiresAt = time.Now().Add(time.Minute)
	session.currentFeedID = feedID
	session.opened = true
	session.read = true
	session.initialCommentIDs = []string{"parent-old"}
	session.commentsComplete = true
	session.openedNoteContent = OpenedNoteContent{
		NoteID: feedID,
		Type:   "normal",
		ImageList: []DetailImageInfo{
			{URLDefault: "https://sns-webpic-qc.xhscdn.com/a"},
			{URLDefault: "https://sns-webpic-qc.xhscdn.com/b"},
		},
	}
	t.Cleanup(session.Close)
	return session
}

type blockedNoteImageBody struct {
	body        io.ReadCloser
	bodyWritten <-chan struct{}
	bodyBlocked chan struct{}
	bodyClosed  chan struct{}
	reads       int
	blockedOnce sync.Once
	closedOnce  sync.Once
}

func (b *blockedNoteImageBody) Read(p []byte) (int, error) {
	b.reads++
	if b.reads == 2 {
		<-b.bodyWritten
		b.blockedOnce.Do(func() { close(b.bodyBlocked) })
	}
	return b.body.Read(p)
}

func (b *blockedNoteImageBody) Close() error {
	err := b.body.Close()
	b.closedOnce.Do(func() { close(b.bodyClosed) })
	return err
}

func newBlockedNoteImageRoundTrip(t *testing.T, data []byte) (func(*http.Request) (*http.Response, error), <-chan struct{}, <-chan struct{}, func()) {
	t.Helper()
	bodyWritten := make(chan struct{})
	bodyBlocked := make(chan struct{})
	bodyClosed := make(chan struct{})
	dialStarted := make(chan struct{})
	serverDone := make(chan error, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	var dialOnce sync.Once
	var mu sync.Mutex
	var cleaned bool
	var conns []net.Conn
	transport := &http.Transport{
		DisableCompression: true,
		DisableKeepAlives:  true,
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			mu.Lock()
			if cleaned {
				mu.Unlock()
				_ = client.Close()
				_ = server.Close()
				return nil, context.Canceled
			}
			conns = append(conns, client, server)
			mu.Unlock()
			dialOnce.Do(func() { close(dialStarted) })
			go func() {
				request, err := http.ReadRequest(bufio.NewReader(server))
				if err != nil {
					close(bodyWritten)
					serverDone <- err
					return
				}
				_ = request.Body.Close()
				_, err = io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nContent-Length: "+strconv.Itoa(len(data)+1)+"\r\nConnection: close\r\n\r\n")
				if err == nil {
					_, err = server.Write(data[:min(len(data), 32)])
				}
				close(bodyWritten)
				if err == nil {
					<-release
				}
				_ = server.Close()
				serverDone <- err
			}()
			return client, nil
		},
	}
	roundTrip := func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		resp.Body = &blockedNoteImageBody{body: resp.Body, bodyWritten: bodyWritten, bodyBlocked: bodyBlocked, bodyClosed: bodyClosed}
		return resp, nil
	}
	cleanup := func() {
		releaseOnce.Do(func() { close(release) })
		mu.Lock()
		cleaned = true
		opened := append([]net.Conn(nil), conns...)
		mu.Unlock()
		for _, conn := range opened {
			_ = conn.Close()
		}
		transport.CloseIdleConnections()
		select {
		case <-dialStarted:
			select {
			case err := <-serverDone:
				if err != nil {
					t.Errorf("net.Pipe HTTP fixture failed: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Errorf("net.Pipe HTTP fixture did not exit")
			}
		default:
		}
	}
	return roundTrip, bodyBlocked, bodyClosed, cleanup
}

func TestNoteImageBounds(t *testing.T) {
	var buf bytes.Buffer
	var truncated []byte
	for _, width := range []int{48, 1600, 8193} {
		buf.Reset()
		if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, width, 100))); err != nil {
			t.Fatal(err)
		}
		if width == 1600 {
			truncated = append([]byte(nil), buf.Bytes()[:30]...)
		}
		data, err := decodeNoteImage(context.Background(), &buf, "image/png")
		if width != 1600 {
			if err == nil || data != nil {
				t.Fatal(width)
			}
			continue
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil || img.Bounds().Dx() != 1280 || img.Bounds().Dy() != 80 {
			t.Fatal("invalid output", err)
		}
	}
	for _, body := range [][]byte{truncated, make([]byte, noteInputLimit+1)} {
		if _, err := decodeNoteImage(context.Background(), bytes.NewReader(body), "image/png"); err == nil {
			t.Fatal("invalid input accepted")
		}
	}
}

func TestNoteImageSource(t *testing.T) {
	const good = "https://sns-webpic-qc.xhscdn.com/a"
	if !trustedNoteImage(good) {
		t.Fatal("valid host rejected")
	}
	for _, raw := range []string{"http://sns-webpic-qc.xhscdn.com/a", "https://sns-webpic-qc.xhscdn.com.evil/a", "https://user@sns-webpic-qc.xhscdn.com/a", "https://sns-webpic-qc.xhscdn.com:8080/a"} {
		if trustedNoteImage(raw) {
			t.Fatal(raw)
		}
	}
	for _, addr := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.1", "100.64.1.1", "::1", "198.18.0.1"} {
		if publicNoteIP(netip.MustParseAddr(addr)) {
			t.Fatal(addr)
		}
	}
}

func TestNoteImagePolicyAndCancel(t *testing.T) {
	t.Setenv("XHS_BROWSER_BLOCK_URLS", "*.mp4")
	if _, err := downloadNoteImage(context.Background(), "invalid"); err == nil || err.Error() != "全局 URL 拦截规则已启用，禁止独立读取图片" {
		t.Fatal("global policy must take precedence", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if data, err := decodeNoteImage(ctx, bytes.NewReader(nil), "image/png"); err != context.Canceled || data != nil {
		t.Fatal(err)
	}
}

func TestNoteImageSessionGate(t *testing.T) {
	s := &BrowseSession{timeout: time.Minute, opToken: make(chan struct{}, 1), expiresAt: time.Now().Add(time.Minute), currentFeedID: "a", openedNoteContent: OpenedNoteContent{NoteID: "a", Type: "video"}}
	s.opToken <- struct{}{}
	defer func() {
		if s.timer != nil {
			s.timer.Stop()
		}
	}()
	s.initialCommentIDs = []string{"saved"}
	s.commentsComplete = true
	for _, tc := range []struct {
		opened, read bool
		id, cached   string
	}{
		{false, false, "a", "a"},
		{true, false, "a", "a"},
		{true, true, "b", "a"},
		{true, true, "a", "b"},
	} {
		s.opened, s.read, s.openedNoteContent.NoteID = tc.opened, tc.read, tc.cached
		if data, err := s.LoadNoteMedia(context.Background(), tc.id, 1); err != ErrDetailIdentityConflict || data != nil || len(s.opToken) != 1 {
			t.Fatal("invalid session result", err)
		}
	}
	s.openedNoteContent.NoteID = "a"
	if data, err := s.LoadNoteMedia(context.Background(), "a", 1); err == nil || err == ErrDetailIdentityConflict || data != nil || len(s.opToken) != 1 {
		t.Fatal("expected unsupported video", err)
	}
	if !s.commentsComplete || len(s.initialCommentIDs) != 1 || s.initialCommentIDs[0] != "saved" {
		t.Fatal("comment state changed")
	}
}
