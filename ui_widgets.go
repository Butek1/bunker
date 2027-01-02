package main

import (
	"image/color"
	"strings"
	"unicode"
	"unicode/utf8"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

// Цвета Discord-темы.
var (
	discordServersBg  = color.NRGBA{R: 0x1E, G: 0x1F, B: 0x22, A: 0xFF}
	discordChannelsBg = color.NRGBA{R: 0x2B, G: 0x2D, B: 0x31, A: 0xFF}
	discordUserBg     = color.NRGBA{R: 0x23, G: 0x24, B: 0x28, A: 0xFF}
	discordMainBg     = color.NRGBA{R: 0x31, G: 0x33, B: 0x38, A: 0xFF}
	discordBlurple    = color.NRGBA{R: 0x58, G: 0x65, B: 0xF2, A: 0xFF}
	discordGreen      = color.NRGBA{R: 0x23, G: 0xA5, B: 0x5A, A: 0xFF}
	discordDND        = color.NRGBA{R: 0xF2, G: 0x3F, B: 0x43, A: 0xFF}
	discordSpeaking   = color.NRGBA{R: 0x43, G: 0xB5, B: 0x81, A: 0xFF}
	discordRed        = color.NRGBA{R: 0xDA, G: 0x37, B: 0x3C, A: 0xFF}
	discordIconBg     = color.NRGBA{R: 0x4E, G: 0x50, B: 0x58, A: 0xFF}
	discordMutedText  = color.NRGBA{R: 0x94, G: 0x9B, B: 0xA4, A: 0xFF}
	discordOfflineDot = color.NRGBA{R: 0x80, G: 0x84, B: 0x8E, A: 0xFF}
	discordText       = color.NRGBA{R: 0xF2, G: 0xF3, B: 0xF5, A: 0xFF}
	discordCardBorder = color.NRGBA{R: 0x3F, G: 0x41, B: 0x47, A: 0xFF}
	discordInputBg    = color.NRGBA{R: 0x1E, G: 0x1F, B: 0x22, A: 0xFF}
	discordHover      = color.NRGBA{R: 0x35, G: 0x37, B: 0x3C, A: 0xFF}
	discordSelected   = color.NRGBA{R: 0x40, G: 0x42, B: 0x49, A: 0xFF}
	discordDisabledBg = color.NRGBA{R: 0x3A, G: 0x3C, B: 0x42, A: 0xFF}
	discordYellow     = color.NRGBA{R: 0xF0, G: 0xB2, B: 0x32, A: 0xFF}
)

// discordTheme — тёмная тема Discord на базе theme.DarkTheme().
type discordTheme struct {
	fyne.Theme
}

func (t *discordTheme) Color(name fyne.ThemeColorName, v fyne.ThemeVariant) color.Color {
	switch name {
	case theme.ColorNameBackground:
		return discordMainBg
	case theme.ColorNameForeground:
		return discordText
	case theme.ColorNameButton:
		return discordIconBg
	case theme.ColorNameDisabledButton:
		return discordDisabledBg
	case theme.ColorNameDisabled:
		return discordMutedText
	case theme.ColorNamePrimary:
		return discordBlurple
	case theme.ColorNameForegroundOnPrimary:
		return color.White
	case theme.ColorNameError:
		return discordRed
	case theme.ColorNameForegroundOnError:
		return color.White
	case theme.ColorNameSuccess:
		return discordSpeaking
	case theme.ColorNameForegroundOnSuccess:
		return color.White
	case theme.ColorNameWarning:
		return discordYellow
	case theme.ColorNameHover:
		return discordHover
	case theme.ColorNameSelection:
		return discordSelected
	case theme.ColorNameInputBackground:
		return discordInputBg
	case theme.ColorNameInputBorder:
		return color.NRGBA{R: 0x11, G: 0x12, B: 0x14, A: 0xFF}
	case theme.ColorNamePlaceHolder:
		return discordMutedText
	case theme.ColorNameMenuBackground:
		return discordServersBg
	case theme.ColorNameSeparator:
		return discordCardBorder
	case theme.ColorNameScrollBar:
		return color.NRGBA{R: 0x1A, G: 0x1B, B: 0x1E, A: 0xFF}
	case theme.ColorNameScrollBarBackground:
		return color.Transparent
	case theme.ColorNameFocus:
		return color.NRGBA{R: 0x58, G: 0x65, B: 0xF2, A: 0x66}
	case theme.ColorNamePressed:
		return color.NRGBA{R: 0x58, G: 0x65, B: 0xF2, A: 0x55}
	}
	return t.Theme.Color(name, v)
}

// fixedWidthLayout задаёт единственному объекту фиксированную ширину и полную высоту.
type fixedWidthLayout struct {
	width float32
}

func (l fixedWidthLayout) Layout(objs []fyne.CanvasObject, size fyne.Size) {
	for _, o := range objs {
		o.Resize(fyne.NewSize(l.width, size.Height))
		o.Move(fyne.NewPos(0, 0))
	}
}

func (l fixedWidthLayout) MinSize(objs []fyne.CanvasObject) fyne.Size {
	var h float32
	for _, o := range objs {
		if m := o.MinSize(); m.Height > h {
			h = m.Height
		}
	}
	return fyne.NewSize(l.width, h)
}

// tapArea — прозрачная кликабельная обёртка над произвольным содержимым.
// Используется для кликабельного блока профиля и строк дерева.
type tapArea struct {
	widget.BaseWidget

	content fyne.CanvasObject
	onTap   func(*fyne.PointEvent)
	onSec   func(*fyne.PointEvent)
}

func newTapArea(content fyne.CanvasObject, onTap, onSec func(*fyne.PointEvent)) *tapArea {
	t := &tapArea{content: content, onTap: onTap, onSec: onSec}
	t.ExtendBaseWidget(t)
	return t
}

func (t *tapArea) Tapped(e *fyne.PointEvent) {
	if t.onTap != nil {
		t.onTap(e)
	}
}

func (t *tapArea) TappedSecondary(e *fyne.PointEvent) {
	if t.onSec != nil {
		t.onSec(e)
	}
}

func (t *tapArea) Cursor() desktop.Cursor {
	return desktop.PointerCursor
}

func (t *tapArea) CreateRenderer() fyne.WidgetRenderer {
	return &tapAreaRenderer{area: t, objects: []fyne.CanvasObject{t.content}}
}

type tapAreaRenderer struct {
	area    *tapArea
	objects []fyne.CanvasObject
}

func (r *tapAreaRenderer) Layout(size fyne.Size) {
	r.area.content.Resize(size)
	r.area.content.Move(fyne.NewPos(0, 0))
}

func (r *tapAreaRenderer) MinSize() fyne.Size {
	return r.area.content.MinSize()
}

func (r *tapAreaRenderer) Refresh() {
	r.area.content.Refresh()
}

func (r *tapAreaRenderer) Objects() []fyne.CanvasObject {
	return r.objects
}

func (r *tapAreaRenderer) Destroy() {}

// ---------- Пункт меню выбора статуса ----------

// statusMenuItem — строка всплывающего меню статуса: настоящий цветной кружок
// (canvas.Circle) и подпись (canvas.Text), с подсветкой при наведении.
type statusMenuItem struct {
	widget.BaseWidget

	label    string
	dotColor color.Color
	hovered  bool
	onTap    func()
}

func newStatusMenuItem(label, status string, onTap func()) *statusMenuItem {
	m := &statusMenuItem{
		label:    label,
		dotColor: userStatusColor(status),
		onTap:    onTap,
	}
	m.ExtendBaseWidget(m)
	return m
}

func (m *statusMenuItem) Tapped(*fyne.PointEvent) {
	if m.onTap != nil {
		m.onTap()
	}
}

func (m *statusMenuItem) MouseIn(*fyne.PointEvent) {
	if !m.hovered {
		m.hovered = true
		m.Refresh()
	}
}

func (m *statusMenuItem) MouseOut() {
	if m.hovered {
		m.hovered = false
		m.Refresh()
	}
}

func (m *statusMenuItem) Cursor() desktop.Cursor {
	return desktop.PointerCursor
}

func (m *statusMenuItem) CreateRenderer() fyne.WidgetRenderer {
	r := &statusMenuItemRenderer{item: m}
	r.bg = canvas.NewRectangle(color.Transparent)
	r.bg.CornerRadius = 4
	r.dot = canvas.NewCircle(m.dotColor)
	r.text = canvas.NewText(m.label, discordText)
	r.text.TextSize = 14
	r.objects = []fyne.CanvasObject{r.bg, r.dot, r.text}
	r.Refresh()
	return r
}

type statusMenuItemRenderer struct {
	item    *statusMenuItem
	bg      *canvas.Rectangle
	dot     *canvas.Circle
	text    *canvas.Text
	objects []fyne.CanvasObject
}

const (
	statusMenuItemHeight float32 = 32
	statusMenuDotSize    float32 = 10
	statusMenuLeftPad    float32 = 10
	statusMenuGap        float32 = 7
	statusMenuRightPad   float32 = 12
)

func (r *statusMenuItemRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	r.bg.Move(fyne.NewPos(0, 0))

	th := r.text.MinSize().Height
	if th <= 0 {
		th = 14
	}
	dotY := (size.Height - statusMenuDotSize) / 2
	r.dot.Resize(fyne.NewSize(statusMenuDotSize, statusMenuDotSize))
	r.dot.Move(fyne.NewPos(statusMenuLeftPad, dotY))

	textX := statusMenuLeftPad + statusMenuDotSize + statusMenuGap
	tw := size.Width - textX - statusMenuRightPad
	if tw < 0 {
		tw = 0
	}
	r.text.Resize(fyne.NewSize(tw, th))
	r.text.Move(fyne.NewPos(textX, (size.Height-th)/2))
}

func (r *statusMenuItemRenderer) MinSize() fyne.Size {
	ts := r.text.MinSize()
	w := ts.Width + statusMenuLeftPad + statusMenuDotSize + statusMenuGap + statusMenuRightPad
	if w < 150 {
		w = 150
	}
	h := ts.Height + 14
	if h < statusMenuItemHeight {
		h = statusMenuItemHeight
	}
	return fyne.NewSize(w, h)
}

func (r *statusMenuItemRenderer) Refresh() {
	m := r.item
	r.dot.FillColor = m.dotColor
	r.dot.Refresh()

	r.text.Text = m.label
	r.text.Color = discordText
	r.text.TextSize = 14
	r.text.Refresh()

	if m.hovered {
		r.bg.FillColor = discordHover
	} else {
		r.bg.FillColor = color.Transparent
	}
	r.bg.Refresh()

	if sz := m.Size(); sz.Width > 0 {
		r.Layout(sz)
	}
}

func (r *statusMenuItemRenderer) Objects() []fyne.CanvasObject {
	return r.objects
}

func (r *statusMenuItemRenderer) Destroy() {}

// coloredPanel рисует цветной фон под содержимым.
func coloredPanel(bg color.Color, content fyne.CanvasObject) fyne.CanvasObject {
	rect := canvas.NewRectangle(bg)
	rect.SetMinSize(fyne.NewSize(1, 1))
	return container.NewStack(rect, content)
}

// makeCard — панель-карточка в стиле Discord (тёмно-серый скруглённый блок).
func makeCard(content fyne.CanvasObject) fyne.CanvasObject {
	bg := canvas.NewRectangle(discordChannelsBg)
	bg.CornerRadius = 8
	bg.StrokeColor = discordCardBorder
	bg.StrokeWidth = 1
	bg.SetMinSize(fyne.NewSize(1, 1))
	return container.NewStack(bg, container.NewPadded(content))
}

// hLine — горизонтальная разделительная линия высотой 1px.
func hLine(c color.Color) *canvas.Rectangle {
	r := canvas.NewRectangle(c)
	r.SetMinSize(fyne.NewSize(1, 1))
	return r
}

func cardTitle(text string) *widget.Label {
	l := widget.NewLabelWithStyle(text, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	l.SizeName = theme.SizeNameSubHeadingText
	return l
}

func sectionTitle(text string) *widget.Label {
	l := widget.NewLabelWithStyle(text, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	l.SizeName = theme.SizeNameHeadingText
	return l
}

func mutedLabel(text string) *widget.Label {
	l := widget.NewLabel(text)
	l.Importance = widget.LowImportance
	return l
}

// lightenColor осветляет цвет к белому на amount (0..1).
func lightenColor(c color.NRGBA, amount float32) color.NRGBA {
	mix := func(v uint8) uint8 {
		return uint8(float32(v) + (255-float32(v))*amount)
	}
	return color.NRGBA{R: mix(c.R), G: mix(c.G), B: mix(c.B), A: c.A}
}

// initialsOf возвращает первые 2 буквы названия (по словам или символам).
func initialsOf(s string) string {
	fields := strings.Fields(strings.TrimSpace(s))
	if len(fields) == 0 {
		return "?"
	}
	var out []rune
	if len(fields) >= 2 {
		r1 := []rune(fields[0])
		r2 := []rune(fields[1])
		if len(r1) > 0 && len(r2) > 0 {
			out = append(out, unicode.ToUpper(r1[0]), unicode.ToUpper(r2[0]))
		}
	} else {
		r := []rune(fields[0])
		n := 2
		if len(r) < n {
			n = len(r)
		}
		for i := 0; i < n; i++ {
			out = append(out, unicode.ToUpper(r[i]))
		}
	}
	if len(out) == 0 {
		return "?"
	}
	return string(out)
}

// ---------- Аватар пользователя ----------

// userStatusColor возвращает цвет индикатора для онлайн-статуса пользователя.
func userStatusColor(status string) color.Color {
	switch normalizeUserStatus(status) {
	case UserStatusAFK:
		return discordYellow
	case UserStatusDND:
		return discordDND
	default:
		return discordGreen
	}
}

// avatarWidget — круглый/скруглённый аватар с инициалами, точкой статуса
// и зелёной рамкой при активной передаче голоса (VAD).
type avatarWidget struct {
	widget.BaseWidget

	initials string
	bg       color.Color
	size     float32
	showDot  bool
	online   bool
	status   string // "online", "afk", "dnd" или "offline"
	speaking bool
	onTap    func(*fyne.PointEvent)
}

func newAvatarWidget(initials string, size float32, showDot bool) *avatarWidget {
	if initials == "" {
		initials = "?"
	}
	a := &avatarWidget{
		initials: initials,
		bg:       discordIconBg,
		size:     size,
		showDot:  showDot,
	}
	a.ExtendBaseWidget(a)
	return a
}

func (a *avatarWidget) SetInitials(s string) {
	if s == "" {
		s = "?"
	}
	if a.initials == s {
		return
	}
	a.initials = s
	a.Refresh()
}

func (a *avatarWidget) SetOnline(online bool) {
	if a.online == online {
		return
	}
	a.online = online
	a.Refresh()
}

// SetStatus задаёт статус для окраски точки: "online", "afk", "dnd" или "offline".
func (a *avatarWidget) SetStatus(status string) {
	if status != "offline" {
		status = normalizeUserStatus(status)
	}
	if a.status == status {
		return
	}
	a.status = status
	a.Refresh()
}

// SetOnTap задаёт обработчик нажатия на аватар.
func (a *avatarWidget) SetOnTap(fn func(*fyne.PointEvent)) {
	a.onTap = fn
}

func (a *avatarWidget) Tapped(e *fyne.PointEvent) {
	if a.onTap != nil {
		a.onTap(e)
	}
}

func (a *avatarWidget) Cursor() desktop.Cursor {
	if a.onTap != nil {
		return desktop.PointerCursor
	}
	return desktop.DefaultCursor
}

func (a *avatarWidget) SetSpeaking(speaking bool) {
	if a.speaking == speaking {
		return
	}
	a.speaking = speaking
	a.Refresh()
}

func (a *avatarWidget) CreateRenderer() fyne.WidgetRenderer {
	r := &avatarRenderer{avatar: a}
	r.bg = canvas.NewRectangle(a.bg)
	r.ring = canvas.NewRectangle(color.Transparent)
	r.text = canvas.NewText(a.initials, color.White)
	r.text.Alignment = fyne.TextAlignCenter
	r.text.TextStyle = fyne.TextStyle{Bold: true}
	r.dot = canvas.NewRectangle(discordOfflineDot)
	r.objects = []fyne.CanvasObject{r.bg, r.ring, r.text, r.dot}
	r.Refresh()
	return r
}

type avatarRenderer struct {
	avatar  *avatarWidget
	bg      *canvas.Rectangle
	ring    *canvas.Rectangle
	text    *canvas.Text
	dot     *canvas.Rectangle
	objects []fyne.CanvasObject
}

func (r *avatarRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	r.bg.Move(fyne.NewPos(0, 0))
	r.ring.Resize(size)
	r.ring.Move(fyne.NewPos(0, 0))
	ts := r.text.MinSize()
	r.text.Resize(ts)
	r.text.Move(fyne.NewPos((size.Width-ts.Width)/2, (size.Height-ts.Height)/2))
	d := size.Width * 0.30
	if d < 10 {
		d = 10
	}
	if d > 14 {
		d = 14
	}
	r.dot.Resize(fyne.NewSize(d, d))
	r.dot.Move(fyne.NewPos(size.Width-d+1, size.Height-d+1))
}

func (r *avatarRenderer) MinSize() fyne.Size {
	return fyne.NewSize(r.avatar.size, r.avatar.size)
}

func (r *avatarRenderer) Refresh() {
	a := r.avatar
	radius := a.size * 0.32
	r.bg.FillColor = a.bg
	r.bg.CornerRadius = radius
	r.bg.Refresh()

	if a.speaking {
		r.ring.StrokeColor = discordSpeaking
		r.ring.StrokeWidth = 3
	} else {
		r.ring.StrokeColor = color.Transparent
		r.ring.StrokeWidth = 1
	}
	r.ring.CornerRadius = radius + 1.5
	r.ring.Refresh()

	r.text.Text = a.initials
	r.text.TextSize = a.size * 0.38
	r.text.Color = color.White
	r.text.Refresh()

	r.dot.Hidden = !a.showDot
	switch {
	case !a.online || a.status == "offline":
		r.dot.FillColor = discordOfflineDot
	default:
		r.dot.FillColor = userStatusColor(a.status)
	}
	r.dot.CornerRadius = 7
	r.dot.Refresh()

	if sz := a.Size(); sz.Width > 0 {
		r.Layout(sz)
	}
}

func (r *avatarRenderer) Objects() []fyne.CanvasObject {
	return r.objects
}

func (r *avatarRenderer) Destroy() {}

// ---------- Кнопка панели серверов ----------

// railButton — квадратная скруглённая кнопка с текстом/иконкой для панели серверов.
type railButton struct {
	widget.BaseWidget

	text    string
	bg      color.Color
	hovered bool
	onTap   func()
	onSec   func(*fyne.PointEvent)
}

func newRailButton(text string, bg color.Color, onTap func(), onSec func(*fyne.PointEvent)) *railButton {
	b := &railButton{text: text, bg: bg, onTap: onTap, onSec: onSec}
	b.ExtendBaseWidget(b)
	return b
}

func (b *railButton) Tapped(*fyne.PointEvent) {
	if b.onTap != nil {
		b.onTap()
	}
}

func (b *railButton) TappedSecondary(e *fyne.PointEvent) {
	if b.onSec != nil {
		b.onSec(e)
	}
}

func (b *railButton) MouseIn(*fyne.PointEvent) {
	b.hovered = true
	b.Refresh()
}

func (b *railButton) MouseOut() {
	b.hovered = false
	b.Refresh()
}

func (b *railButton) CreateRenderer() fyne.WidgetRenderer {
	r := &railButtonRenderer{button: b}
	r.bg = canvas.NewRectangle(b.bg)
	r.text = canvas.NewText(b.text, color.White)
	r.text.Alignment = fyne.TextAlignCenter
	r.text.TextStyle = fyne.TextStyle{Bold: true}
	r.objects = []fyne.CanvasObject{r.bg, r.text}
	r.Refresh()
	return r
}

type railButtonRenderer struct {
	button  *railButton
	bg      *canvas.Rectangle
	text    *canvas.Text
	objects []fyne.CanvasObject
}

func (r *railButtonRenderer) Layout(size fyne.Size) {
	r.bg.Resize(size)
	r.bg.Move(fyne.NewPos(0, 0))
	ts := r.text.MinSize()
	r.text.Resize(ts)
	r.text.Move(fyne.NewPos((size.Width-ts.Width)/2, (size.Height-ts.Height)/2))
}

func (r *railButtonRenderer) MinSize() fyne.Size {
	return fyne.NewSize(44, 44)
}

func (r *railButtonRenderer) Refresh() {
	b := r.button
	fill := b.bg
	if nc, ok := fill.(color.NRGBA); ok {
		if b.hovered {
			fill = lightenColor(nc, 0.14)
		} else {
			fill = nc
		}
	}
	r.bg.FillColor = fill
	r.bg.CornerRadius = 14
	r.bg.Refresh()

	r.text.Text = b.text
	if utf8.RuneCountInString(b.text) <= 1 {
		r.text.TextSize = 20
	} else {
		r.text.TextSize = 15
	}
	r.text.Color = color.White
	r.text.Refresh()
	if sz := b.Size(); sz.Width > 0 {
		r.Layout(sz)
	}
}

func (r *railButtonRenderer) Objects() []fyne.CanvasObject {
	return r.objects
}

func (r *railButtonRenderer) Destroy() {}

// actionIconBtn — крупная кнопка-иконка для нижней панели управления.
type actionIconBtn struct {
	widget.BaseWidget
	icon      string
	active    bool // подсвечивать красным (мут / активный стрим)
	disabled  bool
	minHeight float32
	iconSize  float32
	onTapped  func()
}

func newActionIconBtn(icon string, minH, iconSz float32, onTap func()) *actionIconBtn {
	b := &actionIconBtn{
		icon:      icon,
		minHeight: minH,
		iconSize:  iconSz,
		onTapped:  onTap,
	}
	b.ExtendBaseWidget(b)
	return b
}

func (b *actionIconBtn) SetIcon(icon string) {
	if b.icon != icon {
		b.icon = icon
		b.Refresh()
	}
}

func (b *actionIconBtn) SetActive(active bool) {
	if b.active != active {
		b.active = active
		b.Refresh()
	}
}

func (b *actionIconBtn) Enable() {
	if b.disabled {
		b.disabled = false
		b.Refresh()
	}
}

func (b *actionIconBtn) Disable() {
	if !b.disabled {
		b.disabled = true
		b.Refresh()
	}
}

func (b *actionIconBtn) Tapped(*fyne.PointEvent) {
	if !b.disabled && b.onTapped != nil {
		b.onTapped()
	}
}

func (b *actionIconBtn) CreateRenderer() fyne.WidgetRenderer {
	bg := canvas.NewRectangle(discordChannelsBg)
	bg.CornerRadius = 8

	txt := canvas.NewText(b.icon, color.White)
	txt.Alignment = fyne.TextAlignCenter
	txt.TextSize = b.iconSize

	return &actionIconBtnRenderer{btn: b, bg: bg, txt: txt}
}

type actionIconBtnRenderer struct {
	btn *actionIconBtn
	bg  *canvas.Rectangle
	txt *canvas.Text
}

func (r *actionIconBtnRenderer) Layout(sz fyne.Size) {
	r.bg.Resize(sz)
	r.txt.Resize(sz)
}

func (r *actionIconBtnRenderer) MinSize() fyne.Size {
	return fyne.NewSize(44, r.btn.minHeight)
}

func (r *actionIconBtnRenderer) Refresh() {
	r.txt.Text = r.btn.icon
	r.txt.TextSize = r.btn.iconSize

	switch {
	case r.btn.disabled:
		r.bg.FillColor = color.NRGBA{R: 30, G: 31, B: 34, A: 255}
		r.txt.Color = color.NRGBA{R: 110, G: 114, B: 122, A: 255}
	case r.btn.active:
		r.bg.FillColor = color.NRGBA{R: 218, G: 55, B: 60, A: 255} // Красный акцент Discord
		r.txt.Color = color.White
	default:
		r.bg.FillColor = color.NRGBA{R: 49, G: 51, B: 56, A: 255} // Тёмно-графитовая подложка
		r.txt.Color = color.NRGBA{R: 235, G: 237, B: 239, A: 255}
	}
	r.bg.Refresh()
	r.txt.Refresh()
}

func (r *actionIconBtnRenderer) Objects() []fyne.CanvasObject {
	return []fyne.CanvasObject{r.bg, r.txt}
}

func (r *actionIconBtnRenderer) Destroy() {}
