package main

import (
	"fmt"
	"image/color"
	"math"
	"sync"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

// Цвета VU-метра в стиле OBS Studio.
var (
	vuGreen         = color.NRGBA{R: 0x2E, G: 0xCC, B: 0x71, A: 0xFF}
	vuYellow        = color.NRGBA{R: 0xF1, G: 0xC4, B: 0x0F, A: 0xFF}
	vuRed           = color.NRGBA{R: 0xE7, G: 0x4C, B: 0x3C, A: 0xFF}
	vuBackground    = color.NRGBA{R: 0x1E, G: 0x1F, B: 0x22, A: 0xFF}
	vuSilenceMarker = color.NRGBA{R: 0x4F, G: 0xC3, B: 0xF7, A: 0xFF}
	vuSpeechMarker  = color.NRGBA{R: 0xFF, G: 0x98, B: 0x00, A: 0xFF}
	vuPeakColor     = color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xCC}
	vuDotActive     = color.NRGBA{R: 0x2E, G: 0xCC, B: 0x71, A: 0xFF}
	vuDotInactive   = color.NRGBA{R: 0x3A, G: 0x3B, B: 0x3E, A: 0xFF}
)

// Метки шкалы VU-метра (dBFS).
var vuTicks = []float64{-60, -48, -36, -24, -18, -12, -6, 0}

const (
	vuLeftPad    float32 = 24 // место под подпись «-60»
	vuRightWidth float32 = 136
	vuLabelSpace float32 = 20
)

// VUMeter — горизонтальный измеритель громкости в стиле OBS Studio:
// шкала -60..0 dBFS, цветовые зоны, пик и маркеры порогов VAD.
type VUMeter struct {
	widget.BaseWidget

	mu           sync.Mutex
	currentDB    float64
	peakDB       float64
	silenceDB    float64
	speechDB     float64
	transmitting bool
}

// NewVUMeter создаёт измеритель с порогами по умолчанию.
func NewVUMeter() *VUMeter {
	v := &VUMeter{
		currentDB: micDBFloor,
		peakDB:    micDBFloor,
		silenceDB: -45,
		speechDB:  -35,
	}
	v.ExtendBaseWidget(v)
	return v
}

// roundDB01 округляет уровень до 0.1 dB — шаг отображения VU-метра.
func roundDB01(db float64) float64 {
	return math.Round(db*10) / 10
}

// SetLevels задаёт текущий и пиковый уровень в dBFS (-60..0).
// Уровни округляются до 0.1 dB, чтобы не перерисовывать виджет
// при изменениях меньше шага отображения.
func (v *VUMeter) SetLevels(current, peak float64) {
	current = roundDB01(clampFloat(current, micDBFloor, micDBCeil))
	peak = roundDB01(clampFloat(peak, micDBFloor, micDBCeil))

	v.mu.Lock()
	changed := v.currentDB != current || v.peakDB != peak
	v.currentDB = current
	v.peakDB = peak
	v.mu.Unlock()

	if changed {
		v.Refresh()
	}
}

// SetThresholds задаёт положения маркеров VAD (dBFS).
func (v *VUMeter) SetThresholds(silenceDB, speechDB float64) {
	silenceDB = clampFloat(silenceDB, micDBFloor, micDBCeil)
	speechDB = clampFloat(speechDB, micDBFloor, micDBCeil)

	v.mu.Lock()
	changed := v.silenceDB != silenceDB || v.speechDB != speechDB
	v.silenceDB = silenceDB
	v.speechDB = speechDB
	v.mu.Unlock()

	if changed {
		v.Refresh()
	}
}

// SetTransmitting включает/выключает зелёный индикатор активности передачи.
func (v *VUMeter) SetTransmitting(active bool) {
	v.mu.Lock()
	changed := v.transmitting != active
	v.transmitting = active
	v.mu.Unlock()

	if changed {
		v.Refresh()
	}
}

func (v *VUMeter) snapshot() (current, peak, silence, speech float64, transmitting bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.currentDB, v.peakDB, v.silenceDB, v.speechDB, v.transmitting
}

// CreateRenderer реализует fyne.Widget.
func (v *VUMeter) CreateRenderer() fyne.WidgetRenderer {
	r := &vuRenderer{
		widget:      v,
		bg:          canvas.NewRectangle(vuBackground),
		fillGreen:   canvas.NewRectangle(vuGreen),
		fillYellow:  canvas.NewRectangle(vuYellow),
		fillRed:     canvas.NewRectangle(vuRed),
		peakLine:    canvas.NewLine(vuPeakColor),
		silenceLine: canvas.NewLine(vuSilenceMarker),
		speechLine:  canvas.NewLine(vuSpeechMarker),
		valueText:   canvas.NewText("-60.0 dB", theme.Color(theme.ColorNameForeground)),
		dot:         canvas.NewCircle(vuDotInactive),
	}
	r.peakLine.StrokeWidth = 2
	r.silenceLine.StrokeWidth = 2
	r.speechLine.StrokeWidth = 2
	r.valueText.TextSize = theme.TextSize()
	r.valueText.Alignment = fyne.TextAlignLeading

	tickSize := theme.TextSize() - 2
	if tickSize < 9 {
		tickSize = 9
	}
	textColor := theme.Color(theme.ColorNameForeground)
	for _, db := range vuTicks {
		line := canvas.NewLine(textColor)
		line.StrokeWidth = 1
		label := canvas.NewText(fmt.Sprintf("%d", int(db)), textColor)
		label.TextSize = tickSize
		label.Alignment = fyne.TextAlignCenter
		r.tickLines = append(r.tickLines, line)
		r.tickLabels = append(r.tickLabels, label)
	}

	r.objects = []fyne.CanvasObject{r.bg, r.fillGreen, r.fillYellow, r.fillRed, r.peakLine, r.silenceLine, r.speechLine}
	for i := range r.tickLines {
		r.objects = append(r.objects, r.tickLines[i], r.tickLabels[i])
	}
	r.objects = append(r.objects, r.valueText, r.dot)
	return r
}

type vuRenderer struct {
	widget *VUMeter
	size   fyne.Size

	bg          *canvas.Rectangle
	fillGreen   *canvas.Rectangle
	fillYellow  *canvas.Rectangle
	fillRed     *canvas.Rectangle
	peakLine    *canvas.Line
	silenceLine *canvas.Line
	speechLine  *canvas.Line

	tickLines  []*canvas.Line
	tickLabels []*canvas.Text

	valueText *canvas.Text
	dot       *canvas.Circle

	objects []fyne.CanvasObject
}

func (r *vuRenderer) Layout(size fyne.Size) {
	r.size = size

	barH := size.Height - vuLabelSpace
	if barH < 12 {
		barH = 12
	}
	barW := size.Width - vuLeftPad - vuRightWidth
	if barW < 60 {
		barW = size.Width - vuLeftPad
		if barW < 60 {
			barW = 60
		}
	}

	current, peak, silence, speech, transmitting := r.widget.snapshot()
	current = clampFloat(current, micDBFloor, micDBCeil)
	peak = clampFloat(peak, micDBFloor, micDBCeil)

	dbToX := func(db float64) float32 {
		f := float32((db - micDBFloor) / (micDBCeil - micDBFloor))
		return vuLeftPad + f*barW
	}

	r.bg.Move(fyne.NewPos(vuLeftPad, 0))
	r.bg.Resize(fyne.NewSize(barW, barH))

	setFill := func(rect *canvas.Rectangle, fromDB, toDB float64) {
		if toDB <= fromDB {
			rect.Hide()
			return
		}
		x1 := dbToX(fromDB)
		x2 := dbToX(toDB)
		rect.Move(fyne.NewPos(x1, 0))
		rect.Resize(fyne.NewSize(x2-x1, barH))
		rect.Show()
	}
	// Цветовые зоны OBS: зелёная до -20, жёлтая -20..-9, красная -9..0.
	setFill(r.fillGreen, micDBFloor, math.Min(current, -20))
	setFill(r.fillYellow, -20, math.Min(current, -9))
	setFill(r.fillRed, -9, current)

	peakX := dbToX(peak)
	if peak > micDBFloor {
		r.peakLine.Position1 = fyne.NewPos(peakX, 0)
		r.peakLine.Position2 = fyne.NewPos(peakX, barH)
		r.peakLine.Show()
	} else {
		r.peakLine.Hide()
	}

	silenceX := dbToX(silence)
	r.silenceLine.Position1 = fyne.NewPos(silenceX, 0)
	r.silenceLine.Position2 = fyne.NewPos(silenceX, barH)

	speechX := dbToX(speech)
	r.speechLine.Position1 = fyne.NewPos(speechX, 0)
	r.speechLine.Position2 = fyne.NewPos(speechX, barH)

	for i, db := range vuTicks {
		x := dbToX(db)
		line := r.tickLines[i]
		line.Position1 = fyne.NewPos(x, barH-6)
		line.Position2 = fyne.NewPos(x, barH)

		label := r.tickLabels[i]
		label.Resize(fyne.NewSize(44, label.TextSize+4))
		label.Move(fyne.NewPos(x-22, barH+2))
	}

	valueStr := fmt.Sprintf("%.1f dB", current)
	if r.valueText.Text != valueStr {
		r.valueText.Text = valueStr
		r.valueText.Refresh()
	}
	r.valueText.Resize(fyne.NewSize(96, r.valueText.TextSize+4))
	r.valueText.Move(fyne.NewPos(vuLeftPad+barW+26, (barH-r.valueText.TextSize)/2))

	r.dot.Resize(fyne.NewSize(9, 9))
	r.dot.Move(fyne.NewPos(vuLeftPad+barW+10, barH/2-4.5))
	if transmitting {
		r.dot.FillColor = vuDotActive
	} else {
		r.dot.FillColor = vuDotInactive
	}
	r.dot.Refresh()
}

func (r *vuRenderer) MinSize() fyne.Size {
	return fyne.NewSize(460, 78)
}

func (r *vuRenderer) Refresh() {
	if r.size.Width > 0 && r.size.Height > 0 {
		r.Layout(r.size)
	}
}

func (r *vuRenderer) Objects() []fyne.CanvasObject {
	return r.objects
}

func (r *vuRenderer) Destroy() {}
