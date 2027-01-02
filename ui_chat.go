package main

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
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
	chatImageCardH   float32 = 240
	chatAudioCardH   float32 = 148
	chatUploadCardH  float32 = 112
	chatTimeTextSize float32 = 12
	chatNickTextSize float32 = 14
	chatNickGap      float32 = 8

	// chatMeasureH — произвольная ненулевая высота измерителя текста:
	// на перенос по ширине она не влияет (truncation отключён).
	chatMeasureH float32 = 10

	// Небольшая задержка перед удалением отсутствующих в /api/files файлов:
	// защищает только что отправленную карточку от гонки со старым снимком списка.
	fileFeedPruneGrace = 2 * time.Second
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

// pendingUploadState — стадия исходящей отправки файла в ленте чата.
type pendingUploadState int

const (
	pendingUploadSending pendingUploadState = iota
	pendingUploadProcessing
	pendingUploadWaitingNetwork
	pendingUploadFailed
)

// pendingUpload — активная исходящая загрузка, временно показанная в ленте чата.
type pendingUpload struct {
	ID        string
	ChannelID uint32
	Sender    string
	Name      string
	Size      int64
	FileID    string
	LocalPath string
	TempFile  bool // временный файл (вставка из буфера), удалить после отправки
	P2POnly   bool // раздача локального файла по P2P без загрузки на сервер
	Time      time.Time
	Seq       uint64
	Progress  float64 // 0..1
	State     pendingUploadState
	ErrMsg    string
	cancel    context.CancelFunc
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
	active bool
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

var (
	centerPlayIconRes  = fyne.NewStaticResource("center_play.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><polygon points="8,5 19,12 8,19" fill="#FFFFFF"/></svg>`))
	centerPauseIconRes = fyne.NewStaticResource("center_pause.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><rect x="6" y="5" width="4" height="14" rx="1" fill="#FFFFFF"/><rect x="14" y="5" width="4" height="14" rx="1" fill="#FFFFFF"/></svg>`))
)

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
	lastThumbRes  fyne.Resource
	fileShade     *canvas.Rectangle
	fileIcon      *widget.Label
	fileName      *widget.Label
	fileMeta      *widget.Label
	wpMembers     *widget.Label
	fileStatus    *widget.Label
	thinBar       *thinProgressBar
	centerPlayBg  *canvas.Circle
	centerPlayBtn *widget.Button
	centerBox     *fyne.Container
	wpActionBtn   *delayedTooltipIconBtn
	wpLocalBtn    *delayedTooltipIconBtn
	wpSrcBtn      *delayedTooltipIconBtn
	fileDlBtn     *delayedTooltipIconBtn
	bottomBtns    *fyne.Container

	// Карточка исходящей загрузки.
	uploadCard        *fyne.Container
	uploadName        *widget.Label
	uploadStatus      *widget.Label
	uploadBar         *widget.ProgressBar
	uploadCancelBtn   *widget.Button
	uploadID          string
	uploadBtnText     string
	uploadBtnDisabled bool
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
	// Позволяет выделять текст сообщения мышью и копировать его (Ctrl+C
	// или «Copy» в контекстном меню правого клика).
	r.text.Selectable = true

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
	r.wpMembers.Truncation = fyne.TextTruncateOff

	r.fileStatus = widget.NewLabel("Не скачано")
	r.fileStatus.SizeName = theme.SizeNameCaptionText
	r.fileStatus.Truncation = fyne.TextTruncateEllipsis

	r.wpActionBtn = newDelayedTooltipIconBtn(app, "🍿", "Создать общий просмотр", func() {
		if r.app == nil {
			return
		}
		if st, ok := r.app.getWatchPartySnapshot(r.msg.FileID); ok && (st.Active || st.Joined || st.Host != "") {
			if !st.Joined {
				r.app.onWatchPartyJoin(r.msg)
			} else {
				r.app.onWatchPartyLeave(r.msg)
			}
		} else {
			r.app.onWatchPartyCreate(r.msg)
		}
	})

	r.wpLocalBtn = newDelayedTooltipIconBtn(app, "🎬", "Локальный файл (путь не отправляется на сервер)", func() {
		if r.app != nil {
			r.app.watchPartyChooseLocalFile(r.msg)
		}
	})

	r.wpSrcBtn = newDelayedTooltipIconBtn(app, "🔗", "Источники и управление просмотром", func() {
		if r.app != nil {
			r.app.showWatchPartySourcesDialog(r.msg)
		}
	})

	r.fileDlBtn = newDelayedTooltipIconBtn(app, "📂", "Открыть папку", func() {
		if r.app != nil {
			r.app.onFileCardDownload(r.msg)
		}
	})

	// Центральная кнопка Play поверх тёмной полупрозрачной круглой подложки.
	r.centerPlayBg = canvas.NewCircle(color.NRGBA{R: 18, G: 19, B: 22, A: 205})
	r.centerPlayBg.StrokeWidth = 0
	r.centerPlayBg.StrokeColor = color.Transparent
	r.centerPlayBtn = widget.NewButtonWithIcon("", centerPlayIconRes, func() {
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
	r.centerPlayBtn.Importance = widget.LowImportance
	centerStack := container.NewStack(r.centerPlayBg, r.centerPlayBtn)
	centerSized := container.NewGridWrap(fyne.NewSize(52, 52), centerStack)
	r.centerBox = container.NewCenter(centerSized)

	r.bottomBtns = container.NewHBox(r.wpActionBtn, r.fileDlBtn)
	r.thinBar = newThinProgressBar()

	titleRow := container.NewBorder(nil, nil, r.fileIcon, r.fileStatus, r.fileName)
	topOverlay := container.NewPadded(container.NewVBox(titleRow, r.fileMeta, r.wpMembers))
	bottomOverlay := container.NewVBox(container.NewPadded(r.bottomBtns), r.thinBar)

	fg := container.NewBorder(topOverlay, bottomOverlay, nil, nil, nil)

	baseBg := canvas.NewRectangle(color.NRGBA{R: 0x23, G: 0x24, B: 0x28, A: 0xFF})
	baseBg.CornerRadius = 8
	baseBg.StrokeColor = discordCardBorder
	baseBg.StrokeWidth = 1

	r.fileCard = container.NewStack(baseBg, r.fileBgLayer, r.fileShade, fg, r.centerBox)
	r.fileCard.Hide()

	// Компактная карточка исходящей загрузки.
	r.uploadName = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	r.uploadName.Truncation = fyne.TextTruncateEllipsis
	r.uploadStatus = widget.NewLabel("")
	r.uploadStatus.SizeName = theme.SizeNameCaptionText
	r.uploadStatus.Truncation = fyne.TextTruncateEllipsis
	r.uploadBar = widget.NewProgressBar()
	r.uploadBar.Min = 0
	r.uploadBar.Max = 1
	r.uploadCancelBtn = widget.NewButton("Отмена", func() {
		if r.app != nil && r.uploadID != "" {
			r.app.onPendingUploadAction(r.uploadID)
		}
	})
	r.uploadCancelBtn.Importance = widget.LowImportance
	r.uploadBtnText = "Отмена"
	uploadHeader := container.NewBorder(nil, nil, nil, r.uploadCancelBtn, r.uploadName)
	uploadBg := canvas.NewRectangle(color.NRGBA{R: 0x23, G: 0x24, B: 0x28, A: 0xFF})
	uploadBg.CornerRadius = 8
	uploadBg.StrokeColor = discordCardBorder
	uploadBg.StrokeWidth = 1
	r.uploadCard = container.NewStack(uploadBg,
		container.NewPadded(container.NewVBox(uploadHeader, r.uploadStatus, r.uploadBar)))
	r.uploadCard.Hide()

	r.ExtendBaseWidget(r)
	return r
}

// Tapped открывает картинку карточки по клику на превью/фон.
func (r *chatMessageRow) Tapped(*fyne.PointEvent) {
	if r.app == nil || r.msg.Kind != "file" || r.msg.FileKind != "image" {
		return
	}
	r.app.onFileCardWatch(r.msg)
}

// TappedSecondary открывает контекстное меню сообщения по правому клику.
func (r *chatMessageRow) TappedSecondary(e *fyne.PointEvent) {
	if r.app == nil || r.msg.Kind == "upload" {
		return
	}
	r.app.showChatMessageMenu(r.msg, e.AbsolutePosition)
}

func (r *chatMessageRow) SetMessage(msg ChatMessage) {
	r.unbindUpload()
	msgChanged := r.msg != msg
	r.msg = msg
	r.timeText.Text = msg.Time.Format("15:04")
	r.nickText.Text = truncateRunes(msg.Sender, 32)
	if msg.IsSelf {
		r.nickText.Color = discordBlurple
	} else {
		r.nickText.Color = discordText
	}
	r.uploadCard.Hide()
	// У своих сообщений отключаем встроенное меню выделения Fyne, чтобы
	// правый клик открывал наше меню с редактированием и удалением.
	r.text.Selectable = msg.Kind == "text" && !msg.IsSelf
	if msg.Kind == "file" {
		r.text.Hide()
		r.fileCard.Show()
		r.updateFileCard(msg)
	} else {
		r.fileCard.Hide()
		r.text.Show()
		if r.text.Text != msg.Text {
			r.text.SetText(msg.Text)
		}
	}
	r.timeText.Refresh()
	r.nickText.Refresh()
	if msgChanged && r.Size().Width > 0 {
		// Layout после обновления сообщения гарантирует корректный перенос
		// и размер карточки даже после переиспользования строки списка.
		r.layout(r.Size())
	}
	r.Refresh()
}

// unbindUpload снимает привязку строки к активной загрузке (только UI-поток).
func (r *chatMessageRow) unbindUpload() {
	if r.uploadID == "" {
		return
	}
	if r.app != nil && r.app.pendingRows != nil {
		if r.app.pendingRows[r.uploadID] == r {
			delete(r.app.pendingRows, r.uploadID)
		}
	}
	r.uploadID = ""
}

// SetUpload показывает в строке карточку активной исходящей загрузки.
func (r *chatMessageRow) SetUpload(u pendingUpload) {
	if r.uploadID != u.ID {
		r.unbindUpload()
		r.uploadID = u.ID
		if r.app != nil {
			if r.app.pendingRows == nil {
				r.app.pendingRows = make(map[string]*chatMessageRow)
			}
			r.app.pendingRows[u.ID] = r
		}
	}
	r.msg = ChatMessage{
		ID:        u.ID,
		ChannelID: u.ChannelID,
		Sender:    u.Sender,
		Kind:      "upload",
		Time:      u.Time,
		IsSelf:    true,
	}
	r.timeText.Text = u.Time.Format("15:04")
	r.nickText.Text = truncateRunes(u.Sender, 32)
	r.nickText.Color = discordBlurple
	r.text.Hide()
	r.fileCard.Hide()
	r.uploadCard.Show()
	r.applyUploadState(u)
	r.timeText.Refresh()
	r.nickText.Refresh()
	r.Refresh()
}

// updateUploadProgress точечно обновляет прогресс и статус конкретной карточки.
func (r *chatMessageRow) updateUploadProgress(u pendingUpload) {
	if r.uploadID != u.ID {
		return
	}
	r.applyUploadState(u)
}

func uploadCardStatusText(u pendingUpload) string {
	if u.P2POnly {
		switch u.State {
		case pendingUploadFailed:
			if msg := strings.TrimSpace(u.ErrMsg); msg != "" {
				return "Ошибка P2P-раздачи: " + msg
			}
			return "Ошибка P2P-раздачи"
		case pendingUploadProcessing:
			return "Регистрация в чате…"
		case pendingUploadWaitingNetwork:
			return "Ожидание сети для продолжения…"
		default:
			pct := int(u.Progress * 100)
			if pct < 0 {
				pct = 0
			}
			if pct >= 100 {
				return "Отправка метаданных…"
			}
			return fmt.Sprintf("Подготовка P2P-раздачи… %d%%", pct)
		}
	}
	switch u.State {
	case pendingUploadFailed:
		if msg := strings.TrimSpace(u.ErrMsg); msg != "" {
			return "Ошибка отправки: " + msg
		}
		return "Ошибка отправки"
	case pendingUploadProcessing:
		return "Обработка на сервере…"
	case pendingUploadWaitingNetwork:
		return "Ожидание сети для продолжения…"
	default:
		pct := int(u.Progress * 100)
		if pct < 0 {
			pct = 0
		}
		if pct >= 100 {
			return "Обработка на сервере…"
		}
		return fmt.Sprintf("Отправка на сервер… %d%%", pct)
	}
}

func (r *chatMessageRow) applyUploadState(u pendingUpload) {
	if r.uploadID != u.ID {
		return
	}
	title := u.Name
	if title == "" {
		title = "file"
	}
	title += " • " + formatFileSize(u.Size)
	if r.uploadName.Text != title {
		r.uploadName.SetText(title)
	}
	status := uploadCardStatusText(u)
	if r.uploadStatus.Text != status {
		r.uploadStatus.SetText(status)
	}
	progress := u.Progress
	if progress < 0 {
		progress = 0
	}
	if progress > 1 {
		progress = 1
	}
	if r.uploadBar.Value != progress {
		r.uploadBar.SetValue(progress)
	}

	btnText := "Отмена"
	btnDisabled := false
	switch u.State {
	case pendingUploadFailed:
		btnText = "Закрыть"
	case pendingUploadProcessing:
		btnDisabled = true
	}
	textChanged := false
	if r.uploadBtnText != btnText {
		r.uploadBtnText = btnText
		r.uploadCancelBtn.SetText(btnText)
		textChanged = true
	}
	if r.uploadBtnDisabled != btnDisabled {
		r.uploadBtnDisabled = btnDisabled
		if btnDisabled {
			r.uploadCancelBtn.Disable()
		} else {
			r.uploadCancelBtn.Enable()
		}
	}
	if textChanged {
		r.uploadCard.Refresh()
	}
}

func (r *chatMessageRow) updateFileCard(msg ChatMessage) {
	var st fileCardRuntime
	done := false
	if r.app != nil {
		st = r.app.getFileCard(msg.FileID)
		done = st.Done || (r.app.p2p != nil && r.app.p2p.IsComplete(msg.FileID))
		if done && !st.Done && r.app.p2p != nil {
			r.app.updateFileCard(msg.FileID, func(s *fileCardRuntime) {
				s.Done = true
				s.Downloading = false
				s.Progress = 1
				s.SpeedMBps = 0
			})
		}
	}
	st.Done = done
	p2pOnly := st.Meta != nil && st.Meta.P2POnly
	sourceShare := false
	if r.app != nil && r.app.p2p != nil {
		p2pOnly = p2pOnly || r.app.p2p.IsP2POnly(msg.FileID)
		sourceShare = r.app.p2p.IsSourceShare(msg.FileID)
	}

	kind := msg.FileKind
	icon := "📦"
	switch kind {
	case "video":
		icon = "🎬"
	case "image":
		icon = "🖼"
	case "audio":
		icon = "🎵"
	}
	r.fileIcon.SetText(icon)

	// Фоновое превью для видео и изображений. Не пересоздаём canvas.Image, пока
	// ресурс миниатюры остаётся тем же, чтобы не плодить текстуры в кэше Fyne.
	bgChanged := false
	var shadeColor color.NRGBA
	if (kind == "video" || kind == "image") && st.ThumbRes != nil {
		if r.lastThumbRes != st.ThumbRes {
			img := canvas.NewImageFromResource(st.ThumbRes)
			img.FillMode = canvas.ImageFillCover
			r.fileBgLayer.Objects = []fyne.CanvasObject{img}
			r.lastThumbRes = st.ThumbRes
			bgChanged = true
		}
		shadeColor = color.NRGBA{R: 0x10, G: 0x11, B: 0x14, A: 0x8F}
	} else {
		if r.lastThumbRes != nil || len(r.fileBgLayer.Objects) > 0 {
			r.fileBgLayer.Objects = nil
			r.lastThumbRes = nil
			bgChanged = true
		}
		shadeColor = color.NRGBA{R: 0x1E, G: 0x1F, B: 0x23, A: 0x40}
	}
	if bgChanged {
		r.fileBgLayer.Refresh()
	}
	if r.fileShade.FillColor != shadeColor {
		r.fileShade.FillColor = shadeColor
		r.fileShade.Refresh()
	}

	name := msg.FileName
	if st.Meta != nil && st.Meta.Name != "" {
		name = st.Meta.Name
	}
	if name == "" {
		name = "file"
	}
	size := msg.FileSize
	if st.Meta != nil && st.Meta.Size > 0 {
		size = st.Meta.Size
	}
	r.fileName.SetText(name)

	metaText := formatFileSize(size)
	if p2pOnly {
		metaText += "  ·  P2P (без сервера)"
	}
	if st.SeedsLoaded {
		metaText += fmt.Sprintf("  ·  сидов: %d", st.Seeds)
	} else {
		metaText += "  ·  сидов: …"
	}
	r.fileMeta.SetText(metaText)

	progress := 0.0
	switch {
	case st.Downloading:
		progress = st.Progress
		if progress < 0 {
			progress = 0
		}
		if progress > 1 {
			progress = 1
		}
		r.fileStatus.SetText(fmt.Sprintf("Скачивание: %.0f%% (%.1f МБ/с)", progress*100, st.SpeedMBps))
	case done:
		progress = 1
		if sourceShare {
			r.fileStatus.SetText("Раздаётся напрямую (P2P)")
		} else {
			r.fileStatus.SetText("Готово (100%)")
		}
	case st.ErrMsg != "":
		r.fileStatus.SetText("Ошибка: " + st.ErrMsg)
	default:
		if p2pOnly {
			r.fileStatus.SetText("Не скачано (P2P)")
		} else {
			r.fileStatus.SetText("Не скачано")
		}
	}
	r.thinBar.SetValue(progress)

	if done {
		r.fileDlBtn.SetIconAndTip("📂", "Открыть папку")
	} else {
		r.fileDlBtn.SetIconAndTip("⬇", "Скачать")
	}
	r.fileDlBtn.SetDisabled(st.Downloading)

	if kind == "video" || kind == "audio" {
		r.centerBox.Show()
		r.centerPlayBtn.SetText("")
		r.centerPlayBtn.SetIcon(centerPlayIconRes)
	} else {
		r.centerBox.Hide()
	}

	if kind == "video" {
		r.wpMembers.Show()
		wp, active := watchPartyState{}, false
		if r.app != nil {
			wp, active = r.app.getWatchPartySnapshot(msg.FileID)
		}
		if !active {
			r.wpMembers.SetText("Совместный просмотр: не запущен")
			r.wpActionBtn.SetIconAndTip("🍿", "Создать общий просмотр")
			r.wpActionBtn.SetDisabled(false)
			r.wpActionBtn.SetActive(false)
			r.wpLocalBtn.SetActive(false)
			r.wpSrcBtn.SetActive(false)
			r.bottomBtns.Objects = []fyne.CanvasObject{r.wpActionBtn, r.fileDlBtn}
		} else {
			r.wpMembers.SetText(formatWatchPartyCardInfo(wp))
			if !wp.Joined {
				r.wpActionBtn.SetIconAndTip("➕", "Присоединиться к просмотру")
				r.wpActionBtn.SetDisabled(false)
				r.wpActionBtn.SetActive(false)
				r.wpLocalBtn.SetActive(false)
				r.wpSrcBtn.SetActive(false)
				r.bottomBtns.Objects = []fyne.CanvasObject{r.wpActionBtn, r.fileDlBtn}
			} else {
				r.wpActionBtn.SetDisabled(false)
				r.wpActionBtn.SetActive(true)
				r.wpActionBtn.SetIconAndTip("🍿", "Общий просмотр включён (нажмите, чтобы выключить)")
				r.wpLocalBtn.SetActive(strings.TrimSpace(wp.SelectedSource) == "local")
				r.wpSrcBtn.SetActive(strings.TrimSpace(wp.SelectedSource) != "")
				r.bottomBtns.Objects = []fyne.CanvasObject{r.wpActionBtn, r.wpLocalBtn, r.wpSrcBtn, r.fileDlBtn}
				if wp.Playing {
					r.centerPlayBtn.SetText("")
					r.centerPlayBtn.SetIcon(centerPauseIconRes)
				}
			}
		}
	} else {
		r.wpMembers.Hide()
		r.bottomBtns.Objects = []fyne.CanvasObject{r.fileDlBtn}
	}

	r.bottomBtns.Refresh()
}
func (r *chatMessageRow) CreateRenderer() fyne.WidgetRenderer {
	return &chatMessageRowRenderer{
		row:     r,
		objects: []fyne.CanvasObject{r.timeText, r.nickText, r.text, r.fileCard, r.uploadCard},
	}
}

type chatMessageRowRenderer struct {
	row     *chatMessageRow
	objects []fyne.CanvasObject
}

func (r *chatMessageRowRenderer) Layout(size fyne.Size) {
	r.row.layout(size)
}

func (r *chatMessageRow) layout(size fyne.Size) {
	ts := r.timeText.MinSize()
	ns := r.nickText.MinSize()
	firstH := ts.Height
	if ns.Height > firstH {
		firstH = ns.Height
	}

	r.timeText.Resize(ts)
	r.timeText.Move(fyne.NewPos(chatRowPadX, chatRowPadTop+(firstH-ts.Height)/2))

	nickX := chatRowPadX + ts.Width + chatNickGap
	r.nickText.Resize(ns)
	r.nickText.Move(fyne.NewPos(nickX, chatRowPadTop+(firstH-ns.Height)/2))

	msgY := chatRowPadTop + firstH + chatRowLineGap
	msgW := size.Width - 2*chatRowPadX
	if msgW < 0 {
		msgW = 0
	}
	msgH := size.Height - msgY - chatRowPadBottom
	if msgH < 0 {
		msgH = 0
	}
	if r.msg.Kind == "file" {
		r.fileCard.Resize(fyne.NewSize(msgW, msgH))
		r.fileCard.Move(fyne.NewPos(chatRowPadX, msgY))
		return
	}
	if r.msg.Kind == "upload" {
		r.uploadCard.Resize(fyne.NewSize(msgW, msgH))
		r.uploadCard.Move(fyne.NewPos(chatRowPadX, msgY))
		return
	}
	resizeChatWrapLabel(r.text, fyne.NewSize(msgW, msgH))
	r.text.Move(fyne.NewPos(chatRowPadX, msgY))
}

// resizeChatWrapLabel задаёт размер Label с переносом текста. Fyne пропускает
// Layout при неизменном размере, поэтому после пересоздания истёкшего
// рендерера внутренний RichText остаётся с нулевой шириной и считает текст
// однострочным. Кратковременное изменение высоты заставляет выполнить Layout
// с актуальной шириной.
func resizeChatWrapLabel(l *widget.Label, size fyne.Size) {
	if l.Size() == size && size.Width > 0 {
		l.Resize(fyne.NewSize(size.Width, size.Height+0.01))
	}
	l.Resize(size)
}

func (r *chatMessageRowRenderer) MinSize() fyne.Size {
	// Базовая высота шаблона; фактическая высота каждой строки задаётся
	// через List.SetItemHeight в зависимости от ширины чата и длины текста.
	return fyne.NewSize(160, 40)
}

func (r *chatMessageRowRenderer) Refresh() {
	r.row.timeText.Refresh()
	r.row.nickText.Refresh()
	r.row.text.Refresh()
	r.row.fileCard.Refresh()
	r.row.uploadCard.Refresh()
}

func (r *chatMessageRowRenderer) Objects() []fyne.CanvasObject {
	return r.objects
}

func (r *chatMessageRowRenderer) Destroy() {}

// truncateRunes обрезает строку до max символов (runes), добавляя многоточие.
func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max < 1 {
		return ""
	}
	return string(runes[:max-1]) + "…"
}

// formatFileSize форматирует размер файла в удобочитаемом виде.
func formatFileSize(size int64) string {
	if size < 0 {
		size = 0
	}
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d Б", size)
	}
	units := []string{"КБ", "МБ", "ГБ", "ТБ"}
	value := float64(size)
	idx := -1
	for value >= unit && idx < len(units)-1 {
		value /= unit
		idx++
	}
	return fmt.Sprintf("%.1f %s", value, units[idx])
}

// ---------- Тема поля ввода чата ----------

// chatInputTheme перекрашивает поле ввода чата в #383A40.
type chatInputTheme struct {
	fyne.Theme
}

func (t *chatInputTheme) Color(name fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	switch name {
	case theme.ColorNameInputBackground:
		return discordChatInputBg
	case theme.ColorNameInputBorder:
		return color.Transparent
	}
	return t.Theme.Color(name, v)
}

// ---------- Раскладка ленты чата ----------

// chatFeedLayout растягивает список сообщений на всю область и сообщает
// о смене ширины, чтобы пересчитать высоту многострочных строк.
type chatFeedLayout struct {
	onWidth func(float32)
	lastW   *float32
}

func (l chatFeedLayout) Layout(objs []fyne.CanvasObject, size fyne.Size) {
	for _, o := range objs {
		if o == nil {
			continue
		}
		o.Resize(size)
		o.Move(fyne.NewPos(0, 0))
	}
	if l.onWidth != nil && l.lastW != nil && math.Abs(float64(size.Width-*l.lastW)) > 0.5 {
		*l.lastW = size.Width
		l.onWidth(size.Width)
	}
}

func (l chatFeedLayout) MinSize([]fyne.CanvasObject) fyne.Size {
	return fyne.NewSize(140, 120)
}

// ---------- Панель чата ----------

// buildChatPanel строит центральную панель текстового чата:
// шапка с названием канала, виртуализированная лента сообщений и поле ввода.
func (a *App) buildChatPanel() fyne.CanvasObject {
	if a.chatHistory == nil {
		a.chatHistory = make(map[uint32][]ChatMessage)
	}

	// Шапка чата: название текущего канала и разделительная линия снизу.
	a.chatTitle = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	a.chatTitle.SizeName = theme.SizeNameSubHeadingText
	a.chatTitle.Truncation = fyne.TextTruncateEllipsis
	header := container.NewBorder(nil, hLine(discordCardBorder), nil, nil, container.NewPadded(a.chatTitle))

	// Измеритель высоты переносимого текста (не добавляется на экран).
	a.chatMeasurer = newChatTextMeasurer()

	// Виртуализированная лента сообщений текущего канала.
	a.chatList = widget.NewList(
		func() int {
			total := a.pendingUploadCount(a.viewedChannelID)
			if a.chatHistory != nil {
				total += len(a.chatHistory[a.viewedChannelID])
			}
			return total
		},
		func() fyne.CanvasObject {
			return newChatMessageRow(a)
		},
		func(id widget.ListItemID, o fyne.CanvasObject) {
			row, ok := o.(*chatMessageRow)
			if !ok {
				return
			}
			hist := a.chatHistory[a.viewedChannelID]
			if id >= 0 && id < len(hist) {
				row.SetMessage(hist[id])
				return
			}
			if u, ok := a.pendingUploadAt(a.viewedChannelID, id-len(hist)); ok {
				row.SetUpload(u)
			}
		},
	)
	a.chatLastWidth = 0
	feed := container.New(chatFeedLayout{onWidth: a.onChatWidthChanged, lastW: &a.chatLastWidth}, a.chatList)

	// Нижняя панель ввода: компактная заглушка «+», поле ввода и кнопка отправки.
	a.chatPlusBtn = widget.NewButton("+", func() {
		a.showChatAttachMenu()
	})
	a.chatPlusBtn.Importance = widget.LowImportance

	a.chatEntry = newChatInputEntry(a)
	a.chatEntry.SetPlaceHolder(chatInputPlaceholder)
	a.chatEntry.OnSubmitted = func(string) {
		a.sendChatMessage()
	}

	a.chatSendBtn = widget.NewButton("➤", func() {
		a.sendChatMessage()
	})
	a.chatSendBtn.Importance = widget.HighImportance
	a.updateChatInputState()

	inputRow := container.NewBorder(nil, nil, a.chatPlusBtn, a.chatSendBtn, a.chatEntry)
	inputArea := coloredPanel(discordChatInputBg,
		container.NewPadded(container.NewThemeOverride(inputRow, &chatInputTheme{Theme: a.fyneApp.Settings().Theme()})))
	inputWrap := container.NewBorder(hLine(discordCardBorder), nil, nil, nil, inputArea)

	a.updateChatHeader()
	a.recalcChatHeights()

	content := container.NewBorder(header, inputWrap, nil, nil, feed)
	return coloredPanel(discordMainBg, content)
}

// updateChatHeader обновляет заголовок чата по текущему каналу.
func (a *App) updateChatHeader() {
	if a.chatTitle == nil {
		return
	}
	title := "# В сети (общий чат)"
	if a.viewedChannelID != 0 {
		if ch, ok := a.findChannel(a.viewedChannelID); ok && ch.Name != "" {
			title = "# " + ch.Name
		} else {
			title = fmt.Sprintf("# Комната %d", a.viewedChannelID)
		}
	}
	if a.channelLocked[a.viewedChannelID] {
		title += " 🔒"
	}
	if a.chatTitle.Text != title {
		a.chatTitle.SetText(title)
	}
}

// setChatChannel переключает чат на другую комнату (0 — корневое лобби):
// обновляет заголовок, пересчитывает высоты строк, загружает историю
// сообщений с FileServer и прокручивает ленту вниз.
func (a *App) setChatChannel(channelID uint32) {
	if a.viewedChannelID == channelID {
		a.updateChatHeader()
		if a.channelLocked[channelID] {
			a.showChannelPasswordDialog(channelID)
		}
		return
	}
	a.viewedChannelID = channelID
	a.viewedChannelIDAtomic.Store(channelID)
	if a.channelLocked[channelID] {
		delete(a.chatHistory, channelID)
	}
	a.updateChatHeader()
	a.refreshChatList(true)
	a.updateChatInputState()
	a.wakeRoomFeed()
	go a.pollRoomFeedOnce()
	if a.channelLocked[channelID] {
		a.showChannelPasswordDialog(channelID)
	} else {
		go a.loadChannelHistory(channelID)
	}
}

// handleChannelLocked помечает канал как защищённый паролем, скрывает его
// историю и запрашивает пароль, если канал сейчас открыт для просмотра.
// Вызывается в UI-потоке.
func (a *App) handleChannelLocked(channelID uint32) {
	if a.closing.Load() {
		return
	}
	if a.channelLocked == nil {
		a.channelLocked = make(map[uint32]bool)
	}
	a.channelLocked[channelID] = true
	delete(a.chatHistory, channelID)
	if a.p2p != nil {
		a.p2p.ResetMessagesETag(channelID)
	}
	if channelID != a.viewedChannelID {
		return
	}
	a.updateChatHeader()
	a.refreshChatList(false)
	a.showChannelPasswordDialog(channelID)
}

// showChannelPasswordDialog открывает окно ввода пароля защищённого канала.
func (a *App) showChannelPasswordDialog(channelID uint32) {
	a.showChannelPasswordDialogWithError(channelID, "")
}

func (a *App) showChannelPasswordDialogWithError(channelID uint32, errText string) {
	if a.closing.Load() || a.win == nil {
		return
	}
	if a.passwordPromptOpen && a.passwordPromptChannel == channelID {
		return
	}
	a.passwordPromptOpen = true
	a.passwordPromptChannel = channelID

	entry := widget.NewPasswordEntry()
	entry.SetPlaceHolder("Пароль канала")
	content := container.NewVBox(
		widget.NewLabel("Канал защищён паролем. Введите пароль для доступа к истории и файлам."),
		entry,
	)
	if errText != "" {
		lbl := widget.NewLabel(errText)
		lbl.Wrapping = fyne.TextWrapWord
		content.Add(lbl)
	}

	title := "Пароль канала"
	if ch, ok := a.findChannel(channelID); ok && ch.Name != "" {
		title = "Пароль канала «" + ch.Name + "»"
	}

	var dlg *dialog.ConfirmDialog
	entry.OnSubmitted = func(string) {
		if dlg != nil {
			dlg.Confirm()
		}
	}
	dlg = dialog.NewCustomConfirm(title, "Войти", "Отмена", content, func(ok bool) {
		a.passwordPromptOpen = false
		a.passwordPromptChannel = 0
		if !ok || a.closing.Load() {
			if !ok && channelID == a.viewedChannelID {
				a.setStatusNote("Канал защищён паролем", true)
			}
			return
		}
		pass := strings.TrimSpace(entry.Text)
		if pass == "" {
			a.setStatusNote("Ошибка: введите пароль канала", true)
			a.showChannelPasswordDialogWithError(channelID, "Пароль не может быть пустым.")
			return
		}
		a.verifyChannelPassword(channelID, pass)
	}, a.win)
	dlg.Show()
	a.win.Canvas().Focus(entry)
}

// verifyChannelPassword проверяет пароль на FileServer; при успехе сохраняет
// его, добавляет Mumble Access Token и загружает историю канала.
func (a *App) verifyChannelPassword(channelID uint32, pass string) {
	p2p := a.p2p
	if p2p == nil {
		a.setStatusNote("Файловый сервер недоступен", true)
		return
	}
	go func() {
		err := p2p.ValidateChannelPassword(channelID, pass)
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			if err != nil {
				if errors.Is(err, ErrChannelPasswordRequired) {
					a.setStatusNote("Неверный пароль канала", true)
					a.showChannelPasswordDialogWithError(channelID, "Неверный пароль. Попробуйте ещё раз.")
					return
				}
				a.setStatusNote("Ошибка проверки пароля: "+err.Error(), true)
				return
			}
			delete(a.channelLocked, channelID)
			if a.mumble != nil {
				a.mumble.AddAccessToken(pass)
			}
			a.setStatusNote("Доступ к каналу открыт", false)
			if channelID == a.viewedChannelID {
				a.updateChatHeader()
				a.refreshChatList(true)
			}
			go a.loadChannelHistory(channelID)
			a.wakeRoomFeed()
			go a.pollRoomFeedOnce()
		})
	}()
}

// loadChannelHistory загружает историю сообщений канала с FileServer
// и объединяет её с локальной лентой (файлы и свои сообщения не дублируются).
func (a *App) loadChannelHistory(channelID uint32) {
	p2p := a.p2p
	if p2p == nil || a.closing.Load() {
		return
	}
	msgs, err := p2p.FetchMessages(channelID)
	if err != nil {
		if errors.Is(err, ErrChannelPasswordRequired) {
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.handleChannelLocked(channelID)
			})
		}
		return
	}
	if a.closing.Load() {
		return
	}
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		delete(a.channelLocked, channelID)
		a.mergeServerMessages(channelID, msgs)
		if channelID == a.viewedChannelID {
			a.updateChatHeader()
			a.refreshChatList(true)
		}
	})
}

// mergeServerMessages приводит историю канала в соответствие с серверной:
// добавляет новые сообщения, обновляет изменённый текст и метаданные файлов,
// удаляет устаревшие серверные (Synced) сообщения. Локальные сообщения Mumble
// (Synced == false), ещё не подтверждённые сервером, сохраняются.
func (a *App) mergeServerMessages(channelID uint32, serverMsgs []ChatMessage) (changed, added bool) {
	if a.chatHistory == nil {
		a.chatHistory = make(map[uint32][]ChatMessage)
	}
	hist := a.chatHistory[channelID]
	selfNick := a.chatSelfNick()
	byID := make(map[string]int, len(hist))
	fileIdx := make(map[string]int)
	for i := range hist {
		if hist[i].ID != "" {
			byID[hist[i].ID] = i
		}
		if hist[i].Kind == "file" && hist[i].FileID != "" {
			fileIdx[hist[i].FileID] = i
		}
	}
	matched := make([]bool, len(hist))
	findLocalText := func(raw ChatMessage) int {
		for i := len(hist) - 1; i >= 0; i-- {
			if matched[i] {
				continue
			}
			m := hist[i]
			if m.Kind != "text" || m.Synced {
				continue
			}
			if m.Sender == raw.Sender && m.Text == raw.Text && absDuration(m.Time.Sub(raw.Time)) <= 5*time.Second {
				return i
			}
		}
		return -1
	}

	for _, raw := range serverMsgs {
		if raw.Kind == "" {
			raw.Kind = "text"
		}
		if raw.Kind == "video" || raw.Kind == "image" || raw.Kind == "audio" {
			if raw.FileKind == "" {
				raw.FileKind = raw.Kind
			}
			raw.Kind = "file"
		}
		raw.ChannelID = channelID
		if raw.Time.IsZero() {
			raw.Time = time.Now()
		} else {
			raw.Time = raw.Time.Local()
		}
		raw.IsSelf = selfNick != "" && strings.EqualFold(raw.Sender, selfNick)
		raw.Synced = true
		if raw.ID == "" {
			raw.ID = nextChatMessageID()
		}
		if raw.Kind == "file" {
			if raw.FileID == "" {
				continue
			}
			idx, ok := fileIdx[raw.FileID]
			if !ok {
				if idIdx, okID := byID[raw.ID]; okID && !matched[idIdx] {
					idx, ok = idIdx, true
				}
			}
			if ok {
				old := hist[idx]
				if old.ID != raw.ID || old.Sender != raw.Sender || old.Kind != raw.Kind ||
					old.Text != raw.Text || old.FileID != raw.FileID || old.FileKind != raw.FileKind ||
					old.FileSize != raw.FileSize || old.FileName != raw.FileName ||
					!old.Time.Equal(raw.Time) || old.IsSelf != raw.IsSelf || !old.Synced {
					if old.ID != "" && old.ID != raw.ID {
						delete(byID, old.ID)
					}
					hist[idx] = raw
					changed = true
				}
				matched[idx] = true
				fileIdx[raw.FileID] = idx
				if raw.ID != "" {
					byID[raw.ID] = idx
				}
				continue
			}
			hist = append(hist, raw)
			matched = append(matched, true)
			idx = len(hist) - 1
			fileIdx[raw.FileID] = idx
			if raw.ID != "" {
				byID[raw.ID] = idx
			}
			changed, added = true, true
			a.refreshFileSeeds(raw.FileID)
			continue
		}
		if idx, ok := byID[raw.ID]; ok {
			if matched[idx] {
				continue
			}
			old := hist[idx]
			if old.Kind != raw.Kind || old.Sender != raw.Sender || old.Text != raw.Text ||
				!old.Time.Equal(raw.Time) || old.IsSelf != raw.IsSelf || !old.Synced {
				hist[idx] = raw
				changed = true
			}
			matched[idx] = true
			continue
		}
		if idx := findLocalText(raw); idx >= 0 {
			oldID := hist[idx].ID
			hist[idx] = raw
			matched[idx] = true
			if oldID != "" && oldID != raw.ID {
				delete(byID, oldID)
			}
			if raw.ID != "" {
				byID[raw.ID] = idx
			}
			changed = true
			continue
		}
		hist = append(hist, raw)
		matched = append(matched, true)
		if raw.ID != "" {
			byID[raw.ID] = len(hist) - 1
		}
		changed, added = true, true
	}

	// Удаляем серверные текстовые сообщения, которых больше нет на сервере.
	// Файловые карточки удаляются отдельно по полному списку /api/files.
	if len(hist) > 0 {
		kept := hist[:0]
		for i := range hist {
			m := hist[i]
			if !matched[i] && m.Synced && m.Kind != "file" {
				changed = true
				continue
			}
			kept = append(kept, m)
		}
		for i := len(kept); i < len(hist); i++ {
			hist[i] = ChatMessage{}
		}
		hist = kept
	}
	if changed {
		sort.SliceStable(hist, func(i, j int) bool {
			if hist[i].Time.Equal(hist[j].Time) {
				return hist[i].ID < hist[j].ID
			}
			return hist[i].Time.Before(hist[j].Time)
		})
		if len(hist) > chatHistoryLimit {
			trimmed := make([]ChatMessage, chatHistoryLimit)
			copy(trimmed, hist[len(hist)-chatHistoryLimit:])
			hist = trimmed
		}
		a.chatHistory[channelID] = hist
	}
	return changed, added
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// onChatWidthChanged вызывается при изменении ширины ленты чата.
func (a *App) onChatWidthChanged(w float32) {
	if w <= 0 {
		return
	}
	a.chatWidth = w
	a.recalcChatHeights()
	if a.chatList != nil {
		a.chatList.Refresh()
	}
}

// newChatTextMeasurer создаёт измеритель высоты переносимого текста.
// Используется RichText напрямую: Label при истечении кэша рендерера
// пересоздаёт внутренний RichText с нулевой шириной, из-за чего высота
// многострочного сообщения ошибочно становится однострочной.
func newChatTextMeasurer() *widget.RichText {
	m := widget.NewRichText(&widget.TextSegment{
		Style: widget.RichTextStyleInline,
		Text:  "",
	})
	m.Wrapping = fyne.TextWrapWord
	return m
}

// measureChatTextHeight измеряет высоту переносимого текста сообщения
// при заданной ширине (через widget.RichText с Wrapping = TextWrapWord).
func (a *App) measureChatTextHeight(text string, width float32) float32 {
	if width < 40 {
		width = 40
	}
	m := a.chatMeasurer
	if m == nil || len(m.Segments) == 0 {
		return measureChatTextFallback(text, width)
	}
	seg, ok := m.Segments[0].(*widget.TextSegment)
	if !ok {
		return measureChatTextFallback(text, width)
	}
	changed := false
	if seg.Text != text {
		seg.Text = text
		changed = true
	}
	target := fyne.NewSize(width, chatMeasureH)
	if m.Size() != target {
		// Resize пересчитывает переносы с новой шириной и актуальным текстом.
		m.Resize(target)
	} else if changed {
		m.Refresh()
	}
	h := m.MinSize().Height
	if h < 18 {
		h = 18
	}
	return h
}

// measureChatTextFallback используется, только если измеритель ещё не создан.
func measureChatTextFallback(text string, width float32) float32 {
	m := newChatTextMeasurer()
	m.Segments[0].(*widget.TextSegment).Text = text
	m.Resize(fyne.NewSize(width, chatMeasureH))
	h := m.MinSize().Height
	if h < 18 {
		h = 18
	}
	return h
}

// chatRowHeight вычисляет полную высоту строки сообщения для заданной ширины ленты.
func (a *App) chatRowHeight(msg ChatMessage, width float32) float32 {
	timeH := fyne.MeasureText(msg.Time.Format("15:04"), chatTimeTextSize, fyne.TextStyle{}).Height
	nickH := fyne.MeasureText(truncateRunes(msg.Sender, 32), chatNickTextSize, fyne.TextStyle{Bold: true}).Height
	firstH := timeH
	if nickH > firstH {
		firstH = nickH
	}
	if firstH <= 0 {
		firstH = 18
	}

	if msg.Kind == "file" || msg.Kind == "upload" {
		cardH := chatFileCardH
		switch {
		case msg.Kind == "upload":
			cardH = chatUploadCardH
		case msg.FileKind == "video":
			cardH = chatVideoCardH + a.watchPartyCardExtraHeight(msg.FileID)
		case msg.FileKind == "image":
			cardH = chatImageCardH
		case msg.FileKind == "audio":
			cardH = chatAudioCardH
		}
		h := chatRowPadTop + firstH + chatRowLineGap + cardH + chatRowPadBottom
		if h < chatRowMinHeight {
			h = chatRowMinHeight
		}
		return h
	}

	textW := width - 2*chatRowPadX
	textH := a.measureChatTextHeight(msg.Text, textW)
	h := chatRowPadTop + firstH + chatRowLineGap + textH + chatRowPadBottom
	if h < chatRowMinHeight {
		h = chatRowMinHeight
	}
	return h
}

// recalcChatHeights пересчитывает высоту каждой строки текущего канала,
// чтобы многострочный текст не обрезался при любой ширине панели.
func (a *App) recalcChatHeights() {
	if a.chatList == nil {
		return
	}
	hist := a.chatHistory[a.viewedChannelID]
	pending := a.pendingUploadsForChannel(a.viewedChannelID)
	if len(hist) == 0 && len(pending) == 0 {
		return
	}
	width := a.chatWidth
	if width <= 0 {
		if sz := a.chatList.Size(); sz.Width > 0 {
			width = sz.Width
		} else {
			width = 420
		}
	}
	for i := range hist {
		a.chatList.SetItemHeight(i, a.chatRowHeight(hist[i], width))
	}
	offset := len(hist)
	for i := range pending {
		msg := ChatMessage{
			Sender: pending[i].Sender,
			Kind:   "upload",
			Time:   pending[i].Time,
		}
		a.chatList.SetItemHeight(offset+i, a.chatRowHeight(msg, width))
	}
}

// refreshChatList обновляет ленту сообщений и при необходимости прокручивает вниз.
func (a *App) refreshChatList(scrollBottom bool) {
	a.cacheWPRoomVideos()
	if a.chatList == nil {
		return
	}
	a.recalcChatHeights()
	a.chatList.Refresh()
	if scrollBottom {
		a.chatList.ScrollToBottom()
	}
}

// cacheWPRoomVideos сохраняет список видеокарточек открытой комнаты для
// фонового опроса Watch Party (без обращения к UI из фоновых горутин).
func (a *App) cacheWPRoomVideos() {
	hist := a.chatHistory[a.viewedChannelID]
	var videos []ChatMessage
	for _, msg := range hist {
		if msg.Kind == "file" && msg.FileKind == "video" && msg.FileID != "" {
			videos = append(videos, msg)
		}
	}
	a.wpRoomMu.Lock()
	changed := len(a.wpRoomVideos) != len(videos)
	if !changed {
		for i := range videos {
			if a.wpRoomVideos[i].FileID != videos[i].FileID {
				changed = true
				break
			}
		}
	}
	if changed {
		a.wpRoomVideos = videos
	}
	a.wpRoomMu.Unlock()
	if changed {
		a.wakeWatchPartyPoll()
	}
}

// ---------- История и отправка ----------

// appendChatMessage добавляет сообщение в историю его канала,
// оставляя не более chatHistoryLimit последних сообщений.
func (a *App) appendChatMessage(msg ChatMessage) {
	if a.chatHistory == nil {
		a.chatHistory = make(map[uint32][]ChatMessage)
	}
	if msg.Kind == "" {
		msg.Kind = "text"
	}
	hist := append(a.chatHistory[msg.ChannelID], msg)
	if len(hist) > chatHistoryLimit {
		trimmed := make([]ChatMessage, chatHistoryLimit)
		copy(trimmed, hist[len(hist)-chatHistoryLimit:])
		hist = trimmed
	}
	a.chatHistory[msg.ChannelID] = hist
}

// handleChatMessage принимает входящее сообщение (вызывается в UI-потоке через fyne.Do).
func (a *App) handleChatMessage(msg ChatMessage) {
	if msg.Kind == "" {
		msg.Kind = "text"
	}
	if msg.Time.IsZero() {
		msg.Time = time.Now()
	}
	if a.channelLocked[msg.ChannelID] {
		return
	}
	if msg.Kind == "file" && msg.FileID != "" {
		a.updateFileCard(msg.FileID, func(s *fileCardRuntime) {})
		a.refreshFileSeeds(msg.FileID)
	}
	a.appendChatMessage(msg)
	if msg.ChannelID != a.viewedChannelID {
		return
	}
	a.refreshChatList(true)
}

// chatSelfNick возвращает ник текущего пользователя для собственных сообщений.
func (a *App) chatSelfNick() string {
	if a.roster != nil {
		if u, ok := a.roster.Users[a.roster.SelfSession]; ok && u.Name != "" {
			return u.Name
		}
	}
	if n := strings.TrimSpace(a.cfg.Nickname); n != "" {
		return n
	}
	return "Вы"
}

// updateChatInputState включает поле ввода, кнопку отправки и «+» только при
// активном подключении к Mumble.
func (a *App) updateChatInputState() {
	if a.chatEntry == nil || a.chatSendBtn == nil {
		return
	}
	if a.connected {
		a.chatEntry.Enable()
		a.chatSendBtn.Enable()
	} else {
		a.chatEntry.Disable()
		a.chatSendBtn.Disable()
	}
	if a.chatPlusBtn != nil {
		if a.p2p != nil {
			a.chatPlusBtn.Enable()
		} else {
			a.chatPlusBtn.Disable()
		}
	}
}

// sendChatMessage отправляет текст из поля ввода в просматриваемый канал
// (он может отличаться от текущего голосового канала).
func (a *App) sendChatMessage() {
	if a.chatEntry == nil || !a.connected {
		return
	}
	text := strings.TrimSpace(a.chatEntry.Text)
	if text == "" {
		return
	}
	chID := a.viewedChannelID
	if a.channelLocked[chID] {
		a.showChannelPasswordDialog(chID)
		return
	}
	if err := a.mumble.SendChannelMessageTo(chID, text); err != nil {
		a.setStatusNote("Ошибка чата: "+err.Error(), true)
		return
	}
	a.chatEntry.SetText("")
	if strings.HasPrefix(a.statusNote, "Ошибка чата:") {
		a.setStatusNote("", false)
	}

	// Mumble не возвращает отправителю его собственный пакет TextMessage,
	// поэтому сразу добавляем своё сообщение в историю канала.
	msg := ChatMessage{
		ID:        nextChatMessageID(),
		ChannelID: chID,
		Sender:    a.chatSelfNick(),
		Kind:      "text",
		Text:      text,
		Time:      time.Now(),
		IsSelf:    true,
	}
	a.appendChatMessage(msg)
	a.refreshChatList(true)

	// Сохраняем сообщение в истории канала на FileServer.
	if a.p2p != nil {
		saved := msg
		p2p := a.p2p
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			err := p2p.SaveMessage(ctx, saved)
			if a.closing.Load() {
				return
			}
			if err == nil {
				// Сообщение подтверждено сервером: иначе быстрое удаление
				// с другого клиента оставит локальную копию навсегда.
				fyne.Do(func() {
					if a.closing.Load() {
						return
					}
					a.markLocalMessageSynced(saved.ChannelID, saved.ID)
				})
				return
			}
			if errors.Is(err, ErrChannelPasswordRequired) {
				fyne.Do(func() {
					if a.closing.Load() {
						return
					}
					if saved.ChannelID == a.viewedChannelID {
						a.handleChannelLocked(saved.ChannelID)
					}
				})
			}
		}()
	}

	if a.win != nil {
		a.win.Canvas().Focus(a.chatEntry)
	}
}

// ---------- Файлы: состояние карточек, P2P, отправка и скачивание ----------

// syncP2PConfig передаёт P2P-менеджеру адрес и токен FileServer активного сервера.
func (a *App) syncP2PConfig() {
	if a.p2p == nil {
		return
	}
	srv := a.activeServer()
	host := strings.TrimSpace(srv.MediaMTXIP)
	if host == "" {
		host = strings.TrimSpace(a.cfg.MediaMTXIP)
	}
	if host == "" {
		host = "127.0.0.1"
	}
	a.p2p.SetServer(mediaHostOnly(host), srv.FileServerPort, srv.FileServerToken)
	a.p2p.SetDownloadLimitKBps(a.cfg.DownloadLimitKBps)
	a.p2p.SetUploadLimitKBps(a.cfg.UploadLimitKBps)
	a.p2p.SetNetworkOptions(a.cfg.P2PFixedPort, a.cfg.P2PUPnP)
	a.wakeRoomFeed()
}

// ---------- Карточки исходящих загрузок ----------

func (a *App) pendingUploadCount(channelID uint32) int {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	if len(a.pendingUploads) == 0 {
		return 0
	}
	count := 0
	for _, p := range a.pendingUploads {
		if p != nil && p.ChannelID == channelID {
			count++
		}
	}
	return count
}

func (a *App) pendingUploadsForChannel(channelID uint32) []pendingUpload {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	if len(a.pendingUploads) == 0 {
		return nil
	}
	list := make([]pendingUpload, 0, len(a.pendingUploads))
	for _, p := range a.pendingUploads {
		if p != nil && p.ChannelID == channelID {
			list = append(list, *p)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Seq < list[j].Seq })
	return list
}

func (a *App) pendingUploadAt(channelID uint32, idx int) (pendingUpload, bool) {
	if idx < 0 {
		return pendingUpload{}, false
	}
	list := a.pendingUploadsForChannel(channelID)
	if idx >= len(list) {
		return pendingUpload{}, false
	}
	return list[idx], true
}

func (a *App) addPendingUpload(p *pendingUpload) {
	if p == nil {
		return
	}
	a.pendingMu.Lock()
	if a.pendingUploads == nil {
		a.pendingUploads = make(map[string]*pendingUpload)
	}
	if p.Seq == 0 {
		p.Seq = a.pendingUploadSeq.Add(1)
	}
	a.pendingUploads[p.ID] = p
	a.pendingMu.Unlock()
}

func (a *App) updatePendingUploadProgress(id string, progress float64) {
	if progress < 0 {
		progress = 0
	}
	if progress > 1 {
		progress = 1
	}
	a.pendingMu.Lock()
	p := a.pendingUploads[id]
	if p == nil {
		a.pendingMu.Unlock()
		return
	}
	p.Progress = progress
	snapshot := *p
	a.pendingMu.Unlock()
	if row := a.pendingRows[id]; row != nil {
		row.updateUploadProgress(snapshot)
	}
}

func (a *App) markPendingUploadProcessing(id string) {
	a.pendingMu.Lock()
	p := a.pendingUploads[id]
	if p == nil {
		a.pendingMu.Unlock()
		return
	}
	p.State = pendingUploadProcessing
	p.Progress = 1
	snapshot := *p
	a.pendingMu.Unlock()
	if row := a.pendingRows[id]; row != nil {
		row.updateUploadProgress(snapshot)
	}
}

func (a *App) setPendingUploadFileID(id, fileID string) {
	a.pendingMu.Lock()
	if p := a.pendingUploads[id]; p != nil {
		p.FileID = fileID
	}
	a.pendingMu.Unlock()
}

func (a *App) setPendingUploadError(id, errMsg string) {
	a.pendingMu.Lock()
	p := a.pendingUploads[id]
	if p == nil {
		a.pendingMu.Unlock()
		return
	}
	p.State = pendingUploadFailed
	p.ErrMsg = errMsg
	snapshot := *p
	tempPath := pendingUploadTempPath(p)
	a.pendingMu.Unlock()
	removeTempUploadFile(tempPath)
	if row := a.pendingRows[id]; row != nil {
		row.updateUploadProgress(snapshot)
	}
}

func (a *App) setPendingUploadWaitingNetwork(id string) {
	a.pendingMu.Lock()
	p := a.pendingUploads[id]
	if p == nil {
		a.pendingMu.Unlock()
		return
	}
	p.State = pendingUploadWaitingNetwork
	p.ErrMsg = ""
	snapshot := *p
	a.pendingMu.Unlock()
	if row := a.pendingRows[id]; row != nil {
		row.updateUploadProgress(snapshot)
	}
}

func (a *App) cleanupPendingRow(id string) {
	if a.pendingRows == nil {
		return
	}
	if row := a.pendingRows[id]; row != nil {
		row.unbindUpload()
	}
	delete(a.pendingRows, id)
}

// pendingUploadTempPath возвращает путь временного файла вставки для удаления.
// Вызывается под a.pendingMu.
func pendingUploadTempPath(p *pendingUpload) string {
	if p == nil || !p.TempFile {
		return ""
	}
	return p.LocalPath
}

func removeTempUploadFile(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}

func (a *App) removePendingUpload(id string) bool {
	a.pendingMu.Lock()
	p, ok := a.pendingUploads[id]
	if ok {
		delete(a.pendingUploads, id)
	}
	tempPath := pendingUploadTempPath(p)
	a.pendingMu.Unlock()
	if ok {
		removeTempUploadFile(tempPath)
		a.cleanupPendingRow(id)
	}
	return ok
}

// onPendingUploadAction обрабатывает кнопку «Отмена» / «Закрыть» на карточке.
func (a *App) onPendingUploadAction(id string) {
	if id == "" {
		return
	}
	a.pendingMu.Lock()
	p := a.pendingUploads[id]
	if p == nil {
		a.pendingMu.Unlock()
		return
	}
	state := p.State
	cancel := p.cancel
	if state == pendingUploadProcessing {
		a.pendingMu.Unlock()
		return
	}
	delete(a.pendingUploads, id)
	tempPath := pendingUploadTempPath(p)
	a.pendingMu.Unlock()

	if cancel != nil {
		cancel()
	}
	removeTempUploadFile(tempPath)
	a.cleanupPendingRow(id)
	a.refreshChatList(false)
}

func (a *App) cancelPendingUploads() {
	a.pendingMu.Lock()
	uploads := a.pendingUploads
	a.pendingUploads = nil
	a.pendingMu.Unlock()
	var tempPaths []string
	for _, p := range uploads {
		if p == nil {
			continue
		}
		if path := pendingUploadTempPath(p); path != "" {
			tempPaths = append(tempPaths, path)
		}
		if p.cancel != nil {
			p.cancel()
		}
	}
	for _, path := range tempPaths {
		removeTempUploadFile(path)
	}
}

func (a *App) hasPendingUploadFileID(channelID uint32, fileID string) bool {
	if fileID == "" {
		return false
	}
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	for _, p := range a.pendingUploads {
		if p != nil && p.ChannelID == channelID && p.FileID == fileID {
			return true
		}
	}
	return false
}

func (a *App) getFileCard(id string) fileCardRuntime {
	a.fileMu.Lock()
	defer a.fileMu.Unlock()
	if st := a.fileCards[id]; st != nil {
		return *st
	}
	return fileCardRuntime{}
}

func (a *App) updateFileCard(id string, fn func(*fileCardRuntime)) {
	if id == "" {
		return
	}
	a.fileMu.Lock()
	if a.fileCards == nil {
		a.fileCards = make(map[string]*fileCardRuntime)
	}
	st := a.fileCards[id]
	if st == nil {
		st = &fileCardRuntime{}
		a.fileCards[id] = st
	}
	fn(st)
	a.fileMu.Unlock()
}

// refreshFileSeeds запрашивает у FileServer актуальное число сидов файла.
// Повторные вызовы для того же файла, пока предыдущий запрос ещё выполняется,
// игнорируются — не плодим лишние HTTP-запросы и горутины.
func (a *App) refreshFileSeeds(id string) {
	id = strings.TrimSpace(id)
	if a.p2p == nil || id == "" || a.closing.Load() {
		return
	}
	a.fileSeedMu.Lock()
	if a.fileSeedInFlight == nil {
		a.fileSeedInFlight = make(map[string]bool)
	}
	if a.fileSeedInFlight[id] {
		a.fileSeedMu.Unlock()
		return
	}
	a.fileSeedInFlight[id] = true
	a.fileSeedMu.Unlock()

	go func() {
		defer func() {
			a.fileSeedMu.Lock()
			delete(a.fileSeedInFlight, id)
			a.fileSeedMu.Unlock()
		}()
		meta, seeds, err := a.p2p.FetchMeta(id)
		if err != nil {
			return
		}
		// После upload/download наш announce мог ещё не дойти до сервера.
		if len(seeds) == 0 {
			time.Sleep(400 * time.Millisecond)
			if a.closing.Load() {
				return
			}
			if m2, s2, err2 := a.p2p.FetchMeta(id); err2 == nil {
				meta, seeds = m2, s2
			}
		}
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			prevCard := a.getFileCard(id)
			a.updateFileCard(id, func(s *fileCardRuntime) {
				s.Seeds = len(seeds)
				s.SeedsLoaded = true
				m := meta
				s.Meta = &m
			})
			if !prevCard.SeedsLoaded || prevCard.Seeds != len(seeds) {
				a.refreshChatList(false)
			}
			stCard := a.getFileCard(id)
			thumbKind := fileKindForName(meta.Name)
			if (thumbKind == "video" || thumbKind == "image") && stCard.ThumbRes == nil && !stCard.ThumbTried {
				a.updateFileCard(id, func(s *fileCardRuntime) { s.ThumbTried = true })
				go func(fid string) {
					for attempt := 0; attempt < 5; attempt++ {
						if a.closing.Load() {
							return
						}
						if attempt > 0 {
							time.Sleep(700 * time.Millisecond)
						}
						if data, err := a.p2p.FetchThumb(fid); err == nil && len(data) > 0 {
							res := fyne.NewStaticResource(fid+"_thumb.jpg", data)
							fyne.Do(func() {
								if a.closing.Load() {
									return
								}
								thumbChanged := false
								a.updateFileCard(fid, func(s *fileCardRuntime) {
									if s.ThumbRes != res {
										s.ThumbRes = res
										thumbChanged = true
									}
								})
								if thumbChanged {
									a.refreshChatList(false)
								}
							})
							return
						}
					}
					a.updateFileCard(fid, func(s *fileCardRuntime) { s.ThumbTried = false })
				}(id)
			}
		})
	}()
}

// fileSeedsLoop раз в 20 секунд обновляет число сидов у файлов открытого чата.
func (a *App) fileSeedsLoop() {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.refreshCurrentChatFileSeeds()
		})
	}
}

func (a *App) refreshCurrentChatFileSeeds() {
	if a.p2p == nil {
		return
	}
	hist := a.chatHistory[a.viewedChannelID]
	seen := make(map[string]bool)
	count := 0
	for i := len(hist) - 1; i >= 0 && count < 20; i-- {
		msg := hist[i]
		if msg.Kind != "file" || msg.FileID == "" || seen[msg.FileID] {
			continue
		}
		seen[msg.FileID] = true
		count++
		a.refreshFileSeeds(msg.FileID)
	}
}

// roomFeedLoop опрашивает ленту файлов открытой комнаты на FileServer
// и добавляет новые карточки в чат в хронологическом порядке.
// В простое (нет подключения) тикер не крутится: цикл спит до пробуждения.
func (a *App) roomFeedLoop() {
	const interval = 1800 * time.Millisecond
	var ticker *time.Ticker
	var tick <-chan time.Time
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		if a.closing.Load() {
			return
		}
		if !a.roomFeedActive() {
			if ticker != nil {
				ticker.Stop()
				ticker = nil
				tick = nil
			}
			select {
			case <-a.done:
				return
			case <-a.roomFeedWake:
			}
			continue
		}
		if ticker == nil {
			ticker = time.NewTicker(interval)
			tick = ticker.C
		}
		select {
		case <-a.done:
			return
		case <-a.roomFeedWake:
		case <-tick:
			if a.closing.Load() {
				return
			}
			a.pollRoomFeedOnce()
		}
	}
}

func (a *App) pollRoomFeedOnce() {
	if a.p2p == nil || a.closing.Load() {
		return
	}
	chID := a.viewedChannelIDAtomic.Load()
	fetchStart := time.Now()
	files, err := a.p2p.FetchFiles(chID)
	if err != nil {
		if errors.Is(err, ErrChannelPasswordRequired) && !a.closing.Load() {
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				if chID == a.viewedChannelIDAtomic.Load() && !a.channelLocked[chID] {
					a.handleChannelLocked(chID)
				}
			})
		}
		return
	}
	if a.closing.Load() {
		return
	}
	msgs, msgsChanged, msgErr := a.p2p.FetchMessagesIfChanged(chID)
	if msgErr != nil && errors.Is(msgErr, ErrChannelPasswordRequired) {
		if !a.closing.Load() {
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				if chID == a.viewedChannelIDAtomic.Load() && !a.channelLocked[chID] {
					a.handleChannelLocked(chID)
				}
			})
		}
		return
	}
	if msgErr != nil {
		msgsChanged = false
		msgs = nil
	}
	if a.closing.Load() {
		return
	}
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		if a.channelLocked[chID] {
			delete(a.channelLocked, chID)
			if chID == a.viewedChannelID {
				a.updateChatHeader()
			}
			go a.loadChannelHistory(chID)
		}
		a.mergeFeedFiles(chID, files, fetchStart.Add(-fileFeedPruneGrace))
		if msgsChanged {
			msgChanged, added := a.mergeServerMessages(chID, msgs)
			if msgChanged && chID == a.viewedChannelID {
				a.refreshChatList(added)
			}
		}
	})
}

// mergeFeedFiles объединяет файлы комнаты с историей чата: обновляет карточки
// по FileID и вставляет новые так, чтобы текст и файлы шли по времени.
// Если pruneBefore не нулевой, это полный снимок /api/files: отсутствующие на
// сервере файлы старше pruneBefore удаляются из ленты и локального состояния.
// Возвращает true, если лента текущего канала была обновлена.
func (a *App) mergeFeedFiles(channelID uint32, files []FileMeta, pruneBefore time.Time) bool {
	if a.chatHistory == nil {
		a.chatHistory = make(map[uint32][]ChatMessage)
	}
	hist := a.chatHistory[channelID]
	selfNick := a.chatSelfNick()
	changed := false
	added := false

	var removedFileIDs []string
	if !pruneBefore.IsZero() {
		present := make(map[string]bool, len(files))
		for i := range files {
			if files[i].ID != "" {
				present[files[i].ID] = true
			}
		}
		kept := hist[:0]
		for i := range hist {
			m := hist[i]
			if m.Kind == "file" && m.Synced && m.FileID != "" && !present[m.FileID] {
				// Не удаляем только что появившийся файл: снимок /api/files
				// мог быть получен до завершения его загрузки.
				if !m.Time.IsZero() && m.Time.After(pruneBefore) {
					kept = append(kept, m)
					continue
				}
				removedFileIDs = append(removedFileIDs, m.FileID)
				changed = true
				continue
			}
			kept = append(kept, m)
		}
		for i := len(kept); i < len(hist); i++ {
			hist[i] = ChatMessage{}
		}
		hist = kept

		// Очищаем осиротевшие карточки файлов этого канала.
		a.fileMu.Lock()
		var orphanCards []string
		for id, st := range a.fileCards {
			if id == "" || present[id] || st == nil || st.Meta == nil {
				continue
			}
			if st.Meta.ChannelID != channelID {
				continue
			}
			if !st.Meta.CreatedAt.IsZero() && st.Meta.CreatedAt.After(pruneBefore) {
				continue
			}
			orphanCards = append(orphanCards, id)
		}
		for _, id := range orphanCards {
			delete(a.fileCards, id)
		}
		a.fileMu.Unlock()
	}

	existing := make(map[string]int)
	for i := range hist {
		if hist[i].Kind == "file" && hist[i].FileID != "" {
			existing[hist[i].FileID] = i
		}
	}

	for i := range files {
		meta := files[i]
		if meta.ID == "" {
			continue
		}
		// Пока идёт подготовка превью, временная карточка ещё видна в ленте —
		// не дублируем её стандартной карточкой раньше времени.
		if a.hasPendingUploadFileID(channelID, meta.ID) {
			continue
		}
		if meta.ChannelID == 0 && channelID != 0 {
			meta.ChannelID = channelID
		}
		if meta.CreatedAt.IsZero() {
			meta.CreatedAt = time.Now().UTC()
		}
		sender := strings.TrimSpace(meta.Sender)
		if sender == "" {
			sender = "Пользователь"
		}
		when := meta.CreatedAt.Local()
		kind := fileKindForName(meta.Name)

		a.updateFileCard(meta.ID, func(s *fileCardRuntime) {
			if s.Meta == nil {
				m := meta
				s.Meta = &m
				return
			}
			if s.Meta.Name == "" {
				s.Meta.Name = meta.Name
			}
			if s.Meta.Size == 0 {
				s.Meta.Size = meta.Size
			}
			if s.Meta.ChannelID == 0 {
				s.Meta.ChannelID = meta.ChannelID
			}
			if s.Meta.Sender == "" {
				s.Meta.Sender = meta.Sender
			}
			if s.Meta.CreatedAt.IsZero() {
				s.Meta.CreatedAt = meta.CreatedAt
			}
			if meta.P2POnly {
				s.Meta.P2POnly = true
			}
		})

		if idx, ok := existing[meta.ID]; ok {
			old := hist[idx]
			isSelf := old.IsSelf || (selfNick != "" && strings.EqualFold(sender, selfNick))
			if old.Sender != sender || old.FileKind != kind || old.FileSize != meta.Size ||
				old.FileName != meta.Name || !old.Time.Equal(when) || old.IsSelf != isSelf || !old.Synced {
				old.Sender = sender
				old.IsSelf = isSelf
				old.FileKind = kind
				old.FileSize = meta.Size
				old.FileName = meta.Name
				old.Time = when
				old.Synced = true
				hist[idx] = old
				changed = true
			}
			continue
		}

		hist = append(hist, ChatMessage{
			ID:        nextChatMessageID(),
			ChannelID: channelID,
			Sender:    sender,
			Kind:      "file",
			Time:      when,
			IsSelf:    selfNick != "" && strings.EqualFold(sender, selfNick),
			Synced:    true,
			FileID:    meta.ID,
			FileKind:  kind,
			FileSize:  meta.Size,
			FileName:  meta.Name,
		})
		existing[meta.ID] = len(hist) - 1
		added = true
		changed = true
		a.refreshFileSeeds(meta.ID)
	}

	for _, id := range removedFileIDs {
		a.removeLocalFile(id)
	}

	if changed {
		sort.SliceStable(hist, func(i, j int) bool {
			if hist[i].Time.Equal(hist[j].Time) {
				return hist[i].ID < hist[j].ID
			}
			return hist[i].Time.Before(hist[j].Time)
		})
		if len(hist) > chatHistoryLimit {
			trimmed := make([]ChatMessage, chatHistoryLimit)
			copy(trimmed, hist[len(hist)-chatHistoryLimit:])
			hist = trimmed
		}
		a.chatHistory[channelID] = hist
	}
	if channelID == a.viewedChannelID {
		if added {
			a.refreshChatList(true)
			return true
		}
		if changed {
			a.refreshChatList(false)
			return true
		}
	}
	return false
}

// chooseAndUploadFile открывает системный диалог выбора файла для отправки.
func (a *App) chooseAndUploadFile() {
	if a.p2p == nil {
		a.setStatusNote("Файловый сервер недоступен", true)
		return
	}
	a.showFileOpenDialog(func(rc fyne.URIReadCloser, err error) {
		if err != nil {
			dialog.ShowError(err, a.win)
			return
		}
		if rc == nil {
			return
		}
		path := localPathFromURI(rc.URI())
		_ = rc.Close()
		if path == "" {
			return
		}
		a.startFileUpload(path)
	})
}

// chooseAndShareFileP2P открывает диалог выбора локального видео или аудио,
// которое будет раздаваться напрямую по P2P без загрузки байт на сервер.
func (a *App) chooseAndShareFileP2P() {
	if a.p2p == nil {
		a.setStatusNote("Файловый сервер недоступен", true)
		return
	}
	a.showFileOpenDialog(func(rc fyne.URIReadCloser, err error) {
		if err != nil {
			dialog.ShowError(err, a.win)
			return
		}
		if rc == nil {
			return
		}
		path := localPathFromURI(rc.URI())
		_ = rc.Close()
		if path == "" {
			return
		}
		a.startP2PShare(path)
	})
}

// showChatAttachMenu показывает меню вложений: обычная отправка на сервер
// или P2P-раздача локального видео без загрузки.
func (a *App) showChatAttachMenu() {
	if a == nil || a.win == nil {
		return
	}
	items := []*fyne.MenuItem{
		fyne.NewMenuItem("📎 Отправить файл", func() {
			a.chooseAndUploadFile()
		}),
		fyne.NewMenuItem("🎬 Поделиться видео/аудио по P2P (без загрузки)", func() {
			a.chooseAndShareFileP2P()
		}),
	}
	pos := fyne.NewPos(16, 16)
	if a.chatPlusBtn != nil && a.fyneApp != nil {
		origin := a.fyneApp.Driver().AbsolutePositionForObject(a.chatPlusBtn)
		pos = fyne.NewPos(origin.X, origin.Y)
	}
	widget.ShowPopUpMenuAtPosition(fyne.NewMenu("", items...), a.win.Canvas(), pos)
}

func localPathFromURI(uri fyne.URI) string {
	if uri == nil {
		return ""
	}
	p := uri.Path()
	if p == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		if strings.HasPrefix(p, "/") && len(p) >= 3 && p[2] == ':' {
			p = p[1:]
		}
		p = filepath.FromSlash(p)
	}
	return p
}

// startFileUpload запускает фоновую отправку выбранного файла на FileServer.
// Сразу добавляет в ленту канала карточку отправки с прогрессом и отменой.
func (a *App) startFileUpload(localPath string) {
	a.startFileUploadToChannel(localPath, a.viewedChannelID, false)
}

// startFileUploadToChannel запускает отправку файла в указанный канал.
// tempFile отмечает временный файл вставки из буфера — он удаляется после
// завершения, отмены или ошибки отправки.
func (a *App) startFileUploadToChannel(localPath string, chID uint32, tempFile bool) {
	if a.p2p == nil {
		if tempFile {
			removeTempUploadFile(localPath)
		}
		return
	}
	if a.channelLocked[chID] {
		if tempFile {
			removeTempUploadFile(localPath)
		}
		if chID == a.viewedChannelID {
			a.showChannelPasswordDialog(chID)
		}
		return
	}
	info, err := os.Stat(localPath)
	if err != nil {
		if tempFile {
			removeTempUploadFile(localPath)
		}
		if !a.closing.Load() && a.win != nil {
			dialog.ShowError(err, a.win)
		}
		return
	}
	if info.IsDir() {
		if tempFile {
			removeTempUploadFile(localPath)
		}
		if !a.closing.Load() && a.win != nil {
			dialog.ShowInformation("Файл", "Нельзя отправить папку — выберите файл.", a.win)
		}
		return
	}
	a.enqueueFileUpload(localPath, chID, tempFile, info)
}

// startP2PShare запускает P2P-раздачу локального файла в текущем канале.
func (a *App) startP2PShare(localPath string) {
	a.startP2PShareToChannel(localPath, a.viewedChannelID, false)
}

// startP2PShareToChannel запускает P2P-раздачу файла без загрузки на сервер.
func (a *App) startP2PShareToChannel(localPath string, chID uint32, tempFile bool) {
	if a.p2p == nil {
		if tempFile {
			removeTempUploadFile(localPath)
		}
		return
	}
	if a.channelLocked[chID] {
		if tempFile {
			removeTempUploadFile(localPath)
		}
		if chID == a.viewedChannelID {
			a.showChannelPasswordDialog(chID)
		}
		return
	}
	info, err := os.Stat(localPath)
	if err != nil {
		if tempFile {
			removeTempUploadFile(localPath)
		}
		if !a.closing.Load() && a.win != nil {
			dialog.ShowError(err, a.win)
		}
		return
	}
	if info.IsDir() {
		if tempFile {
			removeTempUploadFile(localPath)
		}
		if !a.closing.Load() && a.win != nil {
			dialog.ShowInformation("Файл", "Нельзя поделиться папкой — выберите файл.", a.win)
		}
		return
	}
	a.enqueueP2PShare(localPath, chID, tempFile, info)
}

// enqueueFileUpload создаёт карточку отправки и запускает фоновую загрузку.
// Вызывается из UI-потока после проверки файла.
func (a *App) enqueueFileUpload(localPath string, chID uint32, tempFile bool, info os.FileInfo) {
	a.enqueueFileUploadMode(localPath, chID, tempFile, info, false)
}

// enqueueP2PShare создаёт карточку P2P-раздачи и запускает подготовку метаданных.
func (a *App) enqueueP2PShare(localPath string, chID uint32, tempFile bool, info os.FileInfo) {
	a.enqueueFileUploadMode(localPath, chID, tempFile, info, true)
}

func (a *App) enqueueFileUploadMode(localPath string, chID uint32, tempFile bool, info os.FileInfo, p2pOnly bool) {
	name := filepath.Base(localPath)
	sender := a.chatSelfNick()
	ctx, cancel := context.WithCancel(context.Background())
	uploadID := nextChatMessageID()
	a.addPendingUpload(&pendingUpload{
		ID:        uploadID,
		ChannelID: chID,
		Sender:    sender,
		Name:      name,
		Size:      info.Size(),
		LocalPath: localPath,
		TempFile:  tempFile,
		P2POnly:   p2pOnly,
		Time:      time.Now(),
		State:     pendingUploadSending,
		cancel:    cancel,
	})
	a.refreshChatList(true)

	go a.runPendingUploadAttempt(uploadID, localPath, chID, sender, ctx, cancel, p2pOnly)
}

// runPendingUploadAttempt выполняет одну попытку отправки файла для карточки.
// При сетевой ошибке карточка переводится в ожидание сети и сохраняется.
func (a *App) runPendingUploadAttempt(uploadID, localPath string, chID uint32, sender string, ctx context.Context, cancel context.CancelFunc, p2pOnly bool) {
	defer cancel()
	onProgress := func(sent, total int64) {
		progress := 0.0
		if total > 0 {
			progress = float64(sent) / float64(total)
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
			a.updatePendingUploadProgress(uploadID, progress)
		})
	}
	var (
		meta      *FileMeta
		uploadErr error
	)
	if p2pOnly {
		meta, uploadErr = a.p2p.ShareFile(ctx, localPath, chID, sender, onProgress)
	} else {
		meta, uploadErr = a.p2p.UploadFile(ctx, localPath, chID, sender, onProgress)
	}
	if uploadErr != nil {
		if a.closing.Load() {
			return
		}
		if errors.Is(uploadErr, context.Canceled) || errors.Is(uploadErr, context.DeadlineExceeded) {
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				if a.removePendingUpload(uploadID) {
					a.refreshChatList(false)
				}
			})
			return
		}
		if errors.Is(uploadErr, ErrChannelPasswordRequired) {
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				if a.removePendingUpload(uploadID) && chID == a.viewedChannelID {
					a.handleChannelLocked(chID)
				}
			})
			return
		}
		if isNetworkUnavailableError(uploadErr) {
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.setPendingUploadWaitingNetwork(uploadID)
			})
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.setPendingUploadError(uploadID, uploadErr.Error())
		})
		return
	}
	if a.closing.Load() {
		return
	}
	if meta == nil {
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.setPendingUploadError(uploadID, "сервер не вернул метаданные файла")
		})
		return
	}
	kind := fileKindForName(meta.Name)
	if kind == "video" || kind == "image" {
		a.setPendingUploadFileID(uploadID, meta.ID)
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.markPendingUploadProcessing(uploadID)
		})
		if kind == "video" {
			a.p2p.GenerateAndUploadThumb(ctx, meta.ID, localPath)
		} else {
			a.p2p.GenerateAndUploadImageThumb(ctx, meta.ID, localPath)
		}
	}
	if a.closing.Load() {
		return
	}
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		a.finishPendingUpload(uploadID, meta, chID, sender)
	})
}

// resumeWaitingUploads перезапускает исходящие отправки, ожидавшие сеть.
// Вызывается в UI-потоке при восстановлении подключения.
func (a *App) resumeWaitingUploads() {
	if a == nil || a.closing.Load() || a.p2p == nil {
		return
	}
	type resumedUpload struct {
		row     pendingUpload
		id      string
		path    string
		chID    uint32
		sender  string
		p2pOnly bool
		ctx     context.Context
		cancel  context.CancelFunc
	}
	var tasks []resumedUpload
	a.pendingMu.Lock()
	for id, p := range a.pendingUploads {
		if p == nil || p.State != pendingUploadWaitingNetwork {
			continue
		}
		if strings.TrimSpace(p.LocalPath) == "" {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		p.cancel = cancel
		p.State = pendingUploadSending
		p.Progress = 0
		p.ErrMsg = ""
		tasks = append(tasks, resumedUpload{
			row:     *p,
			id:      id,
			path:    p.LocalPath,
			chID:    p.ChannelID,
			sender:  p.Sender,
			p2pOnly: p.P2POnly,
			ctx:     ctx,
			cancel:  cancel,
		})
	}
	a.pendingMu.Unlock()
	for _, t := range tasks {
		if row := a.pendingRows[t.id]; row != nil {
			row.updateUploadProgress(t.row)
		}
	}
	for _, t := range tasks {
		go a.runPendingUploadAttempt(t.id, t.path, t.chID, t.sender, t.ctx, t.cancel, t.p2pOnly)
	}
}

// finishPendingUpload убирает временную карточку отправки и добавляет в ленту
// стандартную карточку файла/видео (после отправки превью для видео и картинок).
func (a *App) finishPendingUpload(uploadID string, meta *FileMeta, chID uint32, sender string) {
	removed := a.removePendingUpload(uploadID)
	if meta == nil {
		if removed && chID == a.viewedChannelID {
			a.refreshChatList(false)
		}
		return
	}
	if meta.ChannelID == 0 {
		meta.ChannelID = chID
	}
	if strings.TrimSpace(meta.Sender) == "" {
		meta.Sender = sender
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = time.Now().UTC()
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
	refreshed := a.mergeFeedFiles(chID, []FileMeta{*meta}, time.Time{})
	a.refreshFileSeeds(meta.ID)
	if removed && chID == a.viewedChannelID && !refreshed {
		a.refreshChatList(true)
	}
	if chID == a.viewedChannelID && a.win != nil && a.chatEntry != nil {
		a.win.Canvas().Focus(a.chatEntry)
	}

	// Сохраняем сообщение о файле/видео в истории канала на FileServer.
	if a.p2p != nil {
		kind := fileKindForName(meta.Name)
		fileMsg := ChatMessage{
			ID:        nextChatMessageID(),
			ChannelID: chID,
			Sender:    meta.Sender,
			Kind:      "file",
			Time:      meta.CreatedAt,
			FileID:    meta.ID,
			FileKind:  kind,
			FileSize:  meta.Size,
			FileName:  meta.Name,
		}
		p2p := a.p2p
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if err := p2p.SaveMessage(ctx, fileMsg); err != nil && errors.Is(err, ErrChannelPasswordRequired) {
				if a.closing.Load() {
					return
				}
				fyne.Do(func() {
					if a.closing.Load() {
						return
					}
					if fileMsg.ChannelID == a.viewedChannelID {
						a.handleChannelLocked(fileMsg.ChannelID)
					}
				})
			}
		}()
	}
}

// onFileCardDownload — клик по кнопке «⬇ Скачать» / «📂 Открыть папку».
func (a *App) onFileCardDownload(msg ChatMessage) {
	done := a.getFileCard(msg.FileID).Done || (a.p2p != nil && a.p2p.IsComplete(msg.FileID))
	if done {
		if a.p2p != nil && a.p2p.IsSourceShare(msg.FileID) {
			path := a.p2p.LocalPathByIDName(msg.FileID, msg.FileName)
			if _, err := os.Stat(path); err == nil {
				if err := exec.Command("explorer.exe", "/select,"+path).Start(); err != nil {
					dialog.ShowError(fmt.Errorf("Не удалось открыть папку: %w", err), a.win)
				}
				return
			}
		}
		a.openDownloadsFolder()
		return
	}
	a.startFileDownload(msg, false)
}

// onFileCardWatch — клик по кнопке «▶ Смотреть/Слушать» (видео, аудио и картинки).
func (a *App) onFileCardWatch(msg ChatMessage) {
	if msg.FileKind != "video" && msg.FileKind != "image" && msg.FileKind != "audio" {
		return
	}
	done := a.getFileCard(msg.FileID).Done || (a.p2p != nil && a.p2p.IsComplete(msg.FileID))
	if done {
		a.openDownloadedFile(msg)
		return
	}
	if msg.FileKind == "audio" {
		if !a.ensureDependencies(false, true, "Прослушивание аудио", func() { a.onFileCardWatch(msg) }) {
			return
		}
		a.startFileDownload(msg, false)
		a.openStreamingMedia(msg)
		return
	}
	if msg.FileKind == "video" && a.videoWatchMode() == VideoWatchModeStream {
		if !a.ensureDependencies(false, true, "Просмотр видео", func() { a.onFileCardWatch(msg) }) {
			return
		}
		a.startFileDownload(msg, false)
		a.openStreamingMedia(msg)
		return
	}
	a.startFileDownload(msg, true)
}

// openStreamingMedia запускает mpv, который читает недокачанный файл через
// локальный HTTP-сервер по мере поступления чанков.
func (a *App) openStreamingMedia(msg ChatMessage) {
	if a.p2p == nil {
		return
	}
	name := msg.FileName
	if st := a.getFileCard(msg.FileID); st.Meta != nil && st.Meta.Name != "" {
		name = st.Meta.Name
	}
	fallback := "video"
	titlePrefix := "Видео: "
	if msg.FileKind == "audio" {
		fallback = "audio"
		titlePrefix = "Аудио: "
	}
	if strings.TrimSpace(name) == "" {
		name = fallback
	}
	streamURL, release, err := a.p2p.OpenStream(msg.FileID, name)
	if err != nil {
		dialog.ShowError(fmt.Errorf("Не удалось открыть поток: %w", err), a.win)
		return
	}
	a.launchSoloMPV(titlePrefix+filepath.Base(name), streamURL, release)
}

// launchSoloMPV запускает одиночное окно mpv (локальный файл или поток).
// release вызывается при закрытии окна или замене плеера.
func (a *App) launchSoloMPV(title, target string, release func()) {
	mpvPath, err := getBinaryPath("mpv.exe")
	if err != nil {
		if release != nil {
			release()
		}
		dialog.ShowError(err, a.win)
		return
	}
	mpvArgs := []string{
		"--force-window=yes",
		"--keep-open=yes",
		"--osc=yes",
		"--title=" + title,
	}
	if geom := strings.TrimSpace(a.cfg.StreamWindowGeometry); isValidStreamGeometry(geom) {
		mpvArgs = append(mpvArgs, "--geometry="+geom)
	}
	mpvArgs = append(mpvArgs, target)
	cmd := exec.Command(mpvPath, mpvArgs...)
	a.stopAllVideoPlayers("")
	if err := cmd.Start(); err != nil {
		if release != nil {
			release()
		}
		dialog.ShowError(fmt.Errorf("Не удалось запустить mpv: %w", err), a.win)
		return
	}
	a.wpMu.Lock()
	a.soloMPVCmd = cmd
	a.soloStreamStop = release
	a.wpMu.Unlock()
	geomDone := make(chan struct{})
	go watchMPVWindowGeometry(cmd.Process.Pid, geomDone, a.queueStreamWindowGeometry)
	go func(proc *exec.Cmd) {
		_ = proc.Wait()
		close(geomDone)
		a.wpMu.Lock()
		wasActive := a.soloMPVCmd == proc
		var stop func()
		if wasActive {
			a.soloMPVCmd = nil
			stop = a.soloStreamStop
			a.soloStreamStop = nil
		}
		a.wpMu.Unlock()
		if stop != nil {
			stop()
		}
		if wasActive {
			a.flushStreamWindowGeometry()
		}
	}(cmd)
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
				a.updateDownloadsButton()
			})
		})

		if err != nil {
			if a.closing.Load() {
				return
			}
			paused := errors.Is(err, ErrDownloadPaused) || errors.Is(err, ErrDownloadRemoved)
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.updateFileCard(id, func(s *fileCardRuntime) {
					s.Downloading = false
					if paused {
						s.ErrMsg = ""
					} else {
						s.ErrMsg = err.Error()
					}
					s.OpenWhenDone = false
				})
				a.refreshChatList(false)
				a.refreshFileSeeds(id)
				a.updateDownloadsButton()
				if !paused {
					dialog.ShowError(fmt.Errorf("Не удалось скачать «%s»: %w", msg.FileName, err), a.win)
				}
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
			a.refreshFileSeeds(id)
			a.updateDownloadsButton()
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

// openDownloadedFile открывает скачанный файл: видео и аудио — через mpv.exe,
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

	if msg.FileKind == "audio" {
		if !a.ensureDependencies(false, true, "Прослушивание аудио", func() { a.openDownloadedFile(msg) }) {
			return
		}
		a.launchSoloMPV("Аудио: "+filepath.Base(path), path, nil)
		return
	}
	if msg.FileKind == "video" {
		if !a.ensureDependencies(false, true, "Просмотр видео", func() { a.openDownloadedFile(msg) }) {
			return
		}
	}

	if msg.FileKind == "image" {
		cmd := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", path)
		a.stopAllVideoPlayers("")
		if err := cmd.Start(); err != nil {
			dialog.ShowError(fmt.Errorf("Не удалось открыть изображение: %w", err), a.win)
			return
		}
		a.wpMu.Lock()
		a.soloMPVCmd = cmd
		a.wpMu.Unlock()
		go func(proc *exec.Cmd) {
			_ = proc.Wait()
			a.wpMu.Lock()
			if a.soloMPVCmd == proc {
				a.soloMPVCmd = nil
			}
			a.wpMu.Unlock()
		}(cmd)
		return
	}

	a.launchSoloMPV("Видео: "+filepath.Base(path), path, nil)
}
