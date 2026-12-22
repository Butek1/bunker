package main

import (
	"fmt"
	"image/color"
	"math"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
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
	chatTimeTextSize float32 = 12
	chatNickTextSize float32 = 14
	chatNickGap      float32 = 8
)

// ---------- Строка сообщения чата ----------

// chatMessageRow — строка ленты чата: время (15:04) и жирный ник отправителя
// в первой строке, переносимый текст сообщения — ниже.
type chatMessageRow struct {
	widget.BaseWidget

	timeText *canvas.Text
	nickText *canvas.Text
	text     *widget.Label
}

func newChatMessageRow() *chatMessageRow {
	r := &chatMessageRow{
		timeText: canvas.NewText("", discordMutedText),
		nickText: canvas.NewText("", discordText),
	}
	r.timeText.TextSize = chatTimeTextSize
	r.nickText.TextSize = chatNickTextSize
	r.nickText.TextStyle = fyne.TextStyle{Bold: true}

	r.text = widget.NewLabel("")
	r.text.Wrapping = fyne.TextWrapWord

	r.ExtendBaseWidget(r)
	return r
}

// SetMessage заполняет строку данными сообщения.
func (r *chatMessageRow) SetMessage(msg ChatMessage) {
	r.timeText.Text = msg.Time.Format("15:04")
	r.nickText.Text = truncateRunes(msg.Sender, 32)
	if msg.IsSelf {
		r.nickText.Color = discordBlurple
	} else {
		r.nickText.Color = discordText
	}
	r.text.SetText(msg.Text)
	r.timeText.Refresh()
	r.nickText.Refresh()
	r.Refresh()
}

func (r *chatMessageRow) CreateRenderer() fyne.WidgetRenderer {
	return &chatMessageRowRenderer{
		row:     r,
		objects: []fyne.CanvasObject{r.timeText, r.nickText, r.text},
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
			return newChatMessageRow()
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
	a.chatPlusBtn = widget.NewButton("+", func() {})
	a.chatPlusBtn.Importance = widget.LowImportance
	a.chatPlusBtn.Disable()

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
	textW := width - 2*chatRowPadX
	textH := a.measureChatTextHeight(msg.Text, textW)

	timeH := fyne.MeasureText(msg.Time.Format("15:04"), chatTimeTextSize, fyne.TextStyle{}).Height
	nickH := fyne.MeasureText(truncateRunes(msg.Sender, 32), chatNickTextSize, fyne.TextStyle{Bold: true}).Height
	firstH := timeH
	if nickH > firstH {
		firstH = nickH
	}
	if firstH <= 0 {
		firstH = 18
	}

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

// updateChatInputState включает поле ввода и кнопку отправки только при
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
