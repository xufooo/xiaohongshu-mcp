package xiaohongshu

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/xpzouying/xiaohongshu-mcp/humanize"
)

func TestSearchWheelTargetsNestedResults(t *testing.T) {
	page := navigateFixturePageWithConfig(t, humanize.DefaultConfig())
	for _, height := range []int{2714, 2307} {
		html := fmt.Sprintf(`<style>body{margin:0;display:flex}div{height:459px;width:300px;overflow:auto}</style>
<div id="ai"><section class="note-item" data-model-type="hot_query" style="height:4000px"><a href="/explore/decoy">decoy</a></section></div>
<div id="results"><section class="note-item" data-model-type="note" data-note-id="old" style="height:%dpx"><span class="title">old</span></section></div>
<aside id="mask" style="position:fixed;inset:0"></aside>`, height)
		if err := page.Rod.SetDocumentContent(html); err != nil {
			t.Fatal(err)
		}
		ctx := page.Rod.GetContext()
		probe, err := evalJSNoCounter(ctx, page, searchWheelJS, SelectorFeedCard)
		if err != nil || probe.Value.Get("fallback").Bool() || probe.Value.Get("dy").Num() != 0 {
			t.Fatalf("overlay must block wheel: %v %v", probe, err)
		}
		_, err = page.Rod.Eval(`() => {
			document.getElementById('mask').remove();
			const box = document.getElementById('results');
			box.onscroll = () => {
				if (box.childElementCount === 1 && box.scrollTop >= box.scrollHeight-box.clientHeight-80) box.insertAdjacentHTML('beforeend','<section class="note-item" data-model-type="note"><a href="https://www.xiaohongshu.com/discovery/item/new"><span class="title">new</span></a></section>');
			};
		}`)
		if err != nil {
			t.Fatal(err)
		}
		if height == 2307 {
			if _, err := page.Rod.Eval(`() => document.querySelector('#results section').removeAttribute('data-note-id')`); err != nil {
				t.Fatal(err)
			}
		}
		initial, err := ExtractSearchFeedsFromDOM(page)
		if err != nil || len(initial) != 1 || (height == 2307 && initial[0].ID != "") {
			t.Fatalf("initial cards: %v %v", initial, err)
		}
		cursor := &FeedCursor{Kind: FeedPageSearch, ReturnedIDs: []string{feedKey(initial[0])}}
		if height == 2714 {
			child, cancel := context.WithCancel(ctx)
			calls := 0
			_, _, _, err := LoadFeedBatch(child, page.Context(child), FeedPageSearch, cursor, 1, func() ([]Feed, error) {
				feeds, err := ExtractSearchFeedsFromDOM(page)
				calls++
				if calls == 2 {
					cancel()
				}
				return feeds, err
			})
			cancel()
			if !errors.Is(err, context.Canceled) || calls != 2 || len(cursor.ReturnedIDs) != 1 {
				t.Fatalf("cancel before next wheel: calls=%d cursor=%v err=%v", calls, cursor, err)
			}
			if _, err := page.Rod.Eval(`() => document.getElementById('results').scrollTop = 0`); err != nil {
				t.Fatal(err)
			}
		}
		batch, _, _, err := LoadFeedBatch(ctx, page, FeedPageSearch, cursor, 1, func() ([]Feed, error) {
			return ExtractSearchFeedsFromDOM(page)
		})
		if err != nil || len(batch) != 1 || batch[0].ID != "new" {
			t.Fatalf("height=%d batch=%v err=%v", height, batch, err)
		}
		v, err := page.Rod.Eval(`() => document.getElementById('ai').scrollTop`)
		if err != nil || v.Value.Num() != 0 {
			t.Fatalf("AI panel moved: %v %v", v, err)
		}
	}
}

func TestFullFeedBatchOnlyProbesEndWhenNeeded(t *testing.T) {
	for _, tc := range []struct {
		name       string
		feeds      []Feed
		atEnd      bool
		wantMore   bool
		wantProbes int
	}{
		{"local remaining", []Feed{{ID: "a"}, {ID: "b"}}, true, true, 0},
		{"terminal", []Feed{{ID: "a"}}, true, false, 1},
		{"continuable", []Feed{{ID: "a"}}, false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes := 0
			cursor := &FeedCursor{}
			feeds, more, err := loadFeedBatchWithOps(context.Background(), cursor, 1, feedPageOps{
				collect: func() ([]Feed, error) { return tc.feeds, nil },
				atEnd: func() (bool, error) {
					probes++
					return tc.atEnd, nil
				},
			})
			if err != nil || len(feeds) != 1 || feeds[0].ID != "a" || more != tc.wantMore || probes != tc.wantProbes {
				t.Fatalf("batch=%v more=%t probes=%d err=%v", feeds, more, probes, err)
			}
			if len(cursor.ReturnedIDs) != 1 || cursor.ReturnedIDs[0] != "a" {
				t.Fatalf("cursor changed: %+v", cursor)
			}
		})
	}
}

func TestPartialFeedBatchPreservesTerminalErrors(t *testing.T) {
	for _, stage := range []string{"collect", "scroll", "growth"} {
		for _, failure := range []error{context.Canceled, context.DeadlineExceeded, fmt.Errorf("wrapped: %w", ErrFatalRendererError), errors.New("ordinary")} {
			t.Run(stage+"/"+failure.Error(), func(t *testing.T) {
				calls := 0
				ops := feedPageOps{
					collect: func() ([]Feed, error) {
						calls++
						if stage == "collect" && calls > 1 {
							return nil, failure
						}
						return []Feed{{ID: "a"}}, nil
					},
					scroll: func() error {
						if stage == "scroll" {
							return failure
						}
						return nil
					},
					waitForGrowth: func(context.Context, map[string]bool) (bool, bool, error) {
						if stage == "growth" {
							return false, false, failure
						}
						return true, false, nil
					},
				}
				feeds, more, err := loadFeedBatchWithOps(context.Background(), &FeedCursor{}, 2, ops)
				terminal := isFatalWaitError(failure) || errors.Is(failure, context.Canceled) || errors.Is(failure, context.DeadlineExceeded)
				if len(feeds) != 1 || !more || (terminal && !errors.Is(err, failure)) || (!terminal && err != nil) {
					t.Fatalf("partial result semantics: feeds=%v more=%t err=%v", feeds, more, err)
				}
			})
		}
	}
}

func TestFullFeedBatchRejectsCancellationDuringCollect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _, err := loadFeedBatchWithOps(ctx, &FeedCursor{}, 1, feedPageOps{
		collect: func() ([]Feed, error) {
			cancel()
			return []Feed{{ID: "a"}}, nil
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("full batch masked cancellation: %v", err)
	}
}

func TestFeedEndProbeDoesNotSwallowErrors(t *testing.T) {
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded, ErrFatalRendererError} {
		_, more, err := loadFeedBatchWithOps(context.Background(), &FeedCursor{}, 1, feedPageOps{
			collect: func() ([]Feed, error) { return []Feed{{ID: "a"}}, nil },
			atEnd:   func() (bool, error) { return false, failure },
		})
		if !errors.Is(err, failure) || !more {
			t.Fatalf("end-probe failure became successful pagination: more=%t err=%v", more, err)
		}
	}
}
