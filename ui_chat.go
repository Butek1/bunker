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
	"syscall"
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
	// chatHistoryLimit вЂ” СЃРєРѕР»СЊРєРѕ РїРѕСЃР»РµРґРЅРёС… СЃРѕРѕР±С‰РµРЅРёР№ С…СЂР°РЅРёС‚СЃСЏ РІ РїР°РјСЏС‚Рё РЅР° РєРѕРјРЅР°С‚Сѓ.
	chatHistoryLimit = 300

	chatInputPlaceholder = "РќР°РїРёСЃР°С‚СЊ СЃРѕРѕР±С‰РµРЅРёРµвЂ¦"
)

// discordChatInputBg вЂ” С„РѕРЅ РїРѕР»СЏ РІРІРѕРґР° С‡Р°С‚Р° (#383A40).
var discordChatInputBg = color.NRGBA{R: 0x38, G: 0x3A, B: 0x40, A: 0xFF}

const (
	chatRowPadX      float32 = 12
	chatRowPadTop    float32 = 6
	chatRowPadBottom float32 = 8
	chatRowLineGap   float32 = 4
	chatRowMinHeight float32 = 34
	chatFileCardH    float32 = 160
	chatVideoCardH   float32 = 232
	chatTimeTextSize float32 = 12
	chatNickTextSize float32 = 14
	chatNickGap      float32 = 8
)

// fileCardRuntime вЂ” РёР·РјРµРЅСЏРµРјРѕРµ СЃРѕСЃС‚РѕСЏРЅРёРµ РєР°СЂС‚РѕС‡РєРё С„Р°Р№Р»Р° РІ UI.
type fileCardRuntime struct {
	Downloading  bool
	Progress     float64 // 0..1
	SpeedMBps    float64
	Done         bool
	ErrMsg       string
	Seeds        int
	SeedsLoaded  bool
	Meta         *FileMeta
	OpenWhenDone bool
}

// ---------- РЎС‚СЂРѕРєР° СЃРѕРѕР±С‰РµРЅРёСЏ С‡Р°С‚Р° ----------

// chatMessageRow вЂ” СЃС‚СЂРѕРєР° Р»РµРЅС‚С‹ С‡Р°С‚Р°: РІСЂРµРјСЏ (15:04) Рё Р¶РёСЂРЅС‹Р№ РЅРёРє РѕС‚РїСЂР°РІРёС‚РµР»СЏ
// РІ РїРµСЂРІРѕР№ СЃС‚СЂРѕРєРµ, РїРµСЂРµРЅРѕСЃРёРјС‹Р№ С‚РµРєСЃС‚ СЃРѕРѕР±С‰РµРЅРёСЏ РёР»Рё РєР°СЂС‚РѕС‡РєР° С„Р°Р№Р»Р° вЂ” РЅРёР¶Рµ.
type chatMessageRow struct {
	widget.BaseWidget

	app      *App
	msg      ChatMessage
	timeText *canvas.Text
	nickText *canvas.Text
	text     *widget.Label

	// РљР°СЂС‚РѕС‡РєР° С„Р°Р№Р»Р°/РІРёРґРµРѕ.
	fileCard     *fyne.Container
	fileIcon     *widget.Label
	fileName     *widget.Label
	fileMeta     *widget.Label
	fileStatus   *widget.Label
	fileProgress *widget.ProgressBar
	fileDlBtn    *widget.Button
	fileWatchBtn *widget.Button
	fileBtns     *fyne.Container

	// Р‘Р»РѕРє СЃРѕРІРјРµСЃС‚РЅРѕРіРѕ РїСЂРѕСЃРјРѕС‚СЂР° (Watch Party) РІРЅСѓС‚СЂРё РєР°СЂС‚РѕС‡РєРё РІРёРґРµРѕ.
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

	// РљРѕРјРїР°РєС‚РЅР°СЏ С‚С‘РјРЅР°СЏ РєР°СЂС‚РѕС‡РєР° С„Р°Р№Р»Р°.
	r.fileIcon = widget.NewLabelWithStyle("рџ“¦", fyne.TextAlignCenter, fyne.TextStyle{})
	r.fileIcon.SizeName = theme.SizeNameHeadingText

	r.fileName = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	r.fileName.Truncation = fyne.TextTruncateEllipsis

	r.fileMeta = widget.NewLabel("")
	r.fileMeta.SizeName = theme.SizeNameCaptionText
	r.fileMeta.Importance = widget.LowImportance
	r.fileMeta.Truncation = fyne.TextTruncateEllipsis

	r.fileStatus = widget.NewLabel("РќРµ СЃРєР°С‡Р°РЅРѕ")
	r.fileStatus.SizeName = theme.SizeNameCaptionText
	r.fileStatus.Truncation = fyne.TextTruncateEllipsis

	r.fileProgress = widget.NewProgressBar()
	r.fileProgress.Min = 0
	r.fileProgress.Max = 1

	r.fileDlBtn = widget.NewButton("в¬‡ РЎРєР°С‡Р°С‚СЊ", func() {
		if r.app != nil {
			r.app.onFileCardDownload(r.msg)
		}
	})
	r.fileDlBtn.Importance = widget.MediumImportance

	r.fileWatchBtn = widget.NewButton("в–¶ РЎРјРѕС‚СЂРµС‚СЊ", func() {
		if r.app != nil {
			r.app.onFileCardWatch(r.msg)
		}
	})
	r.fileWatchBtn.Importance = widget.HighImportance

	r.fileBtns = container.NewGridWithColumns(2, r.fileDlBtn, r.fileWatchBtn)

	// Р‘Р»РѕРє Watch Party (РїРѕРєР°Р·С‹РІР°РµС‚СЃСЏ С‚РѕР»СЊРєРѕ РґР»СЏ РІРёРґРµРѕ).
	r.wpTitle = widget.NewLabelWithStyle("рџЌї РЎРѕРІРјРµСЃС‚РЅС‹Р№ РїСЂРѕСЃРјРѕС‚СЂ", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	r.wpTitle.SizeName = theme.SizeNameCaptionText

	r.wpMembers = widget.NewLabel("РќР°Р¶РјРёС‚Рµ РєРЅРѕРїРєСѓ РЅРёР¶Рµ, С‡С‚РѕР±С‹ СЃРјРѕС‚СЂРµС‚СЊ СЃРёРЅС…СЂРѕРЅРЅРѕ")
	r.wpMembers.SizeName = theme.SizeNameCaptionText
	r.wpMembers.Importance = widget.LowImportance
	r.wpMembers.Truncation = fyne.TextTruncateEllipsis

	r.wpActionBtn = widget.NewButton("рџЌї РЎРѕР·РґР°С‚СЊ РѕР±С‰РёР№ РїСЂРѕСЃРјРѕС‚СЂ", func() {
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

	r.wpPlayBtn = widget.NewButton("в–¶ РЎС‚Р°СЂС‚ РґР»СЏ РІСЃРµС…", func() {
		if r.app != nil {
			r.app.onWatchPartyTogglePlay(r.msg)
		}
	})
	r.wpPlayBtn.Importance = widget.SuccessImportance

	r.wpBtns = container.NewGridWithColumns(1, r.wpActionBtn)
	r.wpBox = container.NewVBox(hLine(discordCardBorder), r.wpTitle, r.wpMembers, r.wpBtns)
	r.wpBox.Hide()

	top := container.NewBorder(nil, nil, container.NewCenter(r.fileIcon), nil,
		container.NewVBox(r.fileName, r.fileMeta))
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

// SetMessage Р·Р°РїРѕР»РЅСЏРµС‚ СЃС‚СЂРѕРєСѓ РґР°РЅРЅС‹РјРё СЃРѕРѕР±С‰РµРЅРёСЏ.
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

// updateFileCard РѕР±РЅРѕРІР»СЏРµС‚ СЃРѕРґРµСЂР¶РёРјРѕРµ РєР°СЂС‚РѕС‡РєРё С„Р°Р№Р»Р° Рё СЃРµРєС†РёРё Watch Party.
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
	icon := "рџ“¦"
	switch kind {
	case "video":
		icon = "рџЋ¬"
	case "image":
		icon = "рџ–ј"
	}
	r.fileIcon.SetText(icon)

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
		metaText += fmt.Sprintf("  В·  СЃРёРґРѕРІ: %d", st.Seeds)
	} else {
		metaText += "  В·  СЃРёРґРѕРІ: вЂ¦"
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
		r.fileStatus.SetText(fmt.Sprintf("РЎРєР°С‡РёРІР°РЅРёРµ: %.0f%% (%.1f РњР‘/СЃ)", progress*100, st.SpeedMBps))
	case done:
		progress = 1
		r.fileStatus.SetText("Р“РѕС‚РѕРІРѕ (100%)")
	case st.ErrMsg != "":
		r.fileStatus.SetText("РћС€РёР±РєР°: " + st.ErrMsg)
	default:
		r.fileStatus.SetText("РќРµ СЃРєР°С‡Р°РЅРѕ")
	}
	r.fileProgress.SetValue(progress)

	if done {
		r.fileDlBtn.SetText("рџ“‚ РћС‚РєСЂС‹С‚СЊ РїР°РїРєСѓ")
	} else {
		r.fileDlBtn.SetText("в¬‡ РЎРєР°С‡Р°С‚СЊ")
	}
	if st.Downloading {
		r.fileDlBtn.Disable()
	} else {
		r.fileDlBtn.Enable()
	}

	showWatch := kind == "video" || kind == "image"
	if showWatch {
		if st.Downloading {
			r.fileWatchBtn.SetText("вЏі Р—Р°РіСЂСѓР·РєР°вЂ¦")
			r.fileWatchBtn.Disable()
		} else {
			r.fileWatchBtn.SetText("в–¶ РЎРјРѕС‚СЂРµС‚СЊ")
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

	// РЎРµРєС†РёСЏ Watch Party С‚РѕР»СЊРєРѕ РґР»СЏ РІРёРґРµРѕС„Р°Р№Р»РѕРІ.
	if kind == "video" {
		r.wpBox.Show()
		wp, active := watchPartyState{}, false
		if r.app != nil {
			wp, active = r.app.getWatchPartySnapshot(msg.FileID)
		}
		if !active {
			r.wpTitle.SetText("рџЌї РЎРѕРІРјРµСЃС‚РЅС‹Р№ РїСЂРѕСЃРјРѕС‚СЂ")
			r.wpMembers.SetText("РЎРёРЅС…СЂРѕРЅРЅС‹Р№ РєРёРЅРѕС‚РµР°С‚СЂ С‡РµСЂРµР· mpv СЃ Р°РІС‚Рѕ-РїСЂРµРґР·Р°РіСЂСѓР·РєРѕР№")
			r.wpActionBtn.SetText("рџЌї РЎРѕР·РґР°С‚СЊ РѕР±С‰РёР№ РїСЂРѕСЃРјРѕС‚СЂ")
			r.wpActionBtn.Importance = widget.MediumImportance
			r.wpActionBtn.Enable()
			r.wpPlayBtn.Hide()
			r.wpBtns.Layout = layout.NewGridLayoutWithColumns(1)
			r.wpBtns.Objects = []fyne.CanvasObject{r.wpActionBtn}
		} else {
			stateText := "РїР°СѓР·Р°"
			if wp.Playing {
				stateText = "РёРґС‘С‚ РїРѕРєР°Р·"
			}
			host := wp.Host
			if host == "" {
				host = "СѓС‡Р°СЃС‚РЅРёРє"
			}
			r.wpTitle.SetText(fmt.Sprintf("рџЌї РћР±С‰РёР№ РїСЂРѕСЃРјРѕС‚СЂ (%s) В· %s", host, stateText))
			r.wpMembers.SetText("Р—СЂРёС‚РµР»Рё: " + formatWatchPartyMembers(wp.Members))

			if !wp.Joined {
				r.wpActionBtn.SetText("вћ• РџСЂРёСЃРѕРµРґРёРЅРёС‚СЊСЃСЏ")
				r.wpActionBtn.Importance = widget.HighImportance
				r.wpActionBtn.Enable()
				r.wpPlayBtn.Hide()
				r.wpBtns.Layout = layout.NewGridLayoutWithColumns(1)
				r.wpBtns.Objects = []fyne.CanvasObject{r.wpActionBtn}
			} else {
				r.wpActionBtn.SetText("вњ“ Р’С‹ РІ РїСЂРѕСЃРјРѕС‚СЂРµ")
				r.wpActionBtn.Importance = widget.LowImportance
				r.wpActionBtn.Disable()

				if wp.Playing {
					r.wpPlayBtn.SetText("вЏё РџР°СѓР·Р° РґР»СЏ РІСЃРµС…")
					r.wpPlayBtn.Importance = widget.WarningImportance
				} else {
					r.wpPlayBtn.SetText("в–¶ РЎС‚Р°СЂС‚ РґР»СЏ РІСЃРµС…")
					r.wpPlayBtn.Importance = widget.SuccessImportance
				}
				if done {
					r.wpPlayBtn.Enable()
				} else {
					r.wpPlayBtn.SetText("вЏі Р–РґС‘Рј 100%вЂ¦")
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

// truncateRunes РѕР±СЂРµР·Р°РµС‚ СЃС‚СЂРѕРєСѓ РґРѕ max СЃРёРјРІРѕР»РѕРІ (runes), РґРѕР±Р°РІР»СЏСЏ РјРЅРѕРіРѕС‚РѕС‡РёРµ.
func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max < 1 {
		return ""
	}
	return string(runes[:max-1]) + "вЂ¦"
}

// formatFileSize С„РѕСЂРјР°С‚РёСЂСѓРµС‚ СЂР°Р·РјРµСЂ С„Р°Р№Р»Р° РІ СѓРґРѕР±РѕС‡РёС‚Р°РµРјРѕРј РІРёРґРµ.
func formatFileSize(size int64) string {
	if size < 0 {
		size = 0
	}
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d Р‘", size)
	}
	units := []string{"РљР‘", "РњР‘", "Р“Р‘", "РўР‘"}
	value := float64(size)
	idx := -1
	for value >= unit && idx < len(units)-1 {
		value /= unit
		idx++
	}
	return fmt.Sprintf("%.1f %s", value, units[idx])
}

// ---------- РўРµРјР° РїРѕР»СЏ РІРІРѕРґР° С‡Р°С‚Р° ----------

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

// ---------- Р Р°СЃРєР»Р°РґРєР° Р»РµРЅС‚С‹ С‡Р°С‚Р° ----------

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

// ---------- РџР°РЅРµР»СЊ С‡Р°С‚Р° ----------

func (a *App) buildChatPanel() fyne.CanvasObject {
	if a.chatHistory == nil {
		a.chatHistory = make(map[uint32][]ChatMessage)
	}

	a.chatTitle = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	a.chatTitle.SizeName = theme.SizeNameSubHeadingText
	a.chatTitle.Truncation = fyne.TextTruncateEllipsis
	header := container.NewBorder(nil, hLine(discordCardBorder), nil, nil, container.NewPadded(a.chatTitle))

	a.chatMeasurer = widget.NewLabel("")
	a.chatMeasurer.Wrapping = fyne.TextWrapWord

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

	a.chatPlusBtn = widget.NewButton("+", func() {
		a.chooseAndUploadFile()
	})
	a.chatPlusBtn.Importance = widget.LowImportance

	a.chatEntry = widget.NewEntry()
	a.chatEntry.SetPlaceHolder(chatInputPlaceholder)
	a.chatEntry.OnSubmitted = func(string) {
		a.sendChatMessage()
	}

	a.chatSendBtn = widget.NewButton("вћ¤", func() {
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

func (a *App) updateChatHeader() {
	if a.chatTitle == nil {
		return
	}
	title := "# Р’ СЃРµС‚Рё (РѕР±С‰РёР№ С‡Р°С‚)"
	if a.chatChannelID != 0 {
		if ch, ok := a.findChannel(a.chatChannelID); ok && ch.Name != "" {
			title = "# " + ch.Name
		} else {
			title = fmt.Sprintf("# РљРѕРјРЅР°С‚Р° %d", a.chatChannelID)
		}
	}
	if a.chatTitle.Text != title {
		a.chatTitle.SetText(title)
	}
}

func (a *App) setChatChannel(channelID uint32) {
	if a.chatChannelID == channelID {
		a.updateChatHeader()
		return
	}
	a.chatChannelID = channelID
	a.updateChatHeader()
	a.refreshChatList(true)
}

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

// ---------- РСЃС‚РѕСЂРёСЏ Рё РѕС‚РїСЂР°РІРєР° ----------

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

func (a *App) chatSelfNick() string {
	if a.roster != nil {
		if u, ok := a.roster.Users[a.roster.SelfSession]; ok && u.Name != "" {
			return u.Name
		}
	}
	if n := strings.TrimSpace(a.cfg.Nickname); n != "" {
		return n
	}
	return "Р’С‹"
}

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

func (a *App) sendChatMessage() {
	if a.chatEntry == nil || !a.connected {
		return
	}
	text := strings.TrimSpace(a.chatEntry.Text)
	if text == "" {
		return
	}
	if err := a.mumble.SendChannelMessage(text); err != nil {
		a.setStatusNote("РћС€РёР±РєР° С‡Р°С‚Р°: "+err.Error(), true)
		return
	}
	a.chatEntry.SetText("")
	if strings.HasPrefix(a.statusNote, "РћС€РёР±РєР° С‡Р°С‚Р°:") {
		a.setStatusNote("", false)
	}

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

// ---------- Р¤Р°Р№Р»С‹: СЃРѕСЃС‚РѕСЏРЅРёРµ РєР°СЂС‚РѕС‡РµРє, P2P, РѕС‚РїСЂР°РІРєР° Рё СЃРєР°С‡РёРІР°РЅРёРµ ----------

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

func (a *App) refreshFileSeeds(id string) {
	if a.p2p == nil || strings.TrimSpace(id) == "" {
		return
	}
	go func() {
		meta, seeds, err := a.p2p.FetchMeta(id)
		if err != nil {
			return
		}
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
			a.refreshChatList(false)
		})
	}()
}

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

func (a *App) chooseAndUploadFile() {
	if !a.connected {
		a.setStatusNote("Р”Р»СЏ РѕС‚РїСЂР°РІРєРё С„Р°Р№Р»Р° РїРѕРґРєР»СЋС‡РёС‚РµСЃСЊ Рє СЃРµСЂРІРµСЂСѓ", true)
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
		dialog.ShowInformation("Р¤Р°Р№Р»", "РќРµР»СЊР·СЏ РѕС‚РїСЂР°РІРёС‚СЊ РїР°РїРєСѓ вЂ” РІС‹Р±РµСЂРёС‚Рµ С„Р°Р№Р».", a.win)
		return
	}
	name := filepath.Base(localPath)
	a.setStatusNote(fmt.Sprintf("Р—Р°РіСЂСѓР·РєР° В«%sВ»: 0%%", name), false)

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
				a.setStatusNote(fmt.Sprintf("Р—Р°РіСЂСѓР·РєР° В«%sВ»: %.0f%%", name, pct), false)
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
				dialog.ShowError(fmt.Errorf("РќРµ СѓРґР°Р»РѕСЃСЊ Р·Р°РіСЂСѓР·РёС‚СЊ В«%sВ»: %w", name, uploadErr), a.win)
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
			a.sendFileChatMessage(meta, fileKindForName(meta.Name))
		})
	}()
}

func (a *App) sendFileChatMessage(meta *FileMeta, kind string) {
	if meta == nil {
		return
	}
	text := formatFileChatPayload(meta.ID, kind, meta.Size, meta.Name)
	if err := a.mumble.SendChannelMessage(text); err != nil {
		a.setStatusNote("РћС€РёР±РєР° С‡Р°С‚Р°: "+err.Error(), true)
		dialog.ShowError(fmt.Errorf("Р¤Р°Р№Р» Р·Р°РіСЂСѓР¶РµРЅ, РЅРѕ СЃРѕРѕР±С‰РµРЅРёРµ РЅРµ РѕС‚РїСЂР°РІР»РµРЅРѕ: %w", err), a.win)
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

func (a *App) onFileCardDownload(msg ChatMessage) {
	done := a.getFileCard(msg.FileID).Done || (a.p2p != nil && a.p2p.IsComplete(msg.FileID))
	if done {
		a.openDownloadsFolder()
		return
	}
	a.startFileDownload(msg, false)
}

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
		a.reportWatchPartyProgress(msg.FileID, 100)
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
			pct := int(progress * 100)
			if pct > 99 {
				pct = 99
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
				a.reportWatchPartyProgress(id, pct)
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
				dialog.ShowError(fmt.Errorf("РќРµ СѓРґР°Р»РѕСЃСЊ СЃРєР°С‡Р°С‚СЊ В«%sВ»: %w", msg.FileName, err), a.win)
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

func (a *App) openDownloadsFolder() {
	if a.p2p == nil {
		return
	}
	if err := exec.Command("explorer.exe", a.p2p.Dir()).Start(); err != nil {
		dialog.ShowError(fmt.Errorf("РќРµ СѓРґР°Р»РѕСЃСЊ РѕС‚РєСЂС‹С‚СЊ РїР°РїРєСѓ: %w", err), a.win)
	}
}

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
		dialog.ShowError(fmt.Errorf("Р¤Р°Р№Р» РЅРµ РЅР°Р№РґРµРЅ: %s", path), a.win)
		return
	}

	if msg.FileKind == "image" {
		cmd := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", path)
		if err := cmd.Start(); err != nil {
			dialog.ShowError(fmt.Errorf("РќРµ СѓРґР°Р»РѕСЃСЊ РѕС‚РєСЂС‹С‚СЊ РёР·РѕР±СЂР°Р¶РµРЅРёРµ: %w", err), a.win)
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
