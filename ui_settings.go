package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

// ---------- Единое окно «Настройки» ----------

// openSettings открывает окно настроек на указанном разделе
// ("mic", "output", "stream"; пусто — раздел по умолчанию «Микрофон»).
func (a *App) openSettings(section string) {
	if a.closing.Load() {
		return
	}
	if a.settingsWin == nil {
		a.buildSettingsWindow()
	}
	if !a.settingsOpen {
		a.settingsOpen = true
		a.startSettingsTicker()
		a.syncAudioDevices()
	}
	a.reloadMicrophones()
	a.reloadOutputDevices()
	a.selectSettingsSection(section)
	a.settingsWin.Show()
	a.settingsWin.RequestFocus()
}

func (a *App) buildSettingsWindow() {
	w := a.fyneApp.NewWindow("Bunker — Настройки")
	w.Resize(fyne.NewSize(float32(a.cfg.SettingsWinW), float32(a.cfg.SettingsWinH)))
	a.settingsWin = w

	a.settingsPages = map[string]fyne.CanvasObject{
		"mic":     a.buildMicSettingsPage(),
		"output":  a.buildOutputSettingsPage(),
		"stream":  a.buildStreamSettingsPage(),
		"network": a.buildNetworkSettingsPage(),
		"updates": a.buildUpdateSettingsPage(),
	}
	a.settingsSection = "mic"
	a.settingsRight = container.NewStack(a.settingsPages["mic"])

	nav := a.buildSettingsNav()
	navPanel := container.New(fixedWidthLayout{250},
		coloredPanel(discordChannelsBg, container.NewPadded(nav)))

	a.settingsScroll = container.NewVScroll(a.settingsRight)
	rightPanel := coloredPanel(discordMainBg, container.NewPadded(a.settingsScroll))

	w.SetContent(container.NewBorder(nil, nil, navPanel, nil, rightPanel))
	w.SetCloseIntercept(func() { a.closeSettings() })
	w.CenterOnScreen()
}

func (a *App) buildSettingsNav() fyne.CanvasObject {
	nav := container.NewVBox(
		sectionTitle("Настройки"),
		hLine(discordServersBg),
	)
	a.settingsNavBtns = map[string]*widget.Button{}
	sections := []struct {
		id    string
		title string
	}{
		{"mic", "Исходящий звук (Микрофон)"},
		{"output", "Входящий звук (Вывод)"},
		{"stream", "Стрим экрана"},
		{"network", "Скорость сети"},
		{"updates", "Обновления"},
	}
	for _, s := range sections {
		id := s.id
		btn := widget.NewButton(s.title, func() { a.selectSettingsSection(id) })
		btn.Alignment = widget.ButtonAlignLeading
		btn.Importance = widget.LowImportance
		a.settingsNavBtns[id] = btn
		nav.Add(btn)
	}
	version := mutedLabel("Версия: Bunker " + displayVersion(AppVersion))
	return container.NewBorder(nil, version, nil, nil, nav)
}

// selectSettingsSection переключает правую часть окна настроек.
func (a *App) selectSettingsSection(id string) {
	if id == "" {
		id = "mic"
	}
	page, ok := a.settingsPages[id]
	if !ok {
		id = "mic"
		page = a.settingsPages["mic"]
	}
	if page == nil || a.settingsRight == nil {
		return
	}
	a.settingsSection = id
	a.settingsRight.Objects = []fyne.CanvasObject{page}
	a.settingsRight.Refresh()
	if a.settingsScroll != nil {
		a.settingsScroll.Refresh()
		a.settingsScroll.ScrollToTop()
	}
	for k, btn := range a.settingsNavBtns {
		if k == id {
			btn.Importance = widget.MediumImportance
		} else {
			btn.Importance = widget.LowImportance
		}
		btn.Refresh()
	}
}

// startSettingsTicker запускает живое обновление VU-метра (35 мс).
func (a *App) startSettingsTicker() {
	done := make(chan struct{})
	a.settingsDone = done
	go func() {
		ticker := time.NewTicker(35 * time.Millisecond)
		defer ticker.Stop()
		ticks := 0
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if a.closing.Load() {
					return
				}
				ticks++
				updateNetwork := ticks%30 == 0
				current, peak := a.audio.MicLevels()
				sending := a.audio.IsTransmitting()
				fyne.Do(func() {
					select {
					case <-done:
						return
					default:
					}
					if a.closing.Load() || !a.settingsOpen {
						return
					}
					if a.vuMeter != nil {
						a.vuMeter.SetLevels(current, peak)
						a.vuMeter.SetTransmitting(sending)
					}
					if updateNetwork && a.settingsSection == "network" && a.networkStatusLabel != nil && a.p2p != nil {
						if text := a.p2p.NetworkStatus(); a.networkStatusLabel.Text != text {
							a.networkStatusLabel.SetText(text)
						}
					}
				})
			}
		}
	}()
}

func (a *App) stopSettingsTicker() {
	if a.settingsDone != nil {
		close(a.settingsDone)
		a.settingsDone = nil
	}
	a.settingsOpen = false
}

// closeSettings закрывает окно настроек: прослушка себя всегда выключается.
func (a *App) closeSettings() {
	a.stopSettingsTicker()
	if a.audio != nil {
		a.audio.SetSelfListen(false)
	}
	if a.listenCheck != nil && a.listenCheck.Checked {
		a.listenCheck.SetChecked(false)
	}
	if a.settingsWin != nil {
		// Сохраняем размер окна настроек при его закрытии.
		if sz := a.settingsWin.Canvas().Size(); sz.Width >= 400 && sz.Height >= 300 {
			w, h := int(sz.Width), int(sz.Height)
			if a.cfg.SettingsWinW != w || a.cfg.SettingsWinH != h {
				a.cfg.SettingsWinW = w
				a.cfg.SettingsWinH = h
				a.saveConfig()
			}
		}
		a.settingsWin.Hide()
	}
	a.syncAudioDevices()
}

// ---------- Раздел «Исходящий звук (Микрофон)» ----------

func voiceModeLabel(mode string) string {
	if mode == VoiceModeAlways {
		return "Непрерывная передача"
	}
	return "Активация по голосу"
}

func voiceModeFromLabel(label string) string {
	if label == "Непрерывная передача" {
		return VoiceModeAlways
	}
	return VoiceModeVAD
}

func audioPacketMsLabel(ms int) string {
	return strconv.Itoa(normalizeAudioPacketMs(ms)) + " мс"
}

func audioPacketMsFromLabel(label string) int {
	label = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(label), "мс"))
	ms, err := strconv.Atoi(strings.TrimSpace(label))
	if err != nil {
		return 20
	}
	return normalizeAudioPacketMs(ms)
}

func (a *App) buildMicSettingsPage() fyne.CanvasObject {
	a.micSelect = widget.NewSelect(nil, func(name string) {
		if a.updatingUI || name == "" || name == a.cfg.SelectedMic {
			return
		}
		a.cfg.SelectedMic = name
		a.saveConfig()
		a.applyMicrophone(name)
	})
	a.micSelect.PlaceHolder = "Микрофон по умолчанию"
	a.micRefreshBtn = widget.NewButton("⟳", func() { a.reloadMicrophones() })
	a.micRefreshBtn.Importance = widget.LowImportance
	deviceRow := container.NewBorder(nil, nil, nil, a.micRefreshBtn, a.micSelect)

	a.modeSelect = widget.NewSelect(
		[]string{voiceModeLabel(VoiceModeVAD), voiceModeLabel(VoiceModeAlways)}, nil)
	a.modeSelect.SetSelected(voiceModeLabel(a.cfg.VoiceMode))

	// Локальная прослушка своего микрофона (sidetone) для настройки VAD.
	// Всегда выключается при закрытии окна настроек.
	a.listenCheck = widget.NewCheck("🎧 Прослушать себя (тест отсечки шума)", func(checked bool) {
		a.audio.SetSelfListen(checked)
	})

	a.vuMeter = NewVUMeter()
	silenceDB := clampFloat(a.cfg.VADSilenceDB, micDBFloor, micDBCeil)
	speechDB := clampFloat(a.cfg.VADSpeechDB, micDBFloor, micDBCeil)
	a.vuMeter.SetThresholds(silenceDB, speechDB)
	cur, peak := a.audio.MicLevels()
	a.vuMeter.SetLevels(cur, peak)
	a.vuMeter.SetTransmitting(a.audio.IsTransmitting())

	a.silenceLabel = widget.NewLabel("")
	a.speechLabel = widget.NewLabel("")
	a.holdLabel = widget.NewLabel("")

	a.silenceSlider = widget.NewSlider(micDBFloor, micDBCeil)
	a.silenceSlider.Step = 1
	a.silenceSlider.SetValue(silenceDB)
	a.speechSlider = widget.NewSlider(micDBFloor, micDBCeil)
	a.speechSlider.Step = 1
	a.speechSlider.SetValue(speechDB)
	a.holdSlider = widget.NewSlider(0, 2)
	a.holdSlider.Step = 0.05
	a.holdSlider.SetValue(clampFloat(a.cfg.VADHoldSec, 0, 2))

	a.updateVoiceLabels()
	a.modeSelect.OnChanged = func(string) {
		if a.modeSelect.Selected == "" {
			return
		}
		a.applyVoiceControls()
		a.saveConfig()
	}
	onSlider := func(float64) {
		a.updateVoiceLabels()
		a.applyVoiceControls()
		a.saveConfig()
	}
	a.silenceSlider.OnChanged = onSlider
	a.speechSlider.OnChanged = onSlider
	a.holdSlider.OnChanged = onSlider

	// Сеть и плохой интернет: битрейт, длительность пакета и TCP для голоса.
	bitrate := clampInt(a.cfg.AudioBitrateKbps, 24, 72)
	a.audioBitrateSlider = widget.NewSlider(24, 72)
	a.audioBitrateSlider.Step = 1
	a.audioBitrateSlider.SetValue(float64(bitrate))
	a.audioBitrateLabel = widget.NewLabel(fmt.Sprintf("Битрейт Opus: %d кбит/с", bitrate))
	a.audioBitrateSlider.OnChanged = func(v float64) {
		if a.updatingUI {
			return
		}
		kbps := clampInt(int(math.Round(v)), 24, 72)
		a.cfg.AudioBitrateKbps = kbps
		a.audioBitrateLabel.SetText(fmt.Sprintf("Битрейт Opus: %d кбит/с", kbps))
		a.mumble.SetAudioBitrate(kbps)
	}
	a.audioBitrateSlider.OnChangeEnded = func(float64) {
		if a.updatingUI {
			return
		}
		a.saveConfig()
	}

	a.audioPacketSelect = widget.NewSelect([]string{"10 мс", "20 мс", "40 мс"}, nil)
	a.audioPacketSelect.SetSelected(audioPacketMsLabel(a.cfg.AudioPacketMs))
	a.audioPacketSelect.OnChanged = func(label string) {
		if a.updatingUI || label == "" {
			return
		}
		ms := audioPacketMsFromLabel(label)
		if a.cfg.AudioPacketMs == ms {
			return
		}
		a.cfg.AudioPacketMs = ms
		a.audio.SetPacketDurationMs(ms)
		a.mumble.SetAudioPacketMs(ms)
		a.saveConfig()
	}

	a.forceTCPCheck = widget.NewCheck("Принудительно использовать TCP для голоса", nil)
	a.forceTCPCheck.SetChecked(a.cfg.ForceTCPAudio)
	a.forceTCPCheck.OnChanged = func(checked bool) {
		if a.updatingUI || a.cfg.ForceTCPAudio == checked {
			return
		}
		a.cfg.ForceTCPAudio = checked
		a.mumble.SetForceTCPAudio(checked)
		a.saveConfig()
		if a.connected {
			a.setStatusNote("Настройка «TCP для голоса» сохранена и будет применена при следующем подключении.", false)
		}
	}

	content := container.NewVBox(
		sectionTitle("Исходящий звук (Микрофон)"),
		mutedLabel("Захват звука с микрофона, режим передачи и пороги активации по голосу."),
		widget.NewLabel("Устройство захвата"),
		deviceRow,
		widget.NewLabel("Режим передачи"),
		a.modeSelect,
		a.listenCheck,
		a.vuMeter,
		a.silenceLabel,
		a.silenceSlider,
		a.speechLabel,
		a.speechSlider,
		a.holdLabel,
		a.holdSlider,
		hLine(discordServersBg),
		sectionTitle("Сеть и плохой интернет"),
		mutedLabel("Оптимизация голоса для мобильного и нестабильного интернета."),
		a.audioBitrateLabel,
		a.audioBitrateSlider,
		mutedLabel("24–72 кбит/с: меньше — экономит трафик, больше — лучше качество."),
		widget.NewLabel("Звук на пакет"),
		a.audioPacketSelect,
		mutedLabel("20–40 мс снижает потери пакетов на мобильном интернете"),
		a.forceTCPCheck,
		mutedLabel("Включите при работе через SIM-карту / LTE или VPN, если голос прерывается"),
		mutedLabel("Изменения применяются сразу."),
	)
	return content
}

func (a *App) updateVoiceLabels() {
	if a.silenceLabel == nil || a.silenceSlider == nil || a.speechSlider == nil || a.holdSlider == nil {
		return
	}
	a.holdLabel.SetText(fmt.Sprintf("Удержание голоса (0.00 - 2.00 с): %.2f с", a.holdSlider.Value))
	a.silenceLabel.SetText(fmt.Sprintf("Уровень тишины (закрытие): %.0f dB", a.silenceSlider.Value))
	a.speechLabel.SetText(fmt.Sprintf("Уровень речи (открытие): %.0f dB", a.speechSlider.Value))
}

func (a *App) applyVoiceControls() {
	if a.modeSelect == nil || a.silenceSlider == nil || a.speechSlider == nil || a.holdSlider == nil {
		return
	}
	mode := voiceModeFromLabel(a.modeSelect.Selected)
	sil := clampFloat(math.Round(a.silenceSlider.Value), micDBFloor, micDBCeil)
	sp := clampFloat(math.Round(a.speechSlider.Value), micDBFloor, micDBCeil)
	hold := math.Round(a.holdSlider.Value*100) / 100

	a.cfg.VoiceMode = mode
	a.cfg.VADSilenceDB = sil
	a.cfg.VADSpeechDB = sp
	a.cfg.VADHoldSec = hold
	a.audio.SetVoiceSettings(mode, sil, sp, hold)
	if a.vuMeter != nil {
		a.vuMeter.SetThresholds(sil, sp)
	}
}

func (a *App) reloadMicrophones() {
	if a.micSelect == nil {
		return
	}
	names, err := a.audio.ListCaptureDevices()
	a.updatingUI = true
	defer func() { a.updatingUI = false }()

	if err != nil {
		a.micSelect.SetOptions(nil)
		a.micSelect.ClearSelected()
		return
	}
	a.micSelect.SetOptions(names)

	sel := a.cfg.SelectedMic
	if sel != "" {
		for _, n := range names {
			if n == sel {
				a.micSelect.SetSelected(sel)
				return
			}
		}
	}
	// Пусто = микрофон по умолчанию.
	a.micSelect.ClearSelected()
}

// ---------- Раздел «Входящий звук (Вывод)» ----------

func (a *App) buildOutputSettingsPage() fyne.CanvasObject {
	a.outSelect = widget.NewSelect([]string{defaultOutputDeviceLabel}, nil)
	a.outRefreshBtn = widget.NewButton("⟳", func() { a.reloadOutputDevices() })
	a.outRefreshBtn.Importance = widget.LowImportance
	outRow := container.NewBorder(nil, nil, nil, a.outRefreshBtn, a.outSelect)

	vol := clampInt(a.cfg.MasterOutputVolume, 0, 200)
	a.masterSlider = widget.NewSlider(0, 200)
	a.masterSlider.Step = 1
	a.masterSlider.SetValue(float64(vol))
	a.masterLabel = widget.NewLabel(fmt.Sprintf("Громкость: %d%%", vol))
	a.masterSlider.OnChanged = func(v float64) {
		if a.updatingUI {
			return
		}
		val := clampInt(int(math.Round(v)), 0, 200)
		a.cfg.MasterOutputVolume = val
		a.audio.SetMasterOutputVolume(val)
		a.masterLabel.SetText(fmt.Sprintf("Громкость: %d%%", val))
	}
	a.masterSlider.OnChangeEnded = func(float64) { a.saveConfig() }

	bufMs := clampInt(a.cfg.OutputBufferMs, 10, 150)
	a.bufferSlider = widget.NewSlider(10, 150)
	a.bufferSlider.Step = 1
	a.bufferSlider.SetValue(float64(bufMs))
	a.bufferLabel = widget.NewLabel(fmt.Sprintf("Задержка вывода (буфер): %d мс", bufMs))
	a.bufferSlider.OnChanged = func(v float64) {
		if a.updatingUI {
			return
		}
		ms := clampInt(int(math.Round(v)), 10, 150)
		a.cfg.OutputBufferMs = ms
		a.bufferLabel.SetText(fmt.Sprintf("Задержка вывода (буфер): %d мс", ms))
	}
	a.bufferSlider.OnChangeEnded = func(v float64) {
		if a.updatingUI {
			return
		}
		a.saveConfig()
		ms := clampInt(int(math.Round(v)), 10, 150)
		a.applyOutputBuffer(ms)
	}

	jitterMs := clampInt(a.cfg.JitterBufferMs, minJitterBufferMs, maxJitterBufferMs)
	a.jitterSlider = widget.NewSlider(minJitterBufferMs, maxJitterBufferMs)
	a.jitterSlider.Step = 10
	a.jitterSlider.SetValue(float64(jitterMs))
	a.jitterLabel = widget.NewLabel(fmt.Sprintf("Буфер дрожания (Jitter Buffer): %d мс", jitterMs))
	a.jitterWarning = mutedLabel("")
	a.jitterWarning.Wrapping = fyne.TextWrapWord
	a.updateJitterLabels(jitterMs)
	a.jitterSlider.OnChanged = func(v float64) {
		if a.updatingUI {
			return
		}
		ms := clampInt(int(math.Round(v/10.0))*10, minJitterBufferMs, maxJitterBufferMs)
		a.cfg.JitterBufferMs = ms
		a.updateJitterLabels(ms)
		a.audio.SetJitterBufferMs(ms)
	}
	a.jitterSlider.OnChangeEnded = func(float64) {
		if a.updatingUI {
			return
		}
		a.saveConfig()
	}

	a.outSelect.OnChanged = func(label string) {
		if a.updatingUI || label == "" {
			return
		}
		name := ""
		if label != defaultOutputDeviceLabel {
			name = label
		}
		if name == a.cfg.SelectedOutputDevice {
			return
		}
		a.cfg.SelectedOutputDevice = name
		a.saveConfig()
		a.applyOutputDevice(name)
	}

	content := container.NewVBox(
		sectionTitle("Входящий звук (Вывод)"),
		mutedLabel("Устройство воспроизведения, общая громкость и задержка вывода."),
		widget.NewLabel("Устройство вывода"),
		outRow,
		a.masterLabel,
		a.masterSlider,
		a.bufferLabel,
		a.bufferSlider,
		a.jitterLabel,
		a.jitterSlider,
		a.jitterWarning,
		mutedLabel("Изменения применяются сразу: смена устройства и буфера перезапускает вывод."),
	)
	return content
}

// updateJitterLabels обновляет подпись и предупреждение Jitter Buffer.
func (a *App) updateJitterLabels(ms int) {
	ms = clampInt(ms, minJitterBufferMs, maxJitterBufferMs)
	if a.jitterLabel != nil {
		a.jitterLabel.SetText(fmt.Sprintf("Буфер дрожания (Jitter Buffer): %d мс", ms))
	}
	if a.jitterWarning == nil {
		return
	}
	if ms > 300 {
		a.jitterWarning.SetText("Высокий буфер убирает обрывы на плохой связи, но добавляет задержку голоса.")
		a.jitterWarning.Importance = widget.WarningImportance
	} else {
		a.jitterWarning.SetText("Сглаживает скачки пинга и убирает заикания")
		a.jitterWarning.Importance = widget.LowImportance
	}
	a.jitterWarning.Refresh()
}

// updateStreamBufferLabel обновляет подпись буфера просмотра стрима.
func (a *App) updateStreamBufferLabel(sec float64) {
	if a.streamBufferLabel != nil {
		a.streamBufferLabel.SetText(fmt.Sprintf("Буфер просмотра стрима: %.1f с", sec))
	}
}

// applyConnectionPreset одним кликом переключает буферы для плохой связи
// (SIM/LTE) или возвращает стандартные низколатентные значения.
func (a *App) applyConnectionPreset(badNetwork bool) {
	jitterMs := defaultJitterBufferMs
	streamSec := defaultStreamBufferSec
	packetMs := 20
	if badNetwork {
		jitterMs = 2000
		streamSec = 2.5
		packetMs = 40
	}
	a.cfg.JitterBufferMs = jitterMs
	a.cfg.StreamBufferSec = streamSec
	a.cfg.AudioPacketMs = packetMs
	if a.audio != nil {
		a.audio.SetJitterBufferMs(jitterMs)
		a.audio.SetPacketDurationMs(packetMs)
	}
	if a.mumble != nil {
		a.mumble.SetAudioPacketMs(packetMs)
	}

	a.updatingUI = true
	if a.jitterSlider != nil {
		a.jitterSlider.SetValue(float64(jitterMs))
	}
	if a.streamBufferSlider != nil {
		a.streamBufferSlider.SetValue(streamSec)
	}
	if a.audioPacketSelect != nil {
		a.audioPacketSelect.SetSelected(audioPacketMsLabel(packetMs))
	}
	a.updatingUI = false

	a.updateJitterLabels(jitterMs)
	a.updateStreamBufferLabel(streamSec)
	a.saveConfig()
}

func (a *App) reloadOutputDevices() {
	if a.outSelect == nil {
		return
	}
	names, err := a.audio.ListPlaybackDevices()
	a.updatingUI = true
	defer func() { a.updatingUI = false }()
	if err != nil {
		a.outSelect.SetOptions([]string{defaultOutputDeviceLabel})
		a.outSelect.SetSelected(defaultOutputDeviceLabel)
		return
	}
	opts := append([]string{defaultOutputDeviceLabel}, names...)
	a.outSelect.SetOptions(opts)

	sel := a.cfg.SelectedOutputDevice
	found := false
	if sel != "" {
		for _, n := range names {
			if n == sel {
				found = true
				break
			}
		}
	}
	if sel == "" || !found {
		a.outSelect.SetSelected(defaultOutputDeviceLabel)
		return
	}
	a.outSelect.SetSelected(sel)
}

func (a *App) applyOutputDevice(name string) {
	if a.audio.InitError() != nil {
		return
	}
	go func() {
		if err := a.audio.SetPlaybackDevice(name); err != nil {
			a.showAudioError(err)
		}
	}()
}

func (a *App) applyOutputBuffer(ms int) {
	if a.audio.InitError() != nil {
		return
	}
	go func() {
		if err := a.audio.SetOutputBufferMs(ms); err != nil {
			a.showAudioError(err)
		}
	}()
}

func (a *App) showAudioError(err error) {
	if err == nil || a.closing.Load() {
		return
	}
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		dialog.ShowError(err, a.uiParent())
	})
}

// ---------- Раздел «Стрим экрана» ----------

const (
	streamPlayerMPVLabel    = "mpv (низкая задержка + авто-догон)"
	streamPlayerFFplayLabel = "ffplay (минимальный буфер)"
	streamAudioNoneLabel    = "Без звука"

	streamAudioDeviceHint = "Для захвата звука игр без виртуального кабеля в Windows можно включить «Стерео микшер» (Stereo Mix) в параметрах звука и выбрать его в списке."
	streamAudioWindowHint = "Звук берётся напрямую из выбранного окна (без виртуального кабеля)."
)

// streamUsesWindowAudio сообщает, будет ли звук стрима браться напрямую из окна.
func streamUsesWindowAudio(cfg *Config) bool {
	if cfg == nil || !cfg.StreamCaptureWindowAudio {
		return false
	}
	source := strings.TrimSpace(cfg.StreamSource)
	if !strings.HasPrefix(source, StreamSourceWindowPref) {
		return false
	}
	return strings.TrimSpace(strings.TrimPrefix(source, StreamSourceWindowPref)) != ""
}

func streamPlayerLabel(player string) string {
	if normalizeStreamPlayer(player) == StreamPlayerFFplay {
		return streamPlayerFFplayLabel
	}
	return streamPlayerMPVLabel
}

func streamPlayerFromLabel(label string) string {
	if label == streamPlayerFFplayLabel {
		return StreamPlayerFFplay
	}
	return StreamPlayerMPV
}

const (
	streamResAutoLabel = "Весь экран (родное)"
	streamRes1080Label = "1920x1080 (Full HD)"
	streamRes900Label  = "1600x900"
	streamRes720Label  = "1280x720 (HD)"
)

func streamResolutionLabel(resolution string) string {
	switch normalizeStreamResolution(resolution) {
	case StreamResolution1080p:
		return streamRes1080Label
	case StreamResolution900p:
		return streamRes900Label
	case StreamResolution720p:
		return streamRes720Label
	default:
		return streamResAutoLabel
	}
}

func streamResolutionFromLabel(label string) string {
	switch label {
	case streamRes1080Label:
		return StreamResolution1080p
	case streamRes900Label:
		return StreamResolution900p
	case streamRes720Label:
		return StreamResolution720p
	default:
		return StreamResolutionAuto
	}
}

// captureSourceLabelForID возвращает подпись источника, даже если он сейчас
// не найден в списке (например, сохранённое окно уже закрыто).
func captureSourceLabelForID(id string) string {
	id = strings.TrimSpace(id)
	switch {
	case id == "" || id == StreamSourceDesktop:
		return "Весь экран (основной)"
	case strings.HasPrefix(id, StreamSourceMonitorPref):
		n, err := strconv.Atoi(strings.TrimPrefix(id, StreamSourceMonitorPref))
		if err == nil && n >= 0 {
			return fmt.Sprintf("Монитор %d (недоступен)", n+1)
		}
		return id
	case strings.HasPrefix(id, StreamSourceWindowPref):
		return "Окно: " + strings.TrimPrefix(id, StreamSourceWindowPref) + " (не найдено)"
	default:
		return id
	}
}

func (a *App) reloadStreamSources() {
	if a.streamSourceSelect == nil {
		return
	}
	sources := listCaptureSources()
	a.streamSources = sources
	cur := strings.TrimSpace(a.cfg.StreamSource)
	if cur == "" {
		cur = StreamSourceDesktop
	}
	labels := make([]string, 0, len(sources)+1)
	selLabel := ""
	for _, src := range sources {
		labels = append(labels, src.Label)
		if src.ID == cur {
			selLabel = src.Label
		}
	}
	if selLabel == "" {
		selLabel = captureSourceLabelForID(cur)
		labels = append(labels, selLabel)
	}

	a.updatingUI = true
	a.streamSourceSelect.SetOptions(labels)
	a.streamSourceSelect.SetSelected(selLabel)
	a.updatingUI = false
	a.updateStreamAudioSelectState()
}

// updateStreamAudioSelectState блокирует выбор dshow-устройства, когда звук
// берётся напрямую из выбранного окна, и обновляет подсказку под списком.
func (a *App) updateStreamAudioSelectState() {
	useWindow := streamUsesWindowAudio(a.cfg)
	if a.streamAudioSelect != nil {
		if useWindow {
			a.streamAudioSelect.Disable()
		} else {
			a.streamAudioSelect.Enable()
		}
	}
	if a.streamAudioHint != nil {
		hint := streamAudioDeviceHint
		if useWindow {
			hint = streamAudioWindowHint
		}
		if a.streamAudioHint.Text != hint {
			a.streamAudioHint.SetText(hint)
		}
	}
}

func (a *App) reloadStreamAudioDevices() {
	if a.streamAudioSelect == nil && a.audioStreamDeviceSelect == nil {
		return
	}
	devices := listStreamAudioDevices()
	a.updatingUI = true
	defer func() { a.updatingUI = false }()
	if a.streamAudioSelect != nil {
		setAudioDeviceSelect(a.streamAudioSelect, strings.TrimSpace(a.cfg.StreamAudioDevice), devices)
	}
	if a.audioStreamDeviceSelect != nil {
		setAudioDeviceSelect(a.audioStreamDeviceSelect, strings.TrimSpace(a.cfg.AudioStreamDevice), devices)
	}
}

// setAudioDeviceSelect заполняет выпадающий список аудиоустройств, добавляя
// «Без звука» и сохраняя текущее значение, даже если устройство сейчас не найдено.
func setAudioDeviceSelect(sel *widget.Select, cur string, devices []string) {
	if sel == nil {
		return
	}
	opts := append([]string{streamAudioNoneLabel}, devices...)
	selLabel := streamAudioNoneLabel
	if cur != "" {
		found := false
		for _, dev := range devices {
			if dev == cur {
				found = true
				break
			}
		}
		if !found {
			opts = append(opts, cur)
		}
		selLabel = cur
	}
	sel.SetOptions(opts)
	sel.SetSelected(selLabel)
}

func (a *App) buildStreamSettingsPage() fyne.CanvasObject {
	a.streamSourceSelect = widget.NewSelect(nil, func(label string) {
		if a.updatingUI || label == "" {
			return
		}
		for _, src := range a.streamSources {
			if src.Label == label {
				if a.cfg.StreamSource == src.ID {
					return
				}
				a.cfg.StreamSource = src.ID
				a.saveConfig()
				a.updateStreamAudioSelectState()
				return
			}
		}
	})
	streamSourceRefreshBtn := widget.NewButton("🔄 Обновить", func() {
		a.reloadStreamSources()
		a.reloadStreamAudioDevices()
		a.updateStreamAudioSelectState()
	})
	streamSourceRefreshBtn.Importance = widget.LowImportance
	sourceRow := container.NewBorder(nil, nil, nil, streamSourceRefreshBtn, a.streamSourceSelect)

	a.streamAudioSelect = widget.NewSelect([]string{streamAudioNoneLabel}, func(label string) {
		if a.updatingUI || label == "" {
			return
		}
		dev := ""
		if label != streamAudioNoneLabel {
			dev = label
		}
		if dev == a.cfg.StreamAudioDevice {
			return
		}
		a.cfg.StreamAudioDevice = dev
		a.saveConfig()
	})
	a.audioStreamDeviceSelect = widget.NewSelect([]string{streamAudioNoneLabel}, func(label string) {
		if a.updatingUI || label == "" {
			return
		}
		dev := ""
		if label != streamAudioNoneLabel {
			dev = label
		}
		if dev == a.cfg.AudioStreamDevice {
			return
		}
		a.cfg.AudioStreamDevice = dev
		a.saveConfig()
	})
	a.streamWindowAudioCheck = widget.NewCheck("Захватывать звук выбранного окна", nil)
	a.streamWindowAudioCheck.SetChecked(a.cfg.StreamCaptureWindowAudio)
	a.streamWindowAudioCheck.OnChanged = func(checked bool) {
		if a.updatingUI {
			return
		}
		if a.cfg.StreamCaptureWindowAudio == checked {
			return
		}
		a.cfg.StreamCaptureWindowAudio = checked
		a.saveConfig()
		a.updateStreamAudioSelectState()
	}
	a.streamAudioHint = mutedLabel(streamAudioDeviceHint)
	a.reloadStreamSources()
	a.reloadStreamAudioDevices()
	a.updateStreamAudioSelectState()

	enc := a.cfg.StreamEncoder
	if !isSupportedEncoder(enc) {
		enc = "x264"
	}
	a.streamEncSelect = widget.NewSelect(streamEncoders, nil)
	a.streamEncSelect.SetSelected(enc)

	a.streamPlayerSelect = widget.NewSelect(
		[]string{streamPlayerMPVLabel, streamPlayerFFplayLabel}, nil)
	a.streamPlayerSelect.SetSelected(streamPlayerLabel(a.cfg.StreamPlayer))
	a.streamPlayerSelect.OnChanged = func(label string) {
		if a.updatingUI || label == "" {
			return
		}
		a.cfg.StreamPlayer = streamPlayerFromLabel(label)
		a.saveConfig()
	}

	streamBufferSec := clampFloat(a.cfg.StreamBufferSec, minStreamBufferSec, 4.0)
	a.streamBufferSlider = widget.NewSlider(minStreamBufferSec, 4.0)
	a.streamBufferSlider.Step = 0.5
	a.streamBufferSlider.SetValue(streamBufferSec)
	a.streamBufferLabel = widget.NewLabel(fmt.Sprintf("Буфер просмотра стрима: %.1f с", streamBufferSec))
	a.updateStreamBufferLabel(streamBufferSec)
	a.streamBufferSlider.OnChanged = func(v float64) {
		if a.updatingUI {
			return
		}
		sec := math.Round(v*2) / 2
		sec = clampFloat(sec, minStreamBufferSec, 4.0)
		a.cfg.StreamBufferSec = sec
		a.updateStreamBufferLabel(sec)
	}
	a.streamBufferSlider.OnChangeEnded = func(float64) {
		if a.updatingUI {
			return
		}
		a.saveConfig()
	}

	a.streamResSelect = widget.NewSelect(
		[]string{streamResAutoLabel, streamRes1080Label, streamRes900Label, streamRes720Label}, nil)
	a.streamResSelect.SetSelected(streamResolutionLabel(a.cfg.StreamResolution))
	a.streamResSelect.OnChanged = func(label string) {
		if a.updatingUI || label == "" {
			return
		}
		a.cfg.StreamResolution = streamResolutionFromLabel(label)
		a.saveConfig()
	}

	fps := clampInt(a.cfg.StreamFPS, 5, 60)
	a.streamFPSSlider = widget.NewSlider(5, 60)
	a.streamFPSSlider.Step = 1
	a.streamFPSSlider.SetValue(float64(fps))
	a.streamFPSLabel = widget.NewLabel(fmt.Sprintf("FPS: %d", fps))

	br := clampInt(a.cfg.StreamBitrate, 500, 10000)
	a.streamBitSlider = widget.NewSlider(500, 10000)
	a.streamBitSlider.Step = 100
	a.streamBitSlider.SetValue(float64(br))
	a.streamBitLabel = widget.NewLabel(fmt.Sprintf("Битрейт: %d кбит/с", br))

	a.streamEncSelect.OnChanged = func(s string) {
		if s == "" {
			return
		}
		a.cfg.StreamEncoder = s
		a.saveConfig()
	}
	a.streamFPSSlider.OnChanged = func(v float64) {
		if a.updatingUI {
			return
		}
		f := clampInt(int(math.Round(v)), 5, 60)
		a.cfg.StreamFPS = f
		a.streamFPSLabel.SetText(fmt.Sprintf("FPS: %d", f))
	}
	a.streamFPSSlider.OnChangeEnded = func(float64) { a.saveConfig() }
	a.streamBitSlider.OnChanged = func(v float64) {
		if a.updatingUI {
			return
		}
		b := clampInt(int(math.Round(v/100.0))*100, 500, 10000)
		a.cfg.StreamBitrate = b
		a.streamBitLabel.SetText(fmt.Sprintf("Битрейт: %d кбит/с", b))
	}
	a.streamBitSlider.OnChangeEnded = func(float64) { a.saveConfig() }

	preset := func(fps, bitrate int) {
		a.cfg.StreamFPS = fps
		a.cfg.StreamBitrate = bitrate
		a.streamFPSSlider.SetValue(float64(fps))
		a.streamBitSlider.SetValue(float64(bitrate))
		a.streamFPSLabel.SetText(fmt.Sprintf("FPS: %d", fps))
		a.streamBitLabel.SetText(fmt.Sprintf("Битрейт: %d кбит/с", bitrate))
		a.saveConfig()
	}

	ffmpegStatusLabel := widget.NewLabel("")
	mpvStatusLabel := widget.NewLabel("")
	refreshDepsStatus := func() {
		ffText, mpvText := dependencyStatusText(checkFFmpegInstalled(), checkBinaryInstalled("mpv.exe"))
		ffmpegStatusLabel.SetText(ffText)
		mpvStatusLabel.SetText(mpvText)
	}
	refreshDepsStatus()
	installDepsBtn := widget.NewButton("Установить недостающие компоненты", func() {
		a.installMissingDependenciesFromSettings(refreshDepsStatus)
	})

	content := container.NewVBox(
		sectionTitle("Стрим экрана"),
		mutedLabel("Источник видео, звук, кодировщик, разрешение, частота кадров, битрейт трансляции и плеер просмотра."),
		widget.NewLabel("Источник видео"),
		sourceRow,
		widget.NewLabel("Звук на стриме"),
		a.streamWindowAudioCheck,
		a.streamAudioSelect,
		a.streamAudioHint,
		widget.NewLabel("Устройство для аудиотрансляции"),
		a.audioStreamDeviceSelect,
		mutedLabel("Отдельный аудиопоток (только звук) публикуется как <ник>_audio. Для музыки из AIMP/Winamp выберите Stereo Mix или виртуальный аудиокабель."),
		widget.NewLabel("Кодировщик"),
		a.streamEncSelect,
		widget.NewLabel("Разрешение стрима"),
		a.streamResSelect,
		widget.NewLabel("Плеер просмотра стрима"),
		a.streamPlayerSelect,
		a.streamBufferLabel,
		a.streamBufferSlider,
		mutedLabel("Поставьте 2.0–3.0 с, если стрим замирает на 1–2 секунды. Применяется при следующем открытии плеера."),
		widget.NewButton("Режим плохой связи (SIM/LTE: буфер 2 с)", func() { a.applyConnectionPreset(true) }),
		widget.NewButton("Обычный режим", func() { a.applyConnectionPreset(false) }),
		widget.NewLabel("Зависимости (ffmpeg и mpv)"),
		ffmpegStatusLabel,
		mpvStatusLabel,
		installDepsBtn,
		a.streamFPSLabel,
		a.streamFPSSlider,
		a.streamBitLabel,
		a.streamBitSlider,
		widget.NewLabel("Пресеты:"),
		container.NewGridWithColumns(3,
			widget.NewButton("Рабочий стол", func() { preset(15, 2000) }),
			widget.NewButton("Баланс", func() { preset(30, 4500) }),
			widget.NewButton("Игры", func() { preset(60, 7500) }),
		),
		mutedLabel("Изменения применяются при следующем запуске стрима."),
	)
	return content
}

// ---------- Раздел «Скорость сети» ----------

func (a *App) buildNetworkSettingsPage() fyne.CanvasObject {
	parseLimit := func(text string) (int, error) {
		text = strings.TrimSpace(text)
		if text == "" {
			return 0, nil
		}
		v, err := strconv.Atoi(text)
		if err != nil {
			return 0, fmt.Errorf("введите целое число КБ/с")
		}
		if v < 0 {
			v = 0
		}
		if v > 10_000_000 {
			v = 10_000_000
		}
		return v, nil
	}

	dlEntry := widget.NewEntry()
	dlEntry.SetText(strconv.Itoa(a.cfg.DownloadLimitKBps))
	dlEntry.SetPlaceHolder("0")
	ulEntry := widget.NewEntry()
	ulEntry.SetText(strconv.Itoa(a.cfg.UploadLimitKBps))
	ulEntry.SetPlaceHolder("0")
	torrentEntry := widget.NewEntry()
	torrentEntry.SetText(strconv.Itoa(a.cfg.TorrentMaxDownloadKBps))
	torrentEntry.SetPlaceHolder("0")

	fixedPortCheck := widget.NewCheck("Фиксированный порт P2P", func(bool) {})
	fixedPortCheck.SetChecked(a.cfg.P2PFixedPort > 0)
	fixedPortEntry := widget.NewEntry()
	fixedPortEntry.SetPlaceHolder("47600")
	if a.cfg.P2PFixedPort > 0 {
		fixedPortEntry.SetText(strconv.Itoa(a.cfg.P2PFixedPort))
	} else {
		fixedPortEntry.SetText("47600")
	}
	upnpCheck := widget.NewCheck("UPnP: автоматически пробросить порт на роутере (TCP)", func(bool) {})
	upnpCheck.SetChecked(a.cfg.P2PUPnP)

	a.networkStatusLabel = widget.NewLabel("")
	a.networkStatusLabel.Wrapping = fyne.TextWrapWord
	if a.p2p != nil {
		a.networkStatusLabel.SetText(a.p2p.NetworkStatus())
	}

	statusLabel := widget.NewLabel("")
	statusLabel.Wrapping = fyne.TextWrapWord
	statusLabel.Importance = widget.LowImportance
	applyBtn := widget.NewButton("Применить", func() {
		dl, err := parseLimit(dlEntry.Text)
		if err != nil {
			statusLabel.SetText("Скачивание: " + err.Error())
			return
		}
		ul, err := parseLimit(ulEntry.Text)
		if err != nil {
			statusLabel.SetText("Раздача: " + err.Error())
			return
		}
		torrentDL, err := parseLimit(torrentEntry.Text)
		if err != nil {
			statusLabel.SetText("Торрент-скачивание: " + err.Error())
			return
		}
		fixedPort := 0
		if fixedPortCheck.Checked {
			raw := strings.TrimSpace(fixedPortEntry.Text)
			v, err := strconv.Atoi(raw)
			if err != nil || v < 1 || v > 65535 {
				statusLabel.SetText("Порт P2P: введите число от 1 до 65535")
				return
			}
			fixedPort = v
		}
		upnp := upnpCheck.Checked
		a.cfg.DownloadLimitKBps = dl
		a.cfg.UploadLimitKBps = ul
		a.cfg.TorrentMaxDownloadKBps = torrentDL
		a.cfg.P2PFixedPort = fixedPort
		a.cfg.P2PUPnP = upnp
		if a.p2p != nil {
			a.p2p.SetDownloadLimitKBps(dl)
			a.p2p.SetUploadLimitKBps(ul)
			a.p2p.SetNetworkOptions(fixedPort, upnp)
		}
		a.setTorrentDownloadLimitKBps(torrentDL)
		a.saveConfig()
		dlEntry.SetText(strconv.Itoa(dl))
		ulEntry.SetText(strconv.Itoa(ul))
		torrentEntry.SetText(strconv.Itoa(torrentDL))
		statusLabel.SetText(fmt.Sprintf("Настройки сети применены: скачивание %s, раздача %s, торрент %s", formatKBps(dl), formatKBps(ul), formatKBps(torrentDL)))
		if a.p2p != nil {
			a.networkStatusLabel.SetText(a.p2p.NetworkStatus())
		}
	})
	// Enter в поле также применяет настройки.
	dlEntry.OnSubmitted = func(string) { applyBtn.OnTapped() }
	ulEntry.OnSubmitted = func(string) { applyBtn.OnTapped() }
	torrentEntry.OnSubmitted = func(string) { applyBtn.OnTapped() }
	fixedPortEntry.OnSubmitted = func(string) { applyBtn.OnTapped() }

	content := container.NewVBox(
		sectionTitle("Скорость сети"),
		mutedLabel("Ограничение скорости скачивания файлов и P2P-раздачи. Укажите значение в КБ/с; 0 = без ограничений."),
		widget.NewLabel("Скачивание (КБ/с):"),
		dlEntry,
		widget.NewLabel("Раздача P2P (КБ/с):"),
		ulEntry,
		widget.NewLabel("Торрент-скачивание (КБ/с):"),
		torrentEntry,
		sectionTitle("P2P-соединения"),
		mutedLabel("Обмен LAN-адресами включён всегда: участники одной локальной сети скачивают файлы и видео напрямую, минуя сервер."),
		fixedPortCheck,
		widget.NewLabel("Порт P2P (1–65535):"),
		fixedPortEntry,
		upnpCheck,
		mutedLabel("Если фиксированный порт занят, Bunker выберет свободный. UPnP не поможет за CGNAT/двойным NAT; для ручного проброса откройте этот TCP-порт на роутере."),
		applyBtn,
		statusLabel,
		a.networkStatusLabel,
		mutedLabel("Настройки применяются сразу и сохраняются в config.json."),
	)
	return content
}

func formatKBps(kbps int) string {
	if kbps <= 0 {
		return "без ограничений"
	}
	if kbps >= 1024 {
		return fmt.Sprintf("%.2f МБ/с (%d КБ/с)", float64(kbps)/1024.0, kbps)
	}
	return fmt.Sprintf("%d КБ/с", kbps)
}

// ---------- Раздел «Обновления» ----------

func (a *App) buildUpdateSettingsPage() fyne.CanvasObject {
	a.updateVersionLabel = widget.NewLabelWithStyle(
		"Текущая версия: Bunker "+displayVersion(AppVersion),
		fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	a.updateStatusLabel = widget.NewLabel("Проверка обновлений с GitHub (" + defaultUpdateRepo + ")")
	a.updateStatusLabel.Wrapping = fyne.TextWrapWord
	a.updateCheckBtn = widget.NewButton("Проверить обновления", func() {
		a.checkForUpdatesManual()
	})

	content := container.NewVBox(
		sectionTitle("Обновления"),
		mutedLabel("Bunker автоматически проверяет новые релизы на GitHub при запуске. Обновление безопасно заменяет Bunker.exe через .old с проверкой SHA-256 и перезапускает приложение."),
		a.updateVersionLabel,
		a.updateCheckBtn,
		a.updateStatusLabel,
		mutedLabel("Репозиторий релизов: github.com/"+defaultUpdateRepo),
	)
	return content
}
