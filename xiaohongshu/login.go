package xiaohongshu

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/pkg/errors"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
)

const (
	// loginReadySelector 是已登录时侧栏的用户入口。上游（origin/main login.go:31,123）与本分支重写前
	// 都用它做**唯一**登录判据：有=已登录，没有=未登录。
	// 本机实测两态：已登录=true，未登录=false。
	loginReadySelector = ".main-container .user .link-wrapper .channel"
	loginQRCodeSelector = `:is(img.qrcode-img, img.login-qrcode):not(` + SelectorFeedCard + ` *)`
	// defaultLoginWaitTimeout 是等扫码的上限；只在没扫码成功时才走到。
	defaultLoginWaitTimeout = 4 * time.Minute
	// loginSurfaceWaitTimeout 是"已登录 或 登录面出现"的失败兜底：命中即返回。
	// 登录面在未登录首页上几秒内就会出现，所以这条上限只在页面极慢时才用得上。
	loginSurfaceWaitTimeout = 120 * time.Second
)

type LoginAction struct {
	page *hrod.Page
}

func NewLogin(page *hrod.Page) *LoginAction {
	return &LoginAction{page: page}
}

// loginPageState 只用于取展示用的用户名/ID，**不参与登录判定**。
type loginPageState struct {
	Guest    *bool  `json:"guest"`
	UserID   string `json:"userId"`
	Nickname string `json:"nickname"`
}

func parseLoginPageState(raw string) (loginPageState, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return loginPageState{}, errors.New("read login state returned empty value")
	}
	var state loginPageState
	if err := json.Unmarshal([]byte(trimmed), &state); err != nil {
		return loginPageState{}, err
	}
	return state, nil
}

const loginPageStateScript = `() => { const raw=((window.__INITIAL_STATE__||{}).user||{}).userInfo; let info=raw; if(info&&typeof info==="object"&&info.value!==undefined)info=info.value; if(info&&typeof info==="object"&&info.ref&&typeof info.ref==="object")info=info.ref; if(info&&typeof info==="object"&&info.value!==undefined)info=info.value; const obj=info&&typeof info==="object"?info:null; return JSON.stringify({guest:obj&&typeof obj.guest==="boolean"?obj.guest:null,userId:(obj&&(obj.userId||obj.user_id||obj.userid))||"",nickname:(obj&&(obj.nickname||obj.nickName))||""}); }`

type CurrentUser struct {
	Nickname string `json:"nickname"`
	UserID   string `json:"userId"`
}

// CurrentUser 从当前页面的 __INITIAL_STATE__ 读取登录用户信息（展示用）。
// 需在登录判定成立之后调用：复用已加载的 explore 页，不做额外导航。
func (a *LoginAction) CurrentUser(ctx context.Context) (*CurrentUser, error) {
	res, err := evalJSDirect(ctx, a.page, loginPageStateScript)
	if err != nil {
		return nil, errors.Wrap(err, "read current user state failed")
	}
	if res == nil {
		return nil, errors.New("read login state returned no value")
	}
	return currentUserFromState(res.Value.String())
}

func currentUserFromState(raw string) (*CurrentUser, error) {
	state, err := parseLoginPageState(raw)
	if err != nil {
		return nil, err
	}
	if state.Guest == nil || *state.Guest || strings.TrimSpace(state.Nickname) == "" {
		return nil, errors.New("current user not found in page state")
	}
	return &CurrentUser{Nickname: state.Nickname, UserID: strings.TrimSpace(state.UserID)}, nil
}

func (a *LoginAction) CheckLoginStatus(ctx context.Context) (bool, error) {
	return a.CheckLoginStatusOnPage(ctx, false)
}

func (a *LoginAction) CheckLoginStatusOnPage(ctx context.Context, newPage bool) (bool, error) {
	loggedIn, _, err := a.LoginStatusWithUser(ctx, newPage)
	return loggedIn, err
}

func (a *LoginAction) LoginStatusWithUser(ctx context.Context, newPage bool) (bool, *CurrentUser, error) {
	if err := a.prepareLoginPage(ctx, newPage); err != nil {
		return false, nil, err
	}
	state, err := waitForLoginSurface(ctx, a.page, loginStatusOnly)
	return state.User, state.Profile, err
}

func (a *LoginAction) prepareLoginPage(ctx context.Context, newPage bool) error {
	pp := a.page.Context(ctx)
	navigate := newPage
	if !navigate {
		onExplore, err := onExplorePage(pp)
		if err != nil {
			return errors.Wrap(err, "check explore URL")
		}
		navigate = !onExplore
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if navigate {
		if err := pp.Navigate(ExploreURL); err != nil {
			return errors.Wrap(err, "navigate to explore")
		}
	}
	return nil
}

type loginSurface struct {
	User, Guest, Expired bool
	Wall, QR, UserEntry  bool
	Src                  string
	Profile              *CurrentUser
}

type LoginProbeSummary struct {
	Signal           string
	LastValidProbeAt time.Time
	EvalTimedOut     bool
	Failure          string
}

type LoginQrcodeRefreshRequest struct {
	Result chan<- string
}

type loginQrcodeRefreshState struct {
	requests <-chan LoginQrcodeRefreshRequest
}

type loginProbeMode int

const (
	loginStatusOnly loginProbeMode = iota
	loginFetchQR
	loginCurrentQR
	loginAwaitScan
)

func waitForLoginSurface(ctx context.Context, page *hrod.Page, mode loginProbeMode) (loginSurface, error) {
	return waitForLoginSurfaceObserved(ctx, page, mode, nil)
}

func waitForLoginSurfaceObserved(ctx context.Context, page *hrod.Page, mode loginProbeMode, summary *LoginProbeSummary, refreshStates ...*loginQrcodeRefreshState) (loginSurface, error) {
	parentCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, loginSurfaceWaitTimeout)
	defer cancel()
	var refresh *loginQrcodeRefreshState
	if len(refreshStates) != 0 {
		refresh = refreshStates[0]
	}
	surfaceDeadline, _ := ctx.Deadline()
	parentDeadline, parentHasDeadline := parentCtx.Deadline()
	surfaceTimeoutOwnsDeadline := !parentHasDeadline || surfaceDeadline.Before(parentDeadline)
	const common = `(user, card, readImage) => {` + xhsVisibleJS + `
		const shown = selector => Array.from(document.querySelectorAll(selector)).find(el => !el.closest(card) && visibleWithSize(el));
		if (shown('iframe[src*="captcha"], .captcha, .captcha-container')) return {risk:"安全验证"};
		for (const el of document.querySelectorAll('[role="alert"], [role="dialog"], h1, h2, body > div, .verify-container, .error-message')) {
			if (el.closest(card) || el.querySelector(card) || !visibleWithSize(el)) continue;
			const risk = el.innerText.match(/安全验证|人机验证|滑块验证|操作频繁|访问太频繁|账号异常/);
			if (risk) return {risk:risk[0]};
		}
		const wall = shown('.login-container, .login-qrcode:not(img), .login-mask');
	`
	const statusProbe = common + `
		if (wall || shown('` + loginQRCodeSelector + `')) return {guest:true};
		if (!shown(user)) return {user:false};
		try { return {user:true, profile:(` + loginPageStateScript + `)()}; } catch { return {user:true}; }
	}`
	const qrProbe = common + `
		const qr = shown('` + loginQRCodeSelector + `');
		const userEntry = !!shown(user);
		const expiryText = /二维码\s*(?:已)?(?:过期|失效)|刷新\s*二维码/;
		const refreshText = /点击\s*刷新/;
		const visibleText = root => {
			if (!root || root === document.body || root === document.documentElement) return '';
			const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
			const visibleTextParent = parent => {
				let current = parent;
				while (current) {
					const style = window.getComputedStyle(current);
					if (style.visibility === 'hidden' || Number(style.opacity || '1') <= 0) return false;
					if (style.display !== 'contents') return visibleInCSS(current);
					current = current.parentElement;
				}
				return false;
			};
			let text = '', node;
			while ((node = walker.nextNode())) {
				const parent = node.parentElement;
				if (!parent || parent.closest(card) || !visibleTextParent(parent)) continue;
				const range = document.createRange();
				range.selectNode(node);
				if (Array.from(range.getClientRects()).some(rect => rect.width > 0 && rect.height > 0)) text += node.nodeValue || '';
			}
			return text.replace(/\s+/g, ' ').trim();
		};
		const panel = qr
			? qr.closest('.login-container') || qr.closest('.login-mask') || qr.closest('.login-qrcode:not(img)') || (qr.parentElement !== document.body && qr.parentElement !== document.documentElement ? qr.parentElement : null)
			: wall;
		const refreshTextInQrAncestors = () => {
			let region = qr?.parentElement;
			while (region && region !== document.body && region !== document.documentElement) {
				if (region.matches('.login-mask, .login-qrcode:not(img)') && refreshText.test(visibleText(region))) return true;
				if (region.matches('.login-container')) break;
				region = region.parentElement;
			}
			return false;
		};
		const expired = expiryText.test(visibleText(panel)) || refreshTextInQrAncestors();
		if (!wall && !qr && !expired) return {user:userEntry, userEntry};
		const src = readImage && !expired ? qr?.getAttribute('src')?.trim() || '' : '';
		return {guest:true, wall:!!wall, qr:!!qr, userEntry, expired, src};
	}`
	probe := qrProbe
	if mode == loginStatusOnly {
		probe = statusProbe
	}
	for {
		var request *LoginQrcodeRefreshRequest
		if refresh != nil && mode == loginAwaitScan && refresh.requests != nil {
			select {
			case next := <-refresh.requests:
				request = &next
			default:
			}
		}
		readImage := mode == loginFetchQR || mode == loginCurrentQR
		if request != nil {
			readImage = true
		}
		res, err := evalJSDirect(ctx, page, probe, loginReadySelector, SelectorFeedCard, readImage)
		if request != nil {
			var image string
			if err == nil {
				risk, _ := res.Value.Get("risk").Val().(string)
				if risk == "" && res.Value.Get("guest").Bool() && !res.Value.Get("user").Bool() && !res.Value.Get("expired").Bool() && res.Value.Get("qr").Bool() {
					image, _ = res.Value.Get("src").Val().(string)
				}
			}
			select {
			case request.Result <- image:
			default:
			}
		}
		if err == nil {
			if summary != nil {
				summary.Signal = "no_signal"
				summary.LastValidProbeAt = time.Now()
				summary.Failure = ""
			}
			if risk, _ := res.Value.Get("risk").Val().(string); risk != "" {
				if summary != nil {
					summary.Signal = "risk_signal"
					summary.Failure = "risk_signal"
				}
				return loginSurface{}, errors.New("页面出现风险信号: " + risk)
			}
			src, _ := res.Value.Get("src").Val().(string)
			state := loginSurface{
				User:      res.Value.Get("user").Bool(),
				Guest:     res.Value.Get("guest").Bool(),
				Expired:   res.Value.Get("expired").Bool(),
				Wall:      res.Value.Get("wall").Bool(),
				QR:        res.Value.Get("qr").Bool(),
				UserEntry: res.Value.Get("userEntry").Bool(),
				Src:       src,
			}
			if summary != nil {
				summary.Signal = loginProbeSignal(state)
			}
			if state.User && mode == loginStatusOnly {
				if raw, ok := res.Value.Get("profile").Val().(string); ok {
					state.Profile, _ = currentUserFromState(raw)
				}
			}
			if state.User || state.Guest && (mode != loginFetchQR || state.Expired || state.Src != "") {
				return state, nil
			}
		} else if errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() != nil {
				if summary != nil && parentCtx.Err() == nil && surfaceTimeoutOwnsDeadline {
					summary.Failure = "surface_timeout"
				}
				return loginSurface{}, errors.Wrap(err, "probe login surface")
			}
			if summary != nil {
				summary.EvalTimedOut = true
			}
		} else {
			if summary != nil && ctx.Err() == nil {
				if strings.Contains(err.Error(), "Runtime.evaluate timed out") {
					summary.EvalTimedOut = true
				}
				summary.Failure = "probe_failed"
			}
			return loginSurface{}, errors.Wrap(err, "probe login surface")
		}
		if err := page.Context(ctx).Sleep(200 * time.Millisecond); err != nil {
			if summary != nil && parentCtx.Err() == nil {
				if errors.Is(err, context.DeadlineExceeded) {
					if surfaceTimeoutOwnsDeadline {
						summary.Failure = "surface_timeout"
					}
				} else {
					summary.Failure = "probe_failed"
				}
			}
			return loginSurface{}, errors.Wrap(err, "wait for login surface")
		}
	}
}

func loginProbeSignal(state loginSurface) string {
	switch {
	case state.Wall && state.QR && state.UserEntry:
		return "login_wall_and_qrcode_and_user_entry"
	case state.Wall && state.QR:
		return "login_wall_and_qrcode"
	case state.Wall && state.UserEntry:
		return "login_wall_and_user_entry"
	case state.QR && state.UserEntry:
		return "qrcode_and_user_entry"
	case state.Wall:
		return "login_wall"
	case state.QR:
		return "qrcode"
	case state.UserEntry:
		return "user_entry"
	default:
		return "no_signal"
	}
}

func (a *LoginAction) Login(ctx context.Context) error {
	loggedIn, err := a.CheckLoginStatus(ctx)
	if err != nil {
		return err
	}
	if loggedIn {
		return nil
	}

	loginCtx := ctx
	cancel := func() {}
	if _, ok := loginCtx.Deadline(); !ok {
		loginCtx, cancel = context.WithTimeout(ctx, defaultLoginWaitTimeout)
	}
	defer cancel()

	loggedIn, err = a.WaitForLogin(loginCtx)
	if err != nil && loginCtx.Err() == nil {
		return err
	}
	if !loggedIn {
		return errors.New("等待登录完成超时")
	}
	return nil
}

func (a *LoginAction) FetchQrcodeImage(ctx context.Context) (string, bool, error) {
	return a.FetchQrcodeImageOnPage(ctx, false)
}

func (a *LoginAction) FetchQrcodeImageOnPage(ctx context.Context, newPage bool) (string, bool, error) {
	if err := a.prepareLoginPage(ctx, newPage); err != nil {
		return "", false, err
	}
	state, err := waitForLoginSurface(ctx, a.page, loginFetchQR)
	if state.Expired {
		return "", false, errQrcodeExpired
	}
	return state.Src, state.User, err
}

// CurrentQrcodeImage 在已有一个待扫码页面会话时复用它：已登录直接返回，二维码过期单独标记。
func (a *LoginAction) CurrentQrcodeImage(ctx context.Context) (string, bool, bool, error) {
	state, err := waitForLoginSurface(ctx, a.page, loginCurrentQR)
	if state.Expired {
		return "", false, true, nil
	}
	return state.Src, state.User, false, err
}

var errQrcodeExpired = errors.New("login qrcode expired")

func (a *LoginAction) WaitForLogin(ctx context.Context) (bool, error) {
	loggedIn, _, err := a.WaitForLoginWithDiagnostics(ctx)
	return loggedIn, err
}

func (a *LoginAction) WaitForLoginWithDiagnostics(ctx context.Context) (bool, LoginProbeSummary, error) {
	return a.waitForLoginWithDiagnostics(ctx, nil)
}

func (a *LoginAction) WaitForLoginWithDiagnosticsAndQrcodeRefresh(ctx context.Context, requests <-chan LoginQrcodeRefreshRequest) (bool, LoginProbeSummary, error) {
	refresh := &loginQrcodeRefreshState{requests: requests}
	return a.waitForLoginWithDiagnostics(ctx, refresh)
}

func (a *LoginAction) waitForLoginWithDiagnostics(ctx context.Context, refresh *loginQrcodeRefreshState) (bool, LoginProbeSummary, error) {
	summary := LoginProbeSummary{Signal: "no_signal"}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, summary, ctx.Err()
		case <-ticker.C:
			state, err := waitForLoginSurfaceObserved(ctx, a.page, loginAwaitScan, &summary, refresh)
			if err != nil || state.User {
				return state.User, summary, err
			}
			if state.Expired {
				summary.Failure = "qrcode_expired"
				return false, summary, errQrcodeExpired
			}
		}
	}
}
