package xiaohongshu

import (
	"context"
	"errors"
	"strings"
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
		src     string
		expired bool
	}{
		{`<div class="login-container">请在手机确认</div>`, "", false},
		{`<div class="login-mask" style="height:80px"></div><div><img class="qrcode-img" width="80" height="80" src="#old"><span>二维码已过期</span></div>`, "", true},
		{`<div><img class="login-qrcode" width="80" height="80" src="#old"><span>二维码已过期</span></div>`, "", true},
		{`<div class="login-qrcode" style="width:160px;height:120px"><div><img class="qrcode-img" width="80" height="80" src="#old"></div><div>二维码已过期</div></div>`, "", true},
		{`<div class="login-container" style="width:160px;height:120px"><div class="login-qrcode"><img class="qrcode-img" width="80" height="80" src="#old"></div><span>二维码已过期</span></div>`, "", true},
		{`<div class="login-container" style="width:160px;height:120px"><img class="qrcode-img" width="80" height="80" src="#old"><span>二维码已<strong>过期</strong></span></div>`, "", true},
		{`<img class="qrcode-img" width="80" height="80"><button>加载失败，点击刷新</button>`, "", false},
		{`<div class="login-container" style="width:160px;height:120px">二维码已过期<section class="note-item">推荐内容</section></div>`, "", true},
		{`<div class="login-container" style="width:160px;height:120px"><section class="note-item">二维码已过期</section></div>`, "", false},
		{`<div class="login-container"><div class="login-mask"><img class="qrcode-img" width="80" height="80" src="#ok"></div><button>推荐内容加载失败，点击刷新</button></div>`, "#ok", false},
		{`<div class="login-container"><div class="login-mask"><img class="qrcode-img" width="80" height="80" src="#old"><span style="display:contents">点击刷新</span></div></div>`, "", true},
		{`<div class="login-container"><div class="login-mask"><div class="login-qrcode"><img class="qrcode-img" width="80" height="80" src="#old"></div><span style="display:contents">点击刷新</span></div></div>`, "", true},
		{`<div class="login-container" style="width:160px;height:120px"><img class="qrcode-img" width="80" height="80" src="#old"><span style="display:contents">二维码已过期</span></div>`, "", true},
	} {
		if err := navigateFixtureEval(page, `() => { document.body.innerHTML = '`+tc.html+`' }`); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		src, user, expired, err := NewLogin(page).CurrentQrcodeImage(ctx)
		cancel()
		if err != nil || src != tc.src || user || expired != tc.expired {
			t.Fatalf("%s: src=%q user=%v expired=%v err=%v", tc.html, src, user, expired, err)
		}
	}
}

func TestLoginProbeIgnoresOrdinaryRefreshText(t *testing.T) {
	page := navigateFixturePage(t)
	userEntry := `<div class="main-container"><div class="user"><div class="link-wrapper"><span class="channel">我</span></div></div></div>`
	for _, tc := range []struct {
		name string
		html string
		user bool
	}{
		{name: "logged in", html: userEntry + `<button>加载失败，点击刷新</button>`, user: true},
		{name: "no login signal", html: `<button>加载失败，点击刷新</button>`},
		{name: "help text without login panel", html: userEntry + `<a>二维码已过期怎么办？</a>`, user: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := navigateFixtureEval(page, `() => { document.body.innerHTML = '`+tc.html+`' }`); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []loginProbeMode{loginStatusOnly, loginAwaitScan} {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				state, err := waitForLoginSurface(ctx, page, mode)
				cancel()
				if tc.user {
					if err != nil || !state.User || state.Expired {
						t.Fatalf("mode=%v state=%+v err=%v", mode, state, err)
					}
				} else if state.Expired || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("mode=%v state=%+v err=%v", mode, state, err)
				}
			}
		})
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

func receiveLoginQrcodeRefreshResult(t *testing.T, result <-chan string) string {
	t.Helper()
	select {
	case image := <-result:
		return image
	case <-time.After(time.Second):
		t.Fatal("login QR refresh result did not arrive")
		return ""
	}
}

func TestLoginQrcodeRefreshReturnsCurrentImage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		probe     string
		wantImage string
	}{
		{name: "same visible source", probe: `{"guest":true,"wall":true,"qr":true,"src":"old-image"}`, wantImage: "old-image"},
		{name: "replaced source", probe: `{"guest":true,"wall":true,"qr":true,"src":"new-image"}`, wantImage: "new-image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &currentPageURLCDPClient{runtimeResponses: [][]byte{
				[]byte(`{"result":{"type":"object","value":` + tc.probe + `}}`),
				[]byte(`{"result":{"type":"object","value":{"user":true}}}`),
			}}
			page := newCurrentPageURLSession(t, client).page
			requests := make(chan LoginQrcodeRefreshRequest, 1)
			result := make(chan string, 1)
			requests <- LoginQrcodeRefreshRequest{Result: result}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			loggedIn, _, err := NewLogin(page).WaitForLoginWithDiagnosticsAndQrcodeRefresh(ctx, requests)
			if err != nil || !loggedIn {
				t.Fatalf("loggedIn=%v err=%v", loggedIn, err)
			}
			got := receiveLoginQrcodeRefreshResult(t, result)
			if got != tc.wantImage {
				t.Fatalf("refresh image=%q", got)
			}
			if client.runtimeCall != 2 || !strings.HasSuffix(client.runtimeExpressions[0], `true)`) {
				t.Fatalf("refresh probe did not read the current image: calls=%d expressions=%v", client.runtimeCall, client.runtimeExpressions)
			}
			if !strings.HasSuffix(client.runtimeExpressions[1], `false)`) {
				t.Fatalf("ordinary scan probe should not read image data: %s", client.runtimeExpressions[1])
			}
		})
	}
}

func TestLoginQrcodeRefreshRejectsMissingImageExpiryAndRisk(t *testing.T) {
	for _, tc := range []struct {
		name       string
		probe      string
		wantExpiry bool
		wantRisk   bool
	}{
		{name: "no current image", probe: `{"guest":true,"wall":true,"qr":true}`},
		{name: "visible expiry", probe: `{"guest":true,"wall":true,"qr":true,"expired":true}`, wantExpiry: true},
		{name: "risk remains an error", probe: `{"risk":"安全验证"}`, wantRisk: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &currentPageURLCDPClient{runtimeResponses: [][]byte{[]byte(`{"result":{"type":"object","value":` + tc.probe + `}}`)}}
			page := newCurrentPageURLSession(t, client).page
			requests := make(chan LoginQrcodeRefreshRequest, 1)
			result := make(chan string, 1)
			requests <- LoginQrcodeRefreshRequest{Result: result}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			state, err := waitForLoginSurfaceObserved(ctx, page, loginAwaitScan, nil, &loginQrcodeRefreshState{requests: requests})
			if tc.wantRisk {
				if err == nil || err.Error() != "页面出现风险信号: 安全验证" {
					t.Fatalf("risk signal was not preserved: state=%+v err=%v", state, err)
				}
			} else if err != nil || state.Expired != tc.wantExpiry || !state.Guest {
				t.Fatalf("state=%+v err=%v", state, err)
			}
			if got := receiveLoginQrcodeRefreshResult(t, result); got != "" {
				t.Fatalf("probe without a current image returned one: %q", got)
			}
		})
	}
}

func TestQrcodeExpiryDetectionIsSharedByInitialAndRefresh(t *testing.T) {
	page := navigateFixturePage(t)
	if err := navigateFixtureEval(page, `() => { document.body.innerHTML = '<div><img class="qrcode-img" width="80" height="80" src="#old"><div>二维码已过期</div></div>' }`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	initial, err := waitForLoginSurface(ctx, page, loginFetchQR)
	if err != nil || !initial.Expired || initial.Src != "" {
		t.Fatalf("initial probe missed visible sibling expiry: state=%+v err=%v", initial, err)
	}
	requests := make(chan LoginQrcodeRefreshRequest, 1)
	result := make(chan string, 1)
	requests <- LoginQrcodeRefreshRequest{Result: result}
	refreshed, err := waitForLoginSurfaceObserved(ctx, page, loginAwaitScan, nil, &loginQrcodeRefreshState{requests: requests})
	if err != nil || !refreshed.Expired || refreshed.Src != "" {
		t.Fatalf("refresh probe missed visible sibling expiry: state=%+v err=%v", refreshed, err)
	}
	if image := receiveLoginQrcodeRefreshResult(t, result); image != "" {
		t.Fatalf("expired visible QR was returned: %q", image)
	}
}

func TestLoginQrcodeRefreshArrivingDuringEvaluationUsesNextProbe(t *testing.T) {
	client := &currentPageURLCDPClient{
		runtimeBlockUntilDone: []bool{true},
		runtimeStarted:        make(chan struct{}, 1),
		runtimeRelease:        make(chan struct{}, 1),
		runtimeResponses: [][]byte{
			[]byte(`{"result":{"type":"object","value":{"guest":true,"wall":true,"qr":true}}}`),
			[]byte(`{"result":{"type":"object","value":{"guest":true,"wall":true,"qr":true,"src":"current-image"}}}`),
		},
	}
	page := newCurrentPageURLSession(t, client).page
	requests := make(chan LoginQrcodeRefreshRequest, 1)
	result := make(chan string, 1)
	refresh := &loginQrcodeRefreshState{requests: requests}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := waitForLoginSurfaceObserved(ctx, page, loginAwaitScan, nil, refresh)
		done <- err
	}()
	select {
	case <-client.runtimeStarted:
	case <-ctx.Done():
		t.Fatal("first scan probe did not start")
	}
	requests <- LoginQrcodeRefreshRequest{Result: result}
	client.runtimeRelease <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	state, err := waitForLoginSurfaceObserved(ctx, page, loginAwaitScan, nil, refresh)
	if err != nil || !state.Guest {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	if got := receiveLoginQrcodeRefreshResult(t, result); got != "current-image" {
		t.Fatalf("refresh image=%q", got)
	}
	if client.runtimeCall != 2 || !strings.HasSuffix(client.runtimeExpressions[0], `false)`) || !strings.HasSuffix(client.runtimeExpressions[1], `true)`) {
		t.Fatalf("request during evaluation was not handled by the next probe: calls=%d expressions=%v", client.runtimeCall, client.runtimeExpressions)
	}
}
