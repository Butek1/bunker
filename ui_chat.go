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
	"fyne.io/fyne/v2/layout"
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
	chatVideoCardH   float32 = 232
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

// chatMessageRow — строка ленты чата: время (15:04) и жирный ник отправителя
// в первой строке, переносимый текст сообщения или карточка файла — ниже.
type chatMessageRow struct {
	widget.BaseWidget

	app      *App
	msg      ChatMessage
	timeText *canvas.Text
	nickText *canvas.Text
	text     *widget.Label

	// Карточка файла/видео.
	fileCard     *fyne.Container
	fileIcon     *widget.Label
	fileThumb    *canvas.Image
	fileLead     *fyne.Container
	fileName     *widget.Label
	fileMeta     *widget.Label
	fileStatus   *widget.Label
	fileProgress *widget.ProgressBar
	fileDlBtn    *widget.Button
	fileWatchBtn *widget.Button
	fileBtns     *fyne.Container

	wpBox       *fyne.Container
	wpTitle     *widget.Label
	wpMembers   *widget.Label
	wpActionBtn *widget.Button
	wpPlayBtn   *widget.Button
	wpBtns      *fyne.Container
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

	// Компактная тёмная карточка файла.
	r.fileIcon = widget.NewLabelWithStyle("📦", fyne.TextAlignCenter, fyne.TextStyle{})
	r.fileIcon.SizeName = theme.SizeNameHeadingText

	r.fileName = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	r.fileName.Truncation = fyne.TextTruncateEllipsis

	r.fileMeta = widget.NewLabel("")
	r.fileMeta.SizeName = theme.SizeNameCaptionText
	r.fileMeta.Importance = widget.LowImportance
	r.fileMeta.Truncation = fyne.TextTruncateEllipsis

	r.fileStatus = widget.NewLabel("Не скачано")
	r.fileStatus.SizeName = theme.SizeNameCaptionText
	r.fileStatus.Truncation = fyne.TextTruncateEllipsis

	r.fileProgress = widget.NewProgressBar()
	r.fileProgress.Min = 0
	r.fileProgress.Max = 1

	r.fileDlBtn = widget.NewButton("⬇ Скачать", func() {
		if r.app != nil {
			r.app.onFileCardDownload(r.msg)
		}
	})
	r.fileDlBtn.Importance = widget.MediumImportance

	r.fileWatchBtn = widget.NewButton("▶ Смотреть", func() {
		if r.app != nil {
			r.app.onFileCardWatch(r.msg)
		}
	})
	r.fileWatchBtn.Importance = widget.HighImportance

	r.fileBtns = container.NewGridWithColumns(2, r.fileDlBtn, r.fileWatchBtn)

	r.fileThumb = canvas.NewImageFromResource(nil)
	r.fileThumb.FillMode = canvas.ImageFillContain
	r.fileThumb.SetMinSize(fyne.NewSize(116, 66))
	r.fileThumb.Hide()
	r.fileLead = container.NewStack(container.NewCenter(r.fileIcon), r.fileThumb)
	top := container.NewBorder(nil, nil, r.fileLead, nil,
		container.NewVBox(r.fileName, r.fileMeta))
	r.wpTitle = widget.NewLabelWithStyle("Совместный просмотр", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	r.wpTitle.SizeName = theme.SizeNameCaptionText
	r.wpMembers = widget.NewLabel("Синхронный просмотр через mpv")
	r.wpMembers.SizeName = theme.SizeNameCaptionText
	r.wpMembers.Importance = widget.LowImportance
	r.wpMembers.Truncation = fyne.TextTruncateEllipsis
	r.wpActionBtn = widget.NewButton("Создать общий просмотр", func() {
		if r.app == nil {
			return
		}
		if st, ok := r.app.getWatchPartySnapshot(r.msg.FileID); ok && st.Active {
			r.app.onWatchPartyJoin(r.msg)
		} else {
			r.app.onWatchPartyCreate(r.msg)
		}
	})
	r.wpActionBtn.Importance = widget.MediumImportance
	r.wpPlayBtn = widget.NewButton("Старт для всех", func() {
		if r.app != nil {
			r.app.onWatchPartyTogglePlay(r.msg)
		}
	})
	r.wpPlayBtn.Importance = widget.SuccessImportance
	r.wpBtns = container.NewGridWithColumns(1, r.wpActionBtn)
	r.wpBox = container.NewVBox(hLine(discordCardBorder), r.wpTitle, r.wpMembers, r.wpBtns)
	r.wpBox.Hide()
	body := container.NewVBox(top, r.fileStatus, r.fileProgress, r.fileBtns, r.wpBox)

	bg := canvas.NewRectangle(color.NRGBA{R: 0x23, G: 0x24, B: 0x28, A: 0xFF})
	bg.CornerRadius = 8
	bg.StrokeColor = discordCardBorder
	bg.StrokeWidth = 1
	r.fileCard = container.NewStack(bg, container.NewPadded(body))
	r.fileCard.Hide()

	r.ExtendBaseWidget(r)
	return r
}

// SetMessage заполняет строку данными сообщения.
func (r *chatMessageRow) SetMessage(msg ChatMessage) {
	r.msg = msg
	r.timeText.Text = msg.Time.Format("15:04")
	r.nickText.Text = truncateRunes(msg.Sender, 32)
	if msg.IsSelf {
		r.nickText.Color = discordBlurple
	} else {
		r.nickText.Color = discordText
	}
	if msg.Kind == "file" {
		r.text.Hide()
		r.fileCard.Show()
		r.updateFileCard(msg)
	} else {
		r.fileCard.Hide()
		r.text.Show()
		r.text.SetText(msg.Text)
	}
	r.timeText.Refresh()
	r.nickText.Refresh()
	r.Refresh()
}

// updateFileCard обновляет содержимое карточки файла по текущему состоянию.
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

	kind := msg.FileKind
	icon := "📦"
	switch kind {
	case "video":
		icon = "🎬"
	case "image":
		icon = "🖼"
	}
	r.fileIcon.SetText(icon)
	if kind == "video" && st.ThumbRes != nil {
		img := canvas.NewImageFromResource(st.ThumbRes)
		img.FillMode = canvas.ImageFillContain
		img.SetMinSize(fyne.NewSize(116, 66))
		r.fileLead.Objects = []fyne.CanvasObject{img}
		r.fileLead.Refresh()
	} else {
		r.fileLead.Objects = []fyne.CanvasObject{container.NewCenter(r.fileIcon)}
		r.fileLead.Refresh()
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
		r.fileStatus.SetText("Готово (100%)")
	case st.ErrMsg != "":
		r.fileStatus.SetText("Ошибка: " + st.ErrMsg)
	default:
		r.fileStatus.SetText("Не скачано")
	}
	r.fileProgress.SetValue(progress)

	if done {
		r.fileDlBtn.SetText("📂 Открыть папку")
	} else {
		r.fileDlBtn.SetText("⬇ Скачать")
	}
	if st.Downloading {
		r.fileDlBtn.Disable()
	} else {
		r.fileDlBtn.Enable()
	}

	showWatch := kind == "video" || kind == "image"
	if showWatch {
		if st.Downloading {
			r.fileWatchBtn.SetText("⏳ Загрузка…")
			r.fileWatchBtn.Disable()
		} else {
			r.fileWatchBtn.SetText("▶ Смотреть")
			r.fileWatchBtn.Enable()
		}
		r.fileWatchBtn.Show()
		r.fileBtns.Layout = layout.NewGridLayoutWithColumns(2)
		r.fileBtns.Objects = []fyne.CanvasObject{r.fileDlBtn, r.fileWatchBtn}
	} else {
		r.fileWatchBtn.Hide()
		r.fileBtns.Layout = layout.NewGridLayoutWithColumns(1)
		r.fileBtns.Objects = []fyne.CanvasObject{r.fileDlBtn}
	}
	if kind == "video" {
		r.wpBox.Show()
		wp, active := watchPartyState{}, false
		if r.app != nil {
			wp, active = r.app.getWatchPartySnapshot(msg.FileID)
		}
		if !active {
			r.wpTitle.SetText("Совместный просмотр")
			r.wpMembers.SetText("Синхронный просмотр через mpv")
			r.wpActionBtn.SetText("Создать общий просмотр")
			r.wpActionBtn.Importance = widget.MediumImportance
			r.wpActionBtn.Enable()
			r.wpPlayBtn.Hide()
			r.wpBtns.Layout = layout.NewGridLayoutWithColumns(1)
			r.wpBtns.Objects = []fyne.CanvasObject{r.wpActionBtn}
		} else {
			stTxt := "пауза"
			if wp.Playing {
				stTxt = "идёт показ"
			}
			r.wpTitle.SetText(fmt.Sprintf("Общий просмотр (%s) - %s", wp.Host, stTxt))
			r.wpMembers.SetText("Зрители: " + formatWatchPartyMembers(wp.Members))
			if !wp.Joined {
				r.wpActionBtn.SetText("Присоединиться")
				r.wpActionBtn.Importance = widget.HighImportance
				r.wpActionBtn.Enable()
				r.wpPlayBtn.Hide()
				r.wpBtns.Layout = layout.NewGridLayoutWithColumns(1)
				r.wpBtns.Objects = []fyne.CanvasObject{r.wpActionBtn}
			} else {
				r.wpActionBtn.SetText("Вы в просмотре")
				r.wpActionBtn.Importance = widget.LowImportance
				r.wpActionBtn.Disable()
				if wp.Playing {
					r.wpPlayBtn.SetText("Пауза для всех")
					r.wpPlayBtn.Importance = widget.WarningImportance
				} else {
					r.wpPlayBtn.SetText("Старт для всех")
					r.wpPlayBtn.Importance = widget.SuccessImportance
				}
				if done {
					r.wpPlayBtn.Enable()
				} else {
					r.wpPlayBtn.SetText("Ждём 100%...")
					r.wpPlayBtn.Disable()
				}
				r.wpPlayBtn.Show()
				r.wpBtns.Layout = layout.NewGridLayoutWithColumns(2)
				r.wpBtns.Objects = []fyne.CanvasObject{r.wpActionBtn, r.wpPlayBtn}
			}
		}
		r.wpActionBtn.Refresh()
		r.wpPlayBtn.Refresh()
		r.wpBtns.Refresh()
	} else {
		r.wpBox.Hide()
	}
	r.fileBtns.Refresh()
	r.fileDlBtn.Refresh()
	r.fileWatchBtn.Refresh()
	r.fileProgress.Refresh()
}

func (r *chatMessageRow) CreateRenderer() fyne.WidgetRenderer {
	return &chatMessageRowRenderer{
		row:     r,
		objects: []fyne.CanvasObject{r.timeText, r.nickText, r.text, r.fileCard},
	}
}

type chatMessageRowRenderer struct {
	row     *chatMessageRow
	objects []fyne.CanvasObject
}

func (r *chatMessageRowRenderer) Layout(size fyne.Size) {
	ts := r.row.timeText.MinSize()
	ns := r.row.nickText.MinSize()
	firstH := ts.Height
	if ns.Height > firstH {
		firstH = ns.Height
	}

	r.row.timeText.Resize(ts)
	r.row.timeText.Move(fyne.NewPos(chatRowPadX, chatRowPadTop+(firstH-ts.Height)/2))

	nickX := chatRowPadX + ts.Width + chatNickGap
	r.row.nickText.Resize(ns)
	r.row.nickText.Move(fyne.NewPos(nickX, chatRowPadTop+(firstH-ns.Height)/2))

	msgY := chatRowPadTop + firstH + chatRowLineGap
	msgW := size.Width - 2*chatRowPadX
	if msgW < 0 {
		msgW = 0
	}
	msgH := size.Height - msgY - chatRowPadBottom
	if msgH < 0 {
		msgH = 0
	}
	if r.row.msg.Kind == "file" {
		r.row.fileCard.Resize(fyne.NewSize(msgW, msgH))
		r.row.fileCard.Move(fyne.NewPos(chatRowPadX, msgY))
		return
	}
	r.row.text.Resize(fyne.NewSize(msgW, msgH))
	r.row.text.Move(fyne.NewPos(chatRowPadX, msgY))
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
	a.chatMeasurer = widget.NewLabel("")
	a.chatMeasurer.Wrapping = fyne.TextWrapWord

	// Виртуализированная лента сообщений текущего канала.
	a.chatList = widget.NewList(
		func() int {
			if a.chatHistory == nil {
				return 0
			}
			return len(a.chatHistory[a.chatChannelID])
		},
		func() fyne.CanvasObject {
			return newChatMessageRow(a)
		},
		func(id widget.ListItemID, o fyne.CanvasObject) {
			row, ok := o.(*chatMessageRow)
			if !ok {
				return
			}
			hist := a.chatHistory[a.chatChannelID]
			if id < 0 || id >= len(hist) {
				return
			}
			row.SetMessage(hist[id])
		},
	)
	a.chatLastWidth = 0
	feed := container.New(chatFeedLayout{onWidth: a.onChatWidthChanged, lastW: &a.chatLastWidth}, a.chatList)

	// Нижняя панель ввода: компактная заглушка «+», поле ввода и кнопка отправки.
	a.chatPlusBtn = widget.NewButton("+", func() {
		a.chooseAndUploadFile()
	})
	a.chatPlusBtn.Importance = widget.LowImportance

	a.chatEntry = widget.NewEntry()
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
	if a.chatChannelID != 0 {
		if ch, ok := a.findChannel(a.chatChannelID); ok && ch.Name != "" {
			title = "# " + ch.Name
		} else {
			title = fmt.Sprintf("# Комната %d", a.chatChannelID)
		}
	}
	if a.chatTitle.Text != title {
		a.chatTitle.SetText(title)
	}
}

// setChatChannel переключает чат на другую комнату (0 — корневое лобби):
// обновляет заголовок, пересчитывает высоты строк и прокручивает ленту вниз.
func (a *App) setChatChannel(channelID uint32) {
	if a.chatChannelID == channelID {
		a.updateChatHeader()
		return
	}
	a.chatChannelID = channelID
	a.updateChatHeader()
	a.refreshChatList(true)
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

// measureChatTextHeight измеряет высоту переносимого текста сообщения
// при заданной ширине (через реальный widget.Label с Wrapping = TextWrapWord).
func (a *App) measureChatTextHeight(text string, width float32) float32 {
	if a.chatMeasurer == nil {
		return fyne.MeasureText(text, theme.TextSize(), fyne.TextStyle{}).Height
	}
	if width < 40 {
		width = 40
	}
	a.chatMeasurer.SetText(text)
	a.chatMeasurer.Resize(fyne.NewSize(width, 10))
	h := a.chatMeasurer.MinSize().Height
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

	if msg.Kind == "file" {
		cardH := chatFileCardH
		if msg.FileKind == "video" {
			cardH = chatVideoCardH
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
	hist := a.chatHistory[a.chatChannelID]
	if len(hist) == 0 {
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
}

// refreshChatList обновляет ленту сообщений и при необходимости прокручивает вниз.
func (a *App) refreshChatList(scrollBottom bool) {
	if a.chatList == nil {
		return
	}
	a.recalcChatHeights()
	a.chatList.Refresh()
	if scrollBottom {
		a.chatList.ScrollToBottom()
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
	if msg.Kind == "file" && msg.FileID != "" {
		a.updateFileCard(msg.FileID, func(s *fileCardRuntime) {})
		go a.refreshFileSeeds(msg.FileID)
	}
	a.appendChatMessage(msg)
	if msg.ChannelID != a.chatChannelID {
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
		if a.chatPlusBtn != nil {
			a.chatPlusBtn.Enable()
		}
	} else {
		a.chatEntry.Disable()
		a.chatSendBtn.Disable()
		if a.chatPlusBtn != nil {
			a.chatPlusBtn.Disable()
		}
	}
}

// sendChatMessage отправляет текст из поля ввода в текущий канал пользователя.
func (a *App) sendChatMessage() {
	if a.chatEntry == nil || !a.connected {
		return
	}
	text := strings.TrimSpace(a.chatEntry.Text)
	if text == "" {
		return
	}
	if err := a.mumble.SendChannelMessage(text); err != nil {
		a.setStatusNote("Ошибка чата: "+err.Error(), true)
		return
	}
	a.chatEntry.SetText("")
	if strings.HasPrefix(a.statusNote, "Ошибка чата:") {
		a.setStatusNote("", false)
	}

	// Mumble не возвращает отправителю его собственный пакет TextMessage,
	// поэтому сразу добавляем своё сообщение в историю текущего канала.
	_, chID, _, _ := a.mumble.SelfInfo()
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
	if a.chatChannelID != chID {
		a.setChatChannel(chID)
	} else {
		a.refreshChatList(true)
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
	a.p2p.SetServer(normalizeMediaIP(host), srv.FileServerPort, srv.FileServerToken)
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
func (a *App) refreshFileSeeds(id string) {
	if a.p2p == nil || strings.TrimSpace(id) == "" {
		return
	}
	go func() {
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
			a.updateFileCard(id, func(s *fileCardRuntime) {
				s.Seeds = len(seeds)
				s.SeedsLoaded = true
				m := meta
				s.Meta = &m
			})
			stCard := a.getFileCard(id)
			if stCard.ThumbRes == nil && !stCard.ThumbTried {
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
								a.updateFileCard(fid, func(s *fileCardRuntime) { s.ThumbRes = res })
								a.refreshChatList(false)
							})
							return
						}
					}
					a.updateFileCard(fid, func(s *fileCardRuntime) { s.ThumbTried = false })
				}(id)
			}
			a.refreshChatList(false)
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
	hist := a.chatHistory[a.chatChannelID]
	seen := make(map[string]bool)
	count := 0
	for i := len(hist) - 1; i >= 0 && count < 20; i-- {
		msg := hist[i]
		if msg.Kind != "file" || msg.FileID == "" || seen[msg.FileID] {
			continue
		}
		seen[msg.FileID] = true
		count++
		go a.refreshFileSeeds(msg.FileID)
	}
}

// chooseAndUploadFile открывает системный диалог выбора файла для отправки.
func (a *App) chooseAndUploadFile() {
	if !a.connected {
		a.setStatusNote("Для отправки файла подключитесь к серверу", true)
		return
	}
	dialog.ShowFileOpen(func(rc fyne.URIReadCloser, err error) {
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
	}, a.win)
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
func (a *App) startFileUpload(localPath string) {
	if a.p2p == nil {
		return
	}
	info, err := os.Stat(localPath)
	if err != nil {
		dialog.ShowError(err, a.win)
		return
	}
	if info.IsDir() {
		dialog.ShowInformation("Файл", "Нельзя отправить папку — выберите файл.", a.win)
		return
	}
	name := filepath.Base(localPath)
	a.setStatusNote(fmt.Sprintf("Загрузка «%s»: 0%%", name), false)

	go func() {
		meta, uploadErr := a.p2p.UploadFile(context.Background(), localPath, func(sent, total int64) {
			pct := 0.0
			if total > 0 {
				pct = float64(sent) / float64(total) * 100
			}
			if pct > 100 {
				pct = 100
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.setStatusNote(fmt.Sprintf("Загрузка «%s»: %.0f%%", name, pct), false)
			})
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
	if !a.getFileCard(meta.ID).ThumbTried {
		a.updateFileCard(meta.ID, func(s *fileCardRuntime) { s.ThumbTried = true })
		go func(fid string) {
			if data, err := a.p2p.FetchThumb(fid); err == nil && len(data) > 0 && !a.closing.Load() {
				res := fyne.NewStaticResource(fid+"_thumb.jpg", data)
				fyne.Do(func() {
					if a.closing.Load() {
						return
					}
					a.updateFileCard(fid, func(s *fileCardRuntime) { s.ThumbRes = res })
					a.refreshChatList(false)
				})
			}
		}(meta.ID)
	}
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
