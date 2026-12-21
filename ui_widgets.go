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
	discordSpeaking   = color.NRGBA{R: 0x2E, G: 0xCC, B: 0x71, A: 0xFF}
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
		return discordGreen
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
