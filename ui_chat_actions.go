package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

// removeLocalFile очищает локальное состояние файла: карточку, сессию
// совместного просмотра и окно mpv. Сообщения ленты удаляются отдельно.
func (a *App) removeLocalFile(fileID string) {
	fileID = strings.TrimSpace(fileID)
	if a == nil || fileID == "" {
		return
	}
	a.fileMu.Lock()
	delete(a.fileCards, fileID)
	a.fileMu.Unlock()

	a.wpMu.Lock()
	if a.wpSessions != nil {
		delete(a.wpSessions, fileID)
	}
	var player *mpvPartyPlayer
	if a.wpPlayer != nil && a.wpPlayer.fileID == fileID {
		player = a.wpPlayer
		a.wpPlayer = nil
	}
	a.wpMu.Unlock()
	if player != nil {
		player.Close()
	}
}

// removeLocalFileMessages убирает из истории канала сообщения файла.
func (a *App) removeLocalFileMessages(channelID uint32, fileID string) bool {
	fileID = strings.TrimSpace(fileID)
	if a == nil || fileID == "" {
		return false
	}
	hist := a.chatHistory[channelID]
	if len(hist) == 0 {
		return false
	}
	kept := hist[:0]
	changed := false
	for _, m := range hist {
		if m.FileID == fileID {
			changed = true
			continue
		}
		kept = append(kept, m)
	}
	for i := len(kept); i < len(hist); i++ {
		hist[i] = ChatMessage{}
	}
	if changed {
		a.chatHistory[channelID] = kept
	}
	return changed
}

// removeLocalMessage убирает сообщение с указанным ID из истории канала.
func (a *App) removeLocalMessage(channelID uint32, msgID string) bool {
	msgID = strings.TrimSpace(msgID)
	if a == nil || msgID == "" {
		return false
	}
	hist := a.chatHistory[channelID]
	if len(hist) == 0 {
		return false
	}
	kept := hist[:0]
	changed := false
	for _, m := range hist {
		if m.ID == msgID {
			changed = true
			continue
		}
		kept = append(kept, m)
	}
	for i := len(kept); i < len(hist); i++ {
		hist[i] = ChatMessage{}
	}
	if changed {
		a.chatHistory[channelID] = kept
	}
	return changed
}

// markLocalMessageSynced помечает локальное сообщение подтверждённым сервером.
func (a *App) markLocalMessageSynced(channelID uint32, msgID string) bool {
	msgID = strings.TrimSpace(msgID)
	if a == nil || msgID == "" {
		return false
	}
	hist := a.chatHistory[channelID]
	for i := range hist {
		if hist[i].ID == msgID {
			if hist[i].Synced {
				return false
			}
			hist[i].Synced = true
			a.chatHistory[channelID] = hist
			return true
		}
	}
	return false
}

// applyLocalMessageEdit обновляет текст сообщения после успешного PATCH.
func (a *App) applyLocalMessageEdit(channelID uint32, msgID, text string) bool {
	hist := a.chatHistory[channelID]
	for i := range hist {
		if hist[i].ID == msgID && hist[i].Kind == "text" {
			if hist[i].Text == text {
				return false
			}
			hist[i].Text = text
			a.chatHistory[channelID] = hist
			return true
		}
	}
	return false
}

// chatMessageOwned сообщает, что сообщение отправлено текущим пользователем.
func (a *App) chatMessageOwned(msg ChatMessage) bool {
	if msg.IsSelf {
		return true
	}
	nick := strings.TrimSpace(a.chatSelfNick())
	return nick != "" && strings.EqualFold(strings.TrimSpace(msg.Sender), nick)
}

// showChatMessageMenu открывает контекстное меню сообщения по правому клику.
func (a *App) showChatMessageMenu(msg ChatMessage, pos fyne.Position) {
	if a == nil || a.win == nil {
		return
	}
	own := a.chatMessageOwned(msg)
	var items []*fyne.MenuItem

	if msg.Kind == "text" && msg.Text != "" {
		text := msg.Text
		items = append(items, fyne.NewMenuItem("Копировать", func() {
			if a.fyneApp != nil {
				a.fyneApp.Clipboard().SetContent(text)
			}
		}))
	}
	if msg.Kind == "file" && msg.FileKind == "video" && msg.FileID != "" {
		if len(items) > 0 {
			items = append(items, fyne.NewMenuItemSeparator())
		}
		items = append(items, a.videoWatchModeMenuItems()...)
	}
	if own && msg.Kind == "text" && msg.ID != "" {
		items = append(items, fyne.NewMenuItem("Редактировать", func() {
			a.openEditChatMessageDialog(msg)
		}))
	}
	if own && ((msg.Kind == "text" && msg.ID != "") || (msg.Kind == "file" && msg.FileID != "")) {
		if len(items) > 0 {
			items = append(items, fyne.NewMenuItemSeparator())
		}
		items = append(items, fyne.NewMenuItem("Удалить", func() {
			a.confirmDeleteChatMessage(msg)
		}))
	}
	if len(items) == 0 {
		return
	}
	widget.ShowPopUpMenuAtPosition(fyne.NewMenu("", items...), a.win.Canvas(), pos)
}

// videoWatchMode возвращает текущий режим просмотра видео (по умолчанию — потоковый).
func (a *App) videoWatchMode() string {
	if a == nil || a.cfg == nil {
		return VideoWatchModeStream
	}
	return normalizeVideoWatchMode(a.cfg.VideoWatchMode)
}

// setVideoWatchMode меняет режим просмотра видео без записи на диск
// (сохранение выполняет вызывающее действие меню).
func (a *App) setVideoWatchMode(mode string) {
	if a == nil || a.cfg == nil {
		return
	}
	a.cfg.VideoWatchMode = normalizeVideoWatchMode(mode)
}

// videoWatchModeMenuItems возвращает пункты выбора режима просмотра видео
// с отметкой активного режима (для контекстного меню видеокарточки).
func (a *App) videoWatchModeMenuItems() []*fyne.MenuItem {
	mode := a.videoWatchMode()
	streamItem := fyne.NewMenuItem("Качать и смотреть", func() {
		a.setVideoWatchMode(VideoWatchModeStream)
		a.saveConfig()
	})
	streamItem.Checked = mode == VideoWatchModeStream
	downloadItem := fyne.NewMenuItem("Сначала скачать, потом посмотреть", func() {
		a.setVideoWatchMode(VideoWatchModeDownload)
		a.saveConfig()
	})
	downloadItem.Checked = mode == VideoWatchModeDownload
	return []*fyne.MenuItem{streamItem, downloadItem}
}

const chatMessageTextLimit = 4000

// clampChatMessageText ограничивает текст той же длиной, что и сервер.
func clampChatMessageText(s string) string {
	rs := []rune(s)
	if len(rs) > chatMessageTextLimit {
		return string(rs[:chatMessageTextLimit])
	}
	return s
}

// openEditChatMessageDialog показывает окно редактирования текста сообщения.
func (a *App) openEditChatMessageDialog(msg ChatMessage) {
	if a == nil || a.win == nil || msg.Kind != "text" || msg.ID == "" {
		return
	}
	entry := widget.NewMultiLineEntry()
	entry.Wrapping = fyne.TextWrapWord
	entry.SetMinRowsVisible(3)
	entry.SetText(msg.Text)

	content := container.NewVBox(
		widget.NewLabel("Изменить текст сообщения:"),
		entry,
	)
	dlg := dialog.NewCustomConfirm("Редактировать сообщение", "Сохранить", "Отмена", content, func(ok bool) {
		if !ok || a.closing.Load() {
			return
		}
		newText := clampChatMessageText(strings.TrimSpace(entry.Text))
		if newText == "" {
			a.setStatusNote("Ошибка: сообщение не может быть пустым", true)
			return
		}
		if newText == strings.TrimSpace(msg.Text) {
			return
		}
		a.editChatMessage(msg, newText)
	}, a.win)
	dlg.Show()
	a.win.Canvas().Focus(entry)
}

// editChatMessage сохраняет новый текст на FileServer и обновляет ленту.
func (a *App) editChatMessage(msg ChatMessage, newText string) {
	p2p := a.p2p
	if p2p == nil {
		a.setStatusNote("Файловый сервер недоступен", true)
		return
	}
	chID := msg.ChannelID
	msgID := msg.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		err := p2p.EditMessage(ctx, chID, msgID, newText)
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			if err != nil {
				if errors.Is(err, ErrChannelPasswordRequired) {
					a.handleChannelLocked(chID)
					return
				}
				if isHTTPStatus(err, http.StatusNotFound) {
					a.setStatusNote("Не удалось изменить сообщение: оно ещё не сохранено на сервере", true)
					return
				}
				a.setStatusNote("Не удалось изменить сообщение: "+err.Error(), true)
				return
			}
			a.applyLocalMessageEdit(chID, msgID, newText)
			if chID == a.viewedChannelID {
				a.refreshChatList(false)
			}
			a.wakeRoomFeed()
		})
	}()
}

// confirmDeleteChatMessage запрашивает подтверждение удаления сообщения/файла.
func (a *App) confirmDeleteChatMessage(msg ChatMessage) {
	if a == nil || a.win == nil {
		return
	}
	title := "Удалить сообщение"
	message := "Удалить это сообщение для всех участников?"
	if msg.Kind == "file" && msg.FileID != "" {
		title = "Удалить файл"
		name := strings.TrimSpace(msg.FileName)
		if name == "" {
			name = "файл"
		}
		message = fmt.Sprintf("Удалить файл «%s» с сервера для всех участников? Связанные с ним сообщения также будут удалены.", name)
	}
	dialog.ShowConfirm(title, message, func(ok bool) {
		if !ok || a.closing.Load() {
			return
		}
		a.deleteChatMessage(msg)
	}, a.win)
}

// deleteChatMessage удаляет сообщение или файл на FileServer и локально.
func (a *App) deleteChatMessage(msg ChatMessage) {
	p2p := a.p2p
	if p2p == nil {
		a.setStatusNote("Файловый сервер недоступен", true)
		return
	}
	chID := msg.ChannelID
	isFile := msg.Kind == "file" && msg.FileID != ""
	fileID := msg.FileID
	msgID := msg.ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		var err error
		if isFile {
			err = p2p.DeleteFile(ctx, chID, fileID)
		} else if msgID != "" {
			err = p2p.DeleteMessage(ctx, chID, msgID)
		} else {
			err = errors.New("не указан идентификатор сообщения")
		}
		// Сообщение/файл уже отсутствует на сервере — убираем локальную копию.
		if err != nil && isHTTPStatus(err, http.StatusNotFound) {
			err = nil
		}
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			if err != nil {
				if errors.Is(err, ErrChannelPasswordRequired) {
					a.handleChannelLocked(chID)
					return
				}
				a.setStatusNote("Не удалось удалить: "+err.Error(), true)
				return
			}
			if isFile {
				a.removeLocalFileMessages(chID, fileID)
				a.removeLocalFile(fileID)
			} else {
				a.removeLocalMessage(chID, msgID)
			}
			if chID == a.viewedChannelID {
				a.refreshChatList(false)
			}
			a.wakeRoomFeed()
		})
	}()
}
