package xiaohongshu

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLoginStatusProfileInSingleProbe(t *testing.T) {
	client := &currentPageURLCDPClient{runtimeResponses: [][]byte{
		[]byte(`{"result":{"type":"object","value":{"user":true,"profile":"{\"guest\":false,\"nickname\":\"test\"}"}}}`),
	}}
	page := newCurrentPageURLSession(t, client).page
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	state, err := waitForLoginSurface(ctx, page, loginStatusOnly)
	if err != nil || !state.User || state.Profile == nil || state.Profile.Nickname != "test" || client.runtimeCall != 1 {
		t.Fatalf("user=%v calls=%d err=%v", state.User, client.runtimeCall, err)
	}
}

func TestFetchQrcodeImageOnNewPageNavigatesWithoutURLLookup(t *testing.T) {
	client := &currentPageURLCDPClient{
		response: []byte(`{}`),
		runtimeResponses: [][]byte{
			[]byte(`{"result":{"type":"object","value":{"guest":true,"src":"#qr"}}}`),
		},
	}
	page := newCurrentPageURLSession(t, client).page
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	src, loggedIn, err := NewLogin(page).FetchQrcodeImageOnPage(ctx, true)
	if err != nil || src != "#qr" || loggedIn {
		t.Fatalf("src=%q loggedIn=%v err=%v", src, loggedIn, err)
	}
	var targetQueries, navigations int
	for _, method := range client.methodHistory {
		if method == "Target.getTargetInfo" {
			targetQueries++
		}
		if method == "Page.navigate" {
			navigations++
		}
	}
	if targetQueries != 0 || navigations != 1 {
		t.Fatalf("target queries=%d navigations=%d methods=%v", targetQueries, navigations, client.methodHistory)
	}
}

func TestFetchQrcodeImageReusesExplorePage(t *testing.T) {
	client := &currentPageURLCDPClient{
		response: []byte(`{"targetInfo":{"targetId":"target-1","url":"https://www.xiaohongshu.com/explore"}}`),
		runtimeResponses: [][]byte{
			[]byte(`{"result":{"type":"object","value":{"guest":true,"src":"#qr"}}}`),
		},
	}
	page := newCurrentPageURLSession(t, client).page
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	src, loggedIn, err := NewLogin(page).FetchQrcodeImage(ctx)
	if err != nil || src != "#qr" || loggedIn {
		t.Fatalf("src=%q loggedIn=%v err=%v", src, loggedIn, err)
	}
	var targetQueries, navigations int
	for _, method := range client.methodHistory {
		if method == "Target.getTargetInfo" {
			targetQueries++
		}
		if method == "Page.navigate" {
			navigations++
		}
	}
	if targetQueries != 1 || navigations != 0 {
		t.Fatalf("target queries=%d navigations=%d methods=%v", targetQueries, navigations, client.methodHistory)
	}
}

func TestFetchQrcodeImageOnNewPageCancellationSkipsNavigation(t *testing.T) {
	client := &currentPageURLCDPClient{}
	page := newCurrentPageURLSession(t, client).page
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := NewLogin(page).FetchQrcodeImageOnPage(ctx, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	for _, method := range client.methodHistory {
		if method == "Page.navigate" {
			t.Fatalf("canceled request navigated: %v", client.methodHistory)
		}
	}
}

func TestLoginSurfaceAfterProbeDeadline(t *testing.T) {
	client := &currentPageURLCDPClient{
		runtimeBlockUntilDone: []bool{true},
		runtimeResponses:      [][]byte{nil, []byte(`{"result":{"type":"object","value":{"guest":true,"src":"#ready"}}}`)},
	}
	page := newCurrentPageURLSession(t, client).page
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	state, err := waitForLoginSurface(ctx, page, loginFetchQR)
	if err != nil || state.Src != "#ready" || !state.Guest || client.runtimeCall != 2 {
		t.Fatalf("state=%+v calls=%d err=%v", state, client.runtimeCall, err)
	}
}

func TestLoginQRTransitionAndExpiry(t *testing.T) {
	page := navigateFixturePage(t)
	for _, tc := range []struct {
		html    string
		expired bool
	}{
		{`<div class="login-container">请在手机确认</div>`, false},
		{`<div class="login-mask" style="height:80px"></div><div><img class="qrcode-img" width="80" height="80" src="#old"><span>二维码已过期</span></div>`, true},
		{`<div><img class="login-qrcode" width="80" height="80" src="#old"><span>二维码已过期</span></div>`, true},
	} {
		if err := navigateFixtureEval(page, `() => { document.body.innerHTML = '`+tc.html+`' }`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		src, user, expired, err := NewLogin(page).CurrentQrcodeImage(ctx)
		cancel()
		if err != nil || src != "" || user || expired != tc.expired {
			t.Fatalf("%s: src=%q user=%v expired=%v err=%v", tc.html, src, user, expired, err)
		}
	}
}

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
	if err := navigateFixtureEval(page, `() => { document.body.innerHTML = '<div class="login-container"><img class="qrcode-img" style="display:none" src="#hidden"><img class="qrcode-img" width="80" height="80" src="#current"></div><div class="main-container"><div class="user"><div class="link-wrapper"><span class="channel">我</span></div></div></div>' }`); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []loginProbeMode{loginStatusOnly, loginAwaitScan} {
		state, err := waitForLoginSurface(ctx, page, mode)
		if err != nil || state.User || !state.Guest || state.Src != "" || state.Expired {
			t.Fatalf("mode=%v state=%+v err=%v", mode, state, err)
		}
	}
	state, err := waitForLoginSurface(ctx, page, loginFetchQR)
	if err != nil || state.User || !state.Guest || state.Expired || state.Src != "#current" {
		t.Fatalf("visible QR behind login wall: %+v, err=%v", state, err)
	}
	if err := navigateFixtureEval(page, `() => { document.querySelector('.login-container').remove(); window.__INITIAL_STATE__ = {user:{userInfo:{ref:{value:{guest:false,nickName:'test',user_id:' 42 '}}}}}; }`); err != nil {
		t.Fatal(err)
	}
	state, err = waitForLoginSurface(ctx, page, loginStatusOnly)
	if err != nil || !state.User || state.Profile == nil || state.Profile.Nickname != "test" || state.Profile.UserID != "42" {
		t.Fatalf("status profile: %+v err=%v", state, err)
	}
	state, err = waitForLoginSurface(ctx, page, loginAwaitScan)
	if err != nil || !state.User || state.Profile != nil {
		t.Fatalf("scan profile: %+v err=%v", state, err)
	}
	if err := navigateFixtureEval(page, `() => { delete window.__INITIAL_STATE__; }`); err != nil {
		t.Fatal(err)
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
		state, err := waitForLoginSurface(ctx, page, loginStatusOnly)
		got := state.User
		cancel()
		if got != tc.want || (err != nil) != tc.risk || errors.Is(err, context.DeadlineExceeded) || tc.risk && err.Error() != "页面出现风险信号: 安全验证" {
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

func TestLoginAwaitScanSummaryReusesProbeAndKeepsAuthDecision(t *testing.T) {
	client := &currentPageURLCDPClient{
		runtimeResponses: [][]byte{[]byte(`{"result":{"type":"object","value":{"guest":true,"wall":true,"qr":true,"userEntry":true}}}`)},
	}
	page := newCurrentPageURLSession(t, client).page
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	summary := LoginProbeSummary{Signal: "no_signal"}
	state, err := waitForLoginSurfaceObserved(ctx, page, loginAwaitScan, &summary)
	if err != nil || state.User || !state.Guest || !state.Wall || !state.QR || !state.UserEntry {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	if summary.Signal != "login_wall_and_qrcode_and_user_entry" || summary.LastValidProbeAt.IsZero() || summary.EvalTimedOut || client.runtimeCall != 1 {
		t.Fatalf("summary=%+v runtime evaluations=%d", summary, client.runtimeCall)
	}
}

func TestLoginAwaitScanSummarySeparatesOuterDeadlineFromEvaluationTimeout(t *testing.T) {
	client := &currentPageURLCDPClient{runtimeBlockUntilDone: []bool{true}}
	page := newCurrentPageURLSession(t, client).page
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	summary := LoginProbeSummary{Signal: "no_signal"}
	_, err := waitForLoginSurfaceObserved(ctx, page, loginAwaitScan, &summary)
	if !errors.Is(err, context.DeadlineExceeded) || summary.EvalTimedOut || summary.Failure != "" || !summary.LastValidProbeAt.IsZero() || client.runtimeCall != 1 {
		t.Fatalf("summary=%+v calls=%d err=%v", summary, client.runtimeCall, err)
	}
}

func TestLoginAwaitScanSeparatesCDPEvaluationTimeoutFromUnknownError(t *testing.T) {
	for _, tc := range []struct {
		name            string
		err             error
		wantEvalTimedOut bool
		wantFailure     string
	}{
		{name: "CDP evaluation timeout", err: errors.New("Runtime.evaluate timed out"), wantEvalTimedOut: true, wantFailure: "probe_failed"},
		{name: "unknown CDP error", err: errors.New("temporary probe failure"), wantFailure: "probe_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &currentPageURLCDPClient{}
			page := newCurrentPageURLSession(t, client).page
			client.err = tc.err
			client.forceErr = true
			callsBeforeProbe := client.calls
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			summary := LoginProbeSummary{Signal: "no_signal"}
			_, err := waitForLoginSurfaceObserved(ctx, page, loginAwaitScan, &summary)
			if err == nil || summary.EvalTimedOut != tc.wantEvalTimedOut || summary.Failure != tc.wantFailure || client.calls != callsBeforeProbe+1 {
				t.Fatalf("summary=%+v calls=%d err=%v", summary, client.calls, err)
			}
		})
	}
}

func TestLoginAwaitScanEvaluationTimeoutRecoversAndRecordsProbeTime(t *testing.T) {
	client := &currentPageURLCDPClient{
		runtimeBlockUntilDone: []bool{true},
		runtimeResponses: [][]byte{
			nil,
			[]byte(`{"result":{"type":"object","value":{"guest":true,"wall":true}}}`),
		},
	}
	page := newCurrentPageURLSession(t, client).page
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	summary := LoginProbeSummary{Signal: "no_signal"}
	state, err := waitForLoginSurfaceObserved(ctx, page, loginAwaitScan, &summary)
	if err != nil || !state.Guest || !summary.EvalTimedOut || summary.Failure != "" || client.runtimeCall != 2 {
		t.Fatalf("state=%+v summary=%+v calls=%d err=%v", state, summary, client.runtimeCall, err)
	}
	if summary.LastValidProbeAt.Before(started.Add(15*time.Second)) || summary.LastValidProbeAt.After(time.Now()) {
		t.Fatalf("last valid probe must be a timestamp from the recovered evaluation: %s", summary.LastValidProbeAt)
	}
}

func TestLoginAwaitScanReportsRiskAndQrcodeExpiry(t *testing.T) {
	page := navigateFixturePage(t)
	for _, tc := range []struct {
		name       string
		html       string
		wantSignal string
		wantFail   string
	}{
		{name: "risk", html: `<div class="captcha-container" style="height:80px">安全验证</div>`, wantSignal: "risk_signal", wantFail: "risk_signal"},
		{name: "expired", html: `<div class="login-container"><img class="qrcode-img" width="80" height="80" src="#old"><span>二维码已过期</span></div>`, wantSignal: "login_wall_and_qrcode", wantFail: "qrcode_expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := navigateFixtureEval(page, `() => { document.body.innerHTML = '`+tc.html+`' }`); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, summary, err := NewLogin(page).WaitForLoginWithDiagnostics(ctx)
			if err == nil || summary.Signal != tc.wantSignal || summary.Failure != tc.wantFail || summary.LastValidProbeAt.IsZero() {
				t.Fatalf("summary=%+v err=%v", summary, err)
			}
		})
	}
}

func TestLoginProbeSignalDistinguishesAllDomCombinations(t *testing.T) {
	for mask := 0; mask < 8; mask++ {
		state := loginSurface{Wall: mask&1 != 0, QR: mask&2 != 0, UserEntry: mask&4 != 0}
		want := []string{
			"no_signal",
			"login_wall",
			"qrcode",
			"login_wall_and_qrcode",
			"user_entry",
			"login_wall_and_user_entry",
			"qrcode_and_user_entry",
			"login_wall_and_qrcode_and_user_entry",
		}[mask]
		if got := loginProbeSignal(state); got != want {
			t.Fatalf("mask=%03b signal=%q want %q", mask, got, want)
		}
	}
}

func TestLoginProbeDoesNotClassifyQrcodeImageAsLoginWall(t *testing.T) {
	page := navigateFixturePage(t)
	if err := navigateFixtureEval(page, `() => { document.body.innerHTML = '<img class="login-qrcode" width="80" height="80" src="#qr">' }`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	state, err := waitForLoginSurface(ctx, page, loginAwaitScan)
	if err != nil || !state.Guest || state.Wall || !state.QR || loginProbeSignal(state) != "qrcode" {
		t.Fatalf("state=%+v signal=%q err=%v", state, loginProbeSignal(state), err)
	}
}
