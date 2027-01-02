package xiaohongshu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/humanize"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
)

const aiProbeNodeRunner = `const {expr,state,href,input,selected,hidden,textareaInput,textareaCount,textareaHidden,textareaCovered,textareaDisabled,textareaAncestor,textareaNoCheckVisibility,competingSearchInput} = JSON.parse(require("fs").readFileSync(0,"utf8"))
const searchInput = {isConnected:true,tagName:"INPUT",value:input,innerText:input,textContent:input,select:()=>{}}
const textarea = {isConnected:true,tagName:"TEXTAREA",value:textareaInput || input,hidden:textareaHidden,readOnly:false,
  matches:(selector)=>selector === ":disabled" && textareaDisabled,
  getAttribute:(name)=>name === "aria-hidden" && textareaHidden ? "true" : name === "aria-disabled" && textareaDisabled ? "true" : null,
  closest:(selector)=>textareaAncestor && selector.includes(textareaAncestor) ? {} : null,
  ...(textareaNoCheckVisibility ? {} : {checkVisibility:()=>!textareaHidden}),
  getBoundingClientRect:()=>({left:10,top:20,width:100,height:40}),
  contains:(target)=>target === textarea}
const value = require("vm").runInNewContext(expr, {
  URL, location:{href},
  window:{__INITIAL_STATE__:state,getComputedStyle:()=>({display:"block",visibility:"visible",opacity:"1"})},
  document:{activeElement:searchInput,querySelectorAll:(selector)=>{
      if (selector === "#search-input-ai") return Array.from({length:textareaCount},()=>textarea)
      return []
    },
    elementFromPoint:()=>textareaCovered?{id:"overlay"}:textarea,
    querySelector:(selector)=>{
    const text = String(selector)
    if (text.includes('data-xhs-mcp-search-input="selected"')) {
      if (text.includes(':not([aria-hidden="true"])')) return selected && !hidden?searchInput:null
      return selected?searchInput:null
    }
    if (competingSearchInput && text === competingSearchInput) return searchInput
    return null
  },execCommand:()=>true}
})
process.stdout.write(value)`

type searchP0CDPClient struct {
	inputProbe           string
	searchInputProbeFound bool
	inputProbeDelay       time.Duration
	inputProbeMiss        bool
	inputProbeHook        func(context.Context, int) ([]byte, error)
	inputProbeCalls       int
	inputProbeRequests    []string
	inputElementHook      func(context.Context) ([]byte, error)
	inputElementPending   bool
	inputElementCalls     int
	inputElementRequests  []string
	inputEvents            []string
	probeErr             error
	eventCh              chan *cdp.Event
	eventOnce            sync.Once
	closeOnce            sync.Once
	panelOpen            bool
	panelProbes          int
	buttonClicks         int
	hit                  bool
	mouseEvents          []proto.InputDispatchMouseEventType
	feedBatch            bool
	searchRoute          bool
	searchAIRoute        bool
	searchKeyword        string
	collections          int
	collectionTimeouts   []proto.RuntimeTimeDelta
	homeCollectionResult string
	searchResult         string
	cancelCollection     context.CancelFunc
	collectionErr        error
	homeReadErr          error
	aiProbeErr           error
	aiProbeHook          func(context.Context, int) ([]byte, error)
	aiStateFixture       json.RawMessage
	aiFixtureHref        string
	aiFixtureInput       string
	aiFixtureUnselected  bool
	aiFixtureHidden      bool
	aiFixtureTextareaInput string
	aiFixtureTextareaCount    int
	aiFixtureTextareaHidden   bool
	aiFixtureTextareaCovered  bool
	aiFixtureTextareaDisabled bool
	aiFixtureTextareaAncestor          string
	aiFixtureTextareaNoCheckVisibility bool
	aiFixtureCompetingSearchInput      string
	searchStateFixture   json.RawMessage
	searchResultFixture  json.RawMessage
	searchFixtureHref    string
	searchResultHref     string
	searchFixtureInput      string
	searchResultInput       string
	searchFixtureUnselected bool
	searchBaselineProbes    int
	searchKeywordOnInput    string
	searchInputCleared      bool
	endSignalErr            error
	aiProbes                int
	aiProbeExpressions      []string
	targetCalls             int
	targetErrAt             int
	targetErr               error
	navigateErr             error
}

func (c *searchP0CDPClient) Event() <-chan *cdp.Event {
	c.eventOnce.Do(func() {
		c.eventCh = make(chan *cdp.Event)
	})
	return c.eventCh
}

func (c *searchP0CDPClient) Close() {
	c.eventOnce.Do(func() {
		c.eventCh = make(chan *cdp.Event)
	})
	c.closeOnce.Do(func() {
		close(c.eventCh)
	})
}

func (c *searchP0CDPClient) Call(ctx context.Context, _ string, method string, params interface{}) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	request, _ := json.Marshal(params)
	requestText := string(request)
	if c.inputElementPending && c.inputElementHook != nil {
		c.inputElementPending = false
		c.inputElementCalls++
		c.inputElementRequests = append(c.inputElementRequests, requestText)
		return c.inputElementHook(ctx)
	}
	if strings.Count(requestText, searchInputElementMode) > 1 &&
		(len(c.searchStateFixture) > 0 || c.inputProbeHook != nil || c.searchInputProbeFound || c.inputProbeMiss || c.inputProbeDelay > 0) {
		c.inputProbeCalls++
		c.inputProbeRequests = append(c.inputProbeRequests, requestText)
		if c.inputProbeHook != nil {
			result, err := c.inputProbeHook(ctx, c.inputProbeCalls)
			if err == nil && strings.Contains(string(result), `"subtype":"node"`) {
				c.inputElementPending = c.inputElementHook != nil
			}
			return result, err
		}
		if c.inputProbeDelay > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(c.inputProbeDelay):
			}
		}
		if c.inputProbeMiss {
			probe, _ := json.Marshal(searchInputProbe{HasSearchInput: false, SearchInputVisible: false})
			return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, string(probe))), nil
		}
		c.inputElementPending = c.inputElementHook != nil
		return []byte(`{"result":{"type":"object","subtype":"node","className":"HTMLInputElement","objectId":"search-input"}}`), nil
	}
	if c.searchKeywordOnInput != "" && (method == "Input.dispatchKeyEvent" || method == "Input.insertText") {
		c.searchKeyword = c.searchKeywordOnInput
		c.searchRoute = true
		c.searchInputCleared = false
	}
	if c.inputProbe != "" {
		switch method {
		case "Runtime.evaluate", "Runtime.callFunctionOn", "DOM.focus", "Input.dispatchKeyEvent", "Input.insertText":
			c.inputEvents = append(c.inputEvents, method)
		}
	}

	switch method {
	case "Target.attachToTarget":
		return []byte(`{"sessionId":"session-1"}`), nil
	case "Page.navigate":
		return []byte(`{}`), c.navigateErr
	case "Target.getTargetInfo":
		c.targetCalls++
		if c.targetCalls == c.targetErrAt && c.targetErr != nil {
			return nil, c.targetErr
		}
		if c.navigateErr != nil {
			return []byte(`{"targetInfo":{"targetId":"target-1","url":"about:blank"}}`), nil
		}
		if c.searchRoute {
			keyword := c.searchKeyword
			if keyword == "" {
				keyword = "same"
			}
			route := "/search_result"
			if c.searchAIRoute {
				route = "/search_result_ai"
			}
			return []byte(fmt.Sprintf(`{"targetInfo":{"targetId":"target-1","url":"https://www.xiaohongshu.com%s?keyword=%s"}}`, route, keyword)), nil
		}
		if c.feedBatch {
			return []byte(`{"targetInfo":{"targetId":"target-1","url":"https://www.xiaohongshu.com/explore"}}`), nil
		}
		return []byte(`{}`), nil
	case "Runtime.evaluate":
		request, ok := params.(proto.RuntimeEvaluate)
		if !ok {
			raw, _ := json.Marshal(params)
			_ = json.Unmarshal(raw, &request)
		}
		switch {
		case strings.Contains(request.Expression, "const search = unwrapRef(rootState?.search)"):
			c.aiProbes++
			c.aiProbeExpressions = append(c.aiProbeExpressions, request.Expression)
			if len(c.aiStateFixture) > 0 {
				href := c.aiFixtureHref
				if href == "" {
					href = "https://www.xiaohongshu.com/search_result_ai?keyword=same"
				}
				input, err := json.Marshal(struct {
					Expr     string          `json:"expr"`
					State    json.RawMessage `json:"state"`
					Href     string          `json:"href"`
					Input    string          `json:"input"`
					Selected bool            `json:"selected"`
					Hidden   bool            `json:"hidden"`
					TextareaInput string `json:"textareaInput"`
					TextareaCount    int  `json:"textareaCount"`
					TextareaHidden              bool   `json:"textareaHidden"`
					TextareaCovered             bool   `json:"textareaCovered"`
					TextareaDisabled            bool   `json:"textareaDisabled"`
					TextareaAncestor             string `json:"textareaAncestor"`
					TextareaNoCheckVisibility bool `json:"textareaNoCheckVisibility"`
					CompetingSearchInput         string `json:"competingSearchInput"`
				}{
					Expr: request.Expression, State: c.aiStateFixture, Href: href, Input: c.aiFixtureInput,
					Selected: !c.aiFixtureUnselected, Hidden: c.aiFixtureHidden,
					TextareaInput: c.aiFixtureTextareaInput,
					TextareaCount: c.aiFixtureTextareaCount, TextareaHidden: c.aiFixtureTextareaHidden,
					TextareaCovered: c.aiFixtureTextareaCovered, TextareaDisabled: c.aiFixtureTextareaDisabled,
					TextareaAncestor: c.aiFixtureTextareaAncestor,
					TextareaNoCheckVisibility: c.aiFixtureTextareaNoCheckVisibility,
					CompetingSearchInput: c.aiFixtureCompetingSearchInput,
				})
				if err != nil {
					return nil, err
				}
			cmd := exec.CommandContext(ctx, "node", "-e", aiProbeNodeRunner)
			cmd.Stdin = bytes.NewReader(input)
			output, err := cmd.CombinedOutput()
			if err != nil {
				return nil, fmt.Errorf("执行生产 AI 探针 JS: %w: %s", err, output)
			}
			return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, string(output))), nil
			}
			if c.aiProbeHook != nil {
				return c.aiProbeHook(ctx, c.aiProbes)
			}
			if c.aiProbeErr != nil {
				return nil, c.aiProbeErr
			}
			return []byte(`{"result":{"type":"string","value":"{}"}}`), nil
		case c.searchKeywordOnInput != "" && strings.Contains(request.Expression, `document.execCommand("delete", false)`):
			c.searchInputCleared = true
			return []byte(`{"result":{"type":"boolean","value":true}}`), nil
		case c.searchKeywordOnInput != "" && strings.Contains(request.Expression, "focused: el === document.activeElement"):
			value := c.searchKeyword
			if c.searchInputCleared {
				value = ""
			}
			state, _ := json.Marshal(map[string]any{"found": true, "focused": true, "empty": value == "", "value": value})
			return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, string(state))), nil
		case len(c.searchStateFixture) > 0 && strings.Contains(request.Expression, "const navSearchInput = document.querySelector("):
			href := c.searchFixtureHref
			if href == "" {
				href = "https://www.xiaohongshu.com/search_result?keyword=old"
			}
			probe, _ := json.Marshal(searchInputProbe{
				URL: href, ReadyState: "complete", HasApp: true,
				HasSearchInput: true, SearchInputVisible: true, SelectedSelector: "#search-input-ai",
			})
			return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, string(probe))), nil
		case len(c.searchStateFixture) > 0 && strings.Contains(request.Expression, "trusted_search_route"):
			c.searchBaselineProbes++
			state, href, inputValue := c.searchStateFixture, c.searchFixtureHref, c.searchFixtureInput
			selected := !c.searchFixtureUnselected
			if c.searchBaselineProbes > 1 && len(c.searchResultFixture) > 0 {
				state, href, inputValue = c.searchResultFixture, c.searchResultHref, c.searchResultInput
			}
			input, err := json.Marshal(struct {
				Expr     string          `json:"expr"`
				State    json.RawMessage `json:"state"`
				Href     string          `json:"href"`
				Input    string          `json:"input"`
				Selected bool            `json:"selected"`
			}{request.Expression, state, href, inputValue, selected})
			if err != nil {
				return nil, err
			}
			cmd := exec.CommandContext(ctx, "node", "-e", aiProbeNodeRunner)
			cmd.Stdin = bytes.NewReader(input)
			output, err := cmd.CombinedOutput()
			if err != nil {
				return nil, fmt.Errorf("执行生产搜索基线 JS: %w: %s", err, output)
			}
			return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, string(output))), nil
		case c.feedBatch && !c.searchRoute && strings.Contains(request.Expression, "out.home_feed_count = sizeOf(unwrap(state.feed?.feeds))"):
			return []byte(`{"result":{"type":"string","value":"{\"home_feed_count\":1}"}}`), nil
		case c.feedBatch && strings.Contains(request.Expression, "Array.isArray(feeds?.value)"):
			return []byte(`{"result":{"type":"boolean","value":true}}`), nil
		case c.feedBatch && strings.Contains(request.Expression, "includeState"):
			c.collections++
			c.collectionTimeouts = append(c.collectionTimeouts, request.Timeout)
			if c.cancelCollection != nil {
				c.cancelCollection()
			}
			if c.collectionErr != nil {
				return nil, c.collectionErr
			}
			collectionResult := `{"dom":[{"id":"a","modelType":"note"},{"id":"b","modelType":"note"}],"state":[]}`
			if c.searchRoute && c.searchResult != "" {
				collectionResult = c.searchResult
			} else if !c.searchRoute && c.homeCollectionResult != "" {
				collectionResult = c.homeCollectionResult
			}
			encoded, _ := json.Marshal(collectionResult)
			return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%s}}`, encoded)), nil
		case strings.Contains(request.Expression, ".filter-panel"):
			c.panelProbes++
			if c.panelOpen {
				return []byte(`{"result":{"type":"boolean","value":true}}`), nil
			}
			return []byte(`{"result":{"type":"boolean","value":false}}`), nil
		case strings.TrimSpace(request.Expression) == "window":
			return []byte(`{"result":{"type":"object","objectId":"window"}}`), nil
		default:
			return []byte(`{"result":{"type":"object","objectId":"window"}}`), nil
		}
	case "Runtime.callFunctionOn":
		request, ok := params.(proto.RuntimeCallFunctionOn)
		if !ok {
			raw, _ := json.Marshal(params)
			_ = json.Unmarshal(raw, &request)
		}
		if c.inputProbe != "" && c.searchKeywordOnInput == "" && len(c.inputEvents) > 32 {
			return nil, fmt.Errorf("search typing CDP call budget exceeded: %s", request.FunctionDeclaration)
		}
		if c.inputProbe != "" && strings.Contains(request.FunctionDeclaration, "/* visible */") {
			return []byte(`{"result":{"type":"boolean","value":true}}`), nil
		}
		if c.inputProbe != "" && strings.Contains(request.FunctionDeclaration, "innerWidth: window.innerWidth") {
			return []byte(`{"result":{"type":"object","value":{"innerWidth":800,"innerHeight":600}}}`), nil
		}
		if c.inputProbe != "" && strings.Contains(request.FunctionDeclaration, "const centerHit =") {
			c.inputEvents = append(c.inputEvents, "probe")
			return []byte(`{"result":{"type":"object","value":{"found":true,"target":{"left":10,"top":20,"right":110,"bottom":60},"visible":{"left":0,"top":0,"right":800,"bottom":600},"centerHit":true` + c.inputProbe + `}}}`), c.probeErr
		}
		if strings.Contains(request.FunctionDeclaration, ".end-container, .no-more") {
			if c.endSignalErr != nil {
				return nil, c.endSignalErr
			}
			return []byte(`{"result":{"type":"boolean","value":true}}`), nil
		}
		switch {
		case c.feedBatch && strings.Contains(request.FunctionDeclaration, "window.__INITIAL_STATE__.feed"):
			if c.homeReadErr != nil {
				return nil, c.homeReadErr
			}
			return []byte(`{"result":{"type":"string","value":"[]"}}`), nil
		case c.feedBatch && strings.Contains(request.FunctionDeclaration, "Array.isArray(feeds?.value)"):
			return []byte(`{"result":{"type":"boolean","value":true}}`), nil
		case strings.TrimSpace(request.FunctionDeclaration) == "() => window":
			return []byte(`{"result":{"type":"object","objectId":"window"}}`), nil
		case strings.Contains(request.FunctionDeclaration, "JSON.stringify([window.innerWidth, window.innerHeight])"):
			return []byte(`{"result":{"type":"string","value":"[800,600]"}}`), nil
		case strings.Contains(request.FunctionDeclaration, "getComputedStyle(this).visibility"):
			return []byte(`{"result":{"type":"string","value":"visible"}}`), nil
		case c.searchKeywordOnInput != "" && strings.Contains(request.FunctionDeclaration, "const clickable = visible && hit"):
			return []byte(`{"result":{"type":"string","value":"{\"connected\":true,\"visible\":true,\"clickable\":true,\"left\":10,\"top\":20,\"width\":100,\"height\":40}"}}`), nil
		case strings.Contains(request.FunctionDeclaration, "elementFromPoint"):
			if c.hit {
				return []byte(`{"result":{"type":"boolean","value":true}}`), nil
			}
			return []byte(`{"result":{"type":"boolean","value":false}}`), nil
		default:
			return []byte(`{"result":{"type":"object","subtype":"node","objectId":"filter-button"}}`), nil
		}
	case "DOM.getContentQuads":
		return []byte(`{"quads":[[10,20,110,20,110,60,10,60]]}`), nil
	case "Input.dispatchMouseEvent":
		request, ok := params.(proto.InputDispatchMouseEvent)
		if !ok {
			raw, _ := json.Marshal(params)
			_ = json.Unmarshal(raw, &request)
		}
		c.mouseEvents = append(c.mouseEvents, request.Type)
		if request.Type == proto.InputDispatchMouseEventTypeMouseReleased {
			c.buttonClicks++
			c.panelOpen = true
		}
		return []byte(`{}`), nil
	}
	return []byte(`{}`), nil
}

func TestSearchTypingCDP(t *testing.T) {
	var baseline string
	for _, mode := range []string{"ordinary", "focused", "missing", "cancel"} {
		client := &searchP0CDPClient{}
		page, el := newSearchP0Element(t, client)
		cfg := humanize.DefaultConfig()
		cfg.Keyboard.TypoProbability = 0
		actor := humanize.New(page, cfg)
		client.inputProbe = `,"focusedTarget":true`
		if mode == "missing" {
			client.inputProbe = ` `
		}
		if err := actor.Mouse.Click(el); err != nil {
			t.Fatal(err)
		}
		client.inputEvents = nil
		if mode == "cancel" {
			client.probeErr = context.Canceled
		}
		var err error
		if mode == "ordinary" {
			err = actor.Keyboard.Type(el, "a中")
		} else {
			err = actor.Keyboard.TypeAfterClick(el, "a中", "#q")
		}
		trace := strings.Join(client.inputEvents, " ")
		if mode == "cancel" {
			if !errors.Is(err, context.Canceled) || client.buttonClicks != 1 || strings.Contains(trace, "Input.") {
				t.Fatalf("cancel: %s err=%v", trace, err)
			}
			continue
		}
		want := 2
		if mode == "focused" {
			want = 1
		}
		if mode == "ordinary" {
			baseline = trace
		}
		if err != nil || client.buttonClicks != want || trace != baseline || strings.Count(trace, "probe") != 1 || !strings.HasSuffix(trace, "Input.dispatchKeyEvent Input.insertText") {
			t.Fatalf("%s: clicks=%d trace=%s baseline=%s err=%v", mode, client.buttonClicks, trace, baseline, err)
		}
		if err := actor.Keyboard.Type(el, "b"); err != nil || client.buttonClicks != want {
			t.Fatalf("%s: repeated input clicks=%d err=%v", mode, client.buttonClicks, err)
		}
	}
}

func newSearchP0Element(t *testing.T, client *searchP0CDPClient) (*rod.Page, *rod.Element) {
	t.Helper()
	browserCtx, cancelBrowser := context.WithCancel(context.Background())
	browser := rod.New().Context(browserCtx).NoDefaultDevice().ControlURL("").Client(client)
	if err := browser.Connect(); err != nil {
		t.Fatalf("初始化 search fake rod browser: %v", err)
	}
	browserEvents := browser.Event()
	t.Cleanup(func() {
		client.Close()
		select {
		case <-browserEvents:
		case <-time.After(time.Second):
			t.Errorf("search fake rod browser 事件 goroutine 未退出")
		}
		cancelBrowser()
	})
	page, err := browser.PageFromTarget("target-1")
	if err != nil {
		t.Fatalf("初始化 search fake rod page: %v", err)
	}
	element, err := page.Element("div.filter")
	if err != nil {
		t.Fatalf("初始化 search fake filter element: %v", err)
	}
	return page, element
}

func TestSelectorSearchInputCoversTextarea(t *testing.T) {
	if !strings.Contains(SelectorSearchInput, "#search-input-ai") {
		t.Fatalf("SelectorSearchInput must include #search-input-ai, got: %s", SelectorSearchInput)
	}
	if strings.Contains(SelectorSearchInput, "textarea.search-input-ai") {
		t.Fatalf("SelectorSearchInput must not include wrong class selector textarea.search-input-ai, got: %s", SelectorSearchInput)
	}
}

func TestSearchCollectTiming(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true}
	client.searchResult = `{"dom":[{"id":"a","modelType":"note"},{"id":"b","modelType":"note"}],"state":[{"id":"a","modelType":"note","noteCard":{"displayTitle":"` + strings.Repeat("标题", 2048) + `"}},{"modelType":"hot_query"}]}`
	raw, _ := newSearchP0Element(t, client)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(ctx)
	var attempts []searchCollectAttempt
	feeds, err := collectSearchFeedsFirstBatchTimed(ctx, page, nil, &attempts)
	if err != nil || len(feeds) != 2 || len(attempts) != 1 || client.collections != 1 || len(client.collectionTimeouts) != 1 ||
		client.collectionTimeouts[0] < 9_000 || client.collectionTimeouts[0] > 10_000 {
		t.Fatalf("unexpected collection: calls=%d attempts=%+v err=%v", client.collections, attempts, err)
	}
	a := attempts[0]
	if a.Number != 1 || a.DOM != 2 || a.State != 1 || a.Bytes != len(client.searchResult) || a.BudgetMS <= 0 || a.Parent != "ok" || a.Result != "ok" || a.ParseUS <= 0 || a.ParseUS > a.ElapsedUS {
		t.Fatalf("unexpected metrics: %+v", a)
	}

	client.collections = 0
	client.collectionTimeouts = nil
	client.collectionErr = fmt.Errorf("private: %w", context.DeadlineExceeded)
	attempts = nil
	counter := &evalTimeoutCounter{}
	_, err = collectSearchFeedsFirstBatchTimed(ctx, page, counter, &attempts)
	if err != client.collectionErr || !errors.Is(err, context.DeadlineExceeded) || len(attempts) != 1 || attempts[0].Number != 1 ||
		client.collections != 1 || counter.timeouts != 1 || len(client.collectionTimeouts) != 1 ||
		client.collectionTimeouts[0] < 9_000 || client.collectionTimeouts[0] > 10_000 {
		t.Fatalf("unexpected single timeout: %+v counter=%+v err=%v", attempts, counter, err)
	}
	if searchCollectClass(err) != "deadline" || attempts[0].Parent != "ok" || strings.Contains(fmt.Sprintf("%+v", attempts), "private") {
		t.Fatal("expected redacted deadline")
	}
}

func TestSearchCollectTimeoutUsesParentBudgetAndContinuationKeepsFiveSeconds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true}
	raw, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(ctx)
	if _, err := collectSearchFeedsFirstBatchTimed(ctx, page, nil, nil); err != nil {
		t.Fatal(err)
	}
	if client.collections != 1 || len(client.collectionTimeouts) != 1 || client.collectionTimeouts[0] <= 0 || client.collectionTimeouts[0] > 2_000 {
		t.Fatalf("first batch exceeded parent budget: calls=%d timeouts=%v", client.collections, client.collectionTimeouts)
	}

	continuation := &searchP0CDPClient{feedBatch: true, searchRoute: true}
	continuationRaw, _ := newSearchP0Element(t, continuation)
	continuationPage := (&hrod.Page{Rod: continuationRaw, Keyboard: continuationRaw.Keyboard}).Context(context.Background())
	if _, err := collectSearchFeeds(context.Background(), continuationPage, nil); err != nil {
		t.Fatal(err)
	}
	if continuation.collections != 1 || len(continuation.collectionTimeouts) != 1 ||
		continuation.collectionTimeouts[0] < 4_900 || continuation.collectionTimeouts[0] > 5_000 {
		t.Fatalf("continuation timeout changed: calls=%d timeouts=%v", continuation.collections, continuation.collectionTimeouts)
	}
	continuation.collections = 0
	continuation.collectionTimeouts = nil
	continuation.collectionErr = fmt.Errorf("private: %w", context.DeadlineExceeded)
	if _, err := collectSearchFeeds(context.Background(), continuationPage, nil); !errors.Is(err, context.DeadlineExceeded) ||
		continuation.collections != 2 || len(continuation.collectionTimeouts) != 2 ||
		continuation.collectionTimeouts[0] < 4_900 || continuation.collectionTimeouts[0] > 5_000 ||
		continuation.collectionTimeouts[1] < 4_900 || continuation.collectionTimeouts[1] > 5_000 {
		t.Fatalf("continuation retry changed: calls=%d timeouts=%v err=%v", continuation.collections, continuation.collectionTimeouts, err)
	}
}

func TestSearchCollectSingleAttemptPreservesEmptyAndParseErrors(t *testing.T) {
	for _, tc := range []struct {
		name, result, class string
	}{
		{name: "empty result", result: `{"dom":[],"state":[]}`, class: "no_feeds"},
		{name: "parse error", result: "not-json", class: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchResult: tc.result}
			raw, _ := newSearchP0Element(t, client)
			page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(context.Background())
			var attempts []searchCollectAttempt
			feeds, err := collectSearchFeedsFirstBatchTimed(context.Background(), page, nil, &attempts)
			if err == nil || feeds != nil || searchCollectClass(err) != tc.class || client.collections != 1 || len(attempts) != 1 || attempts[0].Number != 1 {
				t.Fatalf("calls=%d attempts=%+v feeds=%v err=%v", client.collections, attempts, feeds, err)
			}
		})
	}
}

func TestSearchCollectStopsOnCancellationOrFatal(t *testing.T) {
	for _, tc := range []struct {
		name, parent, result string
		failure, want        error
	}{
		{"parent canceled", "canceled", "canceled", context.DeadlineExceeded, context.Canceled},
		{"fatal renderer", "ok", "fatal_renderer", ErrFatalRendererError, ErrFatalRendererError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := &searchP0CDPClient{feedBatch: true, searchRoute: true, collectionErr: tc.failure}
			raw, _ := newSearchP0Element(t, client)
			page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(ctx)
			if tc.want == context.Canceled {
				client.cancelCollection = cancel
			}
			var attempts []searchCollectAttempt
			feeds, err := collectSearchFeedsFirstBatchTimed(ctx, page, nil, &attempts)
			if !errors.Is(err, tc.want) || feeds != nil || client.collections != 1 || len(attempts) != 1 || attempts[0].Parent != tc.parent || attempts[0].Result != tc.result {
				t.Fatalf("calls=%d attempts=%+v feeds=%v err=%v", client.collections, attempts, feeds, err)
			}
		})
	}
}

func TestSearchCollectWrappedDeadlineAndLogRedaction(t *testing.T) {
	const keyword = "private-query"
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: keyword}
	session := newFocusedSearchBatchSession(t, client)
	failure := fmt.Errorf("private-error https://private.invalid/private-body: %w", context.DeadlineExceeded)
	client.collectionErr = failure
	client.targetCalls, client.collections, client.aiProbes = 0, 0, 0
	var output bytes.Buffer
	logger := logrus.StandardLogger()
	previous, level := logger.Out, logger.GetLevel()
	defer logger.SetLevel(level)
	defer logger.SetOutput(previous)
	logger.SetOutput(&output)
	logger.SetLevel(logrus.InfoLevel)
	result, next, more, err := session.SearchBatchWithAI(context.Background(), keyword, nil, nil, 1)
	logger.SetOutput(previous)
	if err != failure || !errors.Is(err, context.DeadlineExceeded) || result.Feeds != nil || result.AIChat != nil || next != nil || more {
		t.Fatalf("unexpected propagation: result=%+v next=%v more=%t err=%v", result, next, more, err)
	}
	if client.targetCalls != 2 || client.collections != 1 || client.aiProbes != 0 || len(session.opToken) != 1 {
		t.Fatalf("targets=%d calls=%d probes=%d tokens=%d", client.targetCalls, client.collections, client.aiProbes, len(session.opToken))
	}
	assertFocusedSearchResults(t, session, false)
	logs := output.String()
	if strings.Count(logs, "search.collect before_ms=") != 1 || strings.Count(logs, "Result:deadline") != 1 || !strings.Contains(logs, "retried=false final=deadline") {
		t.Fatalf("unexpected collection log: %s", logs)
	}
	success := &searchP0CDPClient{feedBatch: true, searchRoute: true, searchKeyword: keyword}
	success.searchResult = `{"dom":[{"id":"private-id","modelType":"note","noteCard":{"displayTitle":"private-title","user":{"userId":"private-user"}}}],"state":[]}`
	raw, _ := newSearchP0Element(t, success)
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(context.Background())
	output.Reset()
	logger.SetOutput(&output)
	feeds, err := NewSearchAction(page).SearchFeedsOnly(context.Background(), keyword)
	logger.SetOutput(previous)
	if err != nil || len(feeds) != 1 || success.collections != 1 || !strings.Contains(output.String(), "retried=false final=ok") {
		t.Fatalf("unexpected successful search: calls=%d err=%v logs=%s", success.collections, err, output.String())
	}
	if strings.Count(logs, "search.first_batch") != 1 || strings.Contains(output.String(), "search.first_batch") || strings.Contains(logs, "results_wait_ms") {
		t.Fatalf("wrong timing scope: %s / %s", logs, output.String())
	}
	for _, field := range []string{"operation_lock_ms=", "preflight_route_ms=", "route_ms=", "collect_ms=", "body_return_ms=", "cleanup_ms=", "deadline_overrun_ms=", "outcome=deadline"} {
		if !strings.Contains(logs, field) {
			t.Fatalf("missing %s in %s", field, logs)
		}
	}
	logs += output.String()
	for _, secret := range []string{keyword, session.id, "private-error", "private.invalid", "private-body", "context deadline exceeded", "xiaohongshu.com", "private-id", "private-title", "private-user"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log leaked %q", secret)
		}
	}
}

func TestRepeatedOmittedFilterSearchDoesNotClickOrWaitForRefresh(t *testing.T) {
	client := &searchP0CDPClient{feedBatch: true, searchRoute: true}
	rawPage, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	for range 2 {
		feeds, err := NewSearchAction(page).SearchFeedsOnly(context.Background(), "same")
		if err != nil || len(feeds) != 2 {
			t.Fatalf("unchanged search required a filter refresh: feeds=%v err=%v", feeds, err)
		}
	}
	if client.buttonClicks != 0 || client.panelProbes != 0 || client.collections != 2 {
		t.Fatalf("omission caused filter work: clicks=%d probes=%d collections=%d", client.buttonClicks, client.panelProbes, client.collections)
	}
}

func TestSearchPreflightPreservesTerminalAIProbeError(t *testing.T) {
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded, ErrFatalRendererError,
		fatalWait(context.DeadlineExceeded), fatalWait(errors.New("risk")), ErrDetailIdentityConflict,
		errors.Join(context.DeadlineExceeded, ErrDetailIdentityConflict)} {
		client := &searchP0CDPClient{searchRoute: true}
		rawPage, _ := newSearchP0Element(t, client)
		page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
		// Arm only the AI probe after the Rod window/filter setup has succeeded.
		client.aiProbeErr = failure
		result, err := NewSearchAction(page).Search(context.Background(), "different")
		if !errors.Is(err, failure) || result.Feeds != nil || client.collections != 0 || len(client.mouseEvents) != 0 || client.aiProbes != 1 ||
			len(client.aiProbeExpressions) != 1 || !strings.HasSuffix(client.aiProbeExpressions[0], ", true)") {
			t.Fatalf("terminal preflight error continued search: result=%v err=%v probes=%d", result, err, client.aiProbes)
		}
	}
}

func aiProbeResult(id, conversation, text string, active bool, length int, requestKeyword ...string) ([]byte, error) {
	p := map[string]any{}
	if id != "" {
		key := map[byte]string{'r': "search_round_id", 'm': "user_message_id"}[id[0]]
		p[key], p["active"], p["dom_ai_text_length"] = id[1:], active, length
	}
	if text != "" {
		if id == "" && conversation == "" {
			p["dom_ai_message_id"], p["dom_ai_text"], p["dom_ai_text_length"] = "fixture", text, len([]rune(text))
		} else {
			p["conversation_active"], p["conversation_complete"], p["conversation_finished"] = true, true, true
			p["conversation_identity"], p["conversation_text"] = conversation, text
		}
	}
	if len(requestKeyword) > 0 {
		keyword := requestKeyword[0]
		p["search_keyword"] = keyword
		p["search_url"] = "https://www.xiaohongshu.com/search_result_ai?keyword=" + url.QueryEscape(keyword)
		p["trusted_ai_route"] = true
		if p["conversation_active"] == true {
			p["conversation_question"] = keyword
		}
	}
	value, err := json.Marshal(p)
	return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, value)), err
}

func aiProbeTimeoutResult(id, keyword string) ([]byte, error) {
	p := map[string]any{
		"conversation_active":   true,
		"conversation_identity": id,
		"conversation_timeout":  true,
		"conversation_text":     "cached timeout body",
		"search_keyword":        keyword,
		"search_url":            "https://www.xiaohongshu.com/search_result_ai?keyword=" + url.QueryEscape(keyword),
		"trusted_ai_route":      true,
		"conversation_question": keyword,
	}
	if id != "" {
		key := map[byte]string{'r': "search_round_id", 'm': "user_message_id"}[id[0]]
		p[key] = id[1:]
	}
	value, err := json.Marshal(p)
	return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, value)), err
}

func aiProbeFallbackResult(keyword, roundID, conversationID, text string) ([]byte, error) {
	p := map[string]any{
		"search_round_id":           nil,
		"user_message_id":           nil,
		"search_keyword":            keyword,
		"search_url":                "https://www.xiaohongshu.com/search_result_ai?keyword=" + url.QueryEscape(keyword),
		"trusted_ai_route":          true,
		"conversation_active":       true,
		"conversation_identity":     "r" + roundID,
		"conversation_question":     keyword,
		"conversation_round_id":     roundID,
		"user_round_id":             roundID,
		"ai_round_id":               roundID,
		"conversation_id":           conversationID,
		"user_conversation_id":      conversationID,
		"ai_conversation_id":        conversationID,
		"conversation_text":         text,
		"conversation_complete":     true,
		"conversation_finished":     true,
		"conversation_timeout":      false,
	}
	value, err := json.Marshal(p)
	return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, value)), err
}

func aiProbeMissingStateResult(keyword, roundID, messageID, conversationID, text string, aliases ...string) ([]byte, error) {
	if len(aliases) == 0 {
		aliases = []string{"r" + roundID, "m" + messageID}
	}
	p := map[string]any{
		"search_round_id": nil, "user_message_id": nil,
		"search_keyword": "", "has_state_keyword": false,
		"search_url": "https://www.xiaohongshu.com/search_result_ai?keyword=" + url.QueryEscape(keyword),
		"url_keyword": keyword, "has_url_keyword": true,
		"trusted_search_route": true, "trusted_ai_route": true,
		"has_initial_state": true, "has_search_state": true,
		"has_search_input": true, "selected_search_input": true,
		"input_keyword": keyword, "input_matches_expected": true,
		"identity_aliases": aliases, "identity_conflict": false,
		"identity_projection_complete": true, "has_ai_history": true,
		"conversation_active": true, "conversation_identity": "r" + roundID,
		"conversation_question": keyword,
		"conversation_round_id": roundID, "user_round_id": roundID, "ai_round_id": roundID,
		"conversation_user_message_id": messageID,
		"conversation_id": conversationID, "user_conversation_id": conversationID, "ai_conversation_id": conversationID,
		"conversation_text": text, "conversation_complete": true, "conversation_finished": true,
		"conversation_timeout": false,
	}
	value, err := json.Marshal(p)
	return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, value)), err
}

func (c *searchP0CDPClient) expireSnapshot(eval context.Context, n int) ([]byte, error) {
	c.searchKeyword = "new"
	<-eval.Done()
	return nil, eval.Err()
}

func TestSearchSnapshotDeadlinePreservesFailure(t *testing.T) {
	for _, fatal := range []bool{false, true} {
		client := &searchP0CDPClient{searchRoute: true}
		raw, _ := newSearchP0Element(t, client)
		page := &hrod.Page{Rod: raw, Keyboard: raw.Keyboard}
		want := errors.New("navigation stopped")
		if fatal {
			want = fatalWait(errors.Join(context.DeadlineExceeded, ErrFatalRendererError))
		} else {
			client.navigateErr = want
		}
		client.aiProbeHook = func(eval context.Context, n int) ([]byte, error) {
			<-eval.Done()
			if fatal {
				return nil, want
			}
			return nil, eval.Err()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		result, err := NewSearchAction(page).Search(ctx, "different")
		cancel()
		if !errors.Is(err, want) || client.aiProbes != 1 || client.collections != 0 || result.Feeds != nil {
			t.Fatalf("fatal=%t result=%v err=%v probes=%d", fatal, result, err, client.aiProbes)
		}
	}
}

func TestHomeCollectionDoesNotHideTerminalStateErrorBehindDOMFeeds(t *testing.T) {
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded, ErrFatalRendererError} {
		client := &searchP0CDPClient{feedBatch: true, homeReadErr: failure}
		rawPage, _ := newSearchP0Element(t, client)
		page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
		feeds, err := collectHomeFeeds(page)
		if !errors.Is(err, failure) || feeds != nil || client.collections != 1 {
			t.Fatalf("DOM success swallowed state failure: feeds=%v err=%v", feeds, err)
		}
	}
}

func TestSearchReusesTargetBeforeNavigation(t *testing.T) {
	client := &searchP0CDPClient{}
	raw, _ := newSearchP0Element(t, client)
	page := &hrod.Page{Rod: raw, Keyboard: raw.Keyboard}
	client.targetCalls = 0
	client.navigateErr = errors.New("navigation stopped")
	_, err := NewSearchAction(page).SearchFeedsOnly(context.Background(), "next")
	if !errors.Is(err, client.navigateErr) || client.targetCalls != 1 {
		t.Fatalf("target calls=%d err=%v", client.targetCalls, err)
	}
}

func TestCurrentSearchRequiresTrustedSearchRouteAndKeyword(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"https://www.xiaohongshu.com/search_result?keyword=same", true},
		{"https://www.xiaohongshu.com/search_result_ai?keyword=same", true},
		{"https://www.xiaohongshu.com/search_result?keyword=other", false},
		{"https://www.xiaohongshu.com/explore/note?keyword=same", false},
		{"https://other.example/search_result?keyword=same", false},
	} {
		client := &currentPageURLCDPClient{response: []byte(fmt.Sprintf(`{"targetInfo":{"targetId":"target-1","url":%q}}`, tc.url))}
		session := newCurrentPageURLSession(t, client)
		got, err := isCurrentSearchPage(session.page, "same")
		if err != nil || got != tc.want || client.runtimeCall != 0 {
			t.Fatalf("search route %q: got=%t err=%v", tc.url, got, err)
		}
	}
}

func TestMatchesSearchCursorURL(t *testing.T) {
	const ai = "https://www.xiaohongshu.com/search_result_ai?keyword="
	const regular = "https://www.xiaohongshu.com/search_result?keyword="
	const twice = "%25E4%25B8%25AD"
	for _, tt := range []struct {
		page, word string
		want       bool
	}{
		{regular + "%E4%B8%AD", "中", true},
		{ai + "%E4%B8%AD", "中", true},
		{ai + twice, "中", true},
		{ai + twice, "%E4%B8%AD", true},
		{ai + twice + "%2B", "中+", true},
		{ai + twice + "%2B", "中 ", false},
		{regular + twice, "中", false},
		{ai + twice, "文", false},
		{ai + twice + "&keyword=x", "中", false},
		{ai + "x&keyword=x", "x", false},
		{ai + "%2525E4%2525B8%2525AD", "中", false},
		{ai + "%2525E4", "%E4", false},
		{ai + "%25zz", "zz", false},
		{ai + twice + "#other", "中", false},
		{"https://example.org/search_result_ai?keyword=" + twice, "中", false},
	} {
		if got := matchesSearchCursorURL(tt.page, tt.word); got != tt.want {
			t.Errorf("matchesSearchCursorURL(%q, %q) = %v, want %v", tt.page, tt.word, got, tt.want)
		}
	}
	if matchesSearchURL(ai+twice, "中") {
		t.Fatal("首次搜索不能按双编码跳过输入")
	}
}

func TestIsSearchResultPage(t *testing.T) {
	cases := []struct {
		name string
		url  string
		want bool
	}{
		{name: "search_result", url: "https://www.xiaohongshu.com/search_result?keyword=abc", want: true},
		{name: "search_result_ai", url: "https://www.xiaohongshu.com/search_result_ai?keyword=abc", want: true},
		{name: "无 fragment", url: "https://www.xiaohongshu.com/search_result#anchor", want: false},
		{name: "explore", url: "https://www.xiaohongshu.com/explore", want: false},
		{name: "explore detail", url: "https://www.xiaohongshu.com/explore/abc123", want: false},
		{name: "伪域名", url: "https://evil.com/search_result?keyword=abc", want: false},
		{name: "相似路径", url: "https://www.xiaohongshu.com/search_results_extra", want: false},
		{name: "非 https", url: "http://www.xiaohongshu.com/search_result?keyword=abc", want: false},
		{name: "非法 URL", url: "not-a-url", want: false},
	}
	for _, tc := range cases {
		if got := isSearchResultPage(tc.url); got != tc.want {
			t.Errorf("%s: isSearchResultPage(%q) = %v, want %v", tc.name, tc.url, got, tc.want)
		}
	}
}

func TestClickDirectDispatchesOneMouseClick(t *testing.T) {
	client := &searchP0CDPClient{hit: true}
	_, element := newSearchP0Element(t, client)

	if err := humanize.ClickDirect(element); err != nil {
		t.Fatalf("ClickDirect 不应失败: %v", err)
	}
	want := []proto.InputDispatchMouseEventType{
		proto.InputDispatchMouseEventTypeMouseMoved,
		proto.InputDispatchMouseEventTypeMousePressed,
		proto.InputDispatchMouseEventTypeMouseReleased,
	}
	if len(client.mouseEvents) != len(want) {
		t.Fatalf("鼠标事件数量错误: got=%v want=%v", client.mouseEvents, want)
	}
	for i := range want {
		if client.mouseEvents[i] != want[i] {
			t.Fatalf("鼠标事件[%d]错误: got=%v want=%v", i, client.mouseEvents[i], want[i])
		}
	}
}

func TestClickDirectStopsBeforePressWhenHitCheckFails(t *testing.T) {
	client := &searchP0CDPClient{hit: false}
	_, element := newSearchP0Element(t, client)

	if err := humanize.ClickDirect(element); err == nil {
		t.Fatal("按下前命中复核失败时应返回错误")
	}
	if len(client.mouseEvents) != 1 || client.mouseEvents[0] != proto.InputDispatchMouseEventTypeMouseMoved {
		t.Fatalf("命中复核失败后只应有一次 mouseMoved: %v", client.mouseEvents)
	}
	for _, event := range client.mouseEvents {
		if event == proto.InputDispatchMouseEventTypeMousePressed {
			t.Fatal("按下前命中复核失败时不得产生 mousePressed")
		}
		if event == proto.InputDispatchMouseEventTypeMouseReleased {
			t.Fatal("按下前命中复核失败时不得产生 mouseReleased")
		}
	}
}

func TestEnsureFilterPanelOpenRecoversClosedPanel(t *testing.T) {
	client := &searchP0CDPClient{hit: true}
	rawPage, rawButton := newSearchP0Element(t, client)
	button := hrod.NewElement(rawButton, humanize.New(rawPage, humanize.Config{}))
	page := &hrod.Page{Rod: rawPage}

	stage, err := ensureFilterPanelOpen(context.Background(), &evalTimeoutCounter{}, page, button)
	if err != nil {
		t.Fatalf("已筛选状态恢复面板不应失败: stage=%s err=%v", stage, err)
	}
	if stage != "" {
		t.Fatalf("成功路径不应返回失败 stage: %q", stage)
	}
	if client.panelProbes != 1 {
		t.Fatalf("首次恢复应只探针一次: %d", client.panelProbes)
	}
	if client.buttonClicks != 1 {
		t.Fatalf("面板不存在时应点击按钮一次: %d", client.buttonClicks)
	}

	stage, err = ensureFilterPanelOpen(context.Background(), &evalTimeoutCounter{}, page, button)
	if err != nil {
		t.Fatalf("面板已存在时不应失败: stage=%s err=%v", stage, err)
	}
	if client.panelProbes != 2 {
		t.Fatalf("每次调用应各做一次面板探针: %d", client.panelProbes)
	}
	if client.buttonClicks != 1 {
		t.Fatalf("面板已存在时不应再次点击按钮: %d", client.buttonClicks)
	}
}

// TestRiskKeywordsSingleSource 风控关键词只有一份来源：
// Go 判定、页面内探针、写失败探针都从 riskKeywordGroups 生成。
func TestRiskKeywordsSingleSource(t *testing.T) {
	if got := RiskKindFromText("请拖动滑块完成验证"); got != RiskSliderChallenge {
		t.Fatalf("滑块文本应判为滑块风险, got %v", got)
	}
	if got := RiskKindFromText("操作频繁，请稍后再试"); got != RiskAccessAnomaly {
		t.Fatalf("频繁文本应判为访问异常, got %v", got)
	}
	list := riskKeywordsJSList()
	if !strings.HasPrefix(list, "[") || !strings.Contains(list, "验证码") {
		t.Fatalf("关键词 JSON 非法: %s", list)
	}
	// 生成到 JS 里的必须是数组字面量，不能带模板反引号（否则 .find 会炸）。
	probe := xhsProbeRiskJS()
	if !strings.Contains(probe, "const riskKeywords = "+list+";") {
		t.Fatalf("页面探针应内联同源关键词数组: %s", probe)
	}
	if strings.Contains(probe, "`"+list+"`") {
		t.Fatal("关键词不得被包成模板字符串")
	}
	comment := commentSubmissionStateJS()
	if !strings.Contains(comment, "const errorKeywords = "+writeFailureKeywords("评论")+";") {
		t.Fatalf("评论探针关键词异常: %s", comment)
	}
	reply := replySubmitStateJS()
	if !strings.Contains(reply, "const keywords = "+writeFailureKeywords("回复")+";") {
		t.Fatalf("回复探针关键词异常: %s", reply)
	}
	for _, action := range []string{"评论", "回复"} {
		js := writeFailureKeywords(action)
		for _, want := range []string{"操作频繁", action + "失败", "禁止" + action} {
			if !strings.Contains(js, want) {
				t.Fatalf("%s 关键词应含 %q: %s", action, want, js)
			}
		}
	}
}

// 我们自己能选择的可见性文案不能当风控词：
// 「仅自己可见」曾在 permission_denied 组里，导致发布私有笔记必然被判 permission_denied。
func TestRiskRulesExcludeVisibilityLabels(t *testing.T) {
	if got := RiskKindFromText("仅自己可见"); got != RiskNone {
		t.Fatalf("「仅自己可见」是正常可见性设置，不应判为风控, got %v", got)
	}
	if got := RiskKindFromText("发布设置：公开可见 / 仅自己可见 / 仅互关好友可见"); got != RiskNone {
		t.Fatalf("可见性选项文案不应判为风控, got %v", got)
	}
	if strings.Contains(riskKeywordsJSList(), "仅自己可见") || strings.Contains(riskRulesJSList(), "仅自己可见") {
		t.Fatal("两份风险清单里都不应出现「仅自己可见」")
	}
	// 真·无权限仍然要判出来。
	if got := RiskKindFromText("无权限访问该笔记"); got != RiskPermissionDenied {
		t.Fatalf("无权限应判 permission_denied, got %v", got)
	}
	if got := RiskKindFromText("该笔记已被删除"); got != RiskNoteNotFound {
		t.Fatalf("已删除应判 note_not_found, got %v", got)
	}
}

// 页面探针的规则数组必须来自唯一来源（riskRuleGroups），不能自己内联一份。
func TestRiskRulesSingleSource(t *testing.T) {
	rules := riskRulesJSList()
	for _, want := range []string{"login_expired", "slider_challenge", "captcha", "access_anomaly", "note_not_found", "permission_denied"} {
		if !strings.Contains(rules, want) {
			t.Fatalf("规则数组缺少 %s: %s", want, rules)
		}
	}
	if !strings.Contains(classifyRiskJS, rules) {
		t.Fatal("页面探针的规则数组必须由 riskRulesJSList 内联生成")
	}
	if !strings.Contains(riskKeywordsJSList(), "验证码") {
		t.Fatal("文本探针关键词也应来自同一张表")
	}
}

// AI 总结的取值判据：conversation（页面在用的 AI 会话）优先，且"完成"才算就绪。
// 背景：原实现只读 dqa/onebox 且只等 3s，而实测 AI 答案要 ~13s 才生成完 → 永远读不到。
func TestNormalizeAIResponsePrefersConversation(t *testing.T) {
	// 会话活跃但还没有正文：不算就绪，且应继续等（pending=true）
	probe := aiStateProbe{ConversationActive: true}
	if reply, pending := normalizeAIResponse(probe); reply != nil || !pending {
		t.Fatalf("会话活跃但无正文: reply=%v pending=%v", reply, pending)
	}

	// 流式中（有正文但未完成）：返回正文并标记 pending
	probe = aiStateProbe{ConversationActive: true, ConversationText: "露营要注意…"}
	if reply, pending := normalizeAIResponse(probe); reply == nil || !pending || reply.Content != "露营要注意…" {
		t.Fatalf("流式中: reply=%v pending=%v", reply, pending)
	}

	// 完成（round.isComplete && aiMessage.isFinished）：就绪
	probe = aiStateProbe{
		ConversationActive:   true,
		ConversationText:     "露营要注意…",
		ConversationComplete: true,
		ConversationFinished: true,
	}
	reply, pending := normalizeAIResponse(probe)
	if reply == nil || pending {
		t.Fatalf("完成态应就绪: reply=%v pending=%v", reply, pending)
	}
	if reply.Content != "露营要注意…" || reply.HasMore {
		t.Fatalf("完成态内容/HasMore 不对: %+v", reply)
	}

	// 没有 AI 会话（普通搜索页）：不影响既有 dqa/onebox 路径
	if reply, pending := normalizeAIResponse(aiStateProbe{}); reply != nil || pending {
		t.Fatalf("无 AI 会话: reply=%v pending=%v", reply, pending)
	}
}

func TestAIIdentityFallbackRequiresMatchingRequestAndSession(t *testing.T) {
	base := aiStateProbe{
		SearchRoundID:        json.RawMessage("null"),
		UserMessageID:        json.RawMessage("null"),
		SearchKeyword:        "露营",
		SearchURL:            "https://www.xiaohongshu.com/search_result_ai?keyword=%25E9%259C%25B2%25E8%2590%25A5",
		TrustedAIRoute:       true,
		ConversationQuestion: "露营",
		ConversationRoundID:  "round-1",
		UserRoundID:          "round-1",
		AIRoundID:            "round-1",
		ConversationID:       "session-1",
		UserConversationID:   "session-1",
		AIConversationID:     "session-1",
	}
	if got := base.identity("露营"); got != "rround-1" {
		t.Fatalf("valid fallback identity = %q", got)
	}
	for _, tc := range []struct {
		name  string
		want  string
		mutate func(*aiStateProbe)
	}{
		{"request keyword", "", func(p *aiStateProbe) { p.SearchKeyword = "别的" }},
		{"URL keyword", "", func(p *aiStateProbe) { p.SearchURL = "https://www.xiaohongshu.com/search_result_ai?keyword=other" }},
		{"triple-encoded URL", "", func(p *aiStateProbe) { p.SearchURL = "https://www.xiaohongshu.com/search_result_ai?keyword=%2525E9%25259C%2525B2%2525E8%252590%2525A5" }},
		{"question", "", func(p *aiStateProbe) { p.ConversationQuestion = "别的" }},
		{"untrusted route", "", func(p *aiStateProbe) { p.TrustedAIRoute = false }},
		{"round mismatch", "", func(p *aiStateProbe) { p.AIRoundID = "round-2" }},
		{"session mismatch", "", func(p *aiStateProbe) { p.AIConversationID = "session-2" }},
		{"user session mismatch", "", func(p *aiStateProbe) { p.UserConversationID = "session-2" }},
		{"missing round", "", func(p *aiStateProbe) { p.UserRoundID = "" }},
		{"missing session", "", func(p *aiStateProbe) { p.UserConversationID = "" }},
		{"missing explicit null", "", func(p *aiStateProbe) { p.SearchRoundID = nil }},
		{"one strong ID", "mmessage-1", func(p *aiStateProbe) { p.UserMessageID = json.RawMessage(`"message-1"`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := base
			tc.mutate(&probe)
			if got := probe.identity("露营"); got != tc.want {
				t.Fatalf("identity = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAIStrongIdentityAcceptsMissingPiFields(t *testing.T) {
	probe := aiStateProbe{
		SearchRoundID:        json.RawMessage(`"round"`),
		ConversationActive:   true,
		ConversationIdentity: "rround",
	}
	if id := probe.identity("different"); id != "rround" || !probe.matchesConversationIdentity(id) {
		t.Fatalf("single strong round ID required absent Pi fields: id=%q probe=%+v", id, probe)
	}
	probe.ConversationRoundID = "other"
	if probe.matchesConversationIdentity("rround") {
		t.Fatalf("explicit round contradiction was accepted: %+v", probe)
	}
	probe = aiStateProbe{
		UserMessageID:             json.RawMessage(`"message"`),
		ConversationActive:        true,
		ConversationIdentity:      "rround",
		ConversationUserMessageID: "message",
		ConversationRoundID:      "round",
	}
	if id := probe.identity("different"); id != "mmessage" || !probe.matchesConversationIdentity(id) {
		t.Fatalf("message ID was not checked independently of round ID: id=%q probe=%+v", id, probe)
	}
	probe.ConversationUserMessageID = ""
	if probe.matchesConversationIdentity("mmessage") {
		t.Fatal("round alone confirmed message identity")
	}
	probe.SearchRoundID = json.RawMessage(`"round"`)
	probe.ConversationUserMessageID = "other"
	if probe.matchesConversationIdentity("rround") {
		t.Fatal("contradictory strong message ID accepted")
	}
}

func TestAIMarkdownProjectionPreservesRawWhitespace(t *testing.T) {
	probe := aiStateProbe{
		ConversationActive:   true,
		ConversationComplete: true,
		ConversationFinished: true,
		ConversationText:     "  answer\n",
		AgentMarkdownText:    "  **first**\nsecond  ",
	}
	reply, pending := normalizeAIResponse(probe)
	if pending || reply == nil || reply.Content != probe.ConversationText {
		t.Fatalf("completed conversation whitespace changed: reply=%+v pending=%t", reply, pending)
	}
	probe.ConversationText = ""
	reply, pending = normalizeAIResponse(probe)
	if pending || reply == nil || reply.Content != probe.AgentMarkdownText {
		t.Fatalf("completed markdown whitespace changed: reply=%+v pending=%t", reply, pending)
	}
	probe.ConversationFinished = false
	if reply, pending := normalizeAIResponse(probe); !pending || reply != nil {
		t.Fatalf("unfinished markdown escaped: reply=%+v pending=%t", reply, pending)
	}
	probe.ConversationFinished = true
	probe.AgentMarkdownText = " \n  "
	if reply, pending := normalizeAIResponse(probe); pending || reply != nil {
		t.Fatalf("whitespace-only completion should be empty: reply=%+v pending=%t", reply, pending)
	}
	probe.ConversationTimeout = true
	probe.ConversationText = "timed out body"
	if reply, pending := normalizeAIResponse(probe); pending || reply != nil {
		t.Fatalf("timed-out conversation escaped: reply=%+v pending=%t", reply, pending)
	}
}

func TestAIStrongIdentityConflictIsExcluded(t *testing.T) {
	client := &searchP0CDPClient{}
	client.aiProbeHook = func(_ context.Context, n int) ([]byte, error) {
		if n == 1 {
			return aiProbeResult("rstrong", "rother", "stale", false, 0, "露营")
		}
		if n == 2 {
			return aiProbeResult("rother", "rstrong", "stale", false, 0, "露营")
		}
		return aiProbeResult("rstrong", "rstrong", "fresh", false, 0, "露营")
	}
	rawPage, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	block := &searchAIBlock{keyword: "露营"}
	ctx := context.WithValue(context.Background(), searchAIKey{}, block)
	probe, err := probeAIResponseState(ctx, page, nil, "", -1)
	reply, _ := normalizeAIResponse(probe)
	if err != nil || !probe.IdentityConflict || block.identity != "rstrong" || block.disabled ||
		block.excluded["rstrong"] || !block.excluded["rother"] || reply != nil {
		t.Fatalf("strong identity conflict was not rejected: probe=%+v block=%+v err=%v", probe, block, err)
	}
	probe, err = probeAIResponseState(ctx, page, nil, "", -1)
	if err != nil || !probe.IdentityConflict || block.excluded["rstrong"] {
		t.Fatalf("bound identity poisoned: %+v", block)
	}
	probe, err = probeAIResponseState(ctx, page, nil, "", -1)
	reply, _ = normalizeAIResponse(probe)
	if err != nil || probe.IdentityConflict || block.identity != "rstrong" || reply == nil || reply.Content != "fresh" {
		t.Fatalf("verified strong identity did not recover: probe=%+v block=%+v reply=%+v err=%v", probe, block, reply, err)
	}
}

func TestAIProbeExecutesProductionJSFixture(t *testing.T) {
	client := &searchP0CDPClient{}
	rawPage, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	keyword := "露营"
	href := "https://www.xiaohongshu.com/search_result_ai?keyword=" + url.QueryEscape(keyword)
	kinds := []string{"", "base_deeplink", "thinking", "spark", "image", "unknown"}
	sizes := []int{
		-1, -2, -2, -2, -2, -2, -2, -3,
		42, 42, 35, 2, 2, 36, 31, 20, 2, -4, 2, -5,
		41, 22, 26, 2, -4, 2,
		37, 23, 24, 16, 2, -4, 2,
		30, 23, 24, 5, 2, -4, 2,
		25, 23, 10, 2, 37, 26, 19, 2, -4, 2,
		36, 27, 20, 2, -4, 2,
		46, 28, 14, 2, -4, 2,
		40, 36, 7, 2, -4, 2, 2,
		-3, -3, -3, -3, -3, -3, -3,
	}
	elements := make([]any, 0, len(sizes))
	parts := make([]string, 0, 52)
	for i, n := range sizes {
		kind, part := "markdown", "ignored"
		if n < 0 {
			kind = kinds[-n]
		} else {
			part = fmt.Sprintf("%02d", i) + strings.Repeat("x", n-2)
			if n == 2 {
				part = "\n\n"
			}
			parts = append(parts, part)
		}
		elements = append(elements, map[string]any{
			"type": kind, "elementType": kind, "content": part,
		})
	}
	wantMarkdown := strings.Join(parts, "")
	makeState := func() map[string]any {
		return map[string]any{
			"search": map[string]any{
				"searchKeyword": keyword,
				"currentSearchRoundId": nil,
				"currentUserMessageId":  nil,
			},
			"conversation": map[string]any{
				"activeConversation": map[string]any{
					"conversationId": "conv",
					"rounds": []any{map[string]any{
						"roundId": "round",
						"userMessage": map[string]any{"msgId": "msg", "roundId": "round", "conversationId": "conv", "text": keyword},
						"aiMessage":  map[string]any{"roundId": "round", "conversationId": "conv", "text": "", "isFinished": true, "isTimeout": false, "agentElements": elements},
						"isComplete": true,
					}},
				},
			},
		}
	}
	setFixture := func(state map[string]any, location string) {
		t.Helper()
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		client.aiStateFixture = raw
		client.aiFixtureHref = location
	}
	block := &searchAIBlock{keyword: keyword}
	ctx := context.WithValue(context.Background(), searchAIKey{}, block)
	state := makeState()
	setFixture(state, href)
	probe, err := probeAIResponseState(ctx, page, nil, "", -1)
	reply, pending := normalizeAIResponse(probe)
	if err != nil || probe.IdentityConflict || probe.identity(keyword) != "rround" || probe.ConversationUserMessageID != "msg" ||
		!slices.Equal(probe.IdentityAliases, []string{"rround", "mmsg"}) ||
		len(elements) != 76 || len(parts) != 52 || len(wantMarkdown) != 911 || reply == nil || pending || reply.Content != wantMarkdown {
		t.Fatalf("production JS fixture mismatch: probe=%+v reply=%+v pending=%t err=%v", probe, reply, pending, err)
	}
	preSearch, err := probeAIResponseStateForSearch(context.Background(), page, nil, "", -1, "")
	if err != nil || !preSearch.ConversationActive || preSearch.ConversationText != "" || preSearch.AgentMarkdownText != "" {
		t.Fatalf("pre-search fixture read body: probe=%+v err=%v", preSearch, err)
	}

	state = makeState()
	search := state["search"].(map[string]any)
	search["currentUserMessageId"] = "msg"
	round := state["conversation"].(map[string]any)["activeConversation"].(map[string]any)["rounds"].([]any)[0].(map[string]any)
	delete(round, "roundId")
	round["id"] = "round"
	delete(round["userMessage"].(map[string]any), "msgId")
	round["userMessageId"] = "msg"
	setFixture(state, href)
	block = &searchAIBlock{keyword: keyword}
	probe, err = probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
	if err != nil || probe.IdentityConflict || probe.identity(keyword) != "mmsg" || probe.ConversationUserMessageID != "msg" {
		t.Fatalf("message identity or legacy aliases mismatched: probe=%+v err=%v", probe, err)
	}

	for _, tc := range []struct {
		name  string
		href  string
		mutate func(map[string]any)
	}{
		{"search round mismatch", href, func(state map[string]any) {
			state["search"].(map[string]any)["currentSearchRoundId"] = "other-round"
		}},
		{"message mismatch with round present", href, func(state map[string]any) {
			state["search"].(map[string]any)["currentUserMessageId"] = "other-message"
		}},
		{"AI round mismatch", href, func(state map[string]any) {
			r := state["conversation"].(map[string]any)["activeConversation"].(map[string]any)["rounds"].([]any)[0].(map[string]any)
			r["aiMessage"].(map[string]any)["roundId"] = "other-round"
		}},
		{"conversation mismatch", href, func(state map[string]any) {
			r := state["conversation"].(map[string]any)["activeConversation"].(map[string]any)["rounds"].([]any)[0].(map[string]any)
			r["aiMessage"].(map[string]any)["conversationId"] = "other-conversation"
		}},
		{"question mismatch", href, func(state map[string]any) {
			r := state["conversation"].(map[string]any)["activeConversation"].(map[string]any)["rounds"].([]any)[0].(map[string]any)
			r["userMessage"].(map[string]any)["text"] = "别的"
		}},
		{"URL keyword mismatch", "https://www.xiaohongshu.com/search_result_ai?keyword=other", func(map[string]any) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := makeState()
			tc.mutate(state)
			setFixture(state, tc.href)
			block := &searchAIBlock{keyword: keyword}
			probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
			reply, pending := normalizeAIResponse(probe)
			if err != nil || !probe.IdentityConflict || reply != nil || pending {
				t.Fatalf("conflicting fixture escaped: probe=%+v reply=%+v pending=%t err=%v", probe, reply, pending, err)
			}
		})
	}

	state = makeState()
	search = state["search"].(map[string]any)
	delete(search, "currentSearchRoundId")
	delete(search, "currentUserMessageId")
	setFixture(state, href)
	block = &searchAIBlock{keyword: keyword}
	probe, err = probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
	if err != nil || !probe.IdentityConflict {
		t.Fatalf("missing explicit null IDs were accepted: probe=%+v err=%v", probe, err)
	}

	state = makeState()
	round = state["conversation"].(map[string]any)["activeConversation"].(map[string]any)["rounds"].([]any)[0].(map[string]any)
	aiMessage := round["aiMessage"].(map[string]any)
	aiMessage["agentElements"] = []any{}
	aiMessage["text"] = strings.Repeat("文", 2999) + "😀尾"
	setFixture(state, href)
	block = &searchAIBlock{keyword: keyword}
	probe, err = probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
	if err != nil || probe.IdentityConflict || len([]rune(probe.ConversationText)) != 2999 || strings.HasSuffix(probe.ConversationText, "😀") {
		t.Fatalf("Unicode fixture boundary mismatch: text length=%d probe=%+v err=%v", len([]rune(probe.ConversationText)), probe, err)
	}
	aiMessage["text"] = "unfinished"
	aiMessage["isFinished"] = false
	round["isComplete"] = false
	setFixture(state, href)
	probe, err = probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, &searchAIBlock{keyword: keyword}), page, nil, "", -1)
	reply, pending = normalizeAIResponse(probe)
	if err != nil || probe.IdentityConflict || reply == nil || !pending || !reply.HasMore {
		t.Fatalf("unfinished fixture escaped pending state: probe=%+v reply=%+v pending=%t err=%v", probe, reply, pending, err)
	}
	aiMessage["isTimeout"] = true
	setFixture(state, href)
	probe, err = probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, &searchAIBlock{keyword: keyword}), page, nil, "", -1)
	reply, pending = normalizeAIResponse(probe)
	if err != nil || !probe.ConversationTimeout || reply != nil || pending {
		t.Fatalf("timeout fixture returned cached content: probe=%+v reply=%+v pending=%t err=%v", probe, reply, pending, err)
	}
}

func TestAIProbeVerifiesDoubleNullWithMissingStateKeyword(t *testing.T) {
	keyword := strings.Repeat("露", 130)
	href := "https://www.xiaohongshu.com/search_result_ai?keyword=" + url.QueryEscape(keyword)
	makeState := func() map[string]any {
		return map[string]any{
			"search": map[string]any{"currentSearchRoundId": nil, "currentUserMessageId": nil},
			"conversation": map[string]any{"activeConversation": map[string]any{
				"conversationId": "conversation-new",
				"rounds": []any{map[string]any{
					"roundId": "round-new",
					"userMessage": map[string]any{"msgId": "message-new", "roundId": "round-new", "conversationId": "conversation-new", "text": keyword},
					"aiMessage": map[string]any{"roundId": "round-new", "conversationId": "conversation-new", "text": "verified answer", "isFinished": true},
					"isComplete": true,
				}},
			}},
		}
	}
	for _, tc := range []struct {
		name             string
		href             string
		input            string
		unselected       bool
		hidden           bool
		textareaInput    string
		textareaCount    int
		textareaHidden   bool
		textareaCovered  bool
		textareaDisabled bool
		textareaAncestor          string
		textareaNoCheckVisibility bool
		competingSearchInput      string
		markdownOnly     bool
		mutate           func(map[string]any)
		want             bool
	}{
		{name: "verified replacement", href: href, input: keyword, want: true},
		{name: "unique unmarked textarea with double-null markdown", href: href, input: keyword, unselected: true, textareaCount: 1, markdownOnly: true, want: true},
		{name: "contradictory state keyword", href: href, input: keyword, mutate: func(state map[string]any) {
			state["search"].(map[string]any)["searchKeyword"] = "other"
		}},
		{name: "explicit null state keyword", href: href, input: keyword, mutate: func(state map[string]any) {
			state["search"].(map[string]any)["searchKeyword"] = nil
		}},
		{name: "URL mismatch", href: "https://www.xiaohongshu.com/search_result_ai?keyword=other", input: keyword},
		{name: "ordinary search route textarea", href: "https://www.xiaohongshu.com/search_result?keyword=" + url.QueryEscape(keyword), input: keyword, unselected: true, textareaCount: 1},
		{name: "ordinary unselected input", href: href, input: keyword, unselected: true},
		{name: "selected marker keeps priority", href: href, input: keyword + "wrong", textareaInput: keyword, textareaCount: 1},
		{name: "hidden selected marker blocks fallback", href: href, input: keyword, hidden: true, textareaInput: keyword, textareaCount: 1},
		{name: "hidden textarea", href: href, input: keyword, unselected: true, textareaCount: 1, textareaHidden: true},
		{name: "ancestor aria-hidden textarea", href: href, input: keyword, unselected: true, textareaCount: 1, textareaAncestor: `[aria-hidden="true"]`},
		{name: "ancestor hidden textarea", href: href, input: keyword, unselected: true, textareaCount: 1, textareaAncestor: "[hidden]"},
		{name: "ancestor inert textarea", href: href, input: keyword, unselected: true, textareaCount: 1, textareaAncestor: "[inert]"},
		{name: "ancestor aria-disabled textarea", href: href, input: keyword, unselected: true, textareaCount: 1, textareaAncestor: `[aria-disabled="true"]`},
		{name: "textarea without checkVisibility", href: href, input: keyword, unselected: true, textareaCount: 1, textareaNoCheckVisibility: true},
		{name: "competing stable search input", href: href, input: keyword, unselected: true, textareaCount: 1, competingSearchInput: "#search-input"},
		{name: "competing feed search input", href: href, input: keyword, unselected: true, textareaCount: 1, competingSearchInput: "#search-input-in-feeds"},
		{name: "covered textarea", href: href, input: keyword, unselected: true, textareaCount: 1, textareaCovered: true},
		{name: "duplicate textarea ID", href: href, input: keyword, unselected: true, textareaCount: 2},
		{name: "disabled textarea", href: href, input: keyword, unselected: true, textareaCount: 1, textareaDisabled: true},
		{name: "wrong textarea keyword", href: href, input: keyword + " ", unselected: true, textareaCount: 1},
		{name: "hidden old input", href: href, input: keyword, hidden: true},
		{name: "long input mismatch", href: href, input: keyword + "different"},
		{name: "missing explicit null", href: href, input: keyword, mutate: func(state map[string]any) {
			delete(state["search"].(map[string]any), "currentSearchRoundId")
		}},
		{name: "round contradiction", href: href, input: keyword, mutate: func(state map[string]any) {
			round := state["conversation"].(map[string]any)["activeConversation"].(map[string]any)["rounds"].([]any)[0].(map[string]any)
			round["aiMessage"].(map[string]any)["roundId"] = "other-round"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := makeState()
			if tc.mutate != nil {
				tc.mutate(state)
			}
			wantContent := "verified answer"
			if tc.markdownOnly {
				wantContent = strings.Repeat("m", 2803)
				round := state["conversation"].(map[string]any)["activeConversation"].(map[string]any)["rounds"].([]any)[0].(map[string]any)
				aiMessage := round["aiMessage"].(map[string]any)
				aiMessage["text"] = ""
				aiMessage["agentElements"] = []any{map[string]any{"type": "markdown", "elementType": "markdown", "content": wantContent}}
			}
			fixture, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			client := &searchP0CDPClient{
				aiStateFixture: fixture, aiFixtureHref: tc.href,
				aiFixtureInput: tc.input, aiFixtureUnselected: tc.unselected, aiFixtureHidden: tc.hidden,
				aiFixtureTextareaInput: tc.textareaInput,
				aiFixtureTextareaCount: tc.textareaCount, aiFixtureTextareaHidden: tc.textareaHidden,
				aiFixtureTextareaCovered: tc.textareaCovered, aiFixtureTextareaDisabled: tc.textareaDisabled,
				aiFixtureTextareaAncestor: tc.textareaAncestor,
				aiFixtureTextareaNoCheckVisibility: tc.textareaNoCheckVisibility,
				aiFixtureCompetingSearchInput: tc.competingSearchInput,
			}
			rawPage, _ := newSearchP0Element(t, client)
			page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
			block := &searchAIBlock{keyword: keyword}
			probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
			reply, _ := normalizeAIResponse(probe)
			if err != nil || probe.IdentityConflict == tc.want || (tc.want && (probe.verifiedIdentity(keyword) != "rround-new" || len(probe.IdentityAliases) != 2 || reply == nil || reply.Content != wantContent)) ||
				(!tc.want && (reply != nil || block.identity != "")) {
				t.Fatalf("double-null identity proof mismatch: probe=%+v block=%+v reply=%+v err=%v", probe, block, reply, err)
			}
		})
	}

	state, err := json.Marshal(map[string]any{"search": map[string]any{"currentSearchRoundId": nil, "currentUserMessageId": nil}})
	if err != nil {
		t.Fatal(err)
	}
	client := &searchP0CDPClient{
		aiStateFixture: state, aiFixtureHref: href, aiFixtureInput: keyword,
		aiFixtureUnselected: true, aiFixtureTextareaCount: 1,
	}
	rawPage, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	block := &searchAIBlock{keyword: keyword}
	probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
	reply, _ := normalizeAIResponse(probe)
	if err != nil || probe.ConversationActive || reply != nil || block.identity != "" {
		t.Fatalf("textarea evidence without a conversation produced an answer: probe=%+v reply=%+v block=%+v err=%v", probe, reply, block, err)
	}
}

func TestAIProbeEmptyCommittedKeywordUsesStateKeyword(t *testing.T) {
	probe := aiStateProbe{
		SearchRoundID: json.RawMessage("null"), UserMessageID: json.RawMessage("null"),
		TrustedAIRoute: true, SearchURL: "https://www.xiaohongshu.com/search_result_ai?keyword=old",
		HasInitialState: true, HasSearchState: true, HasSearchInput: true, SelectedSearchInput: true,
		HasStateKeyword: true, SearchKeyword: "old", HasURLKeyword: true, URLKeyword: "old",
		InputKeyword: "old", InputMatchesExpected: true,
		ConversationQuestion: "old", ConversationRoundID: "round-old", UserRoundID: "round-old", AIRoundID: "round-old",
		ConversationID: "conversation-old", UserConversationID: "conversation-old", AIConversationID: "conversation-old",
		IdentityProjectionComplete: true, HasAIHistory: true, IdentityAliases: []string{"rround-old", "mmessage-old"},
	}
	snapshotKeyword := ""
	if snapshotKeyword == "" {
		snapshotKeyword = probe.SearchKeyword
	}
	if id := probe.verifiedIdentity(snapshotKeyword); id != "rround-old" {
		t.Fatalf("empty committed keyword rejected complete state identity: %q", id)
	}

	probe.HasStateKeyword = false
	probe.SearchKeyword = ""
	if id := probe.verifiedIdentity(""); id != "" {
		t.Fatalf("missing state keyword accepted without committed keyword: %q", id)
	}
}

func TestPreSearchAIProbeReturnsIdentitySnapshot(t *testing.T) {
	client := &searchP0CDPClient{}
	rawPage, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	if _, err := probeAIResponseStateForSearch(context.Background(), page, nil, "", -1, ""); err != nil {
		t.Fatalf("预采集探针失败: %v", err)
	}
	if client.aiProbes != 1 || len(client.aiProbeExpressions) != 1 {
		t.Fatalf("预采集探针次数错误: probes=%d expressions=%d", client.aiProbes, len(client.aiProbeExpressions))
	}

	expression := client.aiProbeExpressions[0]
	if !strings.HasSuffix(expression, ", true)") {
		t.Fatalf("预采集未启用精简模式: %s", expression)
	}
	conversationAt := strings.Index(expression, "const conversation = (() => {")
	preSearchAt := strings.Index(expression, "if (preSearch) {")
	if conversationAt < 0 || preSearchAt <= conversationAt {
		t.Fatalf("预采集缺少旧轮身份元数据: %s", expression)
	}
	for _, field := range []string{"conversation_question:", "conversation_round_id:", "user_round_id:", "ai_round_id:", "conversation_id:", "user_conversation_id:", "ai_conversation_id:", "identity_aliases:", "identity_conflict:"} {
		if !strings.Contains(expression[conversationAt:preSearchAt], field) {
			t.Fatalf("预采集缺少 %q", field)
		}
	}
	if !strings.Contains(expression[preSearchAt:], "search_round_id:") || !strings.Contains(expression[preSearchAt:], "user_message_id:") {
		t.Fatal("预采集缺少强身份快照")
	}
	fullPayloadAt := strings.Index(expression, "conversation_text: conversation.text")
	if fullPayloadAt <= preSearchAt {
		t.Fatal("完整正文路径未保留")
	}
	for _, field := range []string{"conversation_text:", "agent_markdown_text:", "onebox_info:", "dqa_instant_elements:", "dom_ai_text:"} {
		if strings.Contains(expression[preSearchAt:fullPayloadAt], field) {
			t.Fatalf("预采集分支不应读取 %q", field)
		}
	}
}

func TestPreSearchAITextareaUsesCommittedKeyword(t *testing.T) {
	state, err := json.Marshal(map[string]any{
		"search": map[string]any{"currentSearchRoundId": nil, "currentUserMessageId": nil},
		"conversation": map[string]any{"activeConversation": map[string]any{
			"conversationId": "conversation-old",
			"rounds": []any{map[string]any{
				"roundId": "round-old",
				"userMessage": map[string]any{"msgId": "message-old", "roundId": "round-old", "conversationId": "conversation-old", "text": "old"},
				"aiMessage": map[string]any{"roundId": "round-old", "conversationId": "conversation-old", "text": "cached", "isFinished": true},
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &searchP0CDPClient{
		aiStateFixture: state, aiFixtureHref: "https://www.xiaohongshu.com/search_result_ai?keyword=old",
		aiFixtureInput: "old", aiFixtureUnselected: true, aiFixtureTextareaCount: 1,
	}
	rawPage, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	probe, err := probeAIResponseStateForSearch(context.Background(), page, nil, "", -1, "old")
	if err != nil || !probe.SelectedSearchInput || !probe.InputMatchesExpected || probe.InputKeyword != "old" {
		t.Fatalf("pre-search did not use the committed old keyword: probe=%+v err=%v", probe, err)
	}
	probe, err = probeAIResponseStateForSearch(context.Background(), page, nil, "", -1, "new")
	if err != nil || probe.HasSearchInput || probe.SelectedSearchInput || probe.InputKeyword != "" {
		t.Fatalf("pre-search accepted a new keyword instead of the committed old keyword: probe=%+v err=%v", probe, err)
	}
}

func TestFullAIProbeRetainsSummaryPayload(t *testing.T) {
	client := &searchP0CDPClient{}
	rawPage, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: rawPage, Keyboard: rawPage.Keyboard}).Context(context.Background())
	if _, err := probeAIResponseState(context.Background(), page, nil, "", -1); err != nil {
		t.Fatalf("完整读取探针失败: %v", err)
	}
	if client.aiProbes != 1 || len(client.aiProbeExpressions) != 1 {
		t.Fatalf("完整读取探针次数错误: probes=%d expressions=%d", client.aiProbes, len(client.aiProbeExpressions))
	}

	expression := client.aiProbeExpressions[0]
	if !strings.HasSuffix(expression, ", false)") {
		t.Fatalf("完整读取误启用精简模式: %s", expression)
	}
	for _, field := range []string{
		"conversation_active:", "conversation_text:", "conversation_complete:", "conversation_finished:",
		"conversation_timeout:", "agent_markdown_text:", "onebox_info:", "dqa_instant_elements:", "dom_ai_text:",
	} {
		if !strings.Contains(expression, field) {
			t.Fatalf("完整读取探针缺少 %q", field)
		}
	}
}

func TestInitialInputSlowProbe(t *testing.T) {
	for _, limit := range []time.Duration{3 * time.Second, searchInputWaitTimeout} {
		synctest.Test(t, func(t *testing.T) {
			client := &searchP0CDPClient{searchInputProbeFound: true, inputProbeDelay: 8 * time.Second}
			raw, _ := newSearchP0Element(t, client)
			ctx, timing, _ := WithFirstSearchTiming(context.Background())
			page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(ctx)
			start := time.Now()
			input, err := waitForSearchInputWithProbeBudget(ctx, page, &evalTimeoutCounter{}, limit, SelectorSearchInput, timing, defaultEvalTimeout)
			if timing.fields["input_probes"] != 1 || client.inputProbeCalls != 1 || time.Since(start) != min(limit, client.inputProbeDelay) {
				t.Fatalf("unexpected probe timing: %v", timing.fields)
			}
			if limit < client.inputProbeDelay {
				if err == nil || input != nil {
					t.Fatal("accepted late input")
				}
			} else if err != nil || input == nil || input.Rod.GetContext().Err() != nil {
				t.Fatalf("slow probe failed: %v", err)
			}
		})
	}
}

func TestSearchInputLocalDeadlineTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &searchP0CDPClient{searchInputProbeFound: true, inputProbeDelay: time.Second}
		raw, _ := newSearchP0Element(t, client)
		ctx, timing, _ := WithFirstSearchTiming(context.Background())
		page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(ctx)
		_, err := waitForSearchInputWithProbeBudget(ctx, page, nil, 450*time.Millisecond, SelectorSearchInput, timing, 100*time.Millisecond)
		f := timing.fields
		if !errors.Is(err, errSearchInputWaitTimeout) || f["input_probes"] != 2 || client.inputProbeCalls != 2 ||
			f["input_probe_deadlines"] != 1 || f["input_wait_deadlines"] != 1 || f["input_probe_errors"] != 0 || f["input_overrun_ms"] != int64(0) {
			t.Fatalf("unexpected deadlines: %v %v", f, err)
		}
	})
}

func TestFirstSearchInputTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &searchP0CDPClient{inputProbeMiss: true}
		raw, _ := newSearchP0Element(t, client)
		ctx, timing, _ := WithFirstSearchTiming(context.Background())
		page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(ctx)
		_, err := waitForSearchInput(ctx, page, &evalTimeoutCounter{}, 450*time.Millisecond, SelectorSearchInput, timing)
		f := timing.fields
		if err == nil || f["input_probes"] != 2 || f["input_js_ms"] != int64(0) || f["input_sleep_ms"] != int64(450) || f["input_overrun_ms"] != int64(0) {
			t.Fatalf("input wait: %v %v", f, err)
		}
		if f["input_probe_misses"] != 2 || f["input_wait_deadlines"] != 1 || f["input_probe_deadlines"] != 0 || f["input_probe_errors"] != 0 {
			t.Fatalf("unexpected probe outcomes: %v", f)
		}
		if f["input_element_ms"] != nil || client.inputProbeCalls != 2 || len(client.inputProbeRequests) != 2 {
			t.Fatalf("unexpected handle lookup: %v", f)
		}
		for _, request := range client.inputProbeRequests {
			if !strings.Contains(request, "return searchInput") || !strings.Contains(request, searchInputElementMode) {
				t.Fatalf("search input was not selected and returned in one JS request: %s", request)
			}
		}
	})
}

func TestSearchInputWaitSlowElementResolutionSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &searchP0CDPClient{searchInputProbeFound: true}
		client.inputElementHook = func(ctx context.Context) ([]byte, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(42_563 * time.Millisecond):
				return []byte(`{"result":{"type":"object","subtype":"node","className":"HTMLInputElement","objectId":"search-input"}}`), nil
			}
		}
		raw, _ := newSearchP0Element(t, client)
		ctx, timing, _ := WithFirstSearchTiming(context.Background())
		page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(ctx)
		input, err := waitForSearchInput(ctx, page, &evalTimeoutCounter{}, searchInputWaitTimeout, SelectorSearchInput, timing)
		if err != nil || input == nil || client.inputProbeCalls != 1 || client.inputElementCalls != 1 || timing.fields["input_probes"] != 1 ||
			timing.fields["input_element_ms"] != int64(42_563) || client.buttonClicks != 0 {
			t.Fatalf("slow direct element resolution failed: fields=%v calls=%d err=%v", timing.fields, client.inputElementCalls, err)
		}
		if len(client.inputProbeRequests) != 1 || !strings.Contains(client.inputProbeRequests[0], "#search-input") ||
			!strings.Contains(client.inputProbeRequests[0], "return searchInput") {
			t.Fatalf("selected node was not returned directly: requests=%v", client.inputProbeRequests)
		}
		if err := input.Rod.GetContext().Err(); err != nil {
			t.Fatalf("returned element has an expired context: %v", err)
		}
	})
}

func TestSearchInputWaitReprobesAfterElementRemount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &searchP0CDPClient{searchInputProbeFound: true}
		client.inputProbeHook = func(_ context.Context, call int) ([]byte, error) {
			if call == 1 {
				probe, _ := json.Marshal(searchInputProbe{HasSearchInput: false, SearchInputVisible: false})
				return []byte(fmt.Sprintf(`{"result":{"type":"string","value":%q}}`, string(probe))), nil
			}
			return []byte(`{"result":{"type":"object","subtype":"node","className":"HTMLInputElement","objectId":"search-input-new"}}`), nil
		}
		raw, _ := newSearchP0Element(t, client)
		ctx, timing, _ := WithFirstSearchTiming(context.Background())
		page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(ctx)
		input, err := waitForSearchInput(ctx, page, &evalTimeoutCounter{}, 2*time.Second, SelectorSearchInput, timing)
		if err != nil || input == nil || client.inputProbeCalls != 2 || timing.fields["input_probes"] != 2 ||
			timing.fields["input_probe_misses"] != 1 || client.buttonClicks != 0 {
			t.Fatalf("remount recovery failed: fields=%v calls=%d err=%v", timing.fields, client.inputProbeCalls, err)
		}
		if len(client.inputProbeRequests) != 2 || input.Rod.GetContext().Err() != nil {
			t.Fatalf("remount did not return a usable direct node: requests=%v element=%v", client.inputProbeRequests, input)
		}
	})
}

func TestSearchInputWaitRejectsPersistentElementRemount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &searchP0CDPClient{searchInputProbeFound: true}
		client.inputProbeMiss = true
		raw, _ := newSearchP0Element(t, client)
		ctx, timing, _ := WithFirstSearchTiming(context.Background())
		page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(ctx)
		_, err := waitForSearchInput(ctx, page, &evalTimeoutCounter{}, 450*time.Millisecond, SelectorSearchInput, timing)
		if !errors.Is(err, errSearchInputWaitTimeout) || errors.Is(err, context.DeadlineExceeded) ||
			client.inputProbeCalls != 2 || timing.fields["input_probes"] != 2 || timing.fields["input_probe_misses"] != 2 ||
			timing.fields["input_overrun_ms"] != int64(0) {
			t.Fatalf("persistent remount did not fail within the wait budget: fields=%v calls=%d err=%v", timing.fields, client.inputProbeCalls, err)
		}
	})
}

func TestSearchInputWaitBoundsBlockingCombinedProbe(t *testing.T) {
	client := &searchP0CDPClient{searchInputProbeFound: true}
	client.inputElementHook = func(ctx context.Context) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	raw, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(context.Background())
	start := time.Now()
	_, err := waitForSearchInput(context.Background(), page, nil, 40*time.Millisecond, SelectorSearchInput, nil)
	if !errors.Is(err, errSearchInputWaitTimeout) || errors.Is(err, context.DeadlineExceeded) || client.inputElementCalls != 1 || time.Since(start) > time.Second {
		t.Fatalf("CDP calls=%d elapsed=%s err=%v", client.inputElementCalls, time.Since(start), err)
	}
}

func TestSearchInputWaitCancellationStopsBlockingElementResolution(t *testing.T) {
	for _, scope := range []string{"parent", "page"} {
		t.Run(scope, func(t *testing.T) {
			client := &searchP0CDPClient{searchInputProbeFound: true}
			started := make(chan struct{})
			client.inputElementHook = func(ctx context.Context) ([]byte, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			raw, _ := newSearchP0Element(t, client)
			page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(context.Background())
			waitCtx, cancelWait := context.WithCancel(context.Background())
			cancel := cancelWait
			if scope == "page" {
				pageCtx, cancelPage := context.WithCancel(context.Background())
				page = page.Context(pageCtx)
				waitCtx = context.Background()
				cancel = cancelPage
			}
			defer cancelWait()
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := waitForSearchInput(waitCtx, page, nil, time.Second, SelectorSearchInput, nil)
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("element resolution 未进入阻塞调用")
			}
			cancel()
			select {
			case err := <-result:
				if err != context.Canceled || client.inputElementCalls != 1 {
					t.Fatalf("calls=%d err=%v", client.inputElementCalls, err)
				}
			case <-time.After(time.Second):
				t.Fatal("取消后 element resolution 未退出")
			}
		})
	}
}

func TestSearchInputWaitRebindsElementToParentContext(t *testing.T) {
	client := &searchP0CDPClient{searchInputProbeFound: true}
	raw, _ := newSearchP0Element(t, client)
	parentCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(parentCtx)
	input, err := waitForSearchInput(parentCtx, page, nil, time.Second, SelectorSearchInput, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := input.Rod.GetContext().Err(); err != nil {
		t.Fatalf("returned element kept the expired local context: %v", err)
	}
	cancel()
	if err := input.Rod.GetContext().Err(); err != context.Canceled {
		t.Fatalf("returned element did not retain the parent context: %v", err)
	}
}

func TestFirstSearchWaitTiming(t *testing.T) {
	client := &searchP0CDPClient{}
	session := newFocusedSearchBatchSession(t, client)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	ctx, timing, _ := WithFirstSearchTiming(ctx)
	page := session.page.Context(ctx)
	counter := &evalTimeoutCounter{}
	before := WaitStatsSnapshot()["search_results"].Count
	collections := client.collections
	baseline, err := captureSearchResultsBaseline(ctx, page, counter, "")
	if !errors.Is(err, context.DeadlineExceeded) || timing.fields["baseline_ms"] == nil || timing.fields["results_wait_ms"] != nil {
		t.Fatalf("baseline: %v %v", timing.fields, err)
	}
	timing.deadline, _ = ctx.Deadline()
	err = waitForSearchResults(ctx, page, counter, "new", baseline)
	if !errors.Is(err, context.DeadlineExceeded) || timing.fields["results_wait_enter_remaining_ms"] != int64(0) || timing.fields["results_wait_ms"] == nil {
		t.Fatalf("results: %v %v", timing.fields, err)
	}
	if WaitStatsSnapshot()["search_results"].Count != before+2 || client.collections != collections {
		t.Fatal("expected two waits and no collection")
	}
}

func TestFirstSearchTimingBoundaries(t *testing.T) {
	_, timing, _ := WithFirstSearchTiming(context.Background())
	start := time.Now()
	now := start
	timing.now = func() time.Time { return now }
	timing.deadline = start.Add(10 * time.Millisecond)
	stage := searchStage{timing: timing}
	stage.enter("click_ms")
	stage.enter("input_ms")
	now = start.Add(13 * time.Millisecond)
	stage.enter("")
	timing.elapsed("body_return_ms", start)
	cleanup := now
	now = now.Add(5 * time.Millisecond)
	timing.elapsed("cleanup_ms", cleanup)
	timing.finishOperation(start)
	for key, want := range map[string]int64{"click_ms": 0, "input_ms": 13, "body_return_ms": 13, "cleanup_ms": 5, "deadline_overrun_ms": 8, "operation_ms": 18} {
		if timing.fields[key] != want {
			t.Fatalf("%s: %v", key, timing.fields)
		}
	}
}

func TestFirstSearchResultIdentity(t *testing.T) {
	baseline := searchResultsBaseline{StateSignature: "old", DOMSignature: "old"}
	probe := searchResultsKeywordProbe{HasVisibleCards: true, DOMSignature: "new"}
	if searchResultsReady(probe, baseline) {
		t.Fatal("visible cards alone accepted")
	}
	probe.HasStateKeyword, probe.HasStateFeeds, probe.StateSignature = true, true, "new"
	if searchResultsReady(probe, baseline) {
		t.Fatal("wrong keyword accepted")
	}
	probe.KeywordMatched, probe.URLKeywordMatched, probe.InputMatched = true, true, true
	probe.DOMSignature, probe.StateSignature = "old", "old"
	if searchResultsReady(probe, baseline) {
		t.Fatal("unchanged results accepted")
	}
	probe.StateSignature = "new"
	if !searchResultsReady(probe, baseline) {
		t.Fatal("matching changed results rejected")
	}
}

func TestCleanFirstSearchBaselineRequiresTrustedEmptyDiscoveryState(t *testing.T) {
	if !isCleanFirstSearchBaseline(searchResultsKeywordProbe{
		TrustedExplorePage: true, HasInitialState: true, HasSearchInput: true, IdentityProjectionComplete: true,
	}) {
		t.Fatal("clean trusted explore baseline was rejected")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*searchResultsKeywordProbe)
	}{
		{"untrusted route", func(p *searchResultsKeywordProbe) { p.TrustedExplorePage = false }},
		{"search state keyword", func(p *searchResultsKeywordProbe) { p.HasStateKeyword = true }},
		{"search URL keyword", func(p *searchResultsKeywordProbe) { p.HasURLKeyword = true }},
		{"search input keyword", func(p *searchResultsKeywordProbe) { p.InputKeyword = "old" }},
		{"old search feeds", func(p *searchResultsKeywordProbe) { p.HasStateFeeds = true }},
		{"AI history", func(p *searchResultsKeywordProbe) { p.HasAIHistory = true }},
		{"identity alias", func(p *searchResultsKeywordProbe) { p.IdentityAliases = []string{"rold"} }},
		{"identity conflict", func(p *searchResultsKeywordProbe) { p.IdentityConflict = true }},
		{"incomplete identity projection", func(p *searchResultsKeywordProbe) { p.IdentityProjectionComplete = false }},
		{"missing state", func(p *searchResultsKeywordProbe) { p.HasInitialState = false }},
		{"missing search input", func(p *searchResultsKeywordProbe) { p.HasSearchInput = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := searchResultsKeywordProbe{
				TrustedExplorePage: true, HasInitialState: true, HasSearchInput: true, IdentityProjectionComplete: true,
			}
			tc.mutate(&probe)
			if isCleanFirstSearchBaseline(probe) {
				t.Fatal("dirty baseline was accepted")
			}
		})
	}
}

func TestCleanFirstSearchRecoveryRequiresUnboundFirstSearch(t *testing.T) {
	baseline := searchResultsBaseline{CleanFirstSearch: true}
	block := &searchAIBlock{disabled: true}
	if !canRecoverCleanFirstSearch(true, block, baseline) {
		t.Fatal("clean first search did not recover")
	}
	for _, tc := range []struct {
		name     string
		first    bool
		baseline searchResultsBaseline
		block    searchAIBlock
	}{
		{"not first search", false, baseline, searchAIBlock{disabled: true}},
		{"dirty baseline", true, searchResultsBaseline{}, searchAIBlock{disabled: true}},
		{"bound identity", true, baseline, searchAIBlock{disabled: true, identity: "rold"}},
		{"excluded identity", true, baseline, searchAIBlock{disabled: true, excluded: map[string]bool{"rold": true}}},
		{"not disabled", true, baseline, searchAIBlock{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if canRecoverCleanFirstSearch(tc.first, &tc.block, tc.baseline) {
				t.Fatal("unsafe recovery was accepted")
			}
		})
	}
}

func TestVerifiedSearchBaselineRequiresCompleteIdentityAndRequest(t *testing.T) {
	base := searchResultsKeywordProbe{
		TrustedSearchPage: true, SearchURL: "https://www.xiaohongshu.com/search_result_ai?keyword=old", ProjectedSearchKeyword: "old",
		HasInitialState: true, HasSearchState: true, HasSearchInput: true,
		HasStateKeyword: true, StateKeyword: "old", HasURLKeyword: true, URLKeyword: "old", InputKeyword: "old", InputMatchesState: true,
		IdentityProjectionComplete: true, HasAIHistory: true, IdentityAliases: []string{"rold", "mold"},
	}
	if !isVerifiedSearchIdentityBaseline(base) {
		t.Fatal("complete trusted replacement baseline was rejected")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*searchResultsKeywordProbe)
	}{
		{"untrusted route", func(p *searchResultsKeywordProbe) { p.TrustedSearchPage = false }},
		{"missing search state", func(p *searchResultsKeywordProbe) { p.HasSearchState = false }},
		{"missing input", func(p *searchResultsKeywordProbe) { p.HasSearchInput = false }},
		{"input mismatch", func(p *searchResultsKeywordProbe) { p.InputMatchesState = false }},
		{"state mismatch", func(p *searchResultsKeywordProbe) { p.StateKeyword = "other" }},
		{"projection mismatch", func(p *searchResultsKeywordProbe) { p.ProjectedSearchKeyword = "other" }},
		{"duplicate URL keyword", func(p *searchResultsKeywordProbe) { p.SearchURL += "&keyword=old" }},
		{"incomplete projection", func(p *searchResultsKeywordProbe) { p.IdentityProjectionComplete = false }},
		{"identity conflict", func(p *searchResultsKeywordProbe) { p.IdentityConflict = true }},
		{"unknown old history", func(p *searchResultsKeywordProbe) { p.IdentityAliases = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := base
			tc.mutate(&probe)
			if isVerifiedSearchIdentityBaseline(probe) {
				t.Fatal("unverified replacement baseline was accepted")
			}
		})
	}
	clean := base
	clean.HasAIHistory = false
	clean.IdentityAliases = nil
	if !isVerifiedSearchIdentityBaseline(clean) {
		t.Fatal("complete baseline with no old AI history was rejected")
	}
	block := &searchAIBlock{disabled: true, excluded: map[string]bool{"rold": true}}
	if !canRecoverVerifiedSearchBaseline(block, searchResultsBaseline{VerifiedSearchIdentity: true, IdentityAliases: base.IdentityAliases}) {
		t.Fatal("verified replacement baseline did not permit identity-gated recovery")
	}
	if canRecoverVerifiedSearchBaseline(block, searchResultsBaseline{}) {
		t.Fatal("unknown replacement baseline permitted recovery")
	}
}

func searchIdentityFixture(t *testing.T, keyword, searchRound, searchRoundAlias, message, messageAlias string) json.RawMessage {
	t.Helper()
	ref := func(value any) any { return map[string]any{"__v_isRef": true, "value": value} }
	state := map[string]any{
		"search": ref(map[string]any{
			"searchKeyword": ref(keyword),
			"currentSearchRoundId": ref(searchRound), "searchRoundId": ref(searchRoundAlias),
			"currentUserMessageId": ref(message), "userMessageId": ref(messageAlias),
			"feeds": ref([]any{map[string]any{"id": "old", "title": "old result"}}),
		}),
		"conversation": ref(map[string]any{"activeConversation": ref(map[string]any{
			"conversationId": ref("conversation-old"),
			"rounds": ref([]any{ref(map[string]any{
				"roundId": ref(searchRound), "id": ref(searchRoundAlias),
				"userMessage": ref(map[string]any{"msgId": ref(message), "roundId": ref(searchRound), "conversationId": ref("conversation-old"), "text": keyword}),
				"aiMessage": ref(map[string]any{"roundId": ref(searchRound), "conversationId": ref("conversation-old"), "text": "cached", "isFinished": true}),
			})}),
		})}),
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func searchCommittedIdentityFixture(t *testing.T, keyword, roundID, messageID, conversationID string) json.RawMessage {
	t.Helper()
	ref := func(value any) any { return map[string]any{"__v_isRef": true, "value": value} }
	state := map[string]any{
		"search": ref(map[string]any{
			"currentSearchRoundId": ref(nil), "searchRoundId": ref(roundID),
			"currentUserMessageId": ref(nil), "userMessageId": ref(messageID),
			"feeds": ref([]any{map[string]any{"id": "old", "title": "old result"}}),
		}),
		"conversation": ref(map[string]any{"activeConversation": ref(map[string]any{
			"conversationId": ref(conversationID),
			"rounds": ref([]any{ref(map[string]any{
				"roundId": ref(roundID),
				"userMessage": ref(map[string]any{
					"msgId": ref(messageID), "roundId": ref(roundID), "conversationId": ref(conversationID), "text": keyword,
				}),
				"aiMessage": ref(map[string]any{
					"roundId": ref(roundID), "conversationId": ref(conversationID), "text": "cached", "isFinished": true,
				}),
			})}),
		})}),
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestSearchResultsBaselineExecutesSharedProductionIdentityProjection(t *testing.T) {
	client := &searchP0CDPClient{
		searchStateFixture: searchIdentityFixture(t, "old", "round-old", "round-old", "message-old", "message-old"),
		searchFixtureHref: "https://www.xiaohongshu.com/search_result_ai?keyword=old",
		searchFixtureInput: "old",
	}
	raw, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(context.Background())
	probe, err := probeSearchResultsKeyword(context.Background(), page, nil, "")
	if err != nil || !probe.TrustedSearchPage || !probe.IdentityProjectionComplete || probe.IdentityConflict ||
		!probe.HasAIHistory || !isVerifiedSearchIdentityBaseline(probe) ||
		!slices.Equal(probe.IdentityAliases, []string{"rround-old", "mmessage-old"}) {
		t.Fatalf("production baseline projection mismatch: probe=%+v err=%v", probe, err)
	}
	wrappedFixture, err := json.Marshal(map[string]any{
		"__v_isRef": true,
		"value":     searchIdentityFixture(t, "old", "round-old", "round-old", "message-old", "message-old"),
	})
	if err != nil {
		t.Fatal(err)
	}
	client.searchStateFixture = wrappedFixture
	probe, err = probeSearchResultsKeyword(context.Background(), page, nil, "")
	if err != nil || probe.StateKeyword != "old" || probe.ProjectedSearchKeyword != "old" || !isVerifiedSearchIdentityBaseline(probe) {
		t.Fatalf("wrapped root baseline projection mismatch: probe=%+v err=%v", probe, err)
	}

	client.searchStateFixture = searchIdentityFixture(t, "old", "round-old", "round-other", "message-old", "message-old")
	probe, err = probeSearchResultsKeyword(context.Background(), page, nil, "")
	if err != nil || !probe.IdentityConflict || isVerifiedSearchIdentityBaseline(probe) {
		t.Fatalf("conflicting identity aliases escaped baseline: probe=%+v err=%v", probe, err)
	}
	client.searchFixtureHref = "https://www.xiaohongshu.com/search_result_ai?keyword=&keyword=old"
	client.searchStateFixture = searchIdentityFixture(t, "old", "round-old", "round-old", "message-old", "message-old")
	probe, err = probeSearchResultsKeyword(context.Background(), page, nil, "")
	if err != nil || isVerifiedSearchIdentityBaseline(probe) {
		t.Fatalf("duplicate URL keyword was accepted: probe=%+v err=%v", probe, err)
	}

	client.searchFixtureHref = "https://www.xiaohongshu.com/search_result_ai?keyword=old"
	client.searchFixtureInput = "old"
	client.searchFixtureUnselected = false
	client.searchStateFixture = searchCommittedIdentityFixture(t, "old", "round-old", "message-old", "conversation-old")
	probe, err = probeSearchResultsKeyword(context.Background(), page, nil, "", "old")
	if err != nil || probe.HasStateKeyword || probe.ProjectedSearchKeyword != "" || !probe.TrustedAIRoute ||
		!probe.SelectedSearchInput || !probe.InputMatchesExpected || probe.ConversationQuestion != "old" || !isVerifiedCommittedSearchIdentityBaseline(probe, "old") ||
		!slices.Equal(probe.IdentityAliases, []string{"rround-old", "mmessage-old"}) {
		t.Fatalf("committed-keyword projection mismatch: probe=%+v err=%v", probe, err)
	}
	client.searchFixtureUnselected = true
	probe, err = probeSearchResultsKeyword(context.Background(), page, nil, "", "old")
	if err != nil || isVerifiedCommittedSearchIdentityBaseline(probe, "old") {
		t.Fatalf("unselected input was accepted: probe=%+v err=%v", probe, err)
	}

	longKeyword := strings.Repeat("x", 120)
	client.searchFixtureUnselected = false
	client.searchFixtureHref = "https://www.xiaohongshu.com/search_result_ai?keyword=" + longKeyword
	client.searchFixtureInput = longKeyword + " different"
	client.searchStateFixture = searchCommittedIdentityFixture(t, longKeyword, "round-long", "message-long", "conversation-long")
	probe, err = probeSearchResultsKeyword(context.Background(), page, nil, "", longKeyword)
	if err != nil || probe.InputKeyword != longKeyword || probe.InputMatchesExpected || isVerifiedCommittedSearchIdentityBaseline(probe, longKeyword) {
		t.Fatalf("truncated input passed committed-keyword authentication: probe=%+v err=%v", probe, err)
	}

	client.searchFixtureHref = "https://www.xiaohongshu.com/search_result_ai?keyword=" + longKeyword
	client.searchFixtureInput = longKeyword + " different"
	client.searchStateFixture = searchIdentityFixture(t, longKeyword, "round-long", "round-long", "message-long", "message-long")
	probe, err = probeSearchResultsKeyword(context.Background(), page, nil, "")
	if err != nil || probe.StateKeyword != longKeyword || probe.InputKeyword != longKeyword || probe.InputMatchesState || isVerifiedSearchIdentityBaseline(probe) {
		t.Fatalf("truncated input passed state-keyword authentication: probe=%+v err=%v", probe, err)
	}
}

func TestVerifiedCommittedSearchBaselineRejectsIncompleteEvidence(t *testing.T) {
	base := searchResultsKeywordProbe{
		TrustedSearchPage: true, TrustedAIRoute: true,
		SearchURL: "https://www.xiaohongshu.com/search_result_ai?keyword=old", URLKeyword: "old", HasURLKeyword: true,
		HasInitialState: true, HasSearchState: true, HasSearchInput: true, SelectedSearchInput: true, InputKeyword: "old", InputMatchesExpected: true,
		ConversationQuestion: "old", ConversationRoundID: "round-old", UserRoundID: "round-old", AIRoundID: "round-old",
		ConversationID: "conversation-old", UserConversationID: "conversation-old", AIConversationID: "conversation-old",
		IdentityProjectionComplete: true, HasAIHistory: true, IdentityAliases: []string{"rround-old", "mmessage-old"},
	}
	if !isVerifiedCommittedSearchIdentityBaseline(base, "old") {
		t.Fatal("complete committed-keyword baseline was rejected")
	}
	if isVerifiedCommittedSearchIdentityBaseline(base, "") {
		t.Fatal("empty committed keyword was accepted")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*searchResultsKeywordProbe)
	}{
		{"ordinary search route", func(p *searchResultsKeywordProbe) {
			p.TrustedAIRoute = false
			p.SearchURL = "https://www.xiaohongshu.com/search_result?keyword=old"
		}},
		{"duplicate URL keyword", func(p *searchResultsKeywordProbe) { p.SearchURL += "&keyword=old" }},
		{"unselected input", func(p *searchResultsKeywordProbe) { p.SelectedSearchInput = false }},
		{"input mismatch", func(p *searchResultsKeywordProbe) { p.InputMatchesExpected = false }},
		{"URL mismatch", func(p *searchResultsKeywordProbe) { p.URLKeyword = "other" }},
		{"fake question", func(p *searchResultsKeywordProbe) { p.ConversationQuestion = "other" }},
		{"explicit state keyword", func(p *searchResultsKeywordProbe) {
			p.HasStateKeyword = true
			p.StateKeyword = "other"
			p.ProjectedSearchKeyword = "other"
		}},
		{"projected state keyword", func(p *searchResultsKeywordProbe) { p.ProjectedSearchKeyword = "old" }},
		{"missing conversation round", func(p *searchResultsKeywordProbe) { p.ConversationRoundID = "" }},
		{"missing user round", func(p *searchResultsKeywordProbe) { p.UserRoundID = "" }},
		{"missing AI round", func(p *searchResultsKeywordProbe) { p.AIRoundID = "" }},
		{"conflicting conversation round", func(p *searchResultsKeywordProbe) { p.ConversationRoundID = "other" }},
		{"conflicting user round", func(p *searchResultsKeywordProbe) { p.UserRoundID = "other" }},
		{"conflicting AI round", func(p *searchResultsKeywordProbe) { p.AIRoundID = "other" }},
		{"missing conversation ID", func(p *searchResultsKeywordProbe) { p.ConversationID = "" }},
		{"missing user conversation", func(p *searchResultsKeywordProbe) { p.UserConversationID = "" }},
		{"missing AI conversation", func(p *searchResultsKeywordProbe) { p.AIConversationID = "" }},
		{"conflicting conversation ID", func(p *searchResultsKeywordProbe) { p.ConversationID = "other" }},
		{"conflicting user conversation", func(p *searchResultsKeywordProbe) { p.UserConversationID = "other" }},
		{"conflicting AI conversation", func(p *searchResultsKeywordProbe) { p.AIConversationID = "other" }},
		{"identity conflict", func(p *searchResultsKeywordProbe) { p.IdentityConflict = true }},
		{"incomplete projection", func(p *searchResultsKeywordProbe) { p.IdentityProjectionComplete = false }},
		{"history cannot be excluded", func(p *searchResultsKeywordProbe) { p.IdentityAliases = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := base
			tc.mutate(&probe)
			if isVerifiedCommittedSearchIdentityBaseline(probe, "old") {
				t.Fatal("incomplete committed-keyword baseline was accepted")
			}
		})
	}
}

func TestAIProbeRejectsExcludedAliasAlongsideNewPrimaryIdentity(t *testing.T) {
	client := &searchP0CDPClient{
		aiStateFixture: searchIdentityFixture(t, "new", "round-new", "round-old", "message-new", "message-new"),
		aiFixtureHref:  "https://www.xiaohongshu.com/search_result_ai?keyword=new",
	}
	raw, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(context.Background())
	block := &searchAIBlock{keyword: "new", excluded: map[string]bool{"rround-old": true}}
	probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
	if err != nil || !probe.IdentityConflict || probe.ConversationText != "" || block.identity != "" {
		t.Fatalf("excluded alias escaped beside a new primary identity: probe=%+v block=%+v err=%v", probe, block, err)
	}
}

func TestAIProbeRejectsExcludedAliasWithoutProjectionConflict(t *testing.T) {
	client := &searchP0CDPClient{
		aiStateFixture: searchIdentityFixture(t, "new", "round-new", "round-new", "message-old", "message-old"),
		aiFixtureHref:  "https://www.xiaohongshu.com/search_result_ai?keyword=new",
	}
	raw, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(context.Background())
	block := &searchAIBlock{keyword: "new", excluded: map[string]bool{"mmessage-old": true}}
	probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
	if err != nil || !probe.IdentityConflict || probe.ConversationText != "" || block.identity != "" {
		t.Fatalf("excluded alias escaped without projection conflict: probe=%+v block=%+v err=%v", probe, block, err)
	}
}

func TestAIProbeRejectsNoIdentityReplyForWrongKeyword(t *testing.T) {
	ref := func(value any) any { return map[string]any{"__v_isRef": true, "value": value} }
	state := map[string]any{
		"search": ref(map[string]any{
			"searchKeyword": ref("other"),
			"oneboxInfo":   ref(map[string]any{"content": ref("cached answer")}),
		}),
		"conversation": ref(map[string]any{"activeConversation": ref(map[string]any{"rounds": ref([]any{})})}),
	}
	rawState, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	client := &searchP0CDPClient{
		aiStateFixture: rawState,
		aiFixtureHref:  "https://www.xiaohongshu.com/search_result_ai?keyword=other",
	}
	raw, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(context.Background())
	block := &searchAIBlock{keyword: "new"}
	probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
	if err != nil || !probe.IdentityConflict || probe.OneboxInfo != nil || block.identity != "" {
		t.Fatalf("wrong-keyword fallback escaped: probe=%+v block=%+v err=%v", probe, block, err)
	}
}

func TestAIIdentityProjectionUnwrapsRootStateAndExcludesHistory(t *testing.T) {
	ref := func(value any) any { return map[string]any{"__v_isRef": true, "value": value} }
	round := func(id, message string) any {
		return ref(map[string]any{
			"roundId": ref(id),
			"userMessage": ref(map[string]any{
				"msgId": ref(message), "roundId": ref(id), "conversationId": ref("conversation"), "text": ref("new"),
			}),
			"aiMessage": ref(map[string]any{
				"roundId": ref(id), "conversationId": ref("conversation"), "text": ref("answer"), "isFinished": ref(true),
			}),
		})
	}
	makeState := func(searchRound, searchMessage string, rounds []any) json.RawMessage {
		state := map[string]any{
			"search": ref(map[string]any{
				"searchKeyword": ref("new"), "currentSearchRoundId": ref(searchRound), "currentUserMessageId": ref(searchMessage),
			}),
			"conversation": ref(map[string]any{"activeConversation": ref(map[string]any{
				"conversationId": ref("conversation"), "rounds": ref(rounds),
			})}),
		}
		encoded, err := json.Marshal(map[string]any{"__v_isRef": true, "value": state})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	oldRound, newRound := round("round-A", "message-A"), round("round-B", "message-B")
	client := &searchP0CDPClient{
		searchStateFixture: makeState("round-B", "message-B", []any{oldRound, newRound}),
		searchFixtureHref:  "https://www.xiaohongshu.com/search_result_ai?keyword=new",
		searchFixtureInput: "new",
	}
	raw, _ := newSearchP0Element(t, client)
	page := (&hrod.Page{Rod: raw, Keyboard: raw.Keyboard}).Context(context.Background())
	baseline, err := probeSearchResultsKeyword(context.Background(), page, nil, "")
	if err != nil || baseline.ProjectedSearchKeyword != "new" || !baseline.HasAIHistory || isCleanFirstSearchBaseline(baseline) ||
		!slices.Contains(baseline.IdentityAliases, "rround-A") || !slices.Contains(baseline.IdentityAliases, "mmessage-A") {
		t.Fatalf("root wrapper or historical aliases were missed: probe=%+v err=%v", baseline, err)
	}

	client.aiStateFixture = makeState("round-A", "message-A", []any{oldRound})
	client.aiFixtureHref = "https://www.xiaohongshu.com/search_result_ai?keyword=new"
	block := &searchAIBlock{keyword: "new", excluded: make(map[string]bool)}
	for _, alias := range baseline.IdentityAliases {
		block.excluded[alias] = true
	}
	probe, err := probeAIResponseState(context.WithValue(context.Background(), searchAIKey{}, block), page, nil, "", -1)
	if err != nil || !probe.IdentityConflict || probe.ConversationText != "" {
		t.Fatalf("historical A replay escaped after B: probe=%+v err=%v", probe, err)
	}
}
