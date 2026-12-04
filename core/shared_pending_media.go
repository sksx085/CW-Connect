package core

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const maxSharedPendingMediaBytes = 100 << 20

var errSharedPendingMediaFull = errors.New("pending chat attachments exceed the storage limit")

type sharedPendingMedia struct {
	Images []ImageAttachment `json:"images,omitempty"`
	Files  []FileAttachment  `json:"files,omitempty"`
	IDs    []string          `json:"message_ids,omitempty"`
}

func (e *Engine) sharedPendingMediaPath(peer, session string) string {
	if e.dataDir == "" {
		return ""
	}
	key := sha256.Sum256([]byte(e.name + "\x00" + peer + "\x00" + session))
	return filepath.Join(e.dataDir, "pending-media", fmt.Sprintf("%x.json", key))
}

func (e *Engine) loadSharedPendingMedia(menu *sharedChatMenu, peer, session string) (*sharedPendingMedia, error) {
	path := e.sharedPendingMediaPath(peer, session)
	if path == "" {
		return menu.pendingMedia[session], nil
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var saved sharedPendingMedia
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, err
	}
	return &saved, nil
}

func (e *Engine) saveSharedPendingMedia(menu *sharedChatMenu, peer, session string, media *sharedPendingMedia) error {
	path := e.sharedPendingMediaPath(peer, session)
	if media == nil {
		delete(menu.pendingMedia, session)
		if path != "" {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	}
	if path == "" {
		if menu.pendingMedia == nil {
			menu.pendingMedia = make(map[string]*sharedPendingMedia)
		}
		menu.pendingMedia[session] = media
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	payload, err := json.Marshal(media)
	if err != nil {
		return err
	}
	return AtomicWriteFile(path, payload, 0o600)
}

func sharedPendingMediaSize(images []ImageAttachment, files []FileAttachment) int {
	size := 0
	for _, image := range images {
		size += len(image.Data)
	}
	for _, file := range files {
		size += len(file.Data)
	}
	return size
}

func (e *Engine) holdSharedPendingMedia(menu *sharedChatMenu, msg *Message, session string, pending *sharedPendingMedia) error {
	if pending == nil {
		pending = &sharedPendingMedia{}
	}
	if msg.MessageID != "" && slices.Contains(pending.IDs, msg.MessageID) {
		return nil
	}
	size := sharedPendingMediaSize(pending.Images, pending.Files) + sharedPendingMediaSize(msg.Images, msg.Files)
	if size > maxSharedPendingMediaBytes {
		return errSharedPendingMediaFull
	}
	media := &sharedPendingMedia{
		Images: append(slices.Clone(pending.Images), msg.Images...),
		Files:  append(slices.Clone(pending.Files), msg.Files...),
		IDs:    append(slices.Clone(pending.IDs), msg.MessageID),
	}
	return e.saveSharedPendingMedia(menu, msg.SessionKey, session, media)
}

func cancelSharedPendingMedia(text string) bool {
	return text == "取消图片" || text == "取消圖片" || strings.EqualFold(text, "cancel images")
}

// prepareSharedPendingMedia runs with the chat menu locked so the selected
// session can't change between saving an image and submitting its caption.
func (e *Engine) prepareSharedPendingMedia(p Platform, msg *Message, menu *sharedChatMenu, session *Session, text string, insert bool) (*sharedPendingMedia, bool) {
	hold := !insert && text == "" && len(msg.Images) > 0
	caption := text != "" && !strings.HasPrefix(text, "/")
	if !hold && !caption {
		return nil, false
	}
	replyTo := msg.ReplyCtx
	if caption && !insert && len(msg.Images)+len(msg.Files) == 0 && cancelSharedPendingMedia(text) {
		if err := e.saveSharedPendingMedia(menu, msg.SessionKey, session.ID, nil); err != nil {
			slog.Warn("clear pending chat images", "project", e.name, "error", err)
			e.reply(p, replyTo, e.i18n.T(MsgSharedMediaStorageFailed))
		} else {
			e.reply(p, replyTo, e.i18n.T(MsgSharedMediaCancelled))
		}
		return nil, true
	}

	pending, err := e.loadSharedPendingMedia(menu, msg.SessionKey, session.ID)
	if err != nil {
		slog.Warn("read pending chat images", "project", e.name, "error", err)
		e.reply(p, replyTo, e.i18n.T(MsgSharedMediaStorageFailed))
		return nil, true
	}
	if !hold {
		return pending, false
	}
	switch err := e.holdSharedPendingMedia(menu, msg, session.ID, pending); {
	case errors.Is(err, errSharedPendingMediaFull):
		e.reply(p, replyTo, e.i18n.T(MsgSharedMediaFull))
	case err != nil:
		slog.Warn("save pending chat images", "project", e.name, "error", err)
		e.reply(p, replyTo, e.i18n.T(MsgSharedMediaStorageFailed))
	default:
		session.TouchUserActivity()
		e.sessions.Save()
		if pending == nil {
			e.reply(p, replyTo, e.i18n.T(MsgSharedMediaPrompt))
		}
	}
	return nil, true
}
