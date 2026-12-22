package xiaohongshu

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/xpzouying/xiaohongshu-mcp/configs"
	_ "golang.org/x/image/webp"
)

const noteImageHost = "sns-webpic-qc.xhscdn.com"
const noteInputLimit = 4 << 20

func trustedNoteImage(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host == noteImageHost && u.User == nil && u.Fragment == "" && len(u.Path) > 1
}

func publicNoteIP(ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, block := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4"} {
		if netip.MustParsePrefix(block).Contains(ip) {
			return false
		}
	}
	return true
}

func downloadNoteImage(ctx context.Context, raw string) ([]byte, error) {
	return downloadNoteImageWith(ctx, raw, roundTripNoteImage)
}

func downloadNoteImageWith(ctx context.Context, raw string, roundTrip func(*http.Request) (*http.Response, error)) ([]byte, error) {
	if len(configs.BrowserBlockedURLPatterns()) != 0 {
		return nil, errors.New("全局 URL 拦截规则已启用，禁止独立读取图片")
	}
	for _, arg := range configs.GetBrowserExtraArgs() {
		name, _, _ := strings.Cut(strings.TrimSpace(arg), "=")
		switch strings.ToLower(name) {
		case "--proxy-server", "--proxy-pac-url", "--proxy-auto-detect":
			return nil, errors.New("浏览器启动参数配置了代理，禁止独立直连读取图片")
		}
	}
	for _, key := range []string{"XHS_PROXY", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if os.Getenv(key) != "" {
			return nil, errors.New("已配置代理，禁止独立直连读取图片")
		}
	}
	if !trustedNoteImage(raw) {
		return nil, errors.New("图片来源不受支持")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, errors.New("图片请求无效")
	}
	req.Header.Set("Accept", "image/jpeg, image/png, image/webp")
	resp, err := roundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("图片下载失败")
	}
	return readNoteImageResponse(ctx, resp)
}

func roundTripNoteImage(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	transport := &http.Transport{
		DisableCompression:     true,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 32 << 10,
		TLSHandshakeTimeout:    5 * time.Second,
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			if addr != noteImageHost+":443" {
				return nil, errors.New("图片目标无效")
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", noteImageHost+".")
			if err != nil || len(ips) == 0 || !publicNoteIP(ips[0]) {
				return nil, errors.New("图片地址不可用")
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp4", net.JoinHostPort(ips[0].String(), "443"))
		},
	}
	return transport.RoundTrip(req)
}

func readNoteImageResponse(ctx context.Context, resp *http.Response) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, errors.New("图片响应无效或超过 4 MiB")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > noteInputLimit || resp.Header.Get("Content-Encoding") != "" {
		return nil, errors.New("图片响应无效或超过 4 MiB")
	}
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || (kind != "image/jpeg" && kind != "image/png" && kind != "image/webp") {
		return nil, errors.New("仅支持 JPEG、PNG 或静态 WebP")
	}
	return decodeNoteImage(ctx, resp.Body, kind)
}

func decodeNoteImage(ctx context.Context, body io.Reader, kind string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, noteInputLimit+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || len(data) > noteInputLimit {
		return nil, errors.New("图片内容无效或超过 4 MiB")
	}
	webpWidth, webpHeight := 0, 0
	if kind == "image/webp" {
		var ok bool
		webpWidth, webpHeight, ok = staticNoteWebPSize(data)
		if !ok {
			return nil, errors.New("WebP 内容无效或不受支持")
		}
	} else if http.DetectContentType(data) != kind {
		return nil, errors.New("图片内容无效或超过 4 MiB")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	w, h := cfg.Width, cfg.Height
	if err != nil || "image/"+format != kind || !noteImageSizeAllowed(w, h) || (kind == "image/webp" && (w != webpWidth || h != webpHeight)) {
		return nil, errors.New("图片格式或尺寸不受支持")
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil || src.Bounds() != image.Rect(0, 0, w, h) {
		return nil, errors.New("图片解码失败")
	}
	if longest := max(w, h); longest > 1280 {
		dw, dh := w*1280/longest, h*1280/longest
		dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
		for y := 0; y < dh; y++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			for x := 0; x < dw; x++ {
				dst.Set(x, y, src.At(x*w/dw, y*h/dh))
			}
		}
		src = dst
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, src, &jpeg.Options{Quality: 85}); err != nil || out.Len() > 2<<20 {
		return nil, errors.New("图片生成失败或超过 2 MiB")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func noteImageSizeAllowed(width, height int) bool {
	if width < 49 || height < 49 || width > 8192 || height > 8192 {
		return false
	}
	return uint64(width)*uint64(height) <= 6000000
}

func staticNoteWebPSize(data []byte) (int, int, bool) {
	if len(data) < 20 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" || uint64(binary.LittleEndian.Uint32(data[4:8])) != uint64(len(data)-8) {
		return 0, 0, false
	}
	position := 12
	chunkCount := 0
	seenVP8X, seenICCP, seenEXIF, seenXMP, seenImage := false, false, false, false, false
	flags := byte(0)
	canvasWidth, canvasHeight := 0, 0
	imageWidth, imageHeight := 0, 0
	for position < len(data) {
		if len(data)-position < 8 {
			return 0, 0, false
		}
		chunkType := string(data[position : position+4])
		chunkSize := uint64(binary.LittleEndian.Uint32(data[position+4 : position+8]))
		payloadStart := position + 8
		payloadEnd := uint64(payloadStart) + chunkSize
		if payloadEnd > uint64(len(data)) {
			return 0, 0, false
		}
		next := payloadEnd
		if chunkSize&1 != 0 {
			if next >= uint64(len(data)) {
				return 0, 0, false
			}
			next++
		}
		if next > uint64(len(data)) {
			return 0, 0, false
		}
		payload := data[payloadStart:int(payloadEnd)]
		if chunkCount == 0 && chunkType != "VP8X" && chunkType != "VP8 " {
			return 0, 0, false
		}
		switch chunkType {
		case "VP8X":
			if chunkCount != 0 || seenVP8X || chunkSize != 10 {
				return 0, 0, false
			}
			flags = payload[0]
			if flags&0xc1 != 0 || flags&0x12 != 0 || payload[1] != 0 || payload[2] != 0 || payload[3] != 0 {
				return 0, 0, false
			}
			canvasWidth = 1 + int(payload[4]) + (int(payload[5]) << 8) + (int(payload[6]) << 16)
			canvasHeight = 1 + int(payload[7]) + (int(payload[8]) << 8) + (int(payload[9]) << 16)
			if !noteImageSizeAllowed(canvasWidth, canvasHeight) {
				return 0, 0, false
			}
			seenVP8X = true
		case "ICCP":
			if !seenVP8X || seenImage || seenICCP || flags&0x20 == 0 || chunkSize == 0 {
				return 0, 0, false
			}
			seenICCP = true
		case "EXIF":
			if !seenVP8X || seenEXIF || flags&0x08 == 0 || chunkSize == 0 {
				return 0, 0, false
			}
			seenEXIF = true
		case "XMP ":
			if !seenVP8X || seenXMP || flags&0x04 == 0 || chunkSize == 0 {
				return 0, 0, false
			}
			seenXMP = true
		case "VP8 ":
			if seenImage || chunkSize < 10 {
				return 0, 0, false
			}
			if !seenVP8X && chunkCount != 0 {
				return 0, 0, false
			}
			if payload[0]&1 != 0 || payload[3] != 0x9d || payload[4] != 0x01 || payload[5] != 0x2a {
				return 0, 0, false
			}
			partitionSize := uint32(payload[0]>>5) | uint32(payload[1])<<3 | uint32(payload[2])<<11
			if partitionSize == 0 || uint64(partitionSize) > chunkSize-10 {
				return 0, 0, false
			}
			imageWidth = int(binary.LittleEndian.Uint16(payload[6:8]) & 0x3fff)
			imageHeight = int(binary.LittleEndian.Uint16(payload[8:10]) & 0x3fff)
			if !noteImageSizeAllowed(imageWidth, imageHeight) {
				return 0, 0, false
			}
			seenImage = true
		default:
			return 0, 0, false
		}
		position = int(next)
		chunkCount++
	}
	if !seenImage || (flags&0x20 != 0) != seenICCP || (flags&0x08 != 0) != seenEXIF || (flags&0x04 != 0) != seenXMP {
		return 0, 0, false
	}
	if seenVP8X && (canvasWidth != imageWidth || canvasHeight != imageHeight) {
		return 0, 0, false
	}
	return imageWidth, imageHeight, true
}
