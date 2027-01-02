package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	createNoWindow = 0x08000000 // CREATE_NO_WINDOW: без консоли, но SDL-окно ffplay видно

	streamMPVPollInterval = 300 * time.Millisecond
	streamMPVGeomTicks    = 3 // опрос геометрии окна раз в ~0.9 с
	streamMPVCacheHigh    = 0.8
	streamMPVCacheLow     = 0.25
	streamMPVSpeedFast    = 1.35
	streamMPVSpeedNormal  = 1.0
)

// streamEncoders — список поддерживаемых кодировщиков для UI и настроек.
var streamEncoders = []string{
	"x264",
	"x265",
	"NVENC H.264",
	"NVENC H.265",
	"AMF H.264",
	"AMF H.265",
}

// isSupportedEncoder сообщает, поддерживается ли указанное имя кодировщика.
func isSupportedEncoder(name string) bool {
	for _, e := range streamEncoders {
		if e == name {
			return true
		}
	}
	return false
}

// codecArgs возвращает аргументы ffmpeg (<CodecArgs>) для выбранного кодировщика.
func codecArgs(encoder string) ([]string, error) {
	switch encoder {
	case "x264", "":
		return []string{"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency"}, nil
	case "x265":
		return []string{"-c:v", "libx265", "-preset", "ultrafast", "-tune", "zerolatency"}, nil
	case "NVENC H.264":
		return []string{"-c:v", "h264_nvenc", "-preset", "p1", "-tune", "ull", "-zerolatency", "1"}, nil
	case "NVENC H.265":
		return []string{"-c:v", "hevc_nvenc", "-preset", "p1", "-tune", "ull", "-zerolatency", "1"}, nil
	case "AMF H.264":
		return []string{"-c:v", "h264_amf", "-quality", "speed", "-rc", "cbr", "-header_insertion_mode", "idr"}, nil
	case "AMF H.265":
		return []string{"-c:v", "hevc_amf", "-quality", "speed", "-rc", "cbr", "-header_insertion_mode", "idr"}, nil
	default:
		return nil, fmt.Errorf("неизвестный кодировщик: %s", encoder)
	}
}

// getBinaryPath ищет бинарник сначала рядом с exe, затем в системном PATH.
// Если файл не найден ни там, ни там — возвращает понятную ошибку.
func getBinaryPath(name string) (string, error) {
	if exe, err := os.Executable(); err == nil {
		local := filepath.Join(filepath.Dir(exe), name)
		if info, statErr := os.Stat(local); statErr == nil && !info.IsDir() {
			return local, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	return "", fmt.Errorf(
		"не найден %s.\n\nПоложите %s рядом с Bunker.exe или добавьте папку с ним в системную переменную PATH.",
		name, name)
}

// normalizeMediaIP приводит введённый пользователем адрес MediaMTX к виду
// "host" или "host:port", сохраняя явно указанный порт (например, :18554).
func normalizeMediaIP(ip string) string {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		ip = "127.0.0.1"
	}
	lower := strings.ToLower(ip)
	for _, scheme := range []string{"rtsp://", "http://", "https://"} {
		if strings.HasPrefix(lower, scheme) {
			ip = ip[len(scheme):]
			break
		}
	}
	if i := strings.IndexAny(ip, "/?#"); i >= 0 {
		ip = ip[:i]
	}
	return strings.TrimSpace(ip)
}

// mediaHostOnly возвращает только хост из MediaMTX-адреса (без порта).
func mediaHostOnly(mediaIP string) string {
	host := normalizeMediaIP(mediaIP)
	if host == "" {
		return "127.0.0.1"
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		return strings.Trim(h, "[]")
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return strings.Trim(host, "[]")
	}
	return host
}

// mediaHostPort возвращает "host:port", подставляя порт MediaMTX по умолчанию 8554,
// если порт не указан явно.
func mediaHostPort(mediaIP string) string {
	host := normalizeMediaIP(mediaIP)
	if host == "" {
		host = "127.0.0.1"
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	h := strings.Trim(host, "[]")
	return net.JoinHostPort(h, "8554")
}

// mediaStreamURL строит RTSP-адрес потока MediaMTX с указанным путём.
// auth в формате "user:pass"; пустая строка — без авторизации.
func mediaStreamURL(mediaIP, streamPath, auth string) string {
	host := mediaHostPort(mediaIP)
	streamPath = strings.TrimPrefix(streamPath, "/")

	userinfo := ""
	auth = strings.TrimSpace(auth)
	if auth != "" {
		if i := strings.Index(auth, ":"); i >= 0 {
			userinfo = url.UserPassword(auth[:i], auth[i+1:]).String() + "@"
		} else {
			userinfo = url.User(auth).String() + "@"
		}
	}
	return fmt.Sprintf("rtsp://%s%s/%s", userinfo, host, streamPath)
}

// videoStreamPath возвращает путь видеострима пользователя в MediaMTX.
func videoStreamPath(nick string) string {
	return url.PathEscape(strings.TrimSpace(nick)) + "_screen"
}

// audioStreamPath возвращает путь аудиотрансляции пользователя в MediaMTX.
func audioStreamPath(nick string) string {
	return url.PathEscape(strings.TrimSpace(nick)) + "_audio"
}

// screenStreamURL строит RTSP-адрес трансляции экрана пользователя.
func screenStreamURL(mediaIP, nick, auth string) string {
	return mediaStreamURL(mediaIP, videoStreamPath(nick), auth)
}

// screenStreamDisplayURL — тот же адрес, но без логина/пароля: для интерфейса.
func screenStreamDisplayURL(mediaIP, nick string) string {
	return screenStreamURL(mediaIP, nick, "")
}

// audioStreamURL строит RTSP-адрес отдельной аудиотрансляции пользователя.
func audioStreamURL(mediaIP, nick, auth string) string {
	return mediaStreamURL(mediaIP, audioStreamPath(nick), auth)
}

// audioStreamDisplayURL — адрес аудиопотока без логина/пароля для интерфейса.
func audioStreamDisplayURL(mediaIP, nick string) string {
	return audioStreamURL(mediaIP, nick, "")
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// evenFloor округляет неотрицательное число вниз до чётного. Чётные размеры и
// координаты нужны для корректного crop/кодирования в yuv420p.
func evenFloor(v int) int {
	if v <= 0 {
		return 0
	}
	return v &^ 1
}

// AudioStreamSettings — параметры запуска отдельной аудиотрансляции.
type AudioStreamSettings struct {
	Device    string // имя dshow-устройства захвата звука
	MediaIP   string
	MediaAuth string // "user:pass" для MediaMTX, пусто — без авторизации
	Nick      string
}

const audioStreamBitrateKbps = 128

// buildAudioFFmpegArgs собирает аргументы ffmpeg для захвата только звука
// с dshow-устройства и публикации в MediaMTX по RTSP.
func buildAudioFFmpegArgs(s AudioStreamSettings) (args []string, target string, err error) {
	device := strings.TrimSpace(s.Device)
	if device == "" {
		return nil, "", errors.New("не выбрано устройство захвата звука")
	}
	nick := strings.TrimSpace(s.Nick)
	if nick == "" {
		return nil, "", errors.New("не указан ник для аудиотрансляции")
	}
	target = audioStreamURL(s.MediaIP, nick, s.MediaAuth)
	args = []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-f", "dshow",
		"-i", "audio=" + device,
		"-vn",
		"-c:a", "aac",
		"-b:a", strconv.Itoa(audioStreamBitrateKbps) + "k",
		"-ar", "48000",
		"-ac", "2",
		"-f", "rtsp",
		"-rtsp_transport", "tcp",
		target,
	}
	return args, target, nil
}

// StreamSettings — параметры запуска трансляции экрана.
type StreamSettings struct {
	FPS                int
	Bitrate            int
	Encoder            string
	Resolution         string // "auto" или "1920x1080"/"1600x900"/"1280x720"
	Source             string // "desktop", "monitor:<index>" или "window:<заголовок>"
	AudioDevice        string // имя dshow-устройства захвата звука; пусто — без звука
	CaptureWindowAudio bool   // захватывать звук выбранного окна через WASAPI Process Loopback
	WindowAudioPipe    string // внутренний путь named pipe с PCM (заполняется Streamer)
	MediaIP            string
	MediaAuth          string // "user:pass" для MediaMTX, пусто — без авторизации
	Nick               string
}

// captureWindowLookup используется buildFFmpegArgs и подменяется в тестах.
var captureWindowLookup = findCaptureWindowGeometry

// captureWindowPIDLookup ищет PID процесса окна по заголовку; подменяется в тестах.
var captureWindowPIDLookup = findWindowPIDByTitle

type streamAudioMode int

const (
	streamAudioNone streamAudioMode = iota
	streamAudioDevice
	streamAudioWindow
)

type streamAudioSelection struct {
	Mode   streamAudioMode
	Device string
	PID    uint32
}

// selectStreamAudio выбирает источник звука для видеострима:
// звук окна (WASAPI Process Loopback), dshow-устройство или без звука.
func selectStreamAudio(s StreamSettings) streamAudioSelection {
	source := strings.TrimSpace(s.Source)
	if s.CaptureWindowAudio && strings.HasPrefix(source, StreamSourceWindowPref) {
		title := strings.TrimSpace(strings.TrimPrefix(source, StreamSourceWindowPref))
		if title != "" && captureWindowPIDLookup != nil {
			if pid := captureWindowPIDLookup(title); pid != 0 {
				return streamAudioSelection{Mode: streamAudioWindow, PID: pid}
			}
		}
	}
	if device := strings.TrimSpace(s.AudioDevice); device != "" {
		return streamAudioSelection{Mode: streamAudioDevice, Device: device}
	}
	return streamAudioSelection{Mode: streamAudioNone}
}

// streamAudioInputArgs возвращает аргументы ffmpeg для входа аудиодорожки.
// Приоритет у захвата звука окна через named pipe, иначе используется dshow.
func streamAudioInputArgs(s StreamSettings) (args []string, hasAudio bool) {
	if pipe := strings.TrimSpace(s.WindowAudioPipe); pipe != "" {
		return []string{
			"-f", "s16le",
			"-ar", "48000",
			"-ac", "2",
			"-i", pipe,
		}, true
	}
	if device := strings.TrimSpace(s.AudioDevice); device != "" {
		return []string{"-f", "dshow", "-i", "audio=" + device}, true
	}
	return nil, false
}

// ddagrabSupported проверяет поддержку фильтра ddagrab в установленном ffmpeg.
// При отсутствии ddagrab транслирование откатывается на резервный gdigrab.
var ddagrabSupported = detectDDAGrabSupport

var (
	ddagrabCheckOnce sync.Once
	ddagrabCheckOK   bool
)

func detectDDAGrabSupport() bool {
	ddagrabCheckOnce.Do(func() {
		ffmpegPath, err := getBinaryPath("ffmpeg.exe")
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-filters")
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		out, _ := cmd.CombinedOutput()
		ddagrabCheckOK = strings.Contains(string(out), "ddagrab")
	})
	return ddagrabCheckOK
}

func ddagrabInputArgs(outputIdx, fps int) []string {
	return []string{
		"-f", "lavfi",
		"-i", fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=1", outputIdx, fps),
	}
}

// streamScaleFilter возвращает фильтр масштабирования для выбранного разрешения.
func streamScaleFilter(resolution string) string {
	switch normalizeStreamResolution(resolution) {
	case StreamResolution1080p:
		return "scale=1920:1080:flags=fast_bilinear"
	case StreamResolution900p:
		return "scale=1600:900:flags=fast_bilinear"
	case StreamResolution720p:
		return "scale=1280:720:flags=fast_bilinear"
	default:
		return ""
	}
}

// buildFFmpegArgs собирает аргументы ffmpeg для захвата экрана и отправки по RTSP.
func buildFFmpegArgs(s StreamSettings) (args []string, target string, err error) {
	fps := clampInt(s.FPS, 5, 60)
	bitrate := clampInt(s.Bitrate, 500, 10000)
	codec, err := codecArgs(s.Encoder)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(s.Nick) == "" {
		return nil, "", errors.New("не указан ник для трансляции")
	}
	target = screenStreamURL(s.MediaIP, s.Nick, s.MediaAuth)

	source := strings.TrimSpace(s.Source)
	if source == "" {
		source = StreamSourceDesktop
	}
	useDDAGrab := ddagrabSupported()
	gdigrabBase := []string{
		"-f", "gdigrab",
		"-framerate", strconv.Itoa(fps),
		"-fflags", "nobuffer",
		"-flags", "low_delay",
	}
	var videoInput []string
	cropFilter := ""
	switch {
	case source == StreamSourceDesktop:
		if useDDAGrab {
			// ddagrab (Desktop Duplication API) корректно захватывает браузеры
			// и DirectX-игры с аппаратным ускорением, в отличие от gdigrab.
			videoInput = ddagrabInputArgs(0, fps)
		} else {
			// Резервный gdigrab: весь рабочий стол без жёсткого -video_size,
			// чтобы не обрезать мониторы 2K/4K.
			videoInput = append(append([]string{}, gdigrabBase...), "-i", "desktop")
		}
	case strings.HasPrefix(source, StreamSourceMonitorPref):
		idxStr := strings.TrimPrefix(source, StreamSourceMonitorPref)
		idx, convErr := strconv.Atoi(idxStr)
		if convErr != nil || idx < 0 {
			return nil, "", fmt.Errorf("некорректный источник монитора %q — обновите список источников", source)
		}
		mon, ok := findCaptureMonitor(idx)
		if !ok {
			return nil, "", fmt.Errorf("монитор %d не найден — выберите другой источник или обновите список источников", idx+1)
		}
		if useDDAGrab {
			videoInput = ddagrabInputArgs(idx, fps)
		} else {
			videoInput = append(append([]string{}, gdigrabBase...),
				"-offset_x", strconv.Itoa(mon.Left),
				"-offset_y", strconv.Itoa(mon.Top),
				"-video_size", fmt.Sprintf("%dx%d", mon.Width, mon.Height),
				"-i", "desktop",
			)
		}
	case strings.HasPrefix(source, StreamSourceWindowPref):
		title := strings.TrimSpace(strings.TrimPrefix(source, StreamSourceWindowPref))
		if title == "" {
			return nil, "", errors.New("не указан заголовок окна для трансляции — выберите источник заново")
		}
		geo, ok := captureWindowLookup(title)
		if !ok {
			return nil, "", fmt.Errorf("окно «%s» не найдено, свёрнуто или закрыто — выберите «Весь экран (основной)» или обновите список окон", title)
		}
		if useDDAGrab {
			w := evenFloor(geo.Width)
			h := evenFloor(geo.Height)
			x := evenFloor(geo.X)
			y := evenFloor(geo.Y)
			if w < 2 || h < 2 {
				return nil, "", fmt.Errorf("не удалось определить размеры окна «%s» — выберите другой источник или обновите список окон", title)
			}
			videoInput = ddagrabInputArgs(geo.MonitorIndex, fps)
			cropFilter = fmt.Sprintf("crop=%d:%d:%d:%d", w, h, x, y)
		} else {
			videoInput = append(append([]string{}, gdigrabBase...), "-i", "title="+title)
		}
	default:
		return nil, "", fmt.Errorf("неизвестный источник трансляции %q — обновите список источников", source)
	}

	args = append(args, videoInput...)
	audioArgs, hasAudio := streamAudioInputArgs(s)
	args = append(args, audioArgs...)

	var vfParts []string
	if useDDAGrab {
		vfParts = append(vfParts, "hwdownload,format=bgra")
		if cropFilter != "" {
			vfParts = append(vfParts, cropFilter)
		}
	}
	if vf := streamScaleFilter(s.Resolution); vf != "" {
		vfParts = append(vfParts, vf)
	}
	isAMF := s.Encoder == "AMF H.264" || s.Encoder == "AMF H.265"
	if isAMF {
		// AMD VCN ожидает на входе nv12.
		vfParts = append(vfParts, "format=nv12")
	} else if useDDAGrab {
		vfParts = append(vfParts, "format=yuv420p")
	}
	if len(vfParts) > 0 {
		args = append(args, "-vf", strings.Join(vfParts, ","))
	}
	if hasAudio {
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	}
	args = append(args, codec...)
	args = append(args,
		"-pix_fmt", "yuv420p",
		"-g", strconv.Itoa(fps),
		"-bf", "0",
		"-b:v", fmt.Sprintf("%dk", bitrate),
	)
	if hasAudio {
		args = append(args,
			"-c:a", "aac",
			"-b:a", "128k",
			"-ar", "48000",
			"-ac", "2",
		)
	}
	args = append(args,
		"-f", "rtsp",
		"-rtsp_transport", "tcp",
		target,
	)
	return args, target, nil
}

// buildWGCFFmpegArgs собирает аргументы ffmpeg для сырых BGRA-кадров,
// которые нативный захват Windows Graphics Capture пишет в pipe:0.
func buildWGCFFmpegArgs(s StreamSettings, width, height int) (args []string, target string, err error) {
	fps := clampInt(s.FPS, 5, 60)
	bitrate := clampInt(s.Bitrate, 500, 10000)
	if width < 2 || height < 2 {
		return nil, "", fmt.Errorf("некорректный размер окна для WGC: %dx%d", width, height)
	}
	codec, err := codecArgs(s.Encoder)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(s.Nick) == "" {
		return nil, "", errors.New("не указан ник для трансляции")
	}
	target = screenStreamURL(s.MediaIP, s.Nick, s.MediaAuth)

	args = []string{
		"-f", "rawvideo",
		"-pix_fmt", "bgra",
		"-s", fmt.Sprintf("%dx%d", width, height),
		"-framerate", strconv.Itoa(fps),
		"-i", "pipe:0",
	}
	audioArgs, hasAudio := streamAudioInputArgs(s)
	args = append(args, audioArgs...)

	var vfParts []string
	if vf := streamScaleFilter(s.Resolution); vf != "" {
		vfParts = append(vfParts, vf)
	}
	isAMF := s.Encoder == "AMF H.264" || s.Encoder == "AMF H.265"
	if isAMF {
		vfParts = append(vfParts, "format=nv12")
	} else {
		vfParts = append(vfParts, "format=yuv420p")
	}
	if len(vfParts) > 0 {
		args = append(args, "-vf", strings.Join(vfParts, ","))
	}
	if hasAudio {
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
	}
	args = append(args, codec...)
	args = append(args,
		"-pix_fmt", "yuv420p",
		"-g", strconv.Itoa(fps),
		"-bf", "0",
		"-b:v", fmt.Sprintf("%dk", bitrate),
	)
	if hasAudio {
		args = append(args,
			"-c:a", "aac",
			"-b:a", "128k",
			"-ar", "48000",
			"-ac", "2",
		)
	}
	args = append(args,
		"-f", "rtsp",
		"-rtsp_transport", "tcp",
		target,
	)
	return args, target, nil
}

// isValidStreamGeometry проверяет формат геометрии окна mpv: "WxH+X+Y"
// или "WxH-X-Y" (знаки координат независимы).
func isValidStreamGeometry(geometry string) bool {
	geometry = strings.TrimSpace(geometry)
	if geometry == "" {
		return false
	}
	lower := strings.ToLower(geometry)
	parts := strings.Split(lower, "x")
	if len(parts) != 2 {
		return false
	}
	w, errW := strconv.Atoi(parts[0])
	if errW != nil || w <= 0 {
		return false
	}
	rest := parts[1]
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 0 {
		return false
	}
	h, errH := strconv.Atoi(rest[:i])
	if errH != nil || h <= 0 {
		return false
	}
	rest = rest[i:]
	if len(rest) < 2 || (rest[0] != '+' && rest[0] != '-') {
		return false
	}
	i = 1
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		i++
	}
	if i == 1 {
		return false
	}
	if _, err := strconv.Atoi(rest[:i]); err != nil {
		return false
	}
	rest = rest[i:]
	if len(rest) < 2 || (rest[0] != '+' && rest[0] != '-') {
		return false
	}
	if _, err := strconv.Atoi(rest[1:]); err != nil {
		return false
	}
	return true
}

// buildMPVArgs собирает аргументы mpv для просмотра стрима с буфером по умолчанию.
func buildMPVArgs(targetNick, mediaIP, mediaAuth, ipcPipe, geometry string) ([]string, string) {
	return buildMPVArgsWithBuffer(targetNick, mediaIP, mediaAuth, ipcPipe, geometry, defaultStreamBufferSec)
}

// buildMPVArgsWithBuffer собирает аргументы mpv для просмотра стрима.
// При bufferSec <= 0.5 используется минимальный буфер низкой задержки;
// при больших значениях включаются кеш и предзагрузка для сглаживания провалов.
func buildMPVArgsWithBuffer(targetNick, mediaIP, mediaAuth, ipcPipe, geometry string, bufferSec float64) ([]string, string) {
	targetNick = strings.TrimSpace(targetNick)
	target := screenStreamURL(mediaIP, targetNick, mediaAuth)
	args := []string{
		"--profile=low-latency",
		"--rtsp-transport=tcp",
		"--force-window=yes",
		"--no-keep-open",
		"--osc=yes",
	}
	if bufferSec <= 0.5 {
		args = append(args,
			"--cache=yes",
			"--demuxer-max-bytes=2MiB",
			"--demuxer-readahead-secs=0.5",
		)
	} else {
		sec := strconv.FormatFloat(bufferSec, 'f', -1, 64)
		args = append(args,
			"--cache=yes",
			"--cache-secs="+sec,
			"--demuxer-readahead-secs="+sec,
			"--demuxer-max-bytes=16MiB",
		)
	}
	args = append(args, "--video-sync=audio", "--title=Экран: "+targetNick)
	if strings.TrimSpace(ipcPipe) != "" {
		args = append(args, "--input-ipc-server="+ipcPipe)
	}
	if geometry = strings.TrimSpace(geometry); isValidStreamGeometry(geometry) {
		args = append(args, "--geometry="+geometry)
	}
	args = append(args, target)
	return args, target
}

// buildAudioMPVArgs собирает аргументы mpv для фонового прослушивания
// аудиопотока с буфером по умолчанию.
func buildAudioMPVArgs(targetNick, mediaIP, mediaAuth string) ([]string, string) {
	return buildAudioMPVArgsWithBuffer(targetNick, mediaIP, mediaAuth, defaultStreamBufferSec)
}

// buildAudioMPVArgsWithBuffer собирает аргументы mpv для фонового прослушивания
// аудиопотока без окна. Поток читается по RTSP поверх TCP.
func buildAudioMPVArgsWithBuffer(targetNick, mediaIP, mediaAuth string, bufferSec float64) ([]string, string) {
	targetNick = strings.TrimSpace(targetNick)
	target := audioStreamURL(mediaIP, targetNick, mediaAuth)
	args := []string{
		"--no-video",
		"--force-window=no",
		"--no-keep-open",
		"--no-terminal",
		"--rtsp-transport=tcp",
	}
	if bufferSec <= 0.5 {
		args = append(args,
			"--cache=yes",
			"--demuxer-max-bytes=1MiB",
			"--demuxer-readahead-secs=1",
		)
	} else {
		sec := strconv.FormatFloat(bufferSec, 'f', -1, 64)
		args = append(args,
			"--cache=yes",
			"--cache-secs="+sec,
			"--demuxer-readahead-secs="+sec,
			"--demuxer-max-bytes=16MiB",
		)
	}
	args = append(args, "--title=Аудио: "+targetNick, target)
	return args, target
}

// buildFFplayArgs собирает аргументы ffplay для просмотра чужого стрима.
func buildFFplayArgs(targetNick, mediaIP, mediaAuth string) ([]string, string) {
	targetNick = strings.TrimSpace(targetNick)
	target := screenStreamURL(mediaIP, targetNick, mediaAuth)
	args := []string{
		"-x", "1280",
		"-y", "720",
		"-loglevel", "quiet",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-probesize", "32768",
		"-analyzeduration", "0",
		"-max_delay", "500000",
		"-framedrop",
		// RTSP-демультиплексор ffplay понимает -timeout (мкс), а не -rw_timeout:
		// последний приводит к ошибке «Option rw_timeout not found» и мгновенному выходу.
		"-timeout", "4000000",
		"-rtsp_transport", "tcp",
		"-window_title", "Экран: " + targetNick,
		target,
	}
	return args, target
}

// streamMPVIPCPipe строит уникальный путь Named Pipe для IPC-контроллера mpv.
func streamMPVIPCPipe(targetNick string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '_'
	}, strings.TrimSpace(targetNick))
	if safe == "" {
		safe = "user"
	}
	if len(safe) > 24 {
		safe = safe[:24]
	}
	return fmt.Sprintf(`\\.\pipe\bunker_stream_%s_%d`, safe, time.Now().UnixNano()%1000000)
}

// streamMPVController — лёгкий IPC-контроллер mpv для авто-догона прямого эфира.
type streamMPVController struct {
	pipePath string

	mu     sync.Mutex
	sendMu sync.Mutex
	pipe   *os.File
	closed bool
	speed  float64

	// Актуальная геометрия окна mpv, полученная через WinAPI по PID процесса.
	pid              int
	onGeometryChange func(geom string)
	lastGeom         string

	// Пороги авто-догона. Для большого буфера не сбрасываем накопленный
	// запас: ускоряемся только при превышении целевого буфера.
	cacheHigh float64
	cacheLow  float64
}

func newStreamMPVController(pipePath string, pid int, onGeometryChange func(geom string), bufferSec float64) *streamMPVController {
	c := &streamMPVController{
		pipePath:         pipePath,
		pid:              pid,
		speed:            streamMPVSpeedNormal,
		onGeometryChange: onGeometryChange,
	}
	if bufferSec > defaultStreamBufferSec {
		c.cacheLow = bufferSec
		c.cacheHigh = bufferSec + 0.5
	}
	go c.run()
	return c
}

func (c *streamMPVController) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *streamMPVController) sendRaw(jsonLine string) bool {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.Lock()
	f := c.pipe
	closed := c.closed
	c.mu.Unlock()
	if f == nil || closed {
		return false
	}
	_, err := f.Write([]byte(jsonLine + "\n"))
	return err == nil
}

func (c *streamMPVController) run() {
	var f *os.File
	for i := 0; i < 40; i++ {
		if c.isClosed() {
			return
		}
		if waitNamedPipe(c.pipePath, 150) {
			var err error
			f, err = os.OpenFile(c.pipePath, os.O_RDWR, 0)
			if err == nil {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if f == nil {
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = f.Close()
		return
	}
	c.pipe = f
	c.mu.Unlock()
	defer c.Close()

	done := make(chan struct{})
	defer close(done)
	go c.pollLoop(done)

	scanner := bufio.NewScanner(&streamMPVPipeReader{f: f, c: c})
	scanner.Buffer(make([]byte, 16*1024), 64*1024)
	for scanner.Scan() {
		if c.isClosed() {
			return
		}
		var resp struct {
			RequestID int             `json:"request_id"`
			Error     string          `json:"error"`
			Data      json.RawMessage `json:"data"`
		}
		if json.Unmarshal(scanner.Bytes(), &resp) != nil {
			continue
		}
		if resp.Error != "success" {
			continue
		}
		data := strings.TrimSpace(string(resp.Data))
		if data == "" || data == "null" {
			continue
		}
		if resp.RequestID != 1 {
			continue
		}
		var cache float64
		if json.Unmarshal(resp.Data, &cache) != nil {
			continue
		}
		c.applyCacheDuration(cache)
	}
}

// pollGeometry запрашивает актуальную геометрию окна mpv через WinAPI
// (свойство window-pos в mpv отсутствует) и сообщает об изменении.
func (c *streamMPVController) pollGeometry() {
	geom, ok := streamMPVWindowGeometry(c.pid)
	if !ok {
		return
	}
	c.mu.Lock()
	if geom == c.lastGeom {
		c.mu.Unlock()
		return
	}
	c.lastGeom = geom
	cb := c.onGeometryChange
	c.mu.Unlock()
	if cb != nil {
		cb(geom)
	}
}

// pollLoop раз в 300 мс запрашивает у mpv demuxer-cache-duration, а раз
// в ~0.9 с — геометрию окна для сохранения в config.json.
func (c *streamMPVController) pollLoop(done <-chan struct{}) {
	ticker := time.NewTicker(streamMPVPollInterval)
	defer ticker.Stop()
	geomTick := 0
	for {
		c.sendRaw(`{"command":["get_property","demuxer-cache-duration"],"request_id":1}`)
		if geomTick == 0 {
			c.pollGeometry()
		}
		geomTick = (geomTick + 1) % streamMPVGeomTicks
		select {
		case <-done:
			return
		case <-ticker.C:
		}
	}
}

// applyCacheDuration ускоряет воспроизведение при накоплении кэша и
// возвращает нормальную скорость после догона прямого эфира.
func (c *streamMPVController) applyCacheDuration(cache float64) {
	high, low := c.cacheHigh, c.cacheLow
	if high <= 0 {
		high = streamMPVCacheHigh
	}
	if low <= 0 {
		low = streamMPVCacheLow
	}
	c.mu.Lock()
	target := c.speed
	if cache > high {
		target = streamMPVSpeedFast
	} else if cache < low {
		target = streamMPVSpeedNormal
	}
	changed := target != c.speed
	if changed {
		c.speed = target
	}
	c.mu.Unlock()
	if changed {
		c.sendRaw(fmt.Sprintf(`{"command":["set_property","speed",%g]}`, target))
	}
}

// Close закрывает IPC-канал и останавливает фоновые циклы контроллера.
func (c *streamMPVController) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	f := c.pipe
	c.pipe = nil
	c.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

// streamMPVPipeReader читает Named Pipe без блокирующего ReadFile, чтобы
// запись команд из pollLoop не конфликтовала с ожиданием ответа.
type streamMPVPipeReader struct {
	f *os.File
	c *streamMPVController
}

func (r *streamMPVPipeReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if r.c.isClosed() {
			return 0, io.EOF
		}
		var avail uint32
		ok, _, callErr := procPeekNamedPipe.Call(
			r.f.Fd(), 0, 0, 0, uintptr(unsafe.Pointer(&avail)), 0,
		)
		if ok == 0 {
			if r.c.isClosed() {
				return 0, io.EOF
			}
			if callErr != nil {
				return 0, callErr
			}
			return 0, io.EOF
		}
		if avail > 0 {
			n := len(p)
			if uint64(avail) < uint64(n) {
				n = int(avail)
			}
			return r.f.Read(p[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// limitedBuffer — потокобезопасный буфер, хранящий только последние max байт.
// Нужен, чтобы длительный стрим не копил весь журнал ffmpeg в памяти.
type limitedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// runningProc описывает один запущенный процесс ffmpeg/mpv/ffplay.
type runningProc struct {
	cmd         *exec.Cmd
	done        chan struct{}
	intentional atomic.Bool
	stderr      *limitedBuffer
	ipc         *streamMPVController
	stopCapture func()
}

// Streamer управляет ffmpeg (трансляция своего экрана/аудио) и плеерами
// просмотра/прослушивания чужих стримов.
type Streamer struct {
	mu           sync.Mutex
	stream       *runningProc            // видеострим экрана
	audioStream  *runningProc            // отдельная аудиотрансляция
	viewers      map[string]*runningProc // окна просмотра видео
	audioViewers map[string]*runningProc // фоновые mpv для прослушивания аудио

	// OnStreamExit вызывается, если видео-ffmpeg завершился НЕ по нашей команде останова.
	OnStreamExit func(err error, logTail string)
	// OnAudioStreamExit вызывается, если аудио-ffmpeg завершился НЕ по нашей команде останова.
	OnAudioStreamExit func(err error, logTail string)
	// OnViewerExit вызывается, когда окно просмотра закрылось (err != nil при ошибке запуска/потока).
	OnViewerExit func(target string, err error, logTail string)
	// OnViewerClosed вызывается при закрытии любого окна просмотра.
	OnViewerClosed func(target string)
	// OnAudioViewerExit вызывается, когда фоновое прослушивание закрылось (err != nil при ошибке).
	OnAudioViewerExit func(target string, err error, logTail string)
	// OnAudioViewerClosed вызывается при закрытии любого фонового аудиоплеера.
	OnAudioViewerClosed func(target string)
	// OnGeometryChange вызывается при изменении геометрии окна mpv-просмотрщика.
	OnGeometryChange func(geom string)
}

// NewStreamer создаёт менеджер трансляций.
func NewStreamer() *Streamer {
	return &Streamer{
		viewers:      make(map[string]*runningProc),
		audioViewers: make(map[string]*runningProc),
	}
}

// IsStreaming сообщает, запущен ли сейчас видео-ffmpeg.
func (s *Streamer) IsStreaming() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stream != nil
}

// IsAudioStreaming сообщает, запущен ли сейчас аудио-ffmpeg.
func (s *Streamer) IsAudioStreaming() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.audioStream != nil
}

// StartStream запускает ffmpeg для захвата экрана и возвращает RTSP-адрес
// трансляции без логина/пароля (для подписи в интерфейсе).
func (s *Streamer) StartStream(settings StreamSettings) (string, error) {
	ffmpegPath, err := getBinaryPath("ffmpeg.exe")
	if err != nil {
		return "", err
	}
	displayURL := screenStreamDisplayURL(settings.MediaIP, settings.Nick)

	var (
		args       []string
		wgcStop    func()
		wgcIn      *os.File
		wgcWidth   int
		wgcHeight  int
		wgcStarted bool
		audioCap   *windowAudioCapture
	)
	stopAudio := func() {
		if audioCap != nil {
			audioCap.Stop()
		}
	}

	// Звук выбранного окна захватывается напрямую через WASAPI Process
	// Loopback. При ошибке инициализации WindowAudioPipe остаётся пустым,
	// и build*FFmpegArgs автоматически использует выбранное dshow-устройство.
	if selection := selectStreamAudio(settings); selection.Mode == streamAudioWindow {
		if cap, capErr := startWindowAudioCapture(selection.PID); capErr == nil && cap != nil {
			audioCap = cap
			settings.WindowAudioPipe = cap.PipePath()
		}
	}

	source := strings.TrimSpace(settings.Source)
	if strings.HasPrefix(source, StreamSourceWindowPref) {
		title := strings.TrimSpace(strings.TrimPrefix(source, StreamSourceWindowPref))
		if title != "" {
			if hwnd := findWindowByTitle(title); hwnd != 0 {
				pr, pw, pipeErr := os.Pipe()
				if pipeErr == nil {
					fps := clampInt(settings.FPS, 5, 60)
					stopFn, w, h, wgcErr := startWindowWGCStream(hwnd, fps, pw)
					if wgcErr == nil && w > 0 && h > 0 {
						wgcArgs, _, argsErr := buildWGCFFmpegArgs(settings, w, h)
						if argsErr == nil {
							args = wgcArgs
							wgcStop = stopFn
							wgcIn = pr
							wgcWidth, wgcHeight = w, h
							wgcStarted = true
						} else {
							if stopFn != nil {
								stopFn()
							} else {
								_ = pw.Close()
							}
							_ = pr.Close()
						}
					} else {
						// При ошибке startWindowWGCStream сам закрывает pw.
						_ = pr.Close()
					}
				}
			}
		}
	}
	if !wgcStarted {
		args, _, err = buildFFmpegArgs(settings)
		if err != nil {
			stopAudio()
			return "", err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stream != nil {
		if wgcStop != nil {
			wgcStop()
		}
		if wgcIn != nil {
			_ = wgcIn.Close()
		}
		stopAudio()
		return displayURL, errors.New("трансляция уже запущена")
	}

	cmd := exec.Command(ffmpegPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if wgcIn != nil {
		cmd.Stdin = wgcIn
	}
	stderr := &limitedBuffer{max: 8192}
	if wgcStarted {
		_, _ = stderr.Write([]byte(fmt.Sprintf("capture: Windows Graphics Capture (WGC) %dx%d\n", wgcWidth, wgcHeight)))
	}
	if audioCap != nil {
		_, _ = stderr.Write([]byte("capture: WASAPI Process Loopback (звук окна)\n"))
	}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		if wgcStop != nil {
			wgcStop()
		}
		if wgcIn != nil {
			_ = wgcIn.Close()
		}
		stopAudio()
		return "", fmt.Errorf("не удалось запустить ffmpeg: %w", err)
	}
	if wgcIn != nil {
		_ = wgcIn.Close()
	}

	var stopCapture func()
	if wgcStop != nil || audioCap != nil {
		stopCapture = func() {
			if wgcStop != nil {
				wgcStop()
			}
			if audioCap != nil {
				audioCap.Stop()
			}
		}
	}
	p := &runningProc{cmd: cmd, done: make(chan struct{}), stderr: stderr, stopCapture: stopCapture}
	s.stream = p

	go func() {
		waitErr := cmd.Wait()
		if p.stopCapture != nil {
			p.stopCapture()
		}
		close(p.done)

		s.mu.Lock()
		if s.stream == p {
			s.stream = nil
		}
		cb := s.OnStreamExit
		s.mu.Unlock()

		if p.intentional.Load() {
			return
		}
		if cb != nil {
			cb(waitErr, stderr.String())
		}
	}()

	return displayURL, nil
}

// StopStream останавливает текущую трансляцию (если она запущена) и ждёт завершения ffmpeg.
func (s *Streamer) StopStream() {
	s.mu.Lock()
	p := s.stream
	s.stream = nil
	s.mu.Unlock()
	if p == nil {
		return
	}
	p.intentional.Store(true)
	if p.stopCapture != nil {
		p.stopCapture()
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	<-p.done
}

// StartAudioStream запускает ffmpeg для захвата только звука и возвращает
// RTSP-адрес аудиотрансляции без логина/пароля (для подписи в интерфейсе).
func (s *Streamer) StartAudioStream(settings AudioStreamSettings) (string, error) {
	ffmpegPath, err := getBinaryPath("ffmpeg.exe")
	if err != nil {
		return "", err
	}
	args, _, err := buildAudioFFmpegArgs(settings)
	if err != nil {
		return "", err
	}
	displayURL := audioStreamDisplayURL(settings.MediaIP, settings.Nick)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.audioStream != nil {
		return displayURL, errors.New("аудиотрансляция уже запущена")
	}

	cmd := exec.Command(ffmpegPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	stderr := &limitedBuffer{max: 8192}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("не удалось запустить ffmpeg: %w", err)
	}

	p := &runningProc{cmd: cmd, done: make(chan struct{}), stderr: stderr}
	s.audioStream = p
	go func() {
		waitErr := cmd.Wait()
		close(p.done)

		s.mu.Lock()
		if s.audioStream == p {
			s.audioStream = nil
		}
		cb := s.OnAudioStreamExit
		s.mu.Unlock()

		if p.intentional.Load() {
			return
		}
		if cb != nil {
			cb(waitErr, stderr.String())
		}
	}()

	return displayURL, nil
}

// StopAudioStream останавливает аудиотрансляцию (если она запущена) и ждёт
// завершения ffmpeg.
func (s *Streamer) StopAudioStream() {
	s.mu.Lock()
	p := s.audioStream
	s.audioStream = nil
	s.mu.Unlock()
	if p == nil {
		return
	}
	p.intentional.Store(true)
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	<-p.done
}

// WatchAudioStream запускает фоновый mpv без окна для прослушивания
// аудиотрансляции пользователя targetNick с буфером по умолчанию.
func (s *Streamer) WatchAudioStream(targetNick, mediaIP, mediaAuth string) error {
	return s.WatchAudioStreamWithBuffer(targetNick, mediaIP, mediaAuth, defaultStreamBufferSec)
}

// WatchAudioStreamWithBuffer запускает фоновый mpv без окна с заданным
// буфером воспроизведения аудиотрансляции.
func (s *Streamer) WatchAudioStreamWithBuffer(targetNick, mediaIP, mediaAuth string, bufferSec float64) error {
	targetNick = strings.TrimSpace(targetNick)
	if targetNick == "" {
		return errors.New("не указан пользователь для прослушивания")
	}
	mpvPath, err := getBinaryPath("mpv.exe")
	if err != nil {
		return err
	}
	args, _ := buildAudioMPVArgsWithBuffer(targetNick, mediaIP, mediaAuth, bufferSec)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.audioViewers[targetNick] != nil {
		return nil
	}

	cmd := exec.Command(mpvPath, args...)
	// mpv запускается без окна и без консоли: только фоновое аудио.
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	stderr := &limitedBuffer{max: 4096}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("не удалось запустить mpv: %w", err)
	}

	p := &runningProc{cmd: cmd, done: make(chan struct{}), stderr: stderr}
	if s.audioViewers == nil {
		s.audioViewers = make(map[string]*runningProc)
	}
	s.audioViewers[targetNick] = p
	go func() {
		waitErr := cmd.Wait()
		close(p.done)

		s.mu.Lock()
		if s.audioViewers[targetNick] == p {
			delete(s.audioViewers, targetNick)
		}
		closedCB := s.OnAudioViewerClosed
		cb := s.OnAudioViewerExit
		s.mu.Unlock()

		if closedCB != nil {
			closedCB(targetNick)
		}
		if p.intentional.Load() {
			return
		}
		if cb != nil {
			cb(targetNick, waitErr, stderr.String())
		}
	}()
	return nil
}

// IsListeningAudio сообщает, запущено ли фоновое прослушивание для пользователя.
func (s *Streamer) IsListeningAudio(targetNick string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.audioViewers[strings.TrimSpace(targetNick)] != nil
}

// StopAudioViewer останавливает фоновое прослушивание указанного пользователя.
func (s *Streamer) StopAudioViewer(targetNick string) {
	targetNick = strings.TrimSpace(targetNick)
	if targetNick == "" {
		return
	}
	s.mu.Lock()
	p := s.audioViewers[targetNick]
	if p != nil {
		delete(s.audioViewers, targetNick)
	}
	s.mu.Unlock()
	if p == nil {
		return
	}
	p.intentional.Store(true)
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
	}
}

// SyncActiveAudioStreams останавливает прослушивание пользователей, у которых
// аудиотрансляция больше не активна.
func (s *Streamer) SyncActiveAudioStreams(streamingNicks map[string]bool) {
	s.mu.Lock()
	var stale []string
	for nick := range s.audioViewers {
		if !streamingNicks[nick] {
			stale = append(stale, nick)
		}
	}
	s.mu.Unlock()
	for _, nick := range stale {
		s.StopAudioViewer(nick)
	}
}

// StopAllAudioViewers останавливает все фоновые аудиоплееры.
func (s *Streamer) StopAllAudioViewers() {
	s.mu.Lock()
	viewers := s.audioViewers
	s.audioViewers = make(map[string]*runningProc)
	s.mu.Unlock()

	for _, p := range viewers {
		p.intentional.Store(true)
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	}
	for _, p := range viewers {
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
		}
	}
}

// WatchStream открывает окно выбранного плеера для просмотра стрима
// пользователя targetNick с буфером mpv по умолчанию.
func (s *Streamer) WatchStream(targetNick, mediaIP, mediaAuth, player, geometry string) error {
	return s.WatchStreamWithBuffer(targetNick, mediaIP, mediaAuth, player, geometry, defaultStreamBufferSec)
}

// WatchStreamWithBuffer открывает окно выбранного плеера для просмотра стрима
// пользователя targetNick с заданным буфером mpv.
func (s *Streamer) WatchStreamWithBuffer(targetNick, mediaIP, mediaAuth, player, geometry string, bufferSec float64) error {
	targetNick = strings.TrimSpace(targetNick)
	if targetNick == "" {
		return errors.New("не указан пользователь для просмотра")
	}
	player = normalizeStreamPlayer(player)

	s.mu.Lock()
	defer s.mu.Unlock()

	if p := s.viewers[targetNick]; p != nil {
		// Уже смотрим этот стрим — второе окно не открываем.
		return nil
	}

	var (
		binaryPath string
		args       []string
		ipcPipe    string
		err        error
	)
	if player == StreamPlayerFFplay {
		binaryPath, err = getBinaryPath("ffplay.exe")
		if err != nil {
			return err
		}
		args, _ = buildFFplayArgs(targetNick, mediaIP, mediaAuth)
	} else {
		binaryPath, err = getBinaryPath("mpv.exe")
		if err != nil {
			return err
		}
		ipcPipe = streamMPVIPCPipe(targetNick)
		args, _ = buildMPVArgsWithBuffer(targetNick, mediaIP, mediaAuth, ipcPipe, geometry, bufferSec)
	}

	cmd := exec.Command(binaryPath, args...)
	if player == StreamPlayerFFplay {
		// Не используем HideWindow (SW_HIDE скрывает и SDL-окно), но подавляем
		// консольное окно ffplay через CREATE_NO_WINDOW.
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	}
	// Для mpv.exe (GUI-приложение) SysProcAttr не задаём, чтобы окно гарантированно появилось.
	stderr := &limitedBuffer{max: 4096}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("не удалось запустить %s: %w", player, err)
	}

	p := &runningProc{cmd: cmd, done: make(chan struct{}), stderr: stderr}
	if ipcPipe != "" {
		onGeom := s.OnGeometryChange
		p.ipc = newStreamMPVController(ipcPipe, cmd.Process.Pid, onGeom, bufferSec)
	}
	if s.viewers == nil {
		s.viewers = make(map[string]*runningProc)
	}
	s.viewers[targetNick] = p

	go func() {
		waitErr := cmd.Wait()
		if p.ipc != nil {
			p.ipc.Close()
		}
		close(p.done)

		s.mu.Lock()
		if s.viewers[targetNick] == p {
			delete(s.viewers, targetNick)
		}
		closedCB := s.OnViewerClosed
		cb := s.OnViewerExit
		s.mu.Unlock()

		if closedCB != nil {
			closedCB(targetNick)
		}
		if p.intentional.Load() {
			return
		}
		if cb != nil {
			cb(targetNick, waitErr, stderr.String())
		}
	}()

	return nil
}

// IsWatching сообщает, открыто ли окно просмотра для пользователя.
func (s *Streamer) IsWatching(targetNick string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewers[targetNick] != nil
}

// StopViewer закрывает окно ffplay для указанного пользователя.
func (s *Streamer) StopViewer(targetNick string) {
	targetNick = strings.TrimSpace(targetNick)
	if targetNick == "" {
		return
	}
	s.mu.Lock()
	p := s.viewers[targetNick]
	if p != nil {
		delete(s.viewers, targetNick)
	}
	s.mu.Unlock()
	if p == nil {
		return
	}
	p.intentional.Store(true)
	if p.ipc != nil {
		p.ipc.Close()
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
	}
}

// SyncActiveStreams закрывает просмотрщики пользователей, у которых
// трансляция больше не активна.
func (s *Streamer) SyncActiveStreams(streamingNicks map[string]bool) {
	s.mu.Lock()
	var stale []string
	for nick := range s.viewers {
		if !streamingNicks[nick] {
			stale = append(stale, nick)
		}
	}
	s.mu.Unlock()
	for _, nick := range stale {
		s.StopViewer(nick)
	}
}

// StopAllViewers закрывает все окна ffplay.
func (s *Streamer) StopAllViewers() {
	s.mu.Lock()
	viewers := s.viewers
	s.viewers = make(map[string]*runningProc)
	s.mu.Unlock()

	for _, p := range viewers {
		p.intentional.Store(true)
		if p.ipc != nil {
			p.ipc.Close()
		}
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	}
	for _, p := range viewers {
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
		}
	}
}
