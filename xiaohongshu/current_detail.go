package xiaohongshu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
)

const xhsProbeStateUnwrapJS = `
			const isStateObject = (value) => value !== null && typeof value === "object";
			const unwrapActiveValue = (value) => {
				const seen = new Set();
				let current = value;
				while (isStateObject(current) && !seen.has(current)) {
					seen.add(current);
					if ((current.__v_isReactive || current.__v_isReadonly) &&
						isStateObject(current.__v_raw) && current.__v_raw !== current) {
						current = current.__v_raw;
						continue;
					}
					if (current.__v_isRef === true && "value" in current) {
						const next = current.value;
						if (next === current) break;
						current = next;
						continue;
					}
					if (Object.prototype.hasOwnProperty.call(current, "_value")) {
						const next = current._value;
						if (next === current) break;
						current = next;
						continue;
					}
					if (Object.prototype.hasOwnProperty.call(current, "value")) {
						const next = current.value;
						if (next === current) break;
						current = next;
						continue;
					}
					break;
				}
				return current;
			};`

const xhsProbeFeedMatchJS = xhsProbeStateUnwrapJS + xhsProbeFeedMatchBodyJS

const xhsProbeFeedMatchBodyJS = `
			let detailRejectReason = "none";
			let detailMediaMismatch = "unknown";
			const rejectDetail = (reason) => {
				if (detailRejectReason === "none") detailRejectReason = reason;
				return false;
			};
			const detailMediaURLWithoutScheme = (value) => String(value).replace(/^https?:\/\//, "").split("?")[0].split("#")[0];
			const detailURLMatchesFeedID = (rawURL) => {
				if (!feedID) return false;
				try {
					const parsed = new URL(String(rawURL || ""), location.href);
					if (parsed.protocol !== "https:" || parsed.hostname !== "www.xiaohongshu.com") return false;
					const segments = parsed.pathname.split("/").filter(Boolean).map((part) => {
						try { return decodeURIComponent(part); } catch (_) { return ""; }
					});
					if (segments.length === 2 && segments[0] === "explore" && segments[1] === feedID) return true;
					if (segments.length === 3 && segments[0] === "discovery" && segments[1] === "item" && segments[2] === feedID) return true;
				} catch (_) {
					return false;
				}
				return false;
			};
			const stateNoteDetailMap = () => {
				try {
					const state = unwrapActiveValue(window.__INITIAL_STATE__);
					const note = unwrapActiveValue(state?.note);
					return unwrapActiveValue(note?.noteDetailMap);
				} catch (_) { return null; }
			};
			const activeNoteId = () => {
				try {
					const state = unwrapActiveValue(window.__INITIAL_STATE__);
					const note = unwrapActiveValue(state?.note);
					return String(unwrapActiveValue(note?.currentNoteId) || "");
				} catch (_) { return ""; }
			};
			const targetStateNoteId = (map, fid) => {
				try {
					map = unwrapActiveValue(map);
					if (!fid || !map || !Object.prototype.hasOwnProperty.call(map, fid)) return "";
					const detail = unwrapActiveValue(map[fid]);
					const note = unwrapActiveValue(detail?.note ?? detail);
					const raw = unwrapActiveValue(note?.noteId ?? note?.noteid ?? note?.id);
					return typeof raw === "string" ? raw : "";
				} catch (_) { return ""; }
			};
			const uniqueDetailRootCount = () => {
				try {
					const masks = Array.from(document.querySelectorAll(".note-detail-mask")).filter((el) => visibleWithSize(el, 1));
					const containers = Array.from(document.querySelectorAll(".note-container")).filter((el) => visibleWithSize(el, 1));
					if (masks.length === 1 && containers.length === 1 && masks[0].contains(containers[0])) return 1;
					if (masks.length === 0 && containers.length === 0) return 0;
					if (masks.length > 1) return masks.length;
					return 2;
				} catch (_) { return 0; }
			};
			const uniqueDetailRoot = () => {
				try {
					const masks = Array.from(document.querySelectorAll(".note-detail-mask")).filter((el) => visibleWithSize(el, 1));
					if (masks.length !== 1) return null;
					const root = masks[0];
					const containers = Array.from(root.querySelectorAll(".note-container")).filter((el) => visibleWithSize(el, 1));
					if (containers.length !== 1) return null;
					const allContainers = Array.from(document.querySelectorAll(".note-container")).filter((el) => visibleWithSize(el, 1));
					if (allContainers.length !== 1) return null;
					if (!root.contains(containers[0])) return null;
					return root;
				} catch (_) { return null; }
			};
			const cleanText = (value) => String(value || "").replace(/\s+/g, " ").trim();
			const rootTextBySelectors = (root, selectors) => {
				try {
					for (const selector of selectors) {
						const el = root.querySelector(selector);
						const text = cleanText(el?.innerText || el?.textContent);
						if (text) return text;
					}
				} catch (_) {}
				return "";
			};
			const userIdFromProfileHref = (href) => {
				try {
					const match = String(href || "").match(/\/user\/profile\/([^/?#]+)/);
					return match ? decodeURIComponent(match[1]) : "";
				} catch (_) { return ""; }
			};
			const stateNoteOf = (map, fid) => {
				try {
					map = unwrapActiveValue(map);
					if (!fid || !map || !Object.prototype.hasOwnProperty.call(map, fid)) return null;
					const detail = unwrapActiveValue(map[fid]);
					return unwrapActiveValue(detail?.note ?? detail) ?? null;
				} catch (_) { return null; }
			};
			const stateImageUrlsOf = (note) => {
				const out = [];
				try {
					note = unwrapActiveValue(note);
					const pushList = (rawList) => {
						const list = unwrapActiveValue(rawList);
						if (!Array.isArray(list)) return;
						for (const rawItem of list) {
							const item = unwrapActiveValue(rawItem);
							if (!item) continue;
							if (typeof item === "string") { out.push(item); continue; }
						const url = unwrapActiveValue(item.urlDefault ?? item.urlPre ?? item.url ?? item.src ?? "");
						if (url) out.push(String(url));
						}
					};
					pushList(note?.imageList);
					pushList(note?.images);
					const cover = unwrapActiveValue(note?.cover);
					if (typeof cover === "string" && cover) out.push(cover);
				} catch (_) {}
				return out;
			};
			let detailDescMismatch;
			const rejectDesc = (reason) => {
				detailDescMismatch = reason;
				return rejectDetail("desc");
			};
			const topicDescMatches = (root, stateDesc, rootDesc, note) => {
				const marker = "[话题]#";
				if (!stateDesc.includes(marker)) return rejectDesc("plain_mismatch");
				const desc = root.querySelector("#detail-desc");
				if (!desc || cleanText(desc.innerText) !== rootDesc) return rejectDesc("topic_source");
				const links = Array.from(desc.querySelectorAll("a.tag"));
				if (!links.length || links.some((a) =>
					!visibleWithSize(a, 0) ||
					a.closest(".comments-container, .comments-el, .parent-comment, .comment-item")
				)) return rejectDesc("topic_links");
				const tags = links.map((a) => cleanText(a.innerText));
				if (!tags.every((tag) => /^#[^#\s\[\]]+$/u.test(tag))) return rejectDesc("topic_links");
				if (!stateDesc.endsWith(marker)) {
					const parts = stateDesc.split(marker);
					if (tags.some((tag, i) => {
						const prefix = (parts[i] || "").slice(0, -tag.length);
						return prefix && !/\s$/u.test(prefix);
					})) return rejectDesc("topic_boundary");
					if (parts.length !== links.length + 1 || cleanText(parts.join("")) !== rootDesc ||
						links.some((a, i) => a.textContent !== tags[i])) return rejectDesc("plain_mismatch");
					const clone = desc.cloneNode(true);
					for (const a of clone.querySelectorAll("a.tag")) a.after(marker);
					return cleanText(clone.textContent) === stateDesc || rejectDesc("plain_mismatch");
				}
				let topicText = tags.join(" ");
				const range = desc.ownerDocument.createRange();
				range.setStart(links[0], 0);
				range.setEnd(desc, desc.childNodes.length);
				const tail = cleanText(range.toString());
				if (tail !== topicText) {
					if (!tail.includes(" #") || tail.replace(/ #/g, "#") !== tags.join("")) return rejectDesc("topic_range");
					let mixed = "";
					for (const [i, link] of links.entries()) {
						if (link.textContent !== tags[i]) return rejectDesc("topic_range");
						range.setStartAfter(link);
						if (i + 1 < links.length) range.setEndBefore(links[i + 1]);
						else range.setEnd(desc, desc.childNodes.length);
						const gap = range.cloneContents();
						if (gap.textContent.trim() || gap.querySelector(":not(span)")) return rejectDesc("topic_range");
						mixed += tags[i] + (gap.textContent && i + 1 < links.length ? " " : "");
					}
					if (tail !== mixed) return rejectDesc("topic_range");
					topicText = mixed;
				}
				const markedTopics = topicText.replace(/#[^#\s]+/gu, "$&[话题]#");
				if (rootDesc === topicText) return markedTopics === stateDesc || rejectDesc("topic_rebuild");
				const prefix = rootDesc.slice(0, -topicText.length);
				if (!rootDesc.endsWith(" " + topicText)) {
					let prev = links[0].previousSibling;
					while (prev?.nodeType === 3 && prev.data === "") prev = prev.previousSibling;
					const plainSpan = prev?.nodeName === "SPAN" && !prev.children.length &&
						typeof prev.checkVisibility === "function" && visibleWithSize(prev, 0) &&
						!prev.closest(".comments-container, .comments-el, .parent-comment, .comment-item");
					const before = prev?.nodeType === 3 || plainSpan ? prev.textContent : "";
					if (tags.length < 2 || topicText !== tags.join(" ") || !rootDesc.endsWith(topicText) ||
						!(/\p{Script=Han}$/u.test(before) || (plainSpan && /[，。！？；：、,.!?;:…]$/u.test(before))) ||
						!prefix.endsWith(cleanText(before)) ||
						prefix.includes(marker) || prefix + markedTopics !== stateDesc ||
						stateDesc.split(marker).join("") !== rootDesc) return rejectDesc("topic_boundary");
					const list = unwrapActiveValue(note.tagList);
					if (!Array.isArray(list) || list.length !== tags.length || tags.some((tag, i) => {
						if (!Object.hasOwn(list, i) || links[i].textContent !== tag) return true;
						const name = unwrapActiveValue(unwrapActiveValue(list[i])?.name);
						return typeof name !== "string" || "#" + name !== tag;
					})) return rejectDesc("topic_boundary");
					const clone = desc.cloneNode(true);
					for (const a of clone.querySelectorAll("a.tag")) a.after(marker);
					return cleanText(clone.textContent) === stateDesc || rejectDesc("topic_boundary");
				}
				return prefix + markedTopics === stateDesc || rejectDesc("topic_rebuild");
			};
			const detailRootContentMatched = (fid) => {
				if (!fid) return rejectDetail("active_id");
				try {
					const root = uniqueDetailRoot();
					if (!root) return rejectDetail("root");
					const map = stateNoteDetailMap();
					const note = stateNoteOf(map, fid);
					if (!note) return rejectDetail("state_id");
					const stateTitle = cleanText(unwrapActiveValue(note.title ?? note.displayTitle ?? ""));
					const rootTitle = rootTextBySelectors(root, ["#detail-title", ".note-content .title"]);
					if (stateTitle || rootTitle) {
						if (!stateTitle || !rootTitle || rootTitle !== stateTitle) return rejectDetail("title");
					}
					const stateUser = unwrapActiveValue(note.user);
					const stateUserId = String(unwrapActiveValue(stateUser?.userId ?? stateUser?.user_id ?? stateUser?.id) ?? "");
					if (!stateUserId) return rejectDetail("author");
					let authorOk = false;
					try {
						const zone = root;
						const links = Array.from(zone.querySelectorAll('a[href*="/user/profile/"]')).filter((a) => !a.closest("#detail-desc, .note-content .desc, .note-text, .comments-container, .comments-el, .parent-comment, .comment-item"));
						for (const a of links) {
							if (userIdFromProfileHref(a.href) === stateUserId) { authorOk = true; break; }
						}
					} catch (_) { authorOk = false; }
					if (!authorOk) return rejectDetail("author");
					const stateDesc = cleanText(unwrapActiveValue(note.desc ?? note.description ?? note.content ?? ""));
					if (stateDesc) {
						const rootDesc = rootTextBySelectors(root, ["#detail-desc", ".note-content .desc", ".note-text"]);
						if (!rootDesc) return rejectDesc("dom_empty");
						if (!(rootDesc === stateDesc || rootDesc.startsWith(stateDesc) || topicDescMatches(root, stateDesc, rootDesc, note))) return false;
					}
					const stateImages = stateImageUrlsOf(note);
					if (stateImages.length > 0) {
						let mediaImgs = [];
						try {
							mediaImgs = Array.from(root.querySelectorAll(".swiper img, .media-container img"));
						} catch (_) { mediaImgs = []; }
						const rootImages = [];
						for (const img of mediaImgs) {
							const src = img.currentSrc || img.getAttribute("src") || "";
							if (src && !String(src).startsWith("data:image")) rootImages.push(String(src));
						}
						let allMatch = true;
						for (const src of rootImages) {
							let one = false;
							let schemeOnly = false;
							for (const su of stateImages) {
								if (!su) continue;
								if (src === su || String(su).split("?")[0].split("#")[0] === src.split("?")[0].split("#")[0]) { one = true; break; }
								const srcText = String(src);
								const stateText = String(su);
								const legacyImagePrefix = "http://sns-webpic-qc.xhscdn.com/";
								if (stateText.startsWith(legacyImagePrefix) && srcText === "https://" + stateText.slice("http://".length)) { one = true; break; }
								const srcScheme = srcText.match(/^https?:\/\//)?.[0] || "";
								const stateScheme = stateText.match(/^https?:\/\//)?.[0] || "";
								if (srcScheme && stateScheme && srcScheme !== stateScheme && detailMediaURLWithoutScheme(srcText) === detailMediaURLWithoutScheme(stateText)) schemeOnly = true;
							}
							if (!one) {
								detailMediaMismatch = schemeOnly ? "scheme_only" : "other";
								allMatch = false;
								break;
							}
						}
						if (!allMatch) return rejectDetail("media");
					}
					return true;
				} catch (_) { return rejectDetail("exception"); }
			};
			const detailRootMatched = (fid, rootCount) => {
				if (!fid) return rejectDetail("active_id");
				try {
					if ((rootCount ?? uniqueDetailRootCount()) !== 1) return rejectDetail("root");
					if (!uniqueDetailRoot()) return rejectDetail("root");
					if (!detailURLMatchesFeedID(location.href)) return rejectDetail("url");
					if (activeNoteId() !== fid) return rejectDetail("active_id");
					const map = stateNoteDetailMap();
					if (targetStateNoteId(map, fid) !== fid) return rejectDetail("state_id");
					if (!map || !Object.prototype.hasOwnProperty.call(map, fid)) return rejectDetail("state_id");
					if (!detailRootContentMatched(fid)) return false;
					return true;
				} catch (_) { return rejectDetail("exception"); }
			};
			const elementMatchesFeedID = (el) => {
				if (!feedID || !el) return false;
				try {
					const root = uniqueDetailRoot();
					if (!root) return false;
					if (!root.contains(el)) return false;
					return detailRootMatched(feedID);
				} catch (_) { return false; }
			};
`


const xhsProbeCollectionJS = `
			const count = (selector) => {
				try { return document.querySelectorAll(selector).length; } catch (_) { return 0; }
			};
			const visibleCount = (selector) => {
				try {
					return Array.from(document.querySelectorAll(selector)).filter((el) => visibleWithSize(el, 1)).length;
				} catch (_) {
					return 0;
				}
			};
		const unwrap = (value) => unwrapActiveValue(value);
		const sizeOf = (value) => {
			value = unwrap(value);
			if (Array.isArray(value)) return value.length;
			if (value && typeof value === "object") return Object.keys(value).length;
			return value ? 1 : 0;
		};
`

// xhsProbeRiskJS 生成页面内风险文本探针；关键词与 Go 侧风控判定同源。
func xhsProbeRiskJS() string {
	return `
		const riskOf = (text) => {
			const riskKeywords = ` + riskKeywordsJSList() + `;
			const risk = riskKeywords.find((keyword) => text.includes(keyword)) || "";
			const riskIndex = risk ? text.indexOf(risk) : -1;
			return risk
				? text.slice(Math.max(0, riskIndex - 40), Math.min(text.length, riskIndex + 100))
				: "";
		};
`
}

const xhsSearchInputReadyJS = `
		const searchInputReady = (selector) => {
			const candidates = Array.from(document.querySelectorAll(selector));
			return candidates.some(el => {
				if (!el || !el.isConnected) return false;
				const r = visibleRectWithSize(el, 1);
				if (!r) return false;
				if (el.disabled || el.readOnly) return false;
				if (r.top >= window.innerHeight || r.bottom <= 0 ||
					r.left >= window.innerWidth || r.right <= 0) return false;
				const cx = r.left + r.width / 2;
				const cy = r.top + r.height / 2;
				const hit = document.elementFromPoint(cx, cy);
				return hit && (el === hit || el.contains(hit));
			});
		};
`
var errCurrentDetailEvalTimeout = errors.New("current detail eval timeout")
var errPermanentCurrentDetailProbe = errors.New("permanent current detail probe error")
var ErrDetailIdentityConflict = errors.New("detail identity conflict")

const (
	currentDetailProbeCategoryAttemptContextDeadline   = "attempt_context_deadline"
	currentDetailProbeCategoryOtherCDPError            = "other_cdp_error"
	currentDetailProbeCategoryContextCanceled          = "context_canceled"
	currentDetailProbeCategoryEvalTimeout              = "eval_timeout"
	currentDetailProbeCategoryExecutionContextDestroyed = "execution_context_destroyed"
)

type currentFeedDetailProbe struct {
	URLMatched                bool   `json:"url_matched"`
	VisibleDetailCount        int    `json:"visible_detail_count"`
	VisibleMatchedDetailCount int    `json:"visible_matched_detail_count"`
	StateMatched              bool   `json:"state_matched"`
	Reject                    string `json:"reject"`
	DescMismatch              string `json:"desc_mismatch"`
	MediaMismatch             string `json:"media_mismatch"`
}

func currentDetailProbeExpression(probeJS, feedID, detailSelector string) (string, error) {
	encodedFeedID, err := json.Marshal(feedID)
	if err != nil {
		return "", err
	}
	encodedSelector, err := json.Marshal(detailSelector)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("(%s)(%s, %s)", probeJS, encodedFeedID, encodedSelector), nil
}

func probeCurrentFeedDetail(ctx context.Context, page *hrod.Page, feedID string) (currentFeedDetailProbe, error) {
	probeJS := `(feedID, detailSelector) => {` + xhsVisibleJS + xhsProbeFeedMatchJS + `
			const stateMap = stateNoteDetailMap();
			const rootCount = uniqueDetailRootCount();
			const matched = detailRootMatched(feedID, rootCount);
			const hasState = Boolean(feedID && stateMap && Object.prototype.hasOwnProperty.call(stateMap, feedID) && activeNoteId() === feedID && targetStateNoteId(stateMap, feedID) === feedID);
			return JSON.stringify({
				url_matched: detailURLMatchesFeedID(location.href),
				visible_detail_count: rootCount,
				visible_matched_detail_count: matched ? 1 : 0,
				state_matched: hasState,
				reject: detailRejectReason,
				desc_mismatch: detailDescMismatch,
				media_mismatch: detailMediaMismatch,
		});
	}`
	expression, err := currentDetailProbeExpression(probeJS, feedID, SelectorFeedDetailReady)
	if err != nil {
		return currentFeedDetailProbe{}, fmt.Errorf("%w: %v", errPermanentCurrentDetailProbe, err)
	}
	sample, _ := ctx.Value(detailProbeTraceKey{}).(*detailProbeTrace)
	var start time.Time
	if sample != nil {
		end, _ := ctx.Deadline()
		start = time.Now()
		sample.CallLeftUS = end.Sub(start).Microseconds()
	}
	request := newRuntimeEvaluate(ctx, expression)
	if sample != nil && sample.slow {
		if request.Timeout <= 0 {
			return currentFeedDetailProbe{}, context.DeadlineExceeded
		}
		request.Timeout = min(request.Timeout, 5000)
	}
	result, err := request.Call(page.Rod.Context(ctx))
	if sample != nil {
		sample.CallUS = time.Since(start).Microseconds()
		ctxErr := ctx.Err()
		end, ok := ctx.Deadline()
		sample.localDeadline = ok && start.Before(end) && !time.Now().Before(end) &&
			err == context.DeadlineExceeded && ctxErr == context.DeadlineExceeded &&
			(result == nil || result.Result == nil && result.ExceptionDetails == nil)
		sample.RawType = fmt.Sprintf("%T", err)
		sample.Exception = result != nil && result.ExceptionDetails != nil
		switch ctxErr {
		case context.Canceled:
			sample.Context = "canceled"
		case context.DeadlineExceeded:
			sample.Context = "deadline"
		default:
			sample.Context = "active"
		}
	}
	if err != nil {
		return currentFeedDetailProbe{}, normalizeCurrentDetailProbeError(ctx, err)
	}
	if result == nil {
		return currentFeedDetailProbe{}, fmt.Errorf("%w: 当前详情页探测无返回", errPermanentCurrentDetailProbe)
	}
	if result.ExceptionDetails != nil {
		return currentFeedDetailProbe{}, normalizeCurrentDetailProbeError(ctx, &rod.EvalError{RuntimeExceptionDetails: result.ExceptionDetails})
	}
	if result.Result == nil {
		return currentFeedDetailProbe{}, fmt.Errorf("%w: 当前详情页探测无返回", errPermanentCurrentDetailProbe)
	}

	var probe currentFeedDetailProbe
	if err := json.Unmarshal([]byte(result.Result.Value.Str()), &probe); err != nil {
		return currentFeedDetailProbe{}, fmt.Errorf("%w: %v", errPermanentCurrentDetailProbe, err)
	}
	return probe, nil
}

func normalizeCurrentDetailProbeError(ctx context.Context, err error) error {
	if IsFatalRendererError(err) {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if isEvalTimeout(err) {
		return errCurrentDetailEvalTimeout
	}
	return err
}

func currentFeedDetailMatched(probe currentFeedDetailProbe, feedID string) bool {
	return strictFeedDetailMatched(probe, feedID)
}

// strictFeedDetailMatched 是唯一的 open_note 目标身份判定：官方精确路径、唯一可见详情、
// 目标匹配详情、目标页面状态四者缺一即 fail-closed。query 值、路径其他位置、子链接或
// 宽泛 dataset 命中不能单独证明身份。
func strictFeedDetailMatched(probe currentFeedDetailProbe, feedID string) bool {
	if feedID == "" {
		return false
	}
	return probe.URLMatched &&
		probe.StateMatched &&
		probe.VisibleDetailCount == 1 &&
		probe.VisibleMatchedDetailCount == 1
}

func detailURLMatchesFeedID(rawURL, feedID string) bool {
	if feedID == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	noteID, _, ok := parseOfficialNoteURL(u)
	if !ok {
		return false
	}
	return noteID == feedID
}

func isTransientCurrentDetailProbeError(err error) bool {
	if err == nil || errors.Is(err, errPermanentCurrentDetailProbe) {
		return false
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, errCurrentDetailEvalTimeout) ||
		errors.Is(err, cdp.ErrCtxNotFound) ||
		errors.Is(err, cdp.ErrCtxDestroyed) {
		return true
	}

	message := err.Error()
	return strings.Contains(message, "Execution context was destroyed") ||
		strings.Contains(message, "Cannot find context with specified id") ||
		strings.Contains(message, "context canceled")
}
