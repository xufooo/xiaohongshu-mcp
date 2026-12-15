package xiaohongshu

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLoginSurfaceWithoutFeeds(t *testing.T) {
	page := navigateFixturePage(t)
	if err := navigateFixtureEval(page, `() => { document.body.innerHTML = '<section class="note-item"><img class="qrcode-img" src="#feed"></section><img class="qrcode-img" width="80" height="80" src="#login">' }`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	src, loggedIn, expired, err := NewLogin(page).CurrentQrcodeImage(ctx)
	if err != nil || loggedIn || expired || src != "#login" {
		t.Fatalf("standalone QR: src=%q loggedIn=%v expired=%v err=%v", src, loggedIn, expired, err)
	}
	for _, tc := range []struct {
		html string
		want bool
		risk bool
	}{
		{`<div class="main-container"><div class="user"><div class="link-wrapper"><span class="channel">我</span></div></div></div>`, true, false},
		{`<div class="login-container">扫码登录 验证码登录</div>`, false, false},
		{`<div class="login-container"><button class="captcha-button">获取验证码</button></div>`, false, false},
		{`<div class="login-qrcode">扫码登录</div>`, false, false},
		{`<div class="main-container"><div class="user"><div class="link-wrapper"><span class="channel">我</span></div></div><section class="note-item">滑块验证 无权限</section></div>`, true, false},
		{`<div class="login-container">扫码登录</div><div>安全验证</div>`, false, true},
	} {
		if err := navigateFixtureEval(page, `() => { document.body.innerHTML = '`+tc.html+`' }`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		got, err := waitForLoginSurface(ctx, page)
		cancel()
		if got != tc.want || (err != nil) != tc.risk || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: got %v, err %v", tc.html, got, err)
		}
	}
}

// loginPageState 只用于展示字段（用户名/ID），不参与登录判定 —— 判定是 loginReadySelector 这个 DOM。
func TestParseLoginPageState(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantUser string
		wantName string
	}{
		// 实测已登录快照
		{name: "已登录", raw: `{"guest":false,"userId":"6523ebde000000002b00267b","nickname":"一画一话"}`, wantUser: "6523ebde000000002b00267b", wantName: "一画一话"},
		// 实测未登录快照
		{name: "未登录", raw: `{"guest":true,"userId":"6ab1e4070000000013023403","nickname":""}`, wantUser: "6ab1e4070000000013023403", wantName: ""},
		{name: "空状态", raw: `{}`, wantUser: "", wantName: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, err := parseLoginPageState(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if state.UserID != tc.wantUser || state.Nickname != tc.wantName {
				t.Fatalf("解析结果 = (%q, %q), want (%q, %q)", state.UserID, state.Nickname, tc.wantUser, tc.wantName)
			}
		})
	}
}

func TestParseLoginPageStateRejectsMissingEvalValue(t *testing.T) {
	for _, raw := range []string{"", "null"} {
		if _, err := parseLoginPageState(raw); err == nil {
			t.Fatalf("raw %q 应视为状态读取失败", raw)
		}
	}
}
