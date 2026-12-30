package main

import (
	"os"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/widget"
)

// maxAttachmentBatch ограничивает число файлов, отправляемых одним
// перетаскиванием или вставкой из буфера, чтобы не плодить параллельные
// загрузки и не перегружать сеть.
const maxAttachmentBatch = 64

// chatInputEntry — поле ввода чата с перехватом вставки вложений из буфера.
// Обычная текстовая вставка выполняется штатным widget.Entry.
type chatInputEntry struct {
	*widget.Entry
	app *App
}

func newChatInputEntry(app *App) *chatInputEntry {
	e := &widget.Entry{Wrapping: fyne.TextWrap(fyne.TextTruncateClip)}
	w := &chatInputEntry{Entry: e, app: app}
	// Регистрируем внешний виджет как super, чтобы контекстное меню Entry
	// (правый клик → «Вставить») тоже проходило через TypedShortcut.
	e.ExtendBaseWidget(w)
	return w
}

func (e *chatInputEntry) TypedShortcut(s fyne.Shortcut) {
	if _, ok := s.(*fyne.ShortcutPaste); ok && e.app != nil {
		if e.app.tryPasteClipboardAttachment() {
			return
		}
	}
	e.Entry.TypedShortcut(s)
}

// handleChatDrop принимает файлы, перетащенные в область чата.
func (a *App) handleChatDrop(pos fyne.Position, items []fyne.URI) {
	if a == nil || a.closing.Load() || len(items) == 0 || a.chatPanel == nil {
		return
	}
	if !a.pointInChatPanel(pos) {
		return
	}
	paths := make([]string, 0, len(items))
	for _, it := range items {
		if it == nil {
			continue
		}
		scheme := strings.ToLower(it.Scheme())
		if scheme != "" && scheme != "file" {
			continue
		}
		if p := localPathFromURI(it); p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return
	}
	a.uploadLocalPaths(paths)
}

func (a *App) pointInChatPanel(pos fyne.Position) bool {
	if a.chatPanel == nil {
		return false
	}
	origin := a.fyneApp.Driver().AbsolutePositionForObject(a.chatPanel)
	size := a.chatPanel.Size()
	if size.Width <= 0 || size.Height <= 0 {
		return false
	}
	return pos.X >= origin.X && pos.Y >= origin.Y &&
		pos.X <= origin.X+size.Width && pos.Y <= origin.Y+size.Height
}

// uploadLocalPaths запускает отправку набора локальных файлов в текущий канал.
// Папки и недоступные пути пропускаются без модальных диалогов.
func (a *App) uploadLocalPaths(paths []string) {
	if a == nil || a.closing.Load() || len(paths) == 0 {
		return
	}
	if a.p2p == nil {
		a.setStatusNote("Файловый сервер недоступен", true)
		return
	}
	if len(paths) > maxAttachmentBatch {
		a.setStatusNote("Слишком много файлов за один раз (максимум 64)", true)
		return
	}
	chID := a.viewedChannelID
	if a.channelLocked[chID] {
		a.showChannelPasswordDialog(chID)
		return
	}
	started := 0
	skippedDirs := 0
	failed := 0
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			failed++
			continue
		}
		if info.IsDir() {
			skippedDirs++
			continue
		}
		a.enqueueFileUpload(p, chID, false, info)
		started++
	}
	if started == 0 {
		switch {
		case skippedDirs > 0:
			a.setStatusNote("Папки нельзя отправить — выберите файлы", true)
		case failed > 0:
			a.setStatusNote("Не удалось открыть выбранные файлы", true)
		}
	}
}

// tryPasteClipboardAttachment пытается отправить файлы или изображение из
// буфера обмена. Возвращает true, если вставка обработана как вложение
// (обычный текст в этом случае не вставляется).
func (a *App) tryPasteClipboardAttachment() bool {
	if a == nil || a.closing.Load() {
		return false
	}
	data, ok := readClipboardPaste()
	if !ok {
		return false
	}
	if a.p2p == nil {
		a.setStatusNote("Файловый сервер недоступен", true)
		return true
	}
	if len(data.FilePaths) > 0 {
		a.uploadLocalPaths(data.FilePaths)
		return true
	}
	if len(data.ImageData) == 0 {
		return false
	}

	chID := a.viewedChannelID
	if a.channelLocked[chID] {
		a.showChannelPasswordDialog(chID)
		return true
	}
	raw := data.ImageData
	isPNG := data.ImagePNG
	go func() {
		path, err := saveClipboardImageToTemp(raw, isPNG)
		if err != nil {
			if a.closing.Load() {
				return
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.setStatusNote("Не удалось вставить изображение: "+err.Error(), true)
			})
			return
		}
		if a.closing.Load() {
			removeTempUploadFile(path)
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				removeTempUploadFile(path)
				return
			}
			a.startFileUploadToChannel(path, chID, true)
		})
	}()
	return true
}
