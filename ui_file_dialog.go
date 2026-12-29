package main

import (
	"image/color"
	"reflect"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

const (
	fileDialogGripSize = 16
	fileDialogMinW     = 200
	fileDialogMinH     = 200
)

var (
	fileDialogGripColor      = color.NRGBA{R: 150, G: 154, B: 162, A: 150}
	fileDialogGripHoverColor = color.NRGBA{R: 225, G: 228, B: 234, A: 235}
)

// showFileOpenDialog открывает тёмный Fyne-диалог выбора файла с изменяемым
// пользователем размером и сохранением размера в конфиге.
func (a *App) showFileOpenDialog(callback func(fyne.URIReadCloser, error)) {
	fd := dialog.NewFileOpen(callback, a.win)
	if a.cfg != nil && a.cfg.FileDialogW > 0 && a.cfg.FileDialogH > 0 {
		fd.Resize(fyne.NewSize(float32(a.cfg.FileDialogW), float32(a.cfg.FileDialogH)))
	}

	var (
		size    fyne.Size
		changed bool
	)
	persist := func() {
		if !changed || a.cfg == nil {
			return
		}
		w := int(size.Width + 0.5)
		h := int(size.Height + 0.5)
		if w < fileDialogMinW || h < fileDialogMinH {
			return
		}
		if a.cfg.FileDialogW == w && a.cfg.FileDialogH == h {
			return
		}
		a.cfg.FileDialogW = w
		a.cfg.FileDialogH = h
		a.saveConfig()
	}
	fd.SetOnClosed(persist)

	fd.Show()

	popup := topPopUpOnCanvas(a.win.Canvas())
	if popup == nil {
		return
	}
	content, ok := popup.Content.(*fyne.Container)
	if !ok || len(content.Objects) == 0 {
		return
	}

	size = content.Size()
	if size.IsZero() {
		size = popup.Size()
	}
	if size.IsZero() {
		return
	}

	handle := newFileDialogResizeHandle()
	handle.onDrag = func(dx, dy float32) {
		minSize := fd.MinSize()
		canvasSize := a.win.Canvas().Size()

		nw := size.Width + dx
		nh := size.Height + dy
		if nw < minSize.Width {
			nw = minSize.Width
		}
		if nh < minSize.Height {
			nh = minSize.Height
		}
		if canvasSize.Width > 0 && nw > canvasSize.Width {
			nw = canvasSize.Width
		}
		if canvasSize.Height > 0 && nh > canvasSize.Height {
			nh = canvasSize.Height
		}
		if nw == size.Width && nh == size.Height {
			return
		}
		size = fyne.NewSize(nw, nh)
		fd.Resize(size)
		changed = true
	}
	handle.onDragEnd = persist

	content.Layout = fileDialogResizeLayout{}
	content.Objects = append(content.Objects, handle)
	content.Refresh()
}

// topPopUpOnCanvas возвращает виджет PopUp верхнего overlay через публичное
// поле Content внутреннего OverlayContainer. Если структура Fyne изменится,
// вернётся nil, и диалог просто останется без ручки изменения размера.
func topPopUpOnCanvas(c fyne.Canvas) *widget.PopUp {
	if c == nil {
		return nil
	}
	top := c.Overlays().Top()
	if top == nil {
		return nil
	}
	if p, ok := top.(*widget.PopUp); ok {
		return p
	}
	v := reflect.ValueOf(top)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return nil
	}
	field := v.FieldByName("Content")
	if !field.IsValid() || !field.CanInterface() {
		return nil
	}
	p, _ := field.Interface().(*widget.PopUp)
	return p
}

// fileDialogResizeLayout повторяет PaddedLayout для содержимого диалога, но
// последний дочерний объект (ручку ресайза) кладёт поверх правого нижнего угла.
type fileDialogResizeLayout struct{}

var _ fyne.Layout = fileDialogResizeLayout{}

func (fileDialogResizeLayout) Layout(objects []fyne.CanvasObject, size fyne.Size) {
	if len(objects) == 0 {
		return
	}

	pad := theme.Padding()
	content := objects[0]
	content.Move(fyne.NewPos(pad, pad))
	content.Resize(fyne.NewSize(size.Width-2*pad, size.Height-2*pad))

	if len(objects) < 2 {
		return
	}
	grip := objects[len(objects)-1]
	gs := float32(fileDialogGripSize)
	gx := size.Width - gs
	gy := size.Height - gs
	if gx < 0 {
		gx = 0
	}
	if gy < 0 {
		gy = 0
	}
	grip.Move(fyne.NewPos(gx, gy))
	grip.Resize(fyne.NewSize(gs, gs))
}

func (fileDialogResizeLayout) MinSize(objects []fyne.CanvasObject) fyne.Size {
	if len(objects) == 0 {
		return fyne.Size{}
	}
	var min fyne.Size
	if objects[0].Visible() {
		min = objects[0].MinSize()
	}
	pad := theme.Padding()
	min = min.AddWidthHeight(2*pad, 2*pad)
	if min.Width < fileDialogGripSize {
		min.Width = fileDialogGripSize
	}
	if min.Height < fileDialogGripSize {
		min.Height = fileDialogGripSize
	}
	return min
}

type fileDialogResizeHandle struct {
	widget.BaseWidget

	onDrag    func(dx, dy float32)
	onDragEnd func()
	hovered   bool
}

var (
	_ fyne.Draggable         = (*fileDialogResizeHandle)(nil)
	_ fyne.Tappable          = (*fileDialogResizeHandle)(nil)
	_ fyne.SecondaryTappable = (*fileDialogResizeHandle)(nil)
	_ desktop.Hoverable      = (*fileDialogResizeHandle)(nil)
	_ desktop.Cursorable     = (*fileDialogResizeHandle)(nil)
)

func newFileDialogResizeHandle() *fileDialogResizeHandle {
	h := &fileDialogResizeHandle{}
	h.ExtendBaseWidget(h)
	return h
}

func (h *fileDialogResizeHandle) Dragged(ev *fyne.DragEvent) {
	if h.onDrag != nil {
		h.onDrag(ev.Dragged.DX, ev.Dragged.DY)
	}
}

func (h *fileDialogResizeHandle) DragEnd() {
	if h.onDragEnd != nil {
		h.onDragEnd()
	}
}

func (h *fileDialogResizeHandle) Tapped(*fyne.PointEvent) {}

func (h *fileDialogResizeHandle) TappedSecondary(*fyne.PointEvent) {}

func (h *fileDialogResizeHandle) MouseIn(*desktop.MouseEvent) {
	h.hovered = true
	h.Refresh()
}

func (h *fileDialogResizeHandle) MouseMoved(*desktop.MouseEvent) {}

func (h *fileDialogResizeHandle) MouseOut() {
	h.hovered = false
	h.Refresh()
}

func (h *fileDialogResizeHandle) Cursor() desktop.Cursor {
	return desktop.NWSEResizeCursor
}

func (h *fileDialogResizeHandle) CreateRenderer() fyne.WidgetRenderer {
	r := &fileDialogResizeHandleRenderer{handle: h}
	for i := 0; i < 2; i++ {
		line := canvas.NewLine(fileDialogGripColor)
		line.StrokeWidth = 1.5
		r.lines = append(r.lines, line)
	}
	r.Refresh()
	return r
}

type fileDialogResizeHandleRenderer struct {
	handle *fileDialogResizeHandle
	lines  []*canvas.Line
}

func (r *fileDialogResizeHandleRenderer) Layout(size fyne.Size) {
	if len(r.lines) < 2 {
		return
	}
	w, h := size.Width, size.Height
	r.lines[0].Position1 = fyne.NewPos(w-4, h-14)
	r.lines[0].Position2 = fyne.NewPos(w-14, h-4)
	r.lines[1].Position1 = fyne.NewPos(w-4, h-9)
	r.lines[1].Position2 = fyne.NewPos(w-9, h-4)
	for _, line := range r.lines {
		line.Refresh()
	}
}

func (r *fileDialogResizeHandleRenderer) MinSize() fyne.Size {
	return fyne.NewSquareSize(fileDialogGripSize)
}

func (r *fileDialogResizeHandleRenderer) Refresh() {
	col := fileDialogGripColor
	if r.handle.hovered {
		col = fileDialogGripHoverColor
	}
	for _, line := range r.lines {
		line.StrokeColor = col
		line.Refresh()
	}
}

func (r *fileDialogResizeHandleRenderer) Objects() []fyne.CanvasObject {
	objs := make([]fyne.CanvasObject, len(r.lines))
	for i, line := range r.lines {
		objs[i] = line
	}
	return objs
}

func (r *fileDialogResizeHandleRenderer) Destroy() {}
