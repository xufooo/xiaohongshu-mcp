package humanize

import (
	"context"
	"math/rand"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
	"github.com/ysmood/gson"
)

// Keyboard provides human-like keyboard input.
type Keyboard struct {
	page   *rod.Page
	cfg    Config
	ctx    context.Context
	mouse  *Mouse
	state  *inputState
	lastEl *rod.Element
}

// NewKeyboard creates a new humanized keyboard wrapper.
func NewKeyboard(page *rod.Page, cfg Config, mouse *Mouse) *Keyboard {
	var state *inputState
	if mouse != nil {
		state = mouse.state
	} else {
		state = newInputState()
	}
	return &Keyboard{page: page, cfg: cfg, ctx: context.Background(), mouse: mouse, state: state}
}

func (k *Keyboard) setContext(ctx context.Context) {
	k.ctx = ctx
}

// boundPage 返回绑定当前 ctx 的 page clone。
func (k *Keyboard) boundPage() *rod.Page {
	return k.page.Context(k.ctx)
}

// Type types text into el with realistic timing, occasional typos, and corrections.
// ASCII characters are typed key-by-key; CJK and other non-keyboard characters
// are inserted via simulated voice/IME composition events.
func (k *Keyboard) Type(el *rod.Element, text string) error {
	return k.typeText(el, text, "")
}

func (k *Keyboard) TypeAfterClick(el *rod.Element, text, selector string) error {
	return k.typeText(el, text, selector)
}

func (k *Keyboard) typeText(el *rod.Element, text, selector string) error {
	boundEl := el.Context(k.ctx)
	// Ensure the element is rendered before typing, so the cursor lands on a
	// visible input area even when the page is long.
	if k.mouse == nil {
		if err := boundEl.ScrollIntoView(); err != nil {
			return err
		}
	} else if k.lastEl == el {
		if err := k.mouse.ScrollIntoView(el); err != nil {
			return err
		}
	}

	// Move the cursor onto the element and click it, just like a human would
	// before typing. Skip the click if we just typed into the same element to
	// avoid repeated cursor jumps during continuous input (e.g. typing tags
	// char by char). This also keeps the mouse position continuous between
	// actions without querying DOM state that a page could detect.
	if k.mouse != nil && k.lastEl != el {
		if err := k.mouse.clickWithOptions(el, proto.InputMouseButtonLeft, 1, selector); err != nil {
			return err
		}
	}
	k.lastEl = el

	if err := boundEl.Focus(); err != nil {
		return err
	}

	cfg := k.cfg.Keyboard
	if cfg.TypoChars == nil {
		cfg.TypoChars = []rune("qwertyuiopasdfghjklzxcvbnm1234567890")
	}
	if cfg.BurstLength <= 0 {
		cfg.BurstLength = 1
	}

	cpm := cfg.CPM * (1 + (rand.Float64()*2-1)*cfg.CPMVariance)
	msPerChar := 60000.0 / cpm
	// ASCII is typed roughly 2x faster; CJK voice/IME composition is slower.
	asciiMsPerChar := msPerChar / 2
	cjkMsPerChar := msPerChar * 3

	tokens := tokenizeText(text)
	typed := 0
	lastScrollCheck := 0

	for _, token := range tokens {
		if token.isASCII {
			for _, r := range token.text {
				// Occasional typo for ASCII keys.
				if rand.Float64() < cfg.TypoProbability {
					typo := randomTypo(r, cfg.TypoChars)
					if err := k.press(input.Key(typo)); err != nil {
						return err
					}
					if err := sleepWithContext(k.ctx, cfg.PauseAfterTypo+time.Duration(rand.Float64()*200)*time.Millisecond); err != nil {
						return err
					}
					if err := k.pressBackspace(); err != nil {
						return err
					}
					if err := sleepWithContext(k.ctx, randDuration(50*time.Millisecond, 150*time.Millisecond)); err != nil {
						return err
					}
				}

				if err := k.press(input.Key(r)); err != nil {
					return err
				}
				typed++

				delay := time.Duration(asciiMsPerChar * (0.6 + rand.Float64()*0.8) * float64(time.Millisecond))
				if delay < 10*time.Millisecond {
					delay = 10 * time.Millisecond
				}
				if err := sleepWithContext(k.ctx, delay); err != nil {
					return err
				}

				if typed%cfg.BurstLength == 0 {
					if err := sleepWithContext(k.ctx, randDuration(cfg.BurstPause, cfg.BurstPause+80*time.Millisecond)); err != nil {
						return err
					}
				}

				if typed-lastScrollCheck >= 30 {
					_ = k.scrollToCursor(el)
					lastScrollCheck = typed
				}
			}
		} else {
			// CJK / emoji / special chars: simulate voice/IME composition.
			segments := segmentCJK(token.text)
			for _, seg := range segments {
				if err := k.insertCompositionText(el, seg); err != nil {
					return err
				}
				segRunes := []rune(seg)
				// Pause between voice/IME chunks scales with segment length and
				// the slower CJK speed.
				pause := time.Duration(cjkMsPerChar * float64(len(segRunes)) * (0.8 + rand.Float64()*0.6))
				if pause < 150*time.Millisecond {
					pause = 150 * time.Millisecond
				}
				if err := sleepWithContext(k.ctx, pause); err != nil {
					return err
				}
				typed += len(segRunes)

				if typed-lastScrollCheck >= 30 {
					_ = k.scrollToCursor(el)
					lastScrollCheck = typed
				}
			}
		}
	}

	return nil
}

// Press presses a single key with human-like delay.
func (k *Keyboard) Press(key input.Key) error {
	if err := k.press(key); err != nil {
		return err
	}
	return sleepWithContext(k.ctx, randDuration(50*time.Millisecond, 150*time.Millisecond))
}

func (k *Keyboard) press(key input.Key) error {
	k.state.dispatchMu.Lock()
	defer k.state.dispatchMu.Unlock()
	if k.state.inputErr != nil {
		return k.state.inputErr
	}
	bound := k.boundPage()
	mods := k.state.modifiers() | key.Modifier()
	if err := key.Encode(proto.InputDispatchKeyEventTypeKeyDown, mods).Call(bound); err != nil {
		return err
	}
	k.state.mu.Lock()
	k.state.pressed[key] = true
	k.state.mu.Unlock()
	return nil
}

// pressBackspace sends a Backspace key via CDP directly.
func (k *Keyboard) pressBackspace() error {
	k.state.dispatchMu.Lock()
	defer k.state.dispatchMu.Unlock()
	if k.state.inputErr != nil {
		return k.state.inputErr
	}
	bound := k.boundPage()
	return proto.InputDispatchKeyEvent{
		Type:                  proto.InputDispatchKeyEventTypeKeyDown,
		Key:                   "Backspace",
		Code:                  "Backspace",
		WindowsVirtualKeyCode: 8,
		Modifiers:             k.state.modifiers(),
	}.Call(bound)
}

// scrollToCursor scrolls the page so the text cursor remains visible while
// typing long content. It is best-effort and ignores errors to avoid breaking
// the typing flow.
func (k *Keyboard) scrollToCursor(el *rod.Element) error {
	obj, err := el.Context(k.ctx).Eval(`() => {
		const sel = window.getSelection();
		if (!sel || sel.rangeCount === 0) return null;
		const range = sel.getRangeAt(0);
		const rect = range.getBoundingClientRect();
		if (rect.width === 0 && rect.height === 0) return null;
		return {
			cursorTop: rect.top + window.scrollY,
			cursorBottom: rect.bottom + window.scrollY,
			cursorLeft: rect.left + window.scrollX,
			cursorRight: rect.right + window.scrollX,
		};
	}`)
	if err != nil {
		return err
	}
	if obj == nil {
		return nil
	}
	val, err := k.boundPage().ObjectToJSON(obj)
	if err != nil {
		return err
	}

	cursorTop := val.Get("cursorTop").Num()
	cursorBottom := val.Get("cursorBottom").Num()

	vp, err := k.viewport()
	if err != nil {
		return err
	}

	const margin = 100
	var deltaY float64
	if cursorBottom > vp.scrollY+vp.height-margin {
		deltaY = cursorBottom - (vp.scrollY + vp.height) + margin + 50
	} else if cursorTop < vp.scrollY+margin {
		deltaY = cursorTop - vp.scrollY - margin - 50
	}

	if deltaY != 0 {
		return k.dispatchScroll(0, deltaY)
	}
	return nil
}

// dispatchScroll 发送滚轮事件到绑定 ctx 的页面，不依赖 k.mouse。
func (k *Keyboard) dispatchScroll(deltaX, deltaY float64) error {
	k.state.dispatchMu.Lock()
	defer k.state.dispatchMu.Unlock()
	if k.state.inputErr != nil {
		return k.state.inputErr
	}
	bound := k.boundPage()
	snap := k.state.mouseSnapshot()
	if err := (proto.InputDispatchMouseEvent{
		Type:      proto.InputDispatchMouseEventTypeMouseWheel,
		X:         snap.pos.X,
		Y:         snap.pos.Y,
		DeltaX:    deltaX,
		DeltaY:    deltaY,
		Buttons:   gson.Int(snap.buttons),
		Modifiers: snap.modifiers,
	}).Call(bound); err != nil {
		return err
	}
	return nil
}

func (k *Keyboard) viewport() (struct {
	scrollX, scrollY float64
	width, height    float64
}, error) {
	var vp struct {
		scrollX, scrollY float64
		width, height    float64
	}
	bound := k.boundPage()
	obj, err := bound.Eval(`() => ({
		scrollX: window.scrollX,
		scrollY: window.scrollY,
		innerWidth: window.innerWidth,
		innerHeight: window.innerHeight,
	})`)
	if err != nil {
		return vp, err
	}
	res, err := bound.ObjectToJSON(obj)
	if err != nil {
		return vp, err
	}
	vp.scrollX = res.Get("scrollX").Num()
	vp.scrollY = res.Get("scrollY").Num()
	vp.width = res.Get("innerWidth").Num()
	vp.height = res.Get("innerHeight").Num()
	return vp, nil
}

// insertText inserts text directly via CDP Input.insertText.
func (k *Keyboard) insertText(text string) error {
	k.state.dispatchMu.Lock()
	defer k.state.dispatchMu.Unlock()
	if k.state.inputErr != nil {
		return k.state.inputErr
	}
	return proto.InputInsertText{Text: text}.Call(k.boundPage())
}

// insertCompositionText inserts CJK and other IME text through CDP so the
// browser dispatches the native editing events expected by controlled inputs.
func (k *Keyboard) insertCompositionText(_ *rod.Element, text string) error {
	return k.insertText(text)
}

// isRodKeySupported reports whether r can be sent via rod.Keyboard.Press.
// Rod only supports a subset of printable ASCII keys; CJK characters panic.
func isRodKeySupported(r rune) bool {
	return r >= 32 && r <= 126
}

// textToken represents a contiguous ASCII or non-ASCII run of text.
type textToken struct {
	text   string
	isASCII bool
}

// tokenizeText splits text into alternating ASCII and non-ASCII tokens.
func tokenizeText(text string) []textToken {
	var tokens []textToken
	var current []rune
	var currentASCII bool
	var hasCurrent bool

	for _, r := range text {
		ascii := isRodKeySupported(r)
		if !hasCurrent {
			current = append(current, r)
			currentASCII = ascii
			hasCurrent = true
			continue
		}
		if ascii == currentASCII {
			current = append(current, r)
		} else {
			tokens = append(tokens, textToken{text: string(current), isASCII: currentASCII})
			current = []rune{r}
			currentASCII = ascii
		}
	}
	if hasCurrent {
		tokens = append(tokens, textToken{text: string(current), isASCII: currentASCII})
	}
	return tokens
}

// segmentCJK splits a CJK string into small segments that mimic voice/IME
// recognition chunks. It prefers splitting at punctuation and keeps segments
// within 2-6 characters.
func segmentCJK(text string) []string {
	runes := []rune(text)
	if len(runes) == 0 {
		return nil
	}

	// Sentence-ending or phrase-breaking punctuation.
	breakers := map[rune]bool{
		'。': true, '，': true, '、': true, '；': true, '：': true,
		'？': true, '！': true, '…': true, '“': true, '”': true,
		'（': true, '）': true, '【': true, '】': true, '《': true, '》': true,
		'.': true, ',': true, '!': true, '?': true, ';': true, ':': true,
	}

	var segments []string
	var start int
	minSeg := 2
	maxSeg := 6

	for i := 0; i < len(runes); i++ {
		length := i - start + 1
		isBreaker := breakers[runes[i]]

		// Break at punctuation or when segment reaches preferred size.
		if isBreaker || length >= maxSeg {
			if length >= minSeg || isBreaker {
				segments = append(segments, string(runes[start:i+1]))
				start = i + 1
				continue
			}
		}

		// If we're approaching max size and next char isn't a breaker, cut here.
		if length >= maxSeg-1 && i+1 < len(runes) && !breakers[runes[i+1]] {
			segments = append(segments, string(runes[start:i+1]))
			start = i + 1
		}
	}

	if start < len(runes) {
		segments = append(segments, string(runes[start:]))
	}

	return segments
}

// randomTypo returns a character near the intended one or a random typo char.
func randomTypo(intended rune, pool []rune) rune {
	// Try to pick a visually/adjacently similar key from QWERTY rows.
	neighbors := map[rune][]rune{
		'q': {'w', 'a', 's'},
		'w': {'q', 'e', 's'},
		'e': {'w', 'r', 'd'},
		'r': {'e', 't', 'f'},
		't': {'r', 'y', 'g'},
		'y': {'t', 'u', 'h'},
		'u': {'y', 'i', 'j'},
		'i': {'u', 'o', 'k'},
		'o': {'i', 'p', 'l'},
		'p': {'o', 'l'},
		'a': {'q', 'w', 's'},
		's': {'a', 'w', 'd'},
		'd': {'s', 'e', 'f'},
		'f': {'d', 'r', 'g'},
		'g': {'f', 't', 'h'},
		'h': {'g', 'y', 'j'},
		'j': {'h', 'u', 'k'},
		'k': {'j', 'i', 'l'},
		'l': {'k', 'o', 'p'},
		'z': {'a', 's', 'x'},
		'x': {'z', 's', 'd'},
		'c': {'x', 'd', 'f'},
		'v': {'c', 'f', 'g'},
		'b': {'v', 'g', 'h'},
		'n': {'b', 'h', 'j'},
		'm': {'n', 'j', 'k'},
	}

	lower := intended
	if intended >= 'A' && intended <= 'Z' {
		lower = intended - 'A' + 'a'
	}

	if nbs, ok := neighbors[lower]; ok && len(nbs) > 0 && rand.Float64() < 0.7 {
		return nbs[rand.Intn(len(nbs))]
	}

	return pool[rand.Intn(len(pool))]
}
