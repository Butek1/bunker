package main

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/gen2brain/malgo"
	"layeh.com/gumble/gumble"
)

const (
	// Параметры аудио Mumble: 48000 Hz, моно, int16, период 10 мс (480 фреймов).
	audioSampleRate   = 48000
	audioChannels     = 1
	audioPeriodFrames = 480

	// Максимальное количество сэмплов, буферизуемых на одного пользователя (0.5 c).
	// Если буфер переполнен (воспроизведение затормозило), старые сэмплы отбрасываются.
	maxPendingSamples = audioSampleRate / 2

	// Максимальная длина кадра для fade VAD (100 мс). Обычный кадр 10 мс,
	// запас нужен на случай нестандартного framecount от аудиодрайвера.
	captureFadeMaxFrames = audioSampleRate / 10

	// Кольцо исходящих PCM-кадров: переиспользует буферы между кадрами захвата.
	// Слотов с запасом больше, чем очередь outgoingPipe (32) + удержание gumble.
	outgoingRingSlots = 48
)

// Режимы передачи звука.
const (
	VoiceModeVAD    = "vad"    // активация по голосу (амплитуда)
	VoiceModeAlways = "always" // непрерывная передача
)

// Диапазон измерителя громкости (dBFS) и скорость спада пика.
const (
	micDBFloor = -60.0
	micDBCeil  = 0.0
	// Пик спадает на весь диапазон 60 dB за 1.5 секунды.
	peakDecayDBPerSec = (micDBCeil - micDBFloor) / 1.5
)

// UserResolver сообщает ник и признак «пользователь в той же комнате, что и я».
type UserResolver interface {
	ResolveUser(session uint32) (nick string, inRoom bool)
}

// mixStream — буфер входящих сэмплов одного пользователя.
type mixStream struct {
	buf []int16
}

// AudioEngine отвечает за захват микрофона, воспроизведение и микширование
// входящего звука Mumble через malgo (miniaudio).
type AudioEngine struct {
	// Ленивая инициализация контекста miniaudio: syncAudioDevices вызывается
	// только при первом реальном обращении к устройствам/воспроизведению/захвату.
	initMu  sync.Mutex
	initErr error

	ctx   *malgo.AllocatedContext
	ctxMu sync.RWMutex

	closed atomic.Bool

	// Захват (микрофон)
	capMu      sync.Mutex
	capDev     *malgo.Device
	capID      *malgo.DeviceID
	capName    string
	capRunning bool

	// Воспроизведение
	playMu       sync.Mutex
	playDev      *malgo.Device
	playID       *malgo.DeviceID
	playName     string // выбранное устройство вывода ("" = по умолчанию)
	playBufferMs int    // размер периода/буфера вывода в миллисекундах (10..150)

	// Микшер входящих потоков
	mixMu   sync.Mutex
	streams map[uint32]*mixStream
	selfBuf []int16         // локальная прослушка своего микрофона (SelfListen)
	volumes map[string]int  // ник -> громкость в процентах (0..200); отсутствует = 100
	muted   map[string]bool // ник -> локальный мьют
	acc     []int64         // аккумулятор для микширования

	// Прослушка своего микрофона (sidetone). Поле SelfListen читать и менять
	// только через SetSelfListen/IsSelfListen (защищено selfListenMu).
	selfListenMu sync.RWMutex
	SelfListen   bool

	resolverMu sync.RWMutex
	resolver   UserResolver

	client atomic.Pointer[MumbleClient]

	// VAD (режим «Амплитуда»), пороги в dBFS.
	vadMu            sync.Mutex
	voiceMode        string
	vadSilenceDB     float64
	vadSpeechDB      float64
	vadHold          time.Duration
	vadTransmitting  bool
	vadLastSpeech    time.Time
	prevTransmitting bool // состояние передачи предыдущего кадра (для fade VAD)

	// Измеритель уровня микрофона для UI (float32 в битах).
	micDB   atomic.Uint32 // текущий уровень, -60..0 dB
	peakDB  atomic.Uint32 // пиковый уровень, -60..0 dB
	sending atomic.Bool   // микрофон реально отправляет звук в Mumble

	// Кольцо буферов исходящего аудио (используется только из onCapture).
	pcmRing     [outgoingRingSlots][audioPeriodFrames]int16
	pcmRingNext int

	// Предалоцированные буферы для fade-in/fade-out и тишины в onCapture.
	captureFadeBuf    [captureFadeMaxFrames * audioChannels]int16
	captureSilenceBuf [audioPeriodFrames * audioChannels]int16

	// Громкость вывода и локальные состояния микрофона/наушников.
	masterVolume atomic.Int32 // 0..200 %, 100 = 1.0
	selfMuted    atomic.Bool
	selfDeafened atomic.Bool

	// Состояние пика (обновляется из аудиопотока).
	peakMu    sync.Mutex
	peakValue float64
	peakLast  time.Time
}

// NewAudioEngine создаёт аудиодвижок с ленивой инициализацией malgo.
// Контекст miniaudio создаётся только при первом обращении к устройствам,
// воспроизведению или захвату (syncAudioDevices).
func NewAudioEngine() *AudioEngine {
	e := &AudioEngine{
		streams:      make(map[uint32]*mixStream),
		volumes:      make(map[string]int),
		muted:        make(map[string]bool),
		voiceMode:    VoiceModeVAD,
		vadSilenceDB: -45.0,
		vadSpeechDB:  -35.0,
		vadHold:      200 * time.Millisecond,
		peakValue:    micDBFloor,
		playBufferMs: 50,
	}
	e.masterVolume.Store(100)
	return e
}

// syncAudioDevices лениво инициализирует контекст miniaudio, если он ещё не создан.
// Потокобезопасно; при ошибке инициализации возвращает сохранённую ошибку,
// чтобы приложение могло работать без звука.
func (e *AudioEngine) syncAudioDevices() error {
	if e.closed.Load() {
		return errors.New("аудиодвижок остановлен")
	}
	e.initMu.Lock()
	defer e.initMu.Unlock()
	if e.closed.Load() {
		return errors.New("аудиодвижок остановлен")
	}
	if e.ctx != nil {
		return nil
	}
	if e.initErr != nil {
		return e.initErr
	}
	ctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, nil)
	if err != nil {
		e.initErr = fmt.Errorf("не удалось инициализировать аудио (miniaudio): %w", err)
		return e.initErr
	}
	e.ctx = ctx
	return nil
}

// InitError возвращает ошибку инициализации аудиоподсистемы (nil, если всё в порядке).
// Не запускает ленивую инициализацию: до первого обращения к устройствам ошибка ещё неизвестна.
func (e *AudioEngine) InitError() error {
	e.initMu.Lock()
	defer e.initMu.Unlock()
	return e.initErr
}

// SetClient задаёт Mumble-клиент, через который отправляется захваченный звук.
// Вызывается один раз до запуска захвата.
func (e *AudioEngine) SetClient(mc *MumbleClient) {
	e.client.Store(mc)
}

// SetResolver задаёт источник информации о пользователях для микшера.
// Вызывается один раз до запуска воспроизведения.
func (e *AudioEngine) SetResolver(r UserResolver) {
	e.resolverMu.Lock()
	e.resolver = r
	e.resolverMu.Unlock()
}

// SetVoiceSettings задаёт режим передачи и параметры VAD (пороги в dBFS).
// Изменения применяются сразу, без перезапуска микрофона.
func (e *AudioEngine) SetVoiceSettings(mode string, silenceDB, speechDB, holdSec float64) {
	if mode != VoiceModeAlways {
		mode = VoiceModeVAD
	}
	e.vadMu.Lock()
	if e.voiceMode != mode {
		// При смене режима сбрасываем состояние гистерезиса,
		// чтобы не «дотягивать» удержание из прошлого режима.
		e.vadTransmitting = false
		e.vadLastSpeech = time.Time{}
		e.prevTransmitting = false
	}
	e.voiceMode = mode
	e.vadSilenceDB = clampFloat(silenceDB, micDBFloor, micDBCeil)
	e.vadSpeechDB = clampFloat(speechDB, micDBFloor, micDBCeil)
	e.vadHold = time.Duration(clampFloat(holdSec, 0, 2) * float64(time.Second))
	e.vadMu.Unlock()
}

// MicLevels возвращает текущий и пиковый уровни микрофона в dBFS (-60..0)
// для отрисовки VU-метра в UI.
func (e *AudioEngine) MicLevels() (current, peak float64) {
	current = float64(math.Float32frombits(e.micDB.Load()))
	peak = float64(math.Float32frombits(e.peakDB.Load()))
	return current, peak
}

// IsTransmitting сообщает, отправляет ли микрофон звук в Mumble прямо сейчас.
func (e *AudioEngine) IsTransmitting() bool {
	return e.sending.Load()
}

// IsVoiceActive сообщает, активна ли передача голоса по VAD (для подсветки
// рамки аватара в UI). При SelfMute голос не считается активным.
func (e *AudioEngine) IsVoiceActive() bool {
	if e.selfMuted.Load() {
		return false
	}
	e.vadMu.Lock()
	active := e.vadTransmitting
	e.vadMu.Unlock()
	return active
}

// SetMasterOutputVolume задаёт общую громкость входящего микса в процентах (0..200).
func (e *AudioEngine) SetMasterOutputVolume(percent int) {
	e.masterVolume.Store(int32(clampInt(percent, 0, 200)))
}

// MasterOutputVolume возвращает общую громкость вывода в процентах (0..200).
func (e *AudioEngine) MasterOutputVolume() int {
	return int(e.masterVolume.Load())
}

// SetSelfMuted включает/выключает локальный мьют собственного микрофона.
func (e *AudioEngine) SetSelfMuted(muted bool) {
	e.selfMuted.Store(muted)
	if muted {
		e.sending.Store(false)
	}
}

// IsSelfMuted сообщает, заглушен ли собственный микрофон.
func (e *AudioEngine) IsSelfMuted() bool {
	return e.selfMuted.Load()
}

// SetSelfDeafened включает/выключает полное глушение вывода (Deafen).
func (e *AudioEngine) SetSelfDeafened(deafened bool) {
	e.selfDeafened.Store(deafened)
}

// IsSelfDeafened сообщает, заглушен ли весь входящий звук.
func (e *AudioEngine) IsSelfDeafened() bool {
	return e.selfDeafened.Load()
}

// SetSelfListen включает/выключает локальную прослушку своего микрофона (sidetone).
// При переключении буфер прослушки очищается, чтобы не проигрывать устаревшие
// сэмплы. При включении добавляется один кадр тишины как запас на дрожание
// захвата/воспроизведения, чтобы поток не прерывался посреди слова.
// Потокобезопасно; вызывается из UI.
func (e *AudioEngine) SetSelfListen(enabled bool) {
	// Порядок блокировок: selfListenMu -> mixMu (как в addSelfSamples).
	e.selfListenMu.Lock()
	e.SelfListen = enabled
	e.mixMu.Lock()
	e.selfBuf = e.selfBuf[:0]
	if enabled {
		e.selfBuf = append(e.selfBuf, e.captureSilenceBuf[:]...)
	}
	e.mixMu.Unlock()
	e.selfListenMu.Unlock()
}

// IsSelfListen сообщает, включена ли локальная прослушка микрофона.
func (e *AudioEngine) IsSelfListen() bool {
	e.selfListenMu.RLock()
	on := e.SelfListen
	e.selfListenMu.RUnlock()
	return on
}

// addSelfSamples добавляет сэмплы микрофона в буфер локальной прослушки,
// если SelfListen включён. Вызывается из аудиопотока захвата.
func (e *AudioEngine) addSelfSamples(samples []int16) {
	if len(samples) == 0 {
		return
	}

	e.selfListenMu.RLock()
	defer e.selfListenMu.RUnlock()
	if !e.SelfListen {
		return
	}

	e.mixMu.Lock()
	defer e.mixMu.Unlock()

	// Ограничиваем размер буфера, как и для входящих потоков.
	if total := len(e.selfBuf) + len(samples); total > maxPendingSamples {
		drop := total - maxPendingSamples
		if drop >= len(e.selfBuf) {
			samples = samples[drop-len(e.selfBuf):]
			e.selfBuf = e.selfBuf[:0]
		} else {
			copy(e.selfBuf, e.selfBuf[drop:])
			e.selfBuf = e.selfBuf[:len(e.selfBuf)-drop]
		}
	}
	e.selfBuf = append(e.selfBuf, samples...)
}

// updateLevels сохраняет текущий уровень и пересчитывает пик с плавным спадом.
func (e *AudioEngine) updateLevels(db float64) {
	db = clampFloat(db, micDBFloor, micDBCeil)
	e.micDB.Store(math.Float32bits(float32(db)))

	e.peakMu.Lock()
	now := time.Now()
	switch {
	case db >= e.peakValue:
		e.peakValue = db
		e.peakLast = now
	default:
		if e.peakLast.IsZero() {
			e.peakLast = now
		}
		dt := now.Sub(e.peakLast).Seconds()
		e.peakLast = now
		e.peakValue -= peakDecayDBPerSec * dt
		if e.peakValue < db {
			e.peakValue = db
		}
		if e.peakValue < micDBFloor {
			e.peakValue = micDBFloor
		}
	}
	peak := e.peakValue
	e.peakMu.Unlock()

	e.peakDB.Store(math.Float32bits(float32(peak)))
}

// resetLevels сбрасывает индикатор уровня и признак передачи.
func (e *AudioEngine) resetLevels() {
	e.micDB.Store(math.Float32bits(float32(micDBFloor)))
	e.peakDB.Store(math.Float32bits(float32(micDBFloor)))
	e.sending.Store(false)

	e.peakMu.Lock()
	e.peakValue = micDBFloor
	e.peakLast = time.Time{}
	e.peakMu.Unlock()
}

// shouldTransmit реализует гистерезис VAD по уровню в dBFS:
//   - передача выключена: включаем при уровне >= VADSpeechDB;
//   - передача включена: пока уровень >= VADSilenceDB, обновляем lastSpeech;
//     ниже порога тишины держим передачу ещё VADHoldSec и затем выключаем.
func (e *AudioEngine) shouldTransmit(db float64) bool {
	e.vadMu.Lock()
	defer e.vadMu.Unlock()

	if e.voiceMode == VoiceModeAlways {
		e.vadTransmitting = true
		e.vadLastSpeech = time.Now()
		return true
	}

	now := time.Now()
	if !e.vadTransmitting {
		if db >= e.vadSpeechDB {
			e.vadTransmitting = true
			e.vadLastSpeech = now
			return true
		}
		return false
	}

	if db >= e.vadSilenceDB {
		e.vadLastSpeech = now
		return true
	}
	if now.Sub(e.vadLastSpeech) <= e.vadHold {
		return true
	}
	e.vadTransmitting = false
	return false
}

// nextCaptureFade обновляет состояние предыдущего кадра и сообщает,
// нужны ли текущему кадру плавное нарастание или затухание.
func (e *AudioEngine) nextCaptureFade(transmit bool) (fadeIn, fadeOut bool) {
	e.vadMu.Lock()
	prev := e.prevTransmitting
	e.prevTransmitting = transmit
	e.vadMu.Unlock()
	return transmit && !prev, !transmit && prev
}

// rmsLevel вычисляет нормализованную RMS-громкость фрейма (0.0..1.0).
func rmsLevel(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		v := float64(s) / 32768.0
		sum += v * v
	}
	return clampFloat(math.Sqrt(sum/float64(len(samples))), 0, 1)
}

// rmsToDB переводит RMS (0.0..1.0) в dBFS с ограничением -60..0.
func rmsToDB(rms float64) float64 {
	if rms <= 0.001 {
		return micDBFloor
	}
	db := 20 * math.Log10(rms)
	if db < micDBFloor {
		return micDBFloor
	}
	if db > micDBCeil {
		return micDBCeil
	}
	return db
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// ListCaptureDevices возвращает имена доступных устройств захвата звука.
func (e *AudioEngine) ListCaptureDevices() ([]string, error) {
	if err := e.syncAudioDevices(); err != nil {
		return nil, err
	}
	e.ctxMu.RLock()
	defer e.ctxMu.RUnlock()
	if e.closed.Load() || e.ctx == nil {
		return nil, errors.New("аудиодвижок остановлен")
	}
	infos, err := e.ctx.Devices(malgo.Capture)
	if err != nil {
		return nil, fmt.Errorf("не удалось получить список микрофонов: %w", err)
	}
	names := make([]string, 0, len(infos))
	for i := range infos {
		names = append(names, infos[i].Name())
	}
	return names, nil
}

// ListPlaybackDevices возвращает имена доступных устройств воспроизведения.
func (e *AudioEngine) ListPlaybackDevices() ([]string, error) {
	if err := e.syncAudioDevices(); err != nil {
		return nil, err
	}
	e.ctxMu.RLock()
	defer e.ctxMu.RUnlock()
	if e.closed.Load() || e.ctx == nil {
		return nil, errors.New("аудиодвижок остановлен")
	}
	infos, err := e.ctx.Devices(malgo.Playback)
	if err != nil {
		return nil, fmt.Errorf("не удалось получить список устройств вывода: %w", err)
	}
	names := make([]string, 0, len(infos))
	for i := range infos {
		names = append(names, infos[i].Name())
	}
	return names, nil
}

// HasPlayback сообщает, запущено ли устройство воспроизведения.
func (e *AudioEngine) HasPlayback() bool {
	e.playMu.Lock()
	defer e.playMu.Unlock()
	return e.playDev != nil
}

// HasCapture сообщает, запущен ли захват микрофона.
func (e *AudioEngine) HasCapture() bool {
	e.capMu.Lock()
	defer e.capMu.Unlock()
	return e.capDev != nil
}

// StopPlayback останавливает устройство воспроизведения, не сбрасывая контекст.
func (e *AudioEngine) StopPlayback() {
	e.playMu.Lock()
	e.stopPlaybackLocked()
	e.playMu.Unlock()
}

// StartPlayback открывает и запускает устройство воспроизведения
// (48000 Hz, 1 канал, S16). deviceName == "" — устройство по умолчанию;
// bufferMs задаёт размер периода/буфера вывода (10..150 мс).
func (e *AudioEngine) StartPlayback(deviceName string, bufferMs int) error {
	if err := e.syncAudioDevices(); err != nil {
		return err
	}
	e.playMu.Lock()
	defer e.playMu.Unlock()
	return e.startPlaybackLocked(deviceName, bufferMs)
}

// SetPlaybackDevice переключает устройство вывода на лету (перезапуск playback).
func (e *AudioEngine) SetPlaybackDevice(deviceName string) error {
	if err := e.syncAudioDevices(); err != nil {
		return err
	}
	e.playMu.Lock()
	defer e.playMu.Unlock()
	return e.startPlaybackLocked(deviceName, e.playBufferMs)
}

// SetOutputBufferMs меняет задержку вывода (PeriodSizeInFrames) на лету.
func (e *AudioEngine) SetOutputBufferMs(ms int) error {
	if err := e.syncAudioDevices(); err != nil {
		return err
	}
	e.playMu.Lock()
	defer e.playMu.Unlock()
	return e.startPlaybackLocked(e.playName, ms)
}

func (e *AudioEngine) stopPlaybackLocked() {
	if e.playDev != nil {
		_ = e.playDev.Stop()
		e.playDev.Uninit()
		e.playDev = nil
	}
	e.playID = nil
}

// startPlaybackLocked останавливает текущее устройство вывода (если есть)
// и запускает новое с указанными параметрами. Вызывать под playMu.
func (e *AudioEngine) startPlaybackLocked(deviceName string, bufferMs int) error {
	if e.closed.Load() {
		return errors.New("аудиодвижок остановлен")
	}
	e.stopPlaybackLocked()

	bufferMs = clampInt(bufferMs, 10, 150)
	deviceName = strings.TrimSpace(deviceName)
	e.playBufferMs = bufferMs

	e.ctxMu.RLock()
	ctx := e.ctx
	var infos []malgo.DeviceInfo
	if ctx != nil && deviceName != "" {
		infos, _ = ctx.Devices(malgo.Playback)
	}
	e.ctxMu.RUnlock()
	if ctx == nil {
		return errors.New("аудиодвижок остановлен")
	}

	var devID *malgo.DeviceID
	if deviceName != "" {
		for i := range infos {
			if infos[i].Name() == deviceName {
				id := infos[i].ID
				devID = &id
				break
			}
		}
	}
	// Если выбранное устройство не найдено — откатываемся на устройство по умолчанию.
	if devID == nil {
		deviceName = ""
	}
	e.playName = deviceName

	cfg := malgo.DefaultDeviceConfig(malgo.Playback)
	cfg.Playback.Format = malgo.FormatS16
	cfg.Playback.Channels = audioChannels
	cfg.SampleRate = audioSampleRate
	// Буфер вывода: миллисекунды -> фреймы при 48 кГц (480..7200).
	periodFrames := uint32(bufferMs * audioSampleRate / 1000)
	if periodFrames < 1 {
		periodFrames = 1
	}
	cfg.PeriodSizeInFrames = periodFrames
	cfg.PerformanceProfile = malgo.LowLatency
	if devID != nil {
		cfg.Playback.DeviceID = unsafe.Pointer(devID)
		e.playID = devID
	} else {
		cfg.Playback.DeviceID = nil
		e.playID = nil
	}

	dev, err := malgo.InitDevice(ctx.Context, cfg, malgo.DeviceCallbacks{
		Data: func(pOutputSample, _ []byte, framecount uint32) {
			e.onPlayback(pOutputSample, int(framecount))
		},
	})
	if err != nil {
		e.playID = nil
		return fmt.Errorf("не удалось открыть устройство воспроизведения: %w", err)
	}
	if err := dev.Start(); err != nil {
		dev.Uninit()
		e.playID = nil
		return fmt.Errorf("не удалось запустить воспроизведение: %w", err)
	}
	e.playDev = dev
	return nil
}

// onPlayback — колбэк аудиопотока воспроизведения. Микширует входящие потоки
// участников текущей комнаты с учётом персональной громкости и мьюта.
func (e *AudioEngine) onPlayback(outBytes []byte, frames int) {
	if frames <= 0 || len(outBytes) < frames*2 {
		return
	}
	out := unsafe.Slice((*int16)(unsafe.Pointer(&outBytes[0])), frames)

	e.resolverMu.RLock()
	resolver := e.resolver
	e.resolverMu.RUnlock()

	e.mixMu.Lock()

	if cap(e.acc) < frames {
		e.acc = make([]int64, frames)
	}
	acc := e.acc[:frames]
	for i := range acc {
		acc[i] = 0
	}

	any := false
	for session, st := range e.streams {
		if len(st.buf) == 0 {
			continue
		}
		var (
			nick   string
			inRoom bool
		)
		if resolver != nil {
			nick, inRoom = resolver.ResolveUser(session)
		}
		if !inRoom {
			// Пользователь не в нашей комнате (или уже отключился) — звук не мешаем.
			st.buf = st.buf[:0]
			continue
		}

		gain := 100 // 100% = 1.0
		if e.muted[nick] {
			gain = 0 // Mute = 0.0
		} else if v, ok := e.volumes[nick]; ok {
			gain = clampInt(v, 0, 200)
		}

		n := len(st.buf)
		if n > frames {
			n = frames
		}
		if gain > 0 {
			if gain == 100 {
				for i := 0; i < n; i++ {
					acc[i] += int64(st.buf[i]) * 100
				}
			} else {
				g := int64(gain)
				for i := 0; i < n; i++ {
					acc[i] += int64(st.buf[i]) * g
				}
			}
			any = true
		}

		// Потребляем использованные сэмплы, остаток сдвигаем к началу буфера.
		if n == len(st.buf) {
			st.buf = st.buf[:0]
		} else {
			copy(st.buf, st.buf[n:])
			st.buf = st.buf[:len(st.buf)-n]
		}
	}

	// Локальная прослушка своего микрофона (sidetone) — без привязки к комнате
	// и персональным громкостям, на полной громкости (как уходит в эфир).
	if len(e.selfBuf) > 0 {
		n := len(e.selfBuf)
		if n > frames {
			n = frames
		}
		for i := 0; i < n; i++ {
			acc[i] += int64(e.selfBuf[i]) * 100
		}
		if n == len(e.selfBuf) {
			e.selfBuf = e.selfBuf[:0]
		} else {
			copy(e.selfBuf, e.selfBuf[n:])
			e.selfBuf = e.selfBuf[:len(e.selfBuf)-n]
		}
		any = true
	}

	e.mixMu.Unlock()

	// SelfDeafen полностью обнуляет вывод; общая громкость применяется
	// ко всему итоговому миксу (участники + локальная прослушка).
	master := int(e.masterVolume.Load())
	if !any || e.selfDeafened.Load() || master <= 0 {
		for i := range out {
			out[i] = 0
		}
		return
	}

	for i := 0; i < frames; i++ {
		v := acc[i] / 100
		if master != 100 {
			v = v * int64(master) / 100
		}
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		out[i] = int16(v)
	}
}

// AddIncoming добавляет сэмплы входящего потока пользователя (session) в буфер микшера.
// Вызывается из горутин чтения gumble.AudioStream; потокобезопасно.
func (e *AudioEngine) AddIncoming(session uint32, samples []int16) {
	if len(samples) == 0 {
		return
	}

	e.mixMu.Lock()
	defer e.mixMu.Unlock()

	st := e.streams[session]
	if st == nil {
		st = &mixStream{buf: make([]int16, 0, 4096)}
		e.streams[session] = st
	}

	// Ограничиваем размер буфера: при переполнении отбрасываем самые старые сэмплы.
	if total := len(st.buf) + len(samples); total > maxPendingSamples {
		drop := total - maxPendingSamples
		if drop >= len(st.buf) {
			samples = samples[drop-len(st.buf):]
			st.buf = st.buf[:0]
		} else {
			copy(st.buf, st.buf[drop:])
			st.buf = st.buf[:len(st.buf)-drop]
		}
	}
	st.buf = append(st.buf, samples...)
}

// RemoveStream удаляет буфер пользователя (например, при его отключении).
func (e *AudioEngine) RemoveStream(session uint32) {
	e.mixMu.Lock()
	delete(e.streams, session)
	e.mixMu.Unlock()
}

// ClearMixBuffers сбрасывает все накопленные входящие сэмплы
// (при смене комнаты или отключении от сервера).
func (e *AudioEngine) ClearMixBuffers() {
	e.mixMu.Lock()
	e.streams = make(map[uint32]*mixStream)
	e.mixMu.Unlock()
}

// SetUserVolume устанавливает персональную громкость пользователя в процентах (0..200).
// Изменение применяется сразу, без перезапуска звука.
func (e *AudioEngine) SetUserVolume(nick string, percent int) {
	percent = clampInt(percent, 0, 200)
	e.mixMu.Lock()
	if percent == 100 {
		delete(e.volumes, nick)
	} else {
		e.volumes[nick] = percent
	}
	e.mixMu.Unlock()
}

// UserVolume возвращает персональную громкость пользователя в процентах (по умолчанию 100).
func (e *AudioEngine) UserVolume(nick string) int {
	e.mixMu.Lock()
	defer e.mixMu.Unlock()
	if v, ok := e.volumes[nick]; ok {
		return v
	}
	return 100
}

// SetUserMuted включает/выключает локальный мьют пользователя.
func (e *AudioEngine) SetUserMuted(nick string, muted bool) {
	e.mixMu.Lock()
	if muted {
		e.muted[nick] = true
	} else {
		delete(e.muted, nick)
	}
	e.mixMu.Unlock()
}

// IsUserMuted сообщает, заглушен ли пользователь локально.
func (e *AudioEngine) IsUserMuted(nick string) bool {
	e.mixMu.Lock()
	defer e.mixMu.Unlock()
	return e.muted[nick]
}

// StartCapture (пере)запускает захват с выбранного микрофона.
// Пустое имя или отсутствие устройства с таким именем — используется устройство по умолчанию.
// Захват идёт постоянно, а отправка в Mumble происходит только при CanTransmit()
// (клиент подключён и находится НЕ в корневом канале).
func (e *AudioEngine) StartCapture(micName string) error {
	if err := e.syncAudioDevices(); err != nil {
		return err
	}
	micName = strings.TrimSpace(micName)

	e.capMu.Lock()
	defer e.capMu.Unlock()

	if e.closed.Load() {
		return errors.New("аудиодвижок остановлен")
	}

	e.stopCaptureLocked()

	// Ищем выбранный микрофон по имени.
	var devID *malgo.DeviceID
	e.ctxMu.RLock()
	infos, err := e.ctx.Devices(malgo.Capture)
	e.ctxMu.RUnlock()
	if err == nil && micName != "" {
		for i := range infos {
			if infos[i].Name() == micName {
				id := infos[i].ID
				devID = &id
				break
			}
		}
	}

	cfg := malgo.DefaultDeviceConfig(malgo.Capture)
	cfg.Capture.Format = malgo.FormatS16
	cfg.Capture.Channels = audioChannels
	cfg.SampleRate = audioSampleRate
	cfg.PeriodSizeInFrames = audioPeriodFrames
	cfg.PerformanceProfile = malgo.LowLatency
	if devID != nil {
		cfg.Capture.DeviceID = unsafe.Pointer(devID)
		e.capID = devID
	} else {
		cfg.Capture.DeviceID = nil
		e.capID = nil
	}

	dev, err := malgo.InitDevice(e.ctx.Context, cfg, malgo.DeviceCallbacks{
		Data: e.onCapture,
	})
	if err != nil {
		e.capID = nil
		return fmt.Errorf("не удалось открыть микрофон: %w", err)
	}
	if err := dev.Start(); err != nil {
		dev.Uninit()
		e.capID = nil
		return fmt.Errorf("не удалось запустить захват с микрофона: %w", err)
	}

	e.capDev = dev
	e.capName = micName
	e.capRunning = true
	return nil
}

// StopCapture останавливает захват микрофона.
func (e *AudioEngine) StopCapture() {
	e.capMu.Lock()
	e.stopCaptureLocked()
	e.capMu.Unlock()
}

func (e *AudioEngine) stopCaptureLocked() {
	if e.capDev != nil {
		_ = e.capDev.Stop()
		e.capDev.Uninit()
		e.capDev = nil
	}
	e.capID = nil
	e.capRunning = false

	e.vadMu.Lock()
	e.vadTransmitting = false
	e.vadLastSpeech = time.Time{}
	e.prevTransmitting = false
	e.vadMu.Unlock()
	e.resetLevels()

	e.mixMu.Lock()
	e.selfBuf = e.selfBuf[:0]
	e.mixMu.Unlock()
}

// onCapture — колбэк захвата микрофона. Вычисляет RMS-уровень, применяет VAD
// (или режим непрерывной передачи). При активной передаче сэмплы уходят:
//   - в локальную прослушку (если включён SelfListen) — даже без подключения к Mumble;
//   - в сеть (Mumble) — только если пользователь подключён и находится не в Root-канале.
func (e *AudioEngine) onCapture(_, inBytes []byte, framecount uint32) {
	frames := int(framecount)
	if frames <= 0 || audioChannels <= 0 {
		return
	}
	n := frames * audioChannels
	if n*2 > len(inBytes) {
		n = len(inBytes) / 2
	}
	if n <= 0 {
		return
	}

	raw := unsafe.Slice((*int16)(unsafe.Pointer(&inBytes[0])), n)

	// Уровень в dBFS обновляем всегда — он нужен для VU-метра в UI.
	db := rmsToDB(rmsLevel(raw))
	e.updateLevels(db)

	transmit := e.shouldTransmit(db)

	// SelfMute: звук с микрофона не уходит ни в сеть, ни в локальную прослушку.
	if e.selfMuted.Load() {
		e.vadMu.Lock()
		e.prevTransmitting = false
		e.vadMu.Unlock()
		e.sending.Store(false)
		return
	}

	// Плавные переходы VAD на границах порога: один кадр fade-in при открытии
	// и один кадр fade-out при закрытии, чтобы не было щелчков и треска.
	fadeIn, fadeOut := e.nextCaptureFade(transmit)
	if !transmit && !fadeOut {
		// В локальную прослушку продолжаем подавать тишину: поток воспроизведения
		// остаётся непрерывным, поэтому открытие VAD не обрывает буфер посередине
		// и не даёт щелчка из-за добивки нулями в onPlayback.
		for off := 0; off < len(raw); {
			chunk := len(raw) - off
			if chunk > len(e.captureSilenceBuf) {
				chunk = len(e.captureSilenceBuf)
			}
			e.addSelfSamples(e.captureSilenceBuf[:chunk])
			off += chunk
		}
		e.sending.Store(false)
		return
	}

	samples := raw
	fadeApplied := false
	if fadeIn || fadeOut {
		if len(raw) <= len(e.captureFadeBuf) {
			buf := e.captureFadeBuf[:len(raw)]
			n := int64(len(raw))
			if fadeIn {
				for i, s := range raw {
					buf[i] = int16(int64(s) * int64(i) / n)
				}
			} else {
				last := n - 1
				for i, s := range raw {
					buf[i] = int16(int64(s) * (last - int64(i)) / n)
				}
			}
			samples = buf
			fadeApplied = true
		}
	}

	// Локальная прослушка получает ровно то, что VAD пропускает в эфир,
	// и работает независимо от подключения к серверу и нахождения в комнате.
	e.addSelfSamples(samples)

	mc := e.client.Load()
	if mc == nil || !mc.CanTransmit() {
		e.sending.Store(false)
		return
	}

	buf := e.nextOutgoingBuffer(samples)
	if mc.SendAudio(buf) {
		e.pcmRingNext = (e.pcmRingNext + 1) % outgoingRingSlots
		if fadeOut && fadeApplied {
			// gumble отправляет удерживаемый кадр только при поступлении
			// следующего. Тишина сразу выталкивает fade-out в сеть, чтобы
			// удалённая сторона не услышала обрыв на последнем громком кадре.
			zlen := len(samples)
			if zlen > len(e.captureSilenceBuf) {
				zlen = len(e.captureSilenceBuf)
			}
			zbuf := e.nextOutgoingBuffer(e.captureSilenceBuf[:zlen])
			if mc.SendAudio(zbuf) {
				e.pcmRingNext = (e.pcmRingNext + 1) % outgoingRingSlots
			}
		}
	}
	e.sending.Store(true)
}

// nextOutgoingBuffer копирует кадр в очередной слот кольца исходящих PCM-буферов.
// Индекс слота сдвигается только после успешной постановки кадра в очередь
// (см. onCapture), поэтому буферы, ещё удерживаемые очередью/gumble, не перезаписываются.
func (e *AudioEngine) nextOutgoingBuffer(samples []int16) gumble.AudioBuffer {
	n := len(samples)
	if n > audioPeriodFrames {
		// Нестандартно большой кадр — редкий случай, выделяем временный буфер.
		buf := make(gumble.AudioBuffer, n)
		copy(buf, samples)
		return buf
	}
	slot := &e.pcmRing[e.pcmRingNext]
	buf := gumble.AudioBuffer(slot[:n])
	copy(buf, samples)
	return buf
}

// Close останавливает захват и воспроизведение и освобождает ресурсы malgo.
// Безопасно вызывать несколько раз.
func (e *AudioEngine) Close() {
	if !e.closed.CompareAndSwap(false, true) {
		return
	}

	e.capMu.Lock()
	e.stopCaptureLocked()
	e.capMu.Unlock()

	e.playMu.Lock()
	e.stopPlaybackLocked()
	e.playMu.Unlock()

	e.initMu.Lock()
	e.ctxMu.Lock()
	if e.ctx != nil {
		_ = e.ctx.Uninit()
		e.ctx.Free()
		e.ctx = nil
	}
	e.ctxMu.Unlock()
	e.initMu.Unlock()

	e.mixMu.Lock()
	e.streams = make(map[uint32]*mixStream)
	e.mixMu.Unlock()
}
