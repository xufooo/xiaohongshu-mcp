package xiaohongshu

import (
	"context"
	"errors"
	"strings"
	"time"
)

func (s *BrowseSession) LoadNoteMedia(ctx context.Context, id string, index int) (data []byte, err error) {
	return s.loadNoteMedia(ctx, id, index, downloadNoteImage)
}

func (s *BrowseSession) loadNoteMedia(ctx context.Context, id string, index int, download func(context.Context, string) ([]byte, error)) (data []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	op, err := s.beginLockedOperation(ctx, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		defer s.releaseOperation()
		s.endOperationWithSnapshot(err, true)
		if err == nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			if op.Err() != nil {
				data, err = nil, op.Err()
			} else if !s.mediaTargetLocked(id) {
				data, err = nil, ErrDetailIdentityConflict
			}
		}
	}()

	s.mu.Lock()
	page, note, valid := s.page, s.openedNoteContent, s.mediaTargetLocked(id)
	s.mu.Unlock()
	if !valid {
		return nil, ErrDetailIdentityConflict
	}
	if note.Type != "normal" {
		return nil, errors.New("仅支持图文笔记，暂不支持视频或视频抽帧")
	}
	if index < 1 || index > len(note.ImageList) {
		return nil, errors.New("image_index 超出当前笔记图片范围（从 1 开始）")
	}
	raw := note.ImageList[index-1].URLDefault
	counter := &evalTimeoutCounter{}
	return checkedNoteImage(raw, func() (string, error) {
		if err := assertOpenTargetIdentity(op, counter, page, id); err != nil {
			return "", err
		}
		live, err := evalJS(op, counter, page, `(feedID, index) => {`+xhsVisibleJS+xhsProbeFeedMatchJS+`
		if (!detailRootMatched(feedID) || uniqueDetailRoot().querySelector("video")) return "";
		const note = stateNoteOf(stateNoteDetailMap(), feedID);
		if (unwrapActiveValue(note?.type) !== "normal") return "";
		const list = unwrapActiveValue(note.imageList);
		if (!Array.isArray(list)) return "";
		const item = unwrapActiveValue(list[index]);
		const url = unwrapActiveValue(item?.urlDefault);
		return typeof url === "string" && url.length <= 8192 ? url : "";
		}`, id, index - 1)
		if err != nil || live == nil {
			return "", err
		}
		return live.Value.Str(), nil
	}, func() ([]byte, error) {
		downloadURL := raw
		if strings.HasPrefix(raw, "http://"+noteImageHost+"/") {
			downloadURL = "https://" + strings.TrimPrefix(raw, "http://")
		}
		if !trustedNoteImage(downloadURL) {
			return nil, errors.New("图片来源不受支持")
		}
		return download(op, downloadURL)
	})
}

func checkedNoteImage(raw string, current func() (string, error), download func() ([]byte, error)) ([]byte, error) {
	check := func() error {
		live, err := current()
		if err != nil {
			return err
		}
		if raw == "" || live != raw {
			return errors.New("当前笔记状态无法确认该图片，不读取封面或其他来源")
		}
		return nil
	}
	if err := check(); err != nil {
		return nil, err
	}
	data, err := download()
	if err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *BrowseSession) mediaTargetLocked(id string) bool {
	return !s.closed && time.Now().Before(s.expiresAt) && s.opened && s.read && id != "" && s.currentFeedID == id && s.openedNoteContent.NoteID == id
}
