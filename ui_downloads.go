package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

const downloadsRefreshInterval = 500 * time.Millisecond

// downloadRowUI — виджеты одной строки в окне «Загрузки».
type downloadRowUI struct {
	id   string
	box  fyne.CanvasObject
	name *widget.Label
	meta *widget.Label
	bar  *widget.ProgressBar
	stat *widget.Label

	pauseBtn  *widget.Button
	openBtn   *widget.Button
	folderBtn *widget.Button
	removeBtn *widget.Button

	info          DownloadInfo
	hasInfo       bool
	pauseDisabled bool
	openDisabled  bool

	nameText    string
	metaText    string
	statText    string
	progress    float64
	progressSet bool
}

// updateDownloadsButton обновляет компактную кнопку и счётчик активных
// загрузок в нижней панели. Вызывать в UI-потоке.
func (a *App) updateDownloadsButton() {
	if a == nil || a.downloadsBtn == nil {
		return
	}
	n := 0
	if a.p2p != nil {
		n = a.p2p.ActiveDownloadsCount()
	}
	text := "Загрузки"
	if n > 0 {
		text = fmt.Sprintf("Загрузки (%d)", n)
	}
	if text != a.downloadsBtnText {
		a.downloadsBtnText = text
		a.downloadsBtn.SetText(text)
	}
}

// newDownloadsButton создаёт компактную кнопку «Загрузки» для нижней панели.
func (a *App) newDownloadsButton() *widget.Button {
	btn := widget.NewButtonWithIcon("Загрузки", theme.DownloadIcon(), func() {
		a.openDownloadsWindow()
	})
	btn.Importance = widget.LowImportance
	return btn
}

// openDownloadsWindow лениво создаёт диалог «Загрузки» (без второго окна ОС)
// и запускает обновление раз в ~500 мс только пока он открыт.
func (a *App) openDownloadsWindow() {
	if a == nil || a.closing.Load() || a.win == nil {
		return
	}
	if a.downloadsOpen {
		if a.downloadsDialog != nil {
			a.downloadsDialog.Show()
			a.downloadsDialog.Refresh()
		}
		a.refreshDownloadsWindow()
		return
	}

	a.downloadsGen++
	gen := a.downloadsGen
	a.downloadsOpen = true
	a.downloadsRows = make(map[string]*downloadRowUI)
	a.downloadsOrderSig = ""

	a.downloadsList = container.NewVBox()
	a.downloadsEmpty = widget.NewLabel("Загрузок пока нет.")
	a.downloadsEmpty.Alignment = fyne.TextAlignCenter
	a.downloadsScroll = container.NewVScroll(a.downloadsList)
	a.downloadsScroll.SetMinSize(fyne.NewSize(560, 340))

	closeBtn := widget.NewButton("Закрыть", func() { a.closeDownloadsWindow() })
	header := container.NewBorder(nil, nil, nil, closeBtn,
		widget.NewLabelWithStyle("Локальные загрузки", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}))
	listStack := container.NewStack(a.downloadsScroll, a.downloadsEmpty)
	content := container.NewBorder(container.NewPadded(header), nil, nil, nil,
		container.NewPadded(listStack))

	d := dialog.NewCustomWithoutButtons("Загрузки", content, a.win)
	a.downloadsDialog = d
	d.SetOnClosed(func() { a.cleanupDownloadsWindow(gen) })
	a.refreshDownloadsWindow()
	d.Show()
	a.scheduleDownloadsRefresh(gen)
}

// closeDownloadsWindow скрывает диалог и освобождает его виджеты.
func (a *App) closeDownloadsWindow() {
	if a == nil {
		return
	}
	d := a.downloadsDialog
	a.cleanupDownloadsWindow(0)
	if d != nil {
		d.Hide()
	}
}

// cleanupDownloadsWindow останавливает таймер и обнуляет ссылки на виджеты.
func (a *App) cleanupDownloadsWindow(gen int) {
	if a == nil {
		return
	}
	if gen != 0 && gen != a.downloadsGen {
		return
	}
	if a.downloadsRefresh != nil {
		a.downloadsRefresh.Stop()
		a.downloadsRefresh = nil
	}
	a.downloadsOpen = false
	a.downloadsGen++
	a.downloadsDialog = nil
	a.downloadsList = nil
	a.downloadsScroll = nil
	a.downloadsEmpty = nil
	a.downloadsRows = nil
	a.downloadsOrderSig = ""
}

func (a *App) scheduleDownloadsRefresh(gen int) {
	if a == nil || !a.downloadsOpen || a.closing.Load() || a.downloadsGen != gen {
		return
	}
	if a.downloadsRefresh != nil {
		a.downloadsRefresh.Stop()
	}
	a.downloadsRefresh = time.AfterFunc(downloadsRefreshInterval, func() {
		fyne.Do(func() {
			if a.closing.Load() || !a.downloadsOpen || a.downloadsGen != gen {
				return
			}
			a.refreshDownloadsWindow()
			a.scheduleDownloadsRefresh(gen)
		})
	})
}

// refreshDownloadsWindow обновляет список локальных загрузок, переиспользуя
// уже созданные строки и перестраивая порядок только при его изменении.
func (a *App) refreshDownloadsWindow() {
	if a == nil || !a.downloadsOpen || a.closing.Load() {
		return
	}
	if a.downloadsList == nil || a.downloadsRows == nil {
		return
	}
	var downloads []DownloadInfo
	if a.p2p != nil {
		downloads = a.p2p.Downloads()
	}
	seen := make(map[string]bool, len(downloads))
	order := make([]string, 0, len(downloads))
	for _, d := range downloads {
		if d.ID == "" {
			continue
		}
		if seen[d.ID] {
			continue
		}
		seen[d.ID] = true
		order = append(order, d.ID)
		row := a.downloadsRows[d.ID]
		if row == nil {
			row = a.newDownloadRow(d.ID)
			a.downloadsRows[d.ID] = row
		}
		row.update(d)
	}
	for id := range a.downloadsRows {
		if !seen[id] {
			delete(a.downloadsRows, id)
		}
	}
	if a.downloadsEmpty != nil {
		if len(order) == 0 {
			a.downloadsEmpty.Show()
		} else {
			a.downloadsEmpty.Hide()
		}
	}

	sig := strings.Join(order, "\x00")
	if sig != a.downloadsOrderSig {
		a.downloadsOrderSig = sig
		objs := make([]fyne.CanvasObject, 0, len(order))
		for _, id := range order {
			if row := a.downloadsRows[id]; row != nil {
				objs = append(objs, row.box)
			}
		}
		a.downloadsList.Objects = objs
		a.downloadsList.Refresh()
		if a.downloadsScroll != nil {
			a.downloadsScroll.Refresh()
		}
	}
	a.updateDownloadsButton()
}

func (a *App) newDownloadRow(id string) *downloadRowUI {
	name := widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	name.Truncation = fyne.TextTruncateEllipsis
	meta := mutedLabel("")
	bar := widget.NewProgressBar()
	bar.Min = 0
	bar.Max = 1
	stat := widget.NewLabel("")
	stat.Truncation = fyne.TextTruncateEllipsis

	pauseBtn := widget.NewButton("Пауза", func() { a.onDownloadPause(id) })
	openBtn := widget.NewButton("Открыть", func() { a.onDownloadOpen(id) })
	folderBtn := widget.NewButton("В папке", func() { a.onDownloadReveal(id) })
	removeBtn := widget.NewButton("Убрать из списка", func() { a.onDownloadRemove(id) })
	openBtn.Disable()
	pauseBtn.Importance = widget.MediumImportance
	openBtn.Importance = widget.LowImportance
	folderBtn.Importance = widget.LowImportance
	removeBtn.Importance = widget.LowImportance

	buttons := container.NewHBox(pauseBtn, openBtn, folderBtn, removeBtn)
	body := container.NewVBox(
		name,
		bar,
		container.NewBorder(nil, nil, nil, meta, stat),
		buttons,
	)
	return &downloadRowUI{
		id:           id,
		box:          makeCard(body),
		name:         name,
		meta:         meta,
		bar:          bar,
		stat:         stat,
		pauseBtn:     pauseBtn,
		openBtn:      openBtn,
		folderBtn:    folderBtn,
		removeBtn:    removeBtn,
		openDisabled: true,
	}
}

func (r *downloadRowUI) update(d DownloadInfo) {
	r.info = d
	r.hasInfo = true

	name := d.Name
	if name == "" {
		name = "file"
	}
	if name != r.nameText {
		r.nameText = name
		r.name.SetText(name)
	}

	speedText := "0.00 МБ/с"
	if d.Active {
		speedText = fmt.Sprintf("%.2f МБ/с", d.SpeedMBps)
	}
	metaText := formatFileSize(d.Size) + "  ·  " + speedText
	if metaText != r.metaText {
		r.metaText = metaText
		r.meta.SetText(metaText)
	}

	progress := d.Progress
	if progress < 0 {
		progress = 0
	}
	if progress > 1 {
		progress = 1
	}
	if !r.progressSet || progress != r.progress {
		r.progressSet = true
		r.progress = progress
		r.bar.SetValue(progress)
	}

	chunkSources := ""
	if d.P2POnly && d.PeerChunks > 0 {
		chunkSources = fmt.Sprintf("P2P: %d", d.PeerChunks)
	} else if d.ServerChunks+d.PeerChunks > 0 {
		chunkSources = fmt.Sprintf("сервер: %d, P2P: %d", d.ServerChunks, d.PeerChunks)
	}
	var status string
	switch {
	case d.Complete:
		if d.SharedSource {
			status = "Раздаётся напрямую (P2P)"
		} else {
			status = "Готово"
		}
		if chunkSources != "" {
			status += " (" + chunkSources + ")"
		}
	case d.WaitingNetwork:
		status = "Ожидание сети"
		if chunkSources != "" {
			status += " • " + chunkSources
		}
	case d.WaitingPeers:
		if d.P2POnly {
			status = "Ожидание хоста (P2P)"
		} else {
			status = "Ожидание пиров (сервер удалил файл)"
		}
		if chunkSources != "" {
			status += " • " + chunkSources
		}
	case d.Active:
		status = fmt.Sprintf("Скачивание • %d%% (сидов: %d)", int(progress*100), d.Seeds)
		if chunkSources != "" {
			status = fmt.Sprintf("Скачивание • %d%% (сидов: %d • %s)", int(progress*100), d.Seeds, chunkSources)
		}
	case d.Paused:
		status = "Пауза"
		if chunkSources != "" {
			status += " (" + chunkSources + ")"
		}
	default:
		status = "Пауза"
		if chunkSources != "" {
			status += " (" + chunkSources + ")"
		}
	}
	if status != r.statText {
		r.statText = status
		r.stat.SetText(status)
	}

	if d.Complete {
		if !r.pauseDisabled {
			r.pauseBtn.Disable()
			r.pauseDisabled = true
		}
		if r.pauseBtn.Text != "Пауза" {
			r.pauseBtn.SetText("Пауза")
		}
	} else {
		if r.pauseDisabled {
			r.pauseBtn.Enable()
			r.pauseDisabled = false
		}
		wantText := "Пауза"
		if d.Paused || d.WaitingNetwork {
			wantText = "Продолжить"
		}
		if r.pauseBtn.Text != wantText {
			r.pauseBtn.SetText(wantText)
		}
	}

	if d.Complete {
		if r.openDisabled {
			r.openBtn.Enable()
			r.openDisabled = false
		}
	} else if !r.openDisabled {
		r.openBtn.Disable()
		r.openDisabled = true
	}
}

func (a *App) downloadInfoByID(id string) (DownloadInfo, bool) {
	if a.p2p == nil {
		return DownloadInfo{}, false
	}
	for _, d := range a.p2p.Downloads() {
		if d.ID == id {
			return d, true
		}
	}
	return DownloadInfo{}, false
}

func (a *App) refreshDownloadsUI() {
	if a == nil || a.closing.Load() {
		return
	}
	a.refreshDownloadsWindow()
	a.updateDownloadsButton()
}

func (a *App) onDownloadPause(id string) {
	if a.p2p == nil {
		return
	}
	info, ok := a.downloadInfoByID(id)
	if !ok {
		return
	}
	if info.Paused {
		a.p2p.ResumeDownload(id)
		a.refreshDownloadsUI()
		return
	}
	if !info.Active {
		a.p2p.ResumeDownload(id)
		a.refreshDownloadsUI()
		return
	}
	go func() {
		a.p2p.PauseDownload(id)
		fyne.Do(func() { a.refreshDownloadsUI() })
	}()
}

func (a *App) onDownloadOpen(id string) {
	if a.p2p == nil {
		return
	}
	info, ok := a.downloadInfoByID(id)
	if !ok {
		return
	}
	path := strings.TrimSpace(info.Path)
	if path == "" {
		path = a.p2p.LocalPathByIDName(info.ID, info.Name)
	}
	if _, err := os.Stat(path); err != nil {
		dialog.ShowError(fmt.Errorf("Файл не найден: %s", path), a.win)
		return
	}
	kind := fileKindForName(info.Name)
	if kind == "video" || kind == "image" || kind == "audio" {
		a.openDownloadedFile(ChatMessage{
			Kind:     "file",
			FileID:   info.ID,
			FileName: info.Name,
			FileKind: kind,
			FileSize: info.Size,
		})
		return
	}
	cmd := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", path)
	if err := cmd.Start(); err != nil {
		dialog.ShowError(fmt.Errorf("Не удалось открыть файл: %w", err), a.win)
		return
	}
	go func() { _ = cmd.Wait() }()
}

func (a *App) onDownloadReveal(id string) {
	if a.p2p == nil {
		return
	}
	info, ok := a.downloadInfoByID(id)
	if !ok {
		return
	}
	path := strings.TrimSpace(info.Path)
	if path == "" {
		path = a.p2p.LocalPathByIDName(info.ID, info.Name)
	}
	var err error
	if _, statErr := os.Stat(path); statErr == nil {
		err = exec.Command("explorer.exe", "/select,"+path).Start()
	} else {
		dir := filepath.Dir(path)
		if dir == "" || dir == "." {
			dir = a.p2p.Dir()
		}
		err = exec.Command("explorer.exe", dir).Start()
	}
	if err != nil {
		dialog.ShowError(fmt.Errorf("Не удалось открыть папку: %w", err), a.win)
	}
}

func (a *App) onDownloadRemove(id string) {
	if a.p2p == nil {
		return
	}
	go func() {
		a.p2p.RemoveDownload(id)
		fyne.Do(func() { a.refreshDownloadsUI() })
	}()
}
