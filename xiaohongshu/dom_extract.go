package xiaohongshu

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/errors"
	hrod "github.com/xpzouying/xiaohongshu-mcp/humanize/rod"
)

const detailIdentityConflictMarker = "__identity_conflict__"

// interactStateJS 是唯一的互动状态来源：按 feedID 精确读取
// __INITIAL_STATE__.note.noteDetailMap[feedID].note.interactInfo。
// map、目标 key、interactInfo 或任一布尔字段缺失时返回 null（unknown，fail-closed）。
const interactStateJS = `
	const rootCount = uniqueDetailRootCount();
	if (rootCount === 0) return null;
	const noteDetailMap = stateNoteDetailMap();
	if (!feedID || !noteDetailMap ||
		!Object.prototype.hasOwnProperty.call(noteDetailMap, feedID)) {
		return "__identity_conflict__";
	}
	if (activeNoteId() !== feedID || targetStateNoteId(noteDetailMap, feedID) !== feedID ||
		rootCount !== 1 || !detailURLMatchesFeedID(location.href) || !uniqueDetailRoot() ||
		!detailRootContentMatched(feedID)) {
		return "__identity_conflict__";
	}
	const detail = unwrapActiveValue(noteDetailMap[feedID]);
	const note = unwrapActiveValue(detail?.note ?? detail);
	const interactInfo = unwrapActiveValue(note?.interactInfo);
	if (!interactInfo ||
		typeof interactInfo.liked !== "boolean" ||
		typeof interactInfo.collected !== "boolean") {
		return null;
	}
	return {
		liked: interactInfo.liked,
		collected: interactInfo.collected,
	};
`

// domCleanJS 只定义 clean（供三个 DOM 提取器共用）。
const domCleanJS = `
	const clean = (value) => (value || "").replace(/\s+/g, " ").trim();
`

// domNoteHelpersJS 只包含 pickText/pickAttr/countNear（依赖 domCleanJS 的 clean）。
const domNoteHelpersJS = `
	const pickText = (selectors) => {
		for (const selector of selectors) {
			const el = targetRoot.querySelector(selector);
			const text = clean(el?.innerText || el?.textContent);
			if (text) return text;
		}
		return "";
	};
	const pickAttr = (selectors, attr) => {
		for (const selector of selectors) {
			const el = targetRoot.querySelector(selector);
			const value = el?.getAttribute(attr) || "";
			if (value) return value;
		}
		return "";
	};
	const countNear = (selectors) => {
		for (const selector of selectors) {
			const el = targetRoot.querySelector(selector);
			if (!el) continue;
			const text = clean(el.innerText || el.textContent || el.parentElement?.innerText);
			const match = text.match(/([\d.万wWkK]+)/);
			if (match) return match[1];
		}
		return "";
	};
`

const domReplyJS = `
	const commentParentID = (parent) => {
		const top = parent.querySelector(":scope > .comment-item") || parent;
		return top.getAttribute("id") || parent.dataset?.id || parent.getAttribute("data-comment-id") || top.dataset?.id || top.getAttribute("data-comment-id") || "";
	};
	const bodySkip = ".comment-item, .comment-item-sub, .parent-comment, .children-comments, .reply-container, .author-wrapper, .name, .nickname, .interactions, .like, .show-more, button, [class*='placeholder']";
	const imageSkip = bodySkip + ", [role='button'], [class*='avatar' i], [class*='author' i], [class*='name' i], [class*='badge' i], [class*='icon' i], [class*='decor' i], [class*='interact' i], [class*='action' i], [class*='like' i], [class*='skeleton' i]";
	const hasBodyImage = (item, id) => {
		if (!id.trim() || id.trim().startsWith("idx_")) return false;
		for (const body of item.querySelectorAll(".content, .note-text")) {
			if (body.closest(imageSkip) !== item) continue;
			for (const img of body.querySelectorAll("img")) {
				if (img.closest(imageSkip) === item) return true;
			}
			const picture = body.nextElementSibling;
			if (picture?.matches(".comment-picture")) {
				for (const img of picture.querySelectorAll(":scope > .img-box > img")) {
					if (img.closest(imageSkip) === item) return true;
				}
			}
		}
		return false;
	};
	const commentBody = (item) => {
		const skip = bodySkip;
		const read = (node) => {
			let text = "";
			for (const child of node.childNodes) {
				if (child.nodeType === 3) text += child.textContent;
				else if (child.nodeType === 1 && !child.matches(skip)) text += child.tagName === "BR" ? " " : read(child);
			}
			return text;
		};
		const bodies = item.querySelectorAll(".content, .note-text");
		let owned = false;
		for (const node of bodies) {
			if (node.closest(skip) !== item) continue;
			owned = true;
			const text = clean(node.querySelector(skip) ? read(node) : node.innerText);
			if (text) return text;
		}
		return owned ? "" : clean(read(item));
	};
	const replyItems = (parent) => {
		const seen = new Set([commentParentID(parent)]);
		const items = [];
		for (const sub of parent.querySelectorAll(":scope > .children-comments > .comment-item-sub, :scope > .reply-container > .list-container > .comment-item")) {
			const id = sub.getAttribute("id") || sub.dataset?.id || sub.getAttribute("data-comment-id") || "";
			if (!id.trim() || id.startsWith("idx_") || seen.has(id)) continue;
			const content = commentBody(sub);
			const image = hasBodyImage(sub, id);
			if (!content && !image) continue;
			seen.add(id);
			items.push({sub, id, content, hasBodyImage: image});
		}
		return items;
	};
	const replyButtons = (parent) => Array.from(parent.querySelectorAll(":scope > .children-comments .show-more, :scope > .reply-container .show-more")).filter((btn) => {
		const text = clean(btn.innerText || btn.textContent);
		return btn.closest(".parent-comment") === parent && !text.includes("收起");
	});
`

// domCommentExtractorJS 定义 extractComments(feedID)，内容逐字符源自三处相同评论遍历逻辑。
const domCommentExtractorJS = domReplyJS + `
	const extractComments = (feedID, keepEmpty = false) => {
		const root = uniqueDetailRoot();
		if (!root) return [];
		return Array.from(root.querySelectorAll(".parent-comment")).map((parent) => {
		const top = parent.querySelector(":scope > .comment-item") || parent;
		const id = commentParentID(parent);
		const content = commentBody(top);
		const user = clean(top.querySelector(".author-wrapper .name, .name, .nickname, [class*='name']")?.innerText);
		const likeText = clean(top.querySelector(".interactions .like, .like, [class*='like']")?.innerText);
		const subComments = replyItems(parent).map(({sub, id, content, hasBodyImage}) => {
			const subUser = clean(sub.querySelector(".author-wrapper .name, .name, .nickname, [class*='name']")?.innerText);
			const subLikeText = clean(sub.querySelector(".interactions .like, .like, [class*='like']")?.innerText);
			return {
				id,
				noteId: feedID,
				content,
				hasBodyImage,
				likeCount: (subLikeText.match(/([\d.万wWkK]+)/) || ["", ""])[1],
				userInfo: { nickname: subUser, nickName: subUser },
				subComments: [],
				showTags: []
			};
		});
		return {
			id,
			hasBodyImage: hasBodyImage(top, id),
			noteId: feedID,
			content,
			likeCount: (likeText.match(/([\d.万wWkK]+)/) || ["", ""])[1],
			userInfo: { nickname: user, nickName: user },
			subCommentCount: subComments.length ? String(subComments.length) : "",
			subComments,
			showTags: []
		};
	}).filter((comment) => keepEmpty || comment.content || comment.hasBodyImage || comment.subComments.length);
	};
`

// OpenedNoteSnapshot 是打开笔记后的一次 DOM 快照：正文、图片、数据层互动状态和当前首屏评论。
type OpenedNoteSnapshot struct {
	Note     OpenedNoteContent `json:"note"`
	Comments []Comment         `json:"comments"`
}

func ExtractOpenedNoteSnapshotFromDOM(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string) (*OpenedNoteSnapshot, error) {
	content, err := extractOpenedNoteFieldsFromDOM(ctx, page, feedID)
	if err != nil {
		return nil, finishOpenedNoteSnapshotAttempt(ctx, counter, page, err)
	}
	comments, err := extractOpenedNoteCommentsFromDOM(ctx, page, feedID)
	if err != nil {
		return nil, finishOpenedNoteSnapshotAttempt(ctx, counter, page, err)
	}
	if strings.TrimSpace(content.Title) == "" && strings.TrimSpace(content.Desc) == "" && len(comments) == 0 {
		return nil, finishOpenedNoteSnapshotAttempt(ctx, counter, page, fmt.Errorf("DOM快照返回为空: %w", errors.ErrNoFeedDetail))
	}
	if err := finishOpenedNoteSnapshotAttempt(ctx, counter, page, nil); err != nil {
		return nil, err
	}
	return &OpenedNoteSnapshot{Note: content, Comments: comments}, nil
}

func finishOpenedNoteSnapshotAttempt(ctx context.Context, counter *evalTimeoutCounter, page *hrod.Page, err error) error {
	if counter == nil {
		return err
	}
	return counter.add(ctx, err, func() error {
		return confirmRendererAlive(ctx, page)
	})
}

func extractOpenedNoteFieldsFromDOM(ctx context.Context, page *hrod.Page, feedID string) (OpenedNoteContent, error) {
	result, err := evalJSDirect(ctx, page, `(feedID) => {` + xhsVisibleJS + xhsProbeFeedMatchJS + domCleanJS + domNoteHelpersJS + `
		if (uniqueDetailRootCount() === 0) return "";
		const targetRoot = uniqueDetailRoot();
		if (!targetRoot || !detailRootMatched(feedID)) return "__identity_conflict__";
		const title = pickText(["#detail-title", ".note-content .title", ".title", "[class*='title']"]);
		const desc = pickText(["#detail-desc", ".note-content .desc", ".note-text", ".desc", "[class*='desc']"]);
		const author = pickText([".author .name", ".author-wrapper .name", ".user .name", ".nickname", "[class*='author'] [class*='name']"]);
		const avatar = pickAttr([".author img", ".user img", ".avatar img", "img.avatar"], "src");
		const images = Array.from(targetRoot.querySelectorAll(".swiper img, .note-content img, .media-container img"))
			.map((img) => ({ width: img.naturalWidth || 0, height: img.naturalHeight || 0, urlDefault: img.src || "", urlPre: img.src || "" }))
			.filter((img) => img.urlDefault);
		const interact = (() => {` + interactStateJS + `})();
		if (interact === "__identity_conflict__") return "__identity_conflict__";
		if (!interact) return "";
		return JSON.stringify({
			note_id: feedID,
			title,
			desc,
			type: targetRoot.querySelector("video") ? "video" : "normal",
			user: { nickname: author, nickName: author, avatar },
			interactInfo: {
				liked: interact.liked,
				collected: interact.collected,
				likedCount: countNear([".interact-container .like-lottie", ".interact-container .like-wrapper", ".interact-container [class*='like']"]),
				commentCount: countNear([".comments-container .total", ".comment-wrapper", "[class*='comment']"]),
				collectedCount: countNear([".interact-container .collect-icon", ".interact-container .collect-wrapper", ".interact-container [class*='collect']"])
			},
			imageList: images
		});
	}`, feedID)
	if err != nil {
		kind := "异常"
		if isEvalTimeout(err) {
			kind = "超时"
		}
		return OpenedNoteContent{}, fmt.Errorf("提取打开笔记快照失败: DOM Eval%s: %w", kind, err)
	}
	if result != nil && strings.TrimSpace(result.Value.Str()) == detailIdentityConflictMarker {
		return OpenedNoteContent{}, ErrDetailIdentityConflict
	}
	if result == nil || strings.TrimSpace(result.Value.Str()) == "" {
		return OpenedNoteContent{}, fmt.Errorf("DOM快照返回为空: %w", errors.ErrNoFeedDetail)
	}

	var content OpenedNoteContent
	if err := json.Unmarshal([]byte(result.Value.Str()), &content); err != nil {
		return OpenedNoteContent{}, fmt.Errorf("提取打开笔记快照失败: JSON解析异常: %w", err)
	}
	return content, nil
}

func extractOpenedNoteCommentsFromDOM(ctx context.Context, page *hrod.Page, feedID string) ([]Comment, error) {
	result, err := evalJSDirect(ctx, page, `(feedID) => {` + xhsVisibleJS + xhsProbeFeedMatchJS + domCleanJS + domCommentExtractorJS + `
		if (uniqueDetailRootCount() === 0) return "";
		if (!detailRootMatched(feedID)) return "__identity_conflict__";
		return JSON.stringify(extractComments(feedID));
	}`, feedID)
	if err != nil {
		kind := "异常"
		if isEvalTimeout(err) {
			kind = "超时"
		}
		return nil, fmt.Errorf("提取打开笔记快照失败: DOM Eval%s: %w", kind, err)
	}
	if result != nil && strings.TrimSpace(result.Value.Str()) == detailIdentityConflictMarker {
		return nil, ErrDetailIdentityConflict
	}
	if result == nil || strings.TrimSpace(result.Value.Str()) == "" {
		return nil, fmt.Errorf("DOM快照返回为空: %w", errors.ErrNoFeedDetail)
	}

	var comments []Comment
	if err := json.Unmarshal([]byte(result.Value.Str()), &comments); err != nil {
		return nil, fmt.Errorf("提取打开笔记快照失败: JSON解析异常: %w", err)
	}
	return comments, nil
}

// ExtractSearchFeedsFromDOM 从渲染后的搜索/首页卡片提取笔记信息。
func ExtractSearchFeedsFromDOM(page *hrod.Page) ([]Feed, error) {
	sources, err := extractSearchFeedSources(page.Rod.GetContext(), page, nil, false, nil)
	if err != nil {
		return nil, err
	}
	if len(sources.DOM) == 0 {
		return nil, errors.ErrNoFeeds
	}
	return sources.DOM, nil
}

type searchFeedSources struct {
	DOM   []Feed `json:"dom"`
	State []Feed `json:"state"`
}

func extractSearchFeedSources(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, includeState bool, attempt *searchCollectAttempt) (searchFeedSources, error) {
	return extractSearchFeedSourcesWithTimeout(ctx, page, counter, includeState, attempt, 5*time.Second)
}

func extractSearchFeedSourcesWithTimeout(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, includeState bool, attempt *searchCollectAttempt, timeout time.Duration) (searchFeedSources, error) {
	result, err := evalJSWithTimeout(ctx, counter, page, timeout, `(selector, includeState) => {
		const clean = (value) => (value || "").replace(/\s+/g, " ").trim();
		const pickText = (root, selectors) => {
			for (const selector of selectors) {
				const el = root.querySelector(selector);
				const text = clean(el?.innerText || el?.textContent);
				if (text) return text;
			}
			return "";
		};
		const pickAttr = (root, selectors, attr) => {
			for (const selector of selectors) {
				const el = root.querySelector(selector);
				const value = el?.getAttribute(attr) || "";
				if (value) return value;
			}
			return "";
		};
		const noteIDFromHref = (href) => {
			const match = String(href || "").match(/\/(?:explore|discovery\/item)\/([^/?#]+)/);
			return match ? decodeURIComponent(match[1]) : "";
		};
		const xsecTokenFromHref = (href) => {
			try { return new URL(href, location.href).searchParams.get("xsec_token") || ""; }
			catch (_) { return ""; }
		};
		const countAfter = (text, labels) => {
			for (const label of labels) {
				const match = text.match(new RegExp(label + "\\s*([\\d.万wWkK]+)"));
				if (match) return match[1];
			}
			return "";
		};
		const pickImageURL = (img) => {
			if (!img) return "";
			for (const value of [
				img.currentSrc,
				img.getAttribute("src"),
				img.getAttribute("data-src"),
				img.getAttribute("data-original"),
				img.getAttribute("data-lazy-src"),
			]) {
				if (value && !value.startsWith("data:image")) return value;
			}
			const srcset = img.getAttribute("srcset") || img.getAttribute("data-srcset") || "";
			return srcset.split(",")[0]?.trim().split(/\s+/)[0] || "";
		};
		const userIDFromHref = (href) => {
			const match = String(href || "").match(/\/user\/profile\/([^/?#]+)/);
			return match ? decodeURIComponent(match[1]) : "";
		};

		const cards = Array.from(document.querySelectorAll(selector));
		const dom = cards.map((card, index) => {
			if (card.dataset?.modelType !== "note") return null;
			const links = Array.from(card.querySelectorAll("a[href]"));
			const noteLink = links.find((a) => /\/(?:explore|discovery\/item)\//.test(a.href)) || links[0];
			const href = noteLink?.href || "";
			let text;
			const getText = () => {
				if (text === undefined) text = clean(card.innerText || card.textContent);
				return text;
			};
			const img = card.querySelector("img");
			const authorLink = links.find((a) => /\/user\/profile\//.test(a.href));
			const coverURL = pickImageURL(img);
			const title = pickText(card, [
				".title", ".note-title", ".footer .title", ".content .title",
				"[class*='title']", "a[title]",
			]) || clean(noteLink?.getAttribute("title")) || clean(noteLink?.textContent);
			const author = pickText(card, [
				".author .name", ".user .name", ".name", ".nickname",
				"[class*='author'] [class*='name']", "[class*='user'] [class*='name']",
			]);
			const avatar = pickAttr(card, [
				".author img", ".user img", ".avatar img", "img.avatar", "[class*='avatar'] img",
			], "src");
			const likedCount = pickText(card, [".like-wrapper .count", ".like-wrapper", "[class*='like'] [class*='count']"])
				|| countAfter(getText(), ["赞", "点赞"]);
			const commentCount = pickText(card, ["[class*='comment'] [class*='count']"]) || countAfter(getText(), ["评论"]);
			const collectedCount = pickText(card, ["[class*='collect'] [class*='count']"]) || countAfter(getText(), ["收藏"]);

			return {
				id: card.dataset?.noteId || card.getAttribute("data-note-id") || card.dataset?.id || noteIDFromHref(href),
				xsecToken: card.dataset?.xsecToken || card.getAttribute("data-xsec-token") || xsecTokenFromHref(href),
				modelType: card.dataset?.modelType || "",
				index,
				noteCard: {
					type: card.dataset?.noteType || (card.querySelector("video, [class*='video']") ? "video" : "normal"),
					displayTitle: title,
					user: {
						userId: card.dataset?.userId || userIDFromHref(authorLink?.href),
						nickname: author,
						nickName: author,
						avatar,
					},
					interactInfo: {
						likedCount,
						commentCount,
						collectedCount,
					},
					cover: {
						width: img?.naturalWidth || img?.width || 0,
						height: img?.naturalHeight || img?.height || 0,
						url: coverURL,
						urlDefault: coverURL,
						urlPre: coverURL,
					},
				},
			};
		}).filter((feed) => feed && (feed.id || feed.noteCard.displayTitle));
		const feeds = includeState ? window.__INITIAL_STATE__?.search?.feeds : null;
		const state = feeds?.value !== undefined ? feeds.value : (feeds?._value !== undefined ? feeds._value : feeds?._rawValue);
		return JSON.stringify({ dom, state: Array.isArray(state) ? state : [] });
	}`, SelectorFeedCard, includeState)
	if err != nil {
		return searchFeedSources{}, err
	}
	if result == nil || strings.TrimSpace(result.Value.Str()) == "" {
		return searchFeedSources{}, errors.ErrNoFeeds
	}

	var sources searchFeedSources
	raw := result.Value.Str()
	var start time.Time
	if attempt != nil {
		attempt.Bytes = len(raw)
		start = time.Now()
	}
	err = json.Unmarshal([]byte(raw), &sources)
	if attempt != nil {
		attempt.ParseUS = time.Since(start).Microseconds()
	}
	if err != nil {
		return searchFeedSources{}, fmt.Errorf("解析搜索结果失败: %w", err)
	}
	// 在「JSON → []Feed」的边界收口：DOM 与 state 两路都只保留笔记条目，
	// 下游（mergeFeedsByID / collectSearchFeeds / session 路径）不必各自过滤。
	sources.DOM = onlyNotes(sources.DOM)
	sources.State = onlyNotes(sources.State)
	return sources, nil
}

// ExtractFeedDetailFromDOM 从当前详情页可见 DOM 提取笔记、作者、评论和互动状态。
func ExtractFeedDetailFromDOM(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string) (*FeedDetailResponse, error) {
	result, err := evalJS(ctx, counter, page, `(feedID) => {` + xhsVisibleJS + xhsProbeFeedMatchJS + domCleanJS + domNoteHelpersJS + domCommentExtractorJS + `
		if (uniqueDetailRootCount() === 0) return "";
		const targetRoot = uniqueDetailRoot();
		if (!targetRoot || !detailRootMatched(feedID)) return "__identity_conflict__";
		const interact = (() => {` + interactStateJS + `})();
		if (interact === "__identity_conflict__") return "__identity_conflict__";
		if (!interact) return "";

		const title = pickText(["#detail-title", ".note-content .title", ".title", "[class*='title']"]);
		const desc = pickText(["#detail-desc", ".note-content .desc", ".note-text", ".desc", "[class*='desc']"]);
		const author = pickText([".author .name", ".author-wrapper .name", ".user .name", ".nickname", "[class*='author'] [class*='name']"]);
		const avatar = pickAttr([".author img", ".user img", ".avatar img", "img.avatar"], "src");
		const images = Array.from(targetRoot.querySelectorAll(".swiper img, .note-content img, .media-container img"))
			.map((img) => ({ width: img.naturalWidth || 0, height: img.naturalHeight || 0, urlDefault: img.src || "", urlPre: img.src || "" }))
			.filter((img) => img.urlDefault);
		const comments = extractComments(feedID);

		const detail = {
			note: {
				noteId: feedID,
				xsecToken: (() => { try { return new URL(location.href).searchParams.get("xsec_token") || ""; } catch (_) { return ""; } })(),
				title,
				desc,
				type: targetRoot.querySelector("video") ? "video" : "normal",
				user: { nickname: author, nickName: author, avatar },
				interactInfo: {
					liked: interact.liked,
					collected: interact.collected,
					likedCount: countNear([".interact-container .like-lottie", ".interact-container .like-wrapper", ".interact-container [class*='like']"]),
					commentCount: countNear([".comments-container .total", ".comment-wrapper", "[class*='comment']"]),
					collectedCount: countNear([".interact-container .collect-icon", ".interact-container .collect-wrapper", ".interact-container [class*='collect']"])
				},
				imageList: images
			},
			comments: { list: comments, cursor: "", hasMore: false }
		};
		if (!title && !desc && comments.length === 0) return "";
		return JSON.stringify(detail);
	}`, feedID)
	if err != nil {
		return nil, fmt.Errorf("提取 DOM Feed 详情失败: %w", err)
	}
	if result != nil && strings.TrimSpace(result.Value.Str()) == detailIdentityConflictMarker {
		return nil, ErrDetailIdentityConflict
	}
	if result == nil || strings.TrimSpace(result.Value.Str()) == "" {
		return nil, errors.ErrNoFeedDetail
	}

	var response FeedDetailResponse
	if err := json.Unmarshal([]byte(result.Value.Str()), &response); err != nil {
		return nil, fmt.Errorf("解析 DOM Feed 详情失败: %w", err)
	}
	return &response, nil
}

func ExtractCommentsFromDOM(ctx context.Context, page *hrod.Page, feedID string) ([]Comment, error) {
	snapshot, err := extractCommentsWithProgressFromDOM(ctx, page, feedID)
	if err != nil {
		return nil, err
	}
	return snapshot.Comments, nil
}

type commentsDOMSnapshot struct {
	Comments []Comment       `json:"comments"`
	Progress commentProgress `json:"progress"`
}

type commentPageDOMSnapshot struct {
	Comments []Comment       `json:"comments"`
	Progress commentProgress `json:"progress"`
}

func extractCommentsPageWithProgressFromDOM(ctx context.Context, page *hrod.Page, feedID string) (commentPageDOMSnapshot, error) {
	result, err := page.Context(ctx).Eval(`(feedID) => {
		const phaseMarker = "__xhsCommentPaginationPhase";
		window[phaseMarker] = "";
		window[phaseMarker] = "dom-query";` + xhsVisibleJS + xhsProbeFeedMatchJS + domCleanJS + domCommentExtractorJS + `
		if (uniqueDetailRootCount() === 0) { window[phaseMarker] = ""; return ""; }
		if (!detailRootMatched(feedID)) { window[phaseMarker] = ""; return "__identity_conflict__"; }
		const targetRoot = uniqueDetailRoot();
		window[phaseMarker] = "full-scan";
		const comments = extractComments(feedID, true);
		window[phaseMarker] = "dom-query";
		const totalText = (targetRoot.querySelector(".comments-container .total") ||
			targetRoot.querySelector(".comment-total") || targetRoot.querySelector(".total"))?.innerText || "";
		const totalMatch = totalText.match(/共\s*(\d+)\s*条评论/);
		const endText = targetRoot.querySelector(".end-container")?.textContent || "";
		const noCommentsText = targetRoot.querySelector(".no-comments-text")?.textContent || "";
		window[phaseMarker] = "stringify";
		const serialized = JSON.stringify({
			comments,
			progress: {
				total: totalMatch ? Number(totalMatch[1]) : 0,
				atEnd: /THE\s*END/i.test(endText),
				remainingReplies: Array.from(targetRoot.querySelectorAll(".parent-comment")).some((parent) => replyButtons(parent).length > 0),
				noComments: noCommentsText.includes("这是一片荒地"),
			},
		});
		window[phaseMarker] = "completed";
		window[phaseMarker] = "";
		return serialized;
	}`, feedID)
	if err != nil {
		if ctx.Err() == nil && !IsFatalRendererError(err) && stderrors.Is(err, context.DeadlineExceeded) {
			phaseResult, phaseErr := evalQuick(ctx, page, `() => {
				const phaseMarker = "__xhsCommentPaginationPhase";
				const phase = window[phaseMarker] || "";
				window[phaseMarker] = "";
				return phase;
			}`)
			if phaseErr == nil && phaseResult != nil {
				phase := phaseResult.Value.Str()
				switch phase {
				case "dom-query", "full-scan", "stringify", "completed":
				default:
					phase = ""
				}
				logrus.Warnf("event=comment_pagination_extract_eval_termination phase=%s", phase)
			}
		}
		return commentPageDOMSnapshot{}, fmt.Errorf("提取分页 DOM 评论失败: %w", err)
	}
	if result != nil && strings.TrimSpace(result.Value.Str()) == detailIdentityConflictMarker {
		return commentPageDOMSnapshot{}, ErrDetailIdentityConflict
	}
	if result == nil || strings.TrimSpace(result.Value.Str()) == "" {
		return commentPageDOMSnapshot{}, errors.ErrNoFeedDetail
	}

	var snapshot commentPageDOMSnapshot
	if err := json.Unmarshal([]byte(result.Value.Str()), &snapshot); err != nil {
		return commentPageDOMSnapshot{}, fmt.Errorf("解析分页 DOM 评论失败: %w", err)
	}
	return snapshot, nil
}

func extractCommentsWithProgressFromDOM(ctx context.Context, page *hrod.Page, feedID string) (commentsDOMSnapshot, error) {
	result, err := evalJSNoCounter(ctx, page, `(feedID) => {` + xhsVisibleJS + xhsProbeFeedMatchJS + domCleanJS + domCommentExtractorJS + `
		if (uniqueDetailRootCount() === 0) return "";
		if (!detailRootMatched(feedID)) return "__identity_conflict__";
		const targetRoot = uniqueDetailRoot();
		const comments = extractComments(feedID);
		const totalText = (targetRoot.querySelector(".comments-container .total") ||
			targetRoot.querySelector(".comment-total") || targetRoot.querySelector(".total"))?.innerText || "";
		const totalMatch = totalText.match(/共\s*(\d+)\s*条评论/);
		const endText = targetRoot.querySelector(".end-container")?.textContent || "";
		const noCommentsText = targetRoot.querySelector(".no-comments-text")?.textContent || "";
		return JSON.stringify({
			comments,
			progress: {
				total: totalMatch ? Number(totalMatch[1]) : 0,
				atEnd: /THE\s*END/i.test(endText),
				noComments: noCommentsText.includes("这是一片荒地"),
			},
		});
	}`, feedID)
	if err != nil {
		return commentsDOMSnapshot{}, fmt.Errorf("提取 DOM 评论失败: %w", err)
	}
	if result != nil && strings.TrimSpace(result.Value.Str()) == detailIdentityConflictMarker {
		return commentsDOMSnapshot{}, ErrDetailIdentityConflict
	}
	if result == nil || strings.TrimSpace(result.Value.Str()) == "" {
		return commentsDOMSnapshot{}, errors.ErrNoFeedDetail
	}

	var snapshot commentsDOMSnapshot
	if err := json.Unmarshal([]byte(result.Value.Str()), &snapshot); err != nil {
		return commentsDOMSnapshot{}, fmt.Errorf("解析 DOM 评论失败: %w", err)
	}
	return snapshot, nil
}

// ExtractInteractStateFromDOM 复用唯一的数据层互动状态片段读取点赞/收藏状态。
func ExtractInteractStateFromDOM(ctx context.Context, page *hrod.Page, counter *evalTimeoutCounter, feedID string) (bool, bool, error) {
	result, err := evalJS(ctx, counter, page, `(feedID) => {` + xhsVisibleJS + xhsProbeFeedMatchJS + `
		const interact = (() => {` + interactStateJS + `})();
		if (interact === "__identity_conflict__") return "__identity_conflict__";
		if (!interact) return "";
		return JSON.stringify(interact);
	}`, feedID)
	if err != nil {
		return false, false, err
	}
	if result != nil && strings.TrimSpace(result.Value.Str()) == detailIdentityConflictMarker {
		return false, false, ErrDetailIdentityConflict
	}
	if result == nil || strings.TrimSpace(result.Value.Str()) == "" {
		return false, false, errors.ErrNoFeedDetail
	}
	var state struct {
		Liked     bool `json:"liked"`
		Collected bool `json:"collected"`
	}
	if err := json.Unmarshal([]byte(result.Value.Str()), &state); err != nil {
		return false, false, fmt.Errorf("解析 DOM 互动状态失败: %w", err)
	}
	return state.Liked, state.Collected, nil
}
