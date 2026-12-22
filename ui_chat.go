package main

import (
	"context"
	"fmt"
	"image/color"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

const (
	// chatHistoryLimit — сколько последних сообщений хранится в памяти на комнату.
	chatHistoryLimit = 300

	chatInputPlaceholder = "Написать сообщение…"
)

// discordChatInputBg — фон поля ввода чата (#383A40).
var discordChatInputBg = color.NRGBA{R: 0x38, G: 0x3A, B: 0x40, A: 0xFF}

const (
	chatRowPadX      float32 = 12
	chatRowPadTop    float32 = 6
	chatRowPadBottom float32 = 6
	chatRowLineGap   float32 = 2
	chatRowMinHeight float32 = 34
	chatFileCardH    float32 = 160
	chatVideoCardH   float32 = 280
	chatTimeTextSize float32 = 12
	chatNickTextSize float32 = 14
	chatNickGap      float32 = 8
)

// fileCardRuntime — изменяемое состояние карточки файла в UI.
type fileCardRuntime struct {
	Downloading  bool
	Progress     float64 // 0..1
	SpeedMBps    float64
	Done         bool
	ErrMsg       string
	Seeds        int
	SeedsLoaded  bool
	Meta         *FileMeta
	ThumbRes     fyne.Resource
	ThumbTried   bool
	OpenWhenDone bool
}

// ---------- Строка сообщения чата ----------

// thinProgressBar — тонкая полоса загрузки (высота 5px) в самом низу карточки.
type thinProgressBar struct {
	widget.BaseWidget
	value float64
	bg    *canvas.Rectangle
	fill  *canvas.Rectangle
}

func newThinProgressBar() *thinProgressBar {
	b := &thinProgressBar{
		bg:   canvas.NewRectangle(color.NRGBA{R: 0x18, G: 0x19, B: 0x1C, A: 0xCC}),
		fill: canvas.NewRectangle(discordBlurple),
	}
	b.ExtendBaseWidget(b)
	return b
}

func (b *thinProgressBar) SetValue(v float64) {
	if v < 0 {
		v = 0
	}
	if v > 1 {
		v = 1
	}
	b.value = v
	b.Refresh()
}

func (b *thinProgressBar) CreateRenderer() fyne.WidgetRenderer {
	return &thinProgressRenderer{b: b, objs: []fyne.CanvasObject{b.bg, b.fill}}
}

type thinProgressRenderer struct {
	b    *thinProgressBar
	objs []fyne.CanvasObject
}

func (r *thinProgressRenderer) Layout(sz fyne.Size) {
	r.b.bg.Resize(sz)
	r.b.bg.Move(fyne.NewPos(0, 0))
	w := float32(float64(sz.Width) * r.b.value)
	r.b.fill.Resize(fyne.NewSize(w, sz.Height))
	r.b.fill.Move(fyne.NewPos(0, 0))
}

func (r *thinProgressRenderer) MinSize() fyne.Size {
	return fyne.NewSize(40, 5)
}

func (r *thinProgressRenderer) Refresh() {
	r.Layout(r.b.Size())
	r.b.bg.Refresh()
	r.b.fill.Refresh()
}

func (r *thinProgressRenderer) Objects() []fyne.CanvasObject { return r.objs }
func (r *thinProgressRenderer) Destroy()                     {}

// delayedTooltipIconBtn — компактная кнопка-иконка, показывающая всплывающую подсказку
// при удержании курсора мыши в течение 2 секунд.
type delayedTooltipIconBtn struct {
	active   bool
	widget.BaseWidget
	app      *App
	iconText string
	tooltip  string
	disabled bool
	hovered  bool
	onTap    func()

	bg    *canvas.Rectangle
	label *canvas.Text
	timer *time.Timer
	popup *widget.PopUp
}

func newDelayedTooltipIconBtn(app *App, iconText, tooltip string, onTap func()) *delayedTooltipIconBtn {
	b := &delayedTooltipIconBtn{
		app:      app,
		iconText: iconText,
		tooltip:  tooltip,
		onTap:    onTap,
		bg:       canvas.NewRectangle(color.NRGBA{R: 0x1E, G: 0x1F, B: 0x24, A: 0xCC}),
		label:    canvas.NewText(iconText, discordText),
	}
	b.bg.CornerRadius = 6
	b.bg.StrokeColor = color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0x33}
	b.bg.StrokeWidth = 1
	b.label.TextSize = 15
	b.label.Alignment = fyne.TextAlignCenter
	b.ExtendBaseWidget(b)
	return b
}

func (b *delayedTooltipIconBtn) SetIconAndTip(iconText, tooltip string) {
	b.iconText = iconText
	b.tooltip = tooltip
	b.label.Text = iconText
	b.label.Refresh()
}

func (b *delayedTooltipIconBtn) SetActive(act bool) {
b.active = act
b.SetDisabled(b.disabled)
}

func (b *delayedTooltipIconBtn) SetDisabled(dis bool) {
	b.disabled = dis
	if dis {
		b.label.Color = discordMutedText
		b.bg.FillColor = color.NRGBA{R: 0x1A, G: 0x1B, B: 0x1E, A: 0x88}
	} else {
		b.label.Color = discordText
		if b.active {
b.bg.FillColor = discordBlurple
} else if b.hovered {
b.bg.FillColor = color.NRGBA{R: 0x35, G: 0x37, B: 0x3E, A: 0xEE}
} else {
b.bg.FillColor = color.NRGBA{R: 0x1E, G: 0x1F, B: 0x24, A: 0xCC}
}
	}
	b.label.Refresh()
	b.bg.Refresh()
}

func (b *delayedTooltipIconBtn) hideTooltip() {
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	if b.popup != nil {
		b.popup.Hide()
		b.popup = nil
	}
}

func (b *delayedTooltipIconBtn) MouseIn(*desktop.MouseEvent) {
	b.hovered = true
	if !b.disabled {
		b.bg.FillColor = color.NRGBA{R: 0x35, G: 0x37, B: 0x3E, A: 0xEE}
		b.bg.Refresh()
	}
	b.hideTooltip()
	if b.tooltip != "" && b.app != nil && b.app.win != nil {
		b.timer = time.AfterFunc(2*time.Second, func() {
			fyne.Do(func() {
				if !b.hovered || b.app == nil || b.app.win == nil || b.app.closing.Load() {
					return
				}
				b.hideTooltip()
				txt := canvas.NewText(b.tooltip, discordText)
				txt.TextSize = 12
				boxBg := canvas.NewRectangle(color.NRGBA{R: 0x11, G: 0x12, B: 0x14, A: 0xF2})
				boxBg.CornerRadius = 5
				boxBg.StrokeColor = discordCardBorder
				boxBg.StrokeWidth = 1
				content := container.NewStack(boxBg, container.NewPadded(txt))
				b.popup = widget.NewPopUp(content, b.app.win.Canvas())
				pos := fyne.CurrentApp().Driver().AbsolutePositionForObject(b)
				pos.Y -= b.popup.MinSize().Height + 4
				if pos.Y < 4 {
					pos.Y = 4
				}
				b.popup.ShowAtPosition(pos)
			})
		})
	}
}

func (b *delayedTooltipIconBtn) MouseMoved(*desktop.MouseEvent) {}

func (b *delayedTooltipIconBtn) MouseOut() {
	b.hovered = false
	b.hideTooltip()
	b.SetDisabled(b.disabled)
}

func (b *delayedTooltipIconBtn) Tapped(*fyne.PointEvent) {
	b.hideTooltip()
	if !b.disabled && b.onTap != nil {
		b.onTap()
	}
}

func (b *delayedTooltipIconBtn) CreateRenderer() fyne.WidgetRenderer {
	return &delayedTipBtnRenderer{b: b, objs: []fyne.CanvasObject{b.bg, b.label}}
}

type delayedTipBtnRenderer struct {
	b    *delayedTooltipIconBtn
	objs []fyne.CanvasObject
}

func (r *delayedTipBtnRenderer) Layout(sz fyne.Size) {
	r.b.bg.Resize(sz)
	r.b.bg.Move(fyne.NewPos(0, 0))
	ts := r.b.label.MinSize()
	r.b.label.Resize(ts)
	r.b.label.Move(fyne.NewPos((sz.Width-ts.Width)/2, (sz.Height-ts.Height)/2))
}

func (r *delayedTipBtnRenderer) MinSize() fyne.Size {
	return fyne.NewSize(34, 32)
}

func (r *delayedTipBtnRenderer) Refresh() {
	r.b.bg.Refresh()
	r.b.label.Refresh()
}

func (r *delayedTipBtnRenderer) Objects() []fyne.CanvasObject { return r.objs }
func (r *delayedTipBtnRenderer) Destroy()                     { r.b.hideTooltip() }

// overlayPlayBtn — полупрозрачная кнопка Play по центру фонового превью видео.
type overlayPlayBtn struct {
	widget.BaseWidget
	onTap func()
	bg    *canvas.Rectangle
	icon  *canvas.Text
}

func newOverlayPlayBtn(onTap func()) *overlayPlayBtn {
	p := &overlayPlayBtn{
		onTap: onTap,
		bg:    canvas.NewRectangle(color.NRGBA{R: 0x11, G: 0x12, B: 0x14, A: 0xA8}),
		icon:  canvas.NewText("▶", color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xE6}),
	}
	p.bg.CornerRadius = 26
	p.bg.StrokeColor = color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0x55}
	p.bg.StrokeWidth = 1.5
	p.icon.TextSize = 22
	p.icon.Alignment = fyne.TextAlignCenter
	p.ExtendBaseWidget(p)
	return p
}

func (p *overlayPlayBtn) SetWatchPartyMode(active bool) {
	if active {
		p.bg.FillColor = color.NRGBA{R: 0x11, G: 0x12, B: 0x14, A: 0x85}
		p.bg.StrokeColor = color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0x55}
	} else {
		p.bg.FillColor = color.NRGBA{R: 0x11, G: 0x12, B: 0x14, A: 0x85}
		p.bg.StrokeColor = color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0x55}
	}
	p.bg.Refresh()
}

func (p *overlayPlayBtn) SetLabel(s string) {
	p.icon.Text = s
	p.icon.Refresh()
}

func (p *overlayPlayBtn) Tapped(*fyne.PointEvent) {
	if p.onTap != nil {
		p.onTap()
	}
}

func (p *overlayPlayBtn) CreateRenderer() fyne.WidgetRenderer {
	return &overlayPlayRenderer{p: p, objs: []fyne.CanvasObject{p.bg, p.icon}}
}

type overlayPlayRenderer struct {
	p    *overlayPlayBtn
	objs []fyne.CanvasObject
}

func (r *overlayPlayRenderer) Layout(sz fyne.Size) {
	r.p.bg.Resize(sz)
	r.p.bg.Move(fyne.NewPos(0, 0))
	ts := r.p.icon.MinSize()
	r.p.icon.Resize(ts)
	r.p.icon.Move(fyne.NewPos((sz.Width-ts.Width)/2+1, (sz.Height-ts.Height)/2))
}

func (r *overlayPlayRenderer) MinSize() fyne.Size {
	return fyne.NewSize(52, 52)
}

func (r *overlayPlayRenderer) Refresh() {
	r.p.bg.Refresh()
	r.p.icon.Refresh()
}

func (r *overlayPlayRenderer) Objects() []fyne.CanvasObject { return r.objs }
func (r *overlayPlayRenderer) Destroy()                     {}

type chatMessageRow struct {
	widget.BaseWidget

	app      *App
	msg      ChatMessage
	timeText *canvas.Text
	nickText *canvas.Text
	text     *widget.Label

	// Карточка файла/видео.
	fileCard      *fyne.Container
	fileBgLayer   *fyne.Container
	fileShade     *canvas.Rectangle
	fileIcon      *widget.Label
	fileName      *widget.Label
	fileMeta      *widget.Label
	wpMembers     *widget.Label
	fileStatus    *widget.Label
	centerPlayBtn *overlayPlayBtn
	centerBox     *fyne.Container
	thinBar       *thinProgressBar
	wpActionBtn   *delayedTooltipIconBtn
	fileDlBtn     *delayedTooltipIconBtn
	fileWatchBtn  *delayedTooltipIconBtn
	bottomBtns    *fyne.Container
}

func newChatMessageRow(app *App) *chatMessageRow {
	r := &chatMessageRow{
		app:      app,
		timeText: canvas.NewText("", discordMutedText),
		nickText: canvas.NewText("", discordText),
	}
	r.timeText.TextSize = chatTimeTextSize
	r.nickText.TextSize = chatNickTextSize
	r.nickText.TextStyle = fyne.TextStyle{Bold: true}

	r.text = widget.NewLabel("")
	r.text.Wrapping = fyne.TextWrapWord

	r.fileBgLayer = container.NewStack()
	r.fileShade = canvas.NewRectangle(color.NRGBA{R: 0x14, G: 0x15, B: 0x18, A: 0x9E})

	r.fileIcon = widget.NewLabelWithStyle("📦", fyne.TextAlignLeading, fyne.TextStyle{})
	r.fileName = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	r.fileName.Truncation = fyne.TextTruncateEllipsis

	r.fileMeta = widget.NewLabel("")
	r.fileMeta.SizeName = theme.SizeNameCaptionText
	r.fileMeta.Truncation = fyne.TextTruncateEllipsis

	r.wpMembers = widget.NewLabel("Совместный просмотр: не запущен")
	r.wpMembers.SizeName = theme.SizeNameCaptionText
	r.wpMembers.Truncation = fyne.TextTruncateEllipsis

	r.fileStatus = widget.NewLabel("Не скачано")
	r.fileStatus.SizeName = theme.SizeNameCaptionText
	r.fileStatus.Truncation = fyne.TextTruncateEllipsis

	r.centerPlayBtn = newOverlayPlayBtn(func() {
		if r.app == nil {
			return
		}
		if r.msg.FileKind == "video" {
			if st, ok := r.app.getWatchPartySnapshot(r.msg.FileID); ok && st.Active && st.Joined {
				r.app.onWatchPartyTogglePlay(r.msg)
				return
			}
		}
		r.app.onFileCardWatch(r.msg)
	})
	r.centerBox = container.NewCenter(r.centerPlayBtn)

	r.wpActionBtn = newDelayedTooltipIconBtn(app, "🍿", "Создать общий просмотр", func() {
if r.app == nil {
return
}
if st, ok := r.app.getWatchPartySnapshot(r.msg.FileID); ok && (st.Active || st.Joined || st.Host != "") {
if st.Joined {
r.app.onWatchPartyLeave(r.msg)
} else {
r.app.onWatchPartyJoin(r.msg)
}
} else {
r.app.onWatchPartyCreate(r.msg)
}
})
		if uploadErr != nil {
			if a.closing.Load() {
				return
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.setStatusNote("", false)
				dialog.ShowError(fmt.Errorf("Не удалось загрузить «%s»: %w", name, uploadErr), a.win)
			})
			return
		}
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.setStatusNote("", false)
			kind := fileKindForName(meta.Name)
			if kind == "video" {
				go func(fid, lp string) {
					a.p2p.GenerateAndUploadThumb(context.Background(), fid, lp)
					a.refreshFileSeeds(fid)
				}(meta.ID, localPath)
			}
			a.sendFileChatMessage(meta, kind)
		})
	}()
}

// sendFileChatMessage отправляет в Mumble служебное сообщение [FILE:...]
// и добавляет карточку файла в ленту текущего канала.
func (a *App) sendFileChatMessage(meta *FileMeta, kind string) {
	if meta == nil {
		return
	}
	text := formatFileChatPayload(meta.ID, kind, meta.Size, meta.Name)
	if err := a.mumble.SendChannelMessage(text); err != nil {
		a.setStatusNote("Ошибка чата: "+err.Error(), true)
		dialog.ShowError(fmt.Errorf("Файл загружен, но сообщение не отправлено: %w", err), a.win)
		return
	}
	a.updateFileCard(meta.ID, func(s *fileCardRuntime) {
		s.Done = true
		s.Progress = 1
		s.Downloading = false
		s.SpeedMBps = 0
		s.ErrMsg = ""
		m := *meta
		s.Meta = &m
	})
	_, chID, _, _ := a.mumble.SelfInfo()
	msg := ChatMessage{
		ID:        nextChatMessageID(),
		ChannelID: chID,
		Sender:    a.chatSelfNick(),
		Kind:      "file",
		Time:      time.Now(),
		IsSelf:    true,
		FileID:    meta.ID,
		FileKind:  kind,
		FileSize:  meta.Size,
		FileName:  meta.Name,
	}
	a.appendChatMessage(msg)
	if a.chatChannelID != chID {
		a.setChatChannel(chID)
	} else {
		a.refreshChatList(true)
	}
	go a.refreshFileSeeds(meta.ID)
	if a.win != nil {
		a.win.Canvas().Focus(a.chatEntry)
	}
}

// onFileCardDownload — клик по кнопке «⬇ Скачать» / «📂 Открыть папку».
func (a *App) onFileCardDownload(msg ChatMessage) {
	done := a.getFileCard(msg.FileID).Done || (a.p2p != nil && a.p2p.IsComplete(msg.FileID))
	if done {
		a.openDownloadsFolder()
		return
	}
	a.startFileDownload(msg, false)
}

// onFileCardWatch — клик по кнопке «▶ Смотреть» (видео и картинки).
func (a *App) onFileCardWatch(msg ChatMessage) {
	if msg.FileKind != "video" && msg.FileKind != "image" {
		return
	}
	done := a.getFileCard(msg.FileID).Done || (a.p2p != nil && a.p2p.IsComplete(msg.FileID))
	if done {
		a.openDownloadedFile(msg)
		return
	}
	a.startFileDownload(msg, true)
}

// startFileDownload запускает фоновую P2P-загрузку файла.
// openAfter=true — открыть файл после завершения загрузки.
func (a *App) startFileDownload(msg ChatMessage, openAfter bool) {
	if a.p2p == nil || msg.FileID == "" {
		return
	}
	st := a.getFileCard(msg.FileID)
	if st.Downloading {
		if openAfter {
			a.updateFileCard(msg.FileID, func(s *fileCardRuntime) { s.OpenWhenDone = true })
		}
		return
	}
	if st.Done || a.p2p.IsComplete(msg.FileID) {
		a.updateFileCard(msg.FileID, func(s *fileCardRuntime) { s.Done = true })
		if openAfter {
			a.openDownloadedFile(msg)
		}
		return
	}

	a.updateFileCard(msg.FileID, func(s *fileCardRuntime) {
		s.Downloading = true
		s.Progress = 0
		s.SpeedMBps = 0
		s.ErrMsg = ""
		s.Done = false
		s.OpenWhenDone = openAfter
	})
	a.refreshChatList(false)

	id := msg.FileID
	go func() {
		meta, err := a.p2p.DownloadFile(context.Background(), id, func(done, total int64, speed float64) {
			progress := 1.0
			if total > 0 {
				progress = float64(done) / float64(total)
			}
			if progress < 0 {
				progress = 0
			}
			if progress > 1 {
				progress = 1
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.updateFileCard(id, func(s *fileCardRuntime) {
					s.Downloading = true
					s.Progress = progress
					s.SpeedMBps = speed
				})
				a.reportWatchPartyProgress(id, int(progress*100))
				a.refreshChatList(false)
			})
		})

		if err != nil {
			if a.closing.Load() {
				return
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.updateFileCard(id, func(s *fileCardRuntime) {
					s.Downloading = false
					s.ErrMsg = err.Error()
					s.OpenWhenDone = false
				})
				a.refreshChatList(false)
				go a.refreshFileSeeds(id)
				dialog.ShowError(fmt.Errorf("Не удалось скачать «%s»: %w", msg.FileName, err), a.win)
			})
			return
		}
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			shouldOpen := false
			a.updateFileCard(id, func(s *fileCardRuntime) {
				s.Downloading = false
				s.Progress = 1
				s.SpeedMBps = 0
				s.Done = true
				s.ErrMsg = ""
				if meta != nil {
					m := *meta
					s.Meta = &m
				}
				shouldOpen = s.OpenWhenDone
				s.OpenWhenDone = false
			})
			a.reportWatchPartyProgress(id, 100)
			a.refreshChatList(false)
			go a.refreshFileSeeds(id)
			if shouldOpen {
				a.openDownloadedFile(msg)
			}
		})
	}()
}

// openDownloadsFolder открывает папку ./downloads в проводнике.
func (a *App) openDownloadsFolder() {
	if a.p2p == nil {
		return
	}
	if err := exec.Command("explorer.exe", a.p2p.Dir()).Start(); err != nil {
		dialog.ShowError(fmt.Errorf("Не удалось открыть папку: %w", err), a.win)
	}
}

// openDownloadedFile открывает скачанный файл: видео — через ffplay.exe,
// картинки — системной программой по умолчанию.
func (a *App) openDownloadedFile(msg ChatMessage) {
	if a.p2p == nil {
		return
	}
	st := a.getFileCard(msg.FileID)
	name := msg.FileName
	if name == "" && st.Meta != nil {
		name = st.Meta.Name
	}
	path := a.p2p.LocalPathByIDName(msg.FileID, name)
	if _, err := os.Stat(path); err != nil && st.Meta != nil {
		path = a.p2p.LocalPath(*st.Meta)
	}
	if _, err := os.Stat(path); err != nil {
		dialog.ShowError(fmt.Errorf("Файл не найден: %s", path), a.win)
		return
	}

	if msg.FileKind == "image" {
		cmd := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", path)
		if err := cmd.Start(); err != nil {
			dialog.ShowError(fmt.Errorf("Не удалось открыть изображение: %w", err), a.win)
			return
		}
		go func() { _ = cmd.Wait() }()
		return
	}

	mpvPath, err := getBinaryPath("mpv.exe")
	if err != nil {
		dialog.ShowError(err, a.win)
		return
	}
	cmd := exec.Command(mpvPath,
		"--force-window=yes",
		"--keep-open=yes",
		"--osc=yes",
		"--title=Видео: "+filepath.Base(path),
		path,
	)
	if err := cmd.Start(); err != nil {
		dialog.ShowError(fmt.Errorf("Не удалось запустить mpv: %w", err), a.win)
		return
	}
	go func() { _ = cmd.Wait() }()
}
