package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestSelectStreamAudio(t *testing.T) {
	oldLookup := captureWindowPIDLookup
	defer func() { captureWindowPIDLookup = oldLookup }()
	captureWindowPIDLookup = func(title string) uint32 {
		if title == "Test Game" {
			return 4242
		}
		return 0
	}

	cases := []struct {
		name       string
		settings   StreamSettings
		wantMode   streamAudioMode
		wantDevice string
		wantPID    uint32
	}{
		{
			name: "галочка включена + окно -> звук окна",
			settings: StreamSettings{
				Source:             StreamSourceWindowPref + "Test Game",
				AudioDevice:        "Stereo Mix",
				CaptureWindowAudio: true,
			},
			wantMode: streamAudioWindow,
			wantPID:  4242,
		},
		{
			name: "галочка включена + весь экран -> устройство звука стрима",
			settings: StreamSettings{
				Source:             StreamSourceDesktop,
				AudioDevice:        "Stereo Mix",
				CaptureWindowAudio: true,
			},
			wantMode:   streamAudioDevice,
			wantDevice: "Stereo Mix",
		},
		{
			name: "галочка снята + окно -> устройство звука стрима",
			settings: StreamSettings{
				Source:             StreamSourceWindowPref + "Test Game",
				AudioDevice:        "Stereo Mix",
				CaptureWindowAudio: false,
			},
			wantMode:   streamAudioDevice,
			wantDevice: "Stereo Mix",
		},
		{
			name: "галочка включена + окно без PID -> устройство звука стрима",
			settings: StreamSettings{
				Source:             StreamSourceWindowPref + "Missing",
				AudioDevice:        "Stereo Mix",
				CaptureWindowAudio: true,
			},
			wantMode:   streamAudioDevice,
			wantDevice: "Stereo Mix",
		},
	}
	for _, tc := range cases {
		got := selectStreamAudio(tc.settings)
		if got.Mode != tc.wantMode || got.Device != tc.wantDevice || got.PID != tc.wantPID {
			t.Fatalf("%s: selectStreamAudio = %+v, ожидалось mode=%v device=%q pid=%d",
				tc.name, got, tc.wantMode, tc.wantDevice, tc.wantPID)
		}
	}
}

func TestBuildFFmpegArgsWindowAudioPipe(t *testing.T) {
	forceDDAGrab(t, true)
	pipe := `\\.\pipe\bunker_win_audio_4242_1`
	args, _, err := buildFFmpegArgs(StreamSettings{
		FPS:             30,
		Bitrate:         2500,
		Encoder:         "x264",
		Source:          StreamSourceDesktop,
		AudioDevice:     "Stereo Mix",
		WindowAudioPipe: pipe,
		MediaIP:         "127.0.0.1",
		Nick:            "user1",
	})
	if err != nil {
		t.Fatalf("buildFFmpegArgs со звуком окна: %v", err)
	}
	for _, want := range [][2]string{
		{"-f", "s16le"},
		{"-ar", "48000"},
		{"-ac", "2"},
		{"-i", pipe},
		{"-map", "0:v:0"},
		{"-map", "1:a:0"},
		{"-c:a", "aac"},
	} {
		if !containsArgPair(args, want[0], want[1]) {
			t.Fatalf("в аргументах нет %v: %v", want, args)
		}
	}
	if containsArgPair(args, "-f", "dshow") {
		t.Fatalf("при захвате звука окна dshow не должен использоваться: %v", args)
	}
}

func TestStreamAudioInputArgsFallback(t *testing.T) {
	args, ok := streamAudioInputArgs(StreamSettings{
		AudioDevice: "Stereo Mix",
	})
	if !ok {
		t.Fatal("при пустом WindowAudioPipe должен использоваться dshow")
	}
	if !containsArgPair(args, "-f", "dshow") || !containsArgPair(args, "-i", "audio=Stereo Mix") {
		t.Fatalf("неожиданные аргументы dshow: %v", args)
	}
	args, ok = streamAudioInputArgs(StreamSettings{
		AudioDevice:     "Stereo Mix",
		WindowAudioPipe: `\\.\pipe\bunker_win_audio_4242_1`,
	})
	if !ok || !containsArgPair(args, "-f", "s16le") || !containsArgPair(args, "-i", `\\.\pipe\bunker_win_audio_4242_1`) {
		t.Fatalf("при наличии WindowAudioPipe должен использоваться он: ok=%v args=%v", ok, args)
	}
	if args, ok := streamAudioInputArgs(StreamSettings{}); ok || len(args) != 0 {
		t.Fatalf("без устройства и pipe звук не должен подключаться: ok=%v args=%v", ok, args)
	}
}

func TestStreamUsesWindowAudio(t *testing.T) {
	if !streamUsesWindowAudio(&Config{
		StreamCaptureWindowAudio: true,
		StreamSource:             StreamSourceWindowPref + "Game",
	}) {
		t.Fatal("при включённой галочке и окне звук должен браться из окна")
	}
	if streamUsesWindowAudio(&Config{
		StreamCaptureWindowAudio: true,
		StreamSource:             StreamSourceDesktop,
	}) {
		t.Fatal("для всего экрана звук окна не используется")
	}
	if streamUsesWindowAudio(&Config{
		StreamCaptureWindowAudio: false,
		StreamSource:             StreamSourceWindowPref + "Game",
	}) {
		t.Fatal("при снятой галочке звук окна не используется")
	}
	if streamUsesWindowAudio(&Config{
		StreamCaptureWindowAudio: true,
		StreamSource:             StreamSourceWindowPref,
	}) {
		t.Fatal("пустой заголовок окна не является конкретным окном")
	}
}

func TestBuildFFplayArgs(t *testing.T) {
	args, target := buildFFplayArgs("user1", "127.0.0.1", "user:pass")
	if target != "rtsp://user:pass@127.0.0.1:8554/user1_screen" {
		t.Fatalf("некорректный RTSP-адрес: %s", target)
	}
	for _, want := range [][]string{
		{"-rtsp_transport", "tcp"},
		{"-probesize", "32768"},
		{"-analyzeduration", "0"},
		{"-max_delay", "500000"},
		{"-timeout", "4000000"},
	} {
		if !containsArgPair(args, want[0], want[1]) {
			t.Fatalf("в аргументах ffplay нет %v: %v", want, args)
		}
	}
	if !slices.Contains(args, "-framedrop") {
		t.Fatalf("в аргументах ffplay нет -framedrop: %v", args)
	}
	if slices.Contains(args, "-rw_timeout") {
		t.Fatalf("ffplay не поддерживает -rw_timeout для RTSP: %v", args)
	}
}

func TestStreamerAudioStateIsIndependent(t *testing.T) {
	s := NewStreamer()
	if s.IsStreaming() || s.IsAudioStreaming() {
		t.Fatal("новый Streamer не должен иметь активных трансляций")
	}
	if s.IsWatching("user1") || s.IsListeningAudio("user1") {
		t.Fatal("новый Streamer не должен иметь активных плееров")
	}
	displayURL := audioStreamDisplayURL("127.0.0.1", "user1")
	if displayURL != "rtsp://127.0.0.1:8554/user1_audio" {
		t.Fatalf("некорректный отображаемый URL аудио: %s", displayURL)
	}
	// Остановка отсутствующих процессов и синхронизация пустого списка безопасны.
	s.StopAudioStream()
	s.StopAudioViewer("user1")
	s.SyncActiveAudioStreams(map[string]bool{})
	s.StopAllAudioViewers()
}

func TestAudioStreamURL(t *testing.T) {
	if got := audioStreamURL("127.0.0.1", "user1", "user:pass"); got != "rtsp://user:pass@127.0.0.1:8554/user1_audio" {
		t.Fatalf("некорректный RTSP-адрес аудио: %s", got)
	}
	if got := audioStreamDisplayURL("127.0.0.1:8555", "user 1"); got != "rtsp://127.0.0.1:8555/user%201_audio" {
		t.Fatalf("некорректный URL аудио без авторизации: %s", got)
	}
	if got := screenStreamURL("127.0.0.1", "user1", ""); got != "rtsp://127.0.0.1:8554/user1_screen" {
		t.Fatalf("видео URL изменился: %s", got)
	}
}

func TestBuildAudioFFmpegArgs(t *testing.T) {
	args, target, err := buildAudioFFmpegArgs(AudioStreamSettings{
		Device:    "Stereo Mix (Realtek(R) Audio)",
		MediaIP:   "127.0.0.1",
		MediaAuth: "user:pass",
		Nick:      "user1",
	})
	if err != nil {
		t.Fatalf("buildAudioFFmpegArgs: %v", err)
	}
	if target != "rtsp://user:pass@127.0.0.1:8554/user1_audio" {
		t.Fatalf("некорректный target: %s", target)
	}
	for _, want := range [][2]string{
		{"-f", "dshow"},
		{"-i", "audio=Stereo Mix (Realtek(R) Audio)"},
		{"-c:a", "aac"},
		{"-b:a", "128k"},
		{"-ar", "48000"},
		{"-ac", "2"},
		{"-f", "rtsp"},
		{"-rtsp_transport", "tcp"},
	} {
		if !containsArgPair(args, want[0], want[1]) {
			t.Fatalf("нет аргумента %v: %v", want, args)
		}
	}
	if !slices.Contains(args, "-vn") {
		t.Fatalf("аудиопоток должен быть без видео (-vn): %v", args)
	}
	if args[len(args)-1] != target {
		t.Fatalf("RTSP-адрес должен быть последним аргументом ffmpeg: %v", args)
	}
	if _, _, err := buildAudioFFmpegArgs(AudioStreamSettings{MediaIP: "127.0.0.1", Nick: "user1"}); err == nil {
		t.Fatal("ожидалась ошибка без устройства захвата")
	}
	if _, _, err := buildAudioFFmpegArgs(AudioStreamSettings{Device: "Stereo Mix", MediaIP: "127.0.0.1"}); err == nil {
		t.Fatal("ожидалась ошибка без ника")
	}
}

func TestBuildAudioMPVArgs(t *testing.T) {
	args, target := buildAudioMPVArgs("user1", "127.0.0.1", "user:pass")
	if target != "rtsp://user:pass@127.0.0.1:8554/user1_audio" {
		t.Fatalf("некорректный RTSP-адрес аудио: %s", target)
	}
	for _, want := range []string{
		"--no-video",
		"--force-window=no",
		"--no-keep-open",
		"--no-terminal",
		"--rtsp-transport=tcp",
		"--title=Аудио: user1",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("в аргументах mpv нет %q: %v", want, args)
		}
	}
	if args[len(args)-1] != target {
		t.Fatalf("RTSP-адрес должен быть последним аргументом mpv: %v", args)
	}
}

func TestBuildMPVArgs(t *testing.T) {
	pipe := `\\.\pipe\bunker_stream_test_1`
	args, target := buildMPVArgs("user1", "127.0.0.1", "user:pass", pipe, "")
	if target != "rtsp://user:pass@127.0.0.1:8554/user1_screen" {
		t.Fatalf("некорректный RTSP-адрес: %s", target)
	}
	for _, want := range []string{
		"--profile=low-latency",
		"--rtsp-transport=tcp",
		"--force-window=yes",
		"--no-keep-open",
		"--osc=yes",
		"--cache=yes",
		"--demuxer-max-bytes=2MiB",
		"--demuxer-readahead-secs=0.5",
		"--video-sync=audio",
		"--title=Экран: user1",
		"--input-ipc-server=" + pipe,
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("в аргументах mpv нет %q: %v", want, args)
		}
	}
	if args[len(args)-1] != target {
		t.Fatalf("RTSP-адрес должен быть последним аргументом mpv: %v", args)
	}
}

func TestBuildMPVArgsWithBuffer(t *testing.T) {
	pipe := `\\.\pipe\bunker_stream_buffer`
	low, _ := buildMPVArgsWithBuffer("user1", "127.0.0.1", "", pipe, "", 0.5)
	for _, want := range []string{
		"--cache=yes",
		"--demuxer-max-bytes=2MiB",
		"--demuxer-readahead-secs=0.5",
	} {
		if !slices.Contains(low, want) {
			t.Fatalf("в низколатентных аргументах mpv нет %q: %v", want, low)
		}
	}
	for _, a := range low {
		if strings.HasPrefix(a, "--cache-secs=") {
			t.Fatalf("при буфере 0.5 с не должно быть --cache-secs: %v", low)
		}
	}

	high, _ := buildMPVArgsWithBuffer("user1", "127.0.0.1", "", pipe, "", 2.5)
	for _, want := range []string{
		"--cache=yes",
		"--cache-secs=2.5",
		"--demuxer-readahead-secs=2.5",
		"--demuxer-max-bytes=16MiB",
	} {
		if !slices.Contains(high, want) {
			t.Fatalf("в аргументах mpv с буфером 2.5 с нет %q: %v", want, high)
		}
	}

	audioHigh, _ := buildAudioMPVArgsWithBuffer("user1", "127.0.0.1", "", 3)
	for _, want := range []string{
		"--cache=yes",
		"--cache-secs=3",
		"--demuxer-readahead-secs=3",
		"--demuxer-max-bytes=16MiB",
	} {
		if !slices.Contains(audioHigh, want) {
			t.Fatalf("в аргументах аудио-mpv с буфером 3 с нет %q: %v", want, audioHigh)
		}
	}
}

func TestStreamMPVAutoCatchUpRespectsLargeBuffer(t *testing.T) {
	c := &streamMPVController{
		speed:     streamMPVSpeedNormal,
		cacheLow:  2.5,
		cacheHigh: 3.0,
	}
	c.applyCacheDuration(2.6)
	if c.speed != streamMPVSpeedNormal {
		t.Fatalf("в пределах целевого буфера скорость должна оставаться %v, получено %v", streamMPVSpeedNormal, c.speed)
	}
	c.applyCacheDuration(3.1)
	if c.speed != streamMPVSpeedFast {
		t.Fatalf("выше целевого буфера ожидалась скорость %v, получено %v", streamMPVSpeedFast, c.speed)
	}
	c.applyCacheDuration(2.4)
	if c.speed != streamMPVSpeedNormal {
		t.Fatalf("после снижения кеша ожидалась скорость %v, получено %v", streamMPVSpeedNormal, c.speed)
	}
}

func TestBuildMPVArgsGeometry(t *testing.T) {
	pipe := `\\.\pipe\bunker_stream_test_geom`
	valid := []string{
		"1280x720+100+100",
		"1280x720-50-20",
		"1920x1080+0-40",
	}
	for _, geom := range valid {
		args, target := buildMPVArgs("user1", "127.0.0.1", "user:pass", pipe, geom)
		if !slices.Contains(args, "--geometry="+geom) {
			t.Fatalf("для геометрии %q не найден флаг --geometry: %v", geom, args)
		}
		if args[len(args)-1] != target {
			t.Fatalf("RTSP-адрес должен быть последним аргументом mpv: %v", args)
		}
	}
	trimmedArgs, _ := buildMPVArgs("user1", "127.0.0.1", "", pipe, " 1280x720+10+20 ")
	if !slices.Contains(trimmedArgs, "--geometry=1280x720+10+20") {
		t.Fatalf("геометрия с пробелами должна обрезаться: %v", trimmedArgs)
	}
	for _, geom := range []string{
		"",
		"bad",
		"1280x720",
		"1280x720+100",
		"0x720+1+1",
		"1280x0+1+1",
		"1280x720+1+2+3",
	} {
		args, _ := buildMPVArgs("user1", "127.0.0.1", "", pipe, geom)
		for _, a := range args {
			if strings.HasPrefix(a, "--geometry=") {
				t.Fatalf("невалидная геометрия %q не должна передаваться в mpv: %v", geom, args)
			}
		}
	}
}

func TestStreamMPVAutoCatchUp(t *testing.T) {
	c := &streamMPVController{speed: streamMPVSpeedNormal}
	c.applyCacheDuration(1.2)
	if c.speed != streamMPVSpeedFast {
		t.Fatalf("при большом кэше ожидалась скорость %v, получено %v", streamMPVSpeedFast, c.speed)
	}
	c.applyCacheDuration(0.5)
	if c.speed != streamMPVSpeedFast {
		t.Fatalf("в гистерезисе скорость должна оставаться %v, получено %v", streamMPVSpeedFast, c.speed)
	}
	c.applyCacheDuration(0.1)
	if c.speed != streamMPVSpeedNormal {
		t.Fatalf("после догона ожидалась скорость %v, получено %v", streamMPVSpeedNormal, c.speed)
	}
}

func forceDDAGrab(t *testing.T, ok bool) {
	t.Helper()
	old := ddagrabSupported
	ddagrabSupported = func() bool { return ok }
	t.Cleanup(func() { ddagrabSupported = old })
}

func TestBuildFFmpegArgsUsesDDAGrabAndRTSPOverTCP(t *testing.T) {
	forceDDAGrab(t, true)
	args, _, err := buildFFmpegArgs(StreamSettings{
		FPS:     30,
		Bitrate: 2500,
		Encoder: "x264",
		MediaIP: "127.0.0.1",
		Nick:    "user1",
	})
	if err != nil {
		t.Fatalf("buildFFmpegArgs: %v", err)
	}
	if !containsArgPair(args, "-rtsp_transport", "tcp") {
		t.Fatalf("ffmpeg должен использовать RTSP поверх TCP: %v", args)
	}
	if !containsArgPair(args, "-f", "lavfi") {
		t.Fatalf("для ddagrab нужен вход lavfi: %v", args)
	}
	if !containsArgPair(args, "-i", "ddagrab=output_idx=0:framerate=30:draw_mouse=1") {
		t.Fatalf("ожидался вход ddagrab для основного экрана: %v", args)
	}
	if slices.Contains(args, "-video_size") {
		t.Fatalf("ddagrab не должен получать жёсткий -video_size: %v", args)
	}
	if !containsArgPair(args, "-vf", "hwdownload,format=bgra,format=yuv420p") {
		t.Fatalf("неверная цепочка фильтров ddagrab: %v", args)
	}
}

func TestBuildFFmpegArgsGDIGrabFallback(t *testing.T) {
	forceDDAGrab(t, false)
	args, _, err := buildFFmpegArgs(StreamSettings{
		FPS:     30,
		Bitrate: 2500,
		Encoder: "x264",
		MediaIP: "127.0.0.1",
		Nick:    "user1",
	})
	if err != nil {
		t.Fatalf("buildFFmpegArgs fallback: %v", err)
	}
	if !containsArgPair(args, "-f", "gdigrab") || !containsArgPair(args, "-i", "desktop") {
		t.Fatalf("ожидался резервный gdigrab: %v", args)
	}
	if slices.Contains(args, "-vf") {
		t.Fatalf("для резервного gdigrab auto-разрешения фильтр не нужен: %v", args)
	}
}

func TestAMFEncodersAndPixelFormat(t *testing.T) {
	forceDDAGrab(t, true)
	idxH264 := slices.Index(streamEncoders, "AMF H.264")
	idxH265 := slices.Index(streamEncoders, "AMF H.265")
	if idxH264 < 0 || idxH265 != idxH264+1 {
		t.Fatalf("AMF H.265 должен идти сразу после AMF H.264: %v", streamEncoders)
	}

	for _, tc := range []struct {
		encoder string
		codec   string
	}{
		{"AMF H.264", "h264_amf"},
		{"AMF H.265", "hevc_amf"},
	} {
		codec, err := codecArgs(tc.encoder)
		if err != nil {
			t.Fatalf("codecArgs(%s): %v", tc.encoder, err)
		}
		want := []string{"-c:v", tc.codec, "-quality", "speed", "-rc", "cbr", "-header_insertion_mode", "idr"}
		if !slices.Equal(codec, want) {
			t.Fatalf("codecArgs(%s) = %v, ожидалось %v", tc.encoder, codec, want)
		}

		args, _, err := buildFFmpegArgs(StreamSettings{
			FPS:        30,
			Bitrate:    2500,
			Encoder:    tc.encoder,
			Resolution: "auto",
			MediaIP:    "127.0.0.1",
			Nick:       "user1",
		})
		if err != nil {
			t.Fatalf("buildFFmpegArgs(%s): %v", tc.encoder, err)
		}
		if !containsArgPair(args, "-vf", "hwdownload,format=bgra,format=nv12") {
			t.Fatalf("для %s нужен -vf hwdownload,format=bgra,format=nv12: %v", tc.encoder, args)
		}

		args, _, err = buildFFmpegArgs(StreamSettings{
			FPS:        30,
			Bitrate:    2500,
			Encoder:    tc.encoder,
			Resolution: "1280x720",
			MediaIP:    "127.0.0.1",
			Nick:       "user1",
		})
		if err != nil {
			t.Fatalf("buildFFmpegArgs(%s, 720p): %v", tc.encoder, err)
		}
		if !containsArgPair(args, "-vf", "hwdownload,format=bgra,scale=1280:720:flags=fast_bilinear,format=nv12") {
			t.Fatalf("для %s с 720p нужен hwdownload+scale+format=nv12: %v", tc.encoder, args)
		}
	}
}

func TestBuildFFmpegArgsResolution(t *testing.T) {
	forceDDAGrab(t, true)
	args, _, err := buildFFmpegArgs(StreamSettings{
		FPS:        30,
		Bitrate:    2500,
		Encoder:    "x264",
		Resolution: "1600x900",
		MediaIP:    "127.0.0.1",
		Nick:       "user1",
	})
	if err != nil {
		t.Fatalf("buildFFmpegArgs: %v", err)
	}
	if slices.Contains(args, "-video_size") {
		t.Fatalf("не должно быть -video_size: %v", args)
	}
	if !containsArgPair(args, "-vf", "hwdownload,format=bgra,scale=1600:900:flags=fast_bilinear,format=yuv420p") {
		t.Fatalf("нет фильтра масштабирования для 1600x900: %v", args)
	}
}

func TestBuildFFmpegArgsMonitorSource(t *testing.T) {
	forceDDAGrab(t, true)
	monitors := listCaptureMonitors()
	if len(monitors) == 0 {
		t.Skip("мониторы не найдены")
	}
	m := monitors[0]
	args, _, err := buildFFmpegArgs(StreamSettings{
		FPS:     30,
		Bitrate: 2500,
		Encoder: "x264",
		Source:  fmt.Sprintf("%s%d", StreamSourceMonitorPref, m.Index),
		MediaIP: "127.0.0.1",
		Nick:    "user1",
	})
	if err != nil {
		t.Fatalf("buildFFmpegArgs монитора: %v", err)
	}
	if !containsArgPair(args, "-i", fmt.Sprintf("ddagrab=output_idx=%d:framerate=30:draw_mouse=1", m.Index)) {
		t.Fatalf("нет входа ddagrab для монитора %d: %v", m.Index, args)
	}
	if !containsArgPair(args, "-vf", "hwdownload,format=bgra,format=yuv420p") {
		t.Fatalf("нет цепочки фильтров ddagrab для монитора: %v", args)
	}
	if slices.Contains(args, "-offset_x") || slices.Contains(args, "-video_size") {
		t.Fatalf("для ddagrab не нужны offset/video_size: %v", args)
	}
}

func TestBuildFFmpegArgsWindowSourceAndMissingWindow(t *testing.T) {
	forceDDAGrab(t, true)
	oldLookup := captureWindowLookup
	defer func() { captureWindowLookup = oldLookup }()

	captureWindowLookup = func(title string) (captureWindowGeometry, bool) {
		if title == "Test Game" {
			return captureWindowGeometry{
				MonitorIndex: 1,
				X:            101,
				Y:            51,
				Width:        801,
				Height:       601,
			}, true
		}
		return captureWindowGeometry{}, false
	}
	args, _, err := buildFFmpegArgs(StreamSettings{
		FPS:     30,
		Bitrate: 2500,
		Encoder: "x264",
		Source:  "window:Test Game",
		MediaIP: "127.0.0.1",
		Nick:    "user1",
	})
	if err != nil {
		t.Fatalf("buildFFmpegArgs окна: %v", err)
	}
	if !containsArgPair(args, "-i", "ddagrab=output_idx=1:framerate=30:draw_mouse=1") {
		t.Fatalf("окно должно захватываться с монитора через ddagrab: %v", args)
	}
	wantVF := "hwdownload,format=bgra,crop=800:600:100:50,format=yuv420p"
	if !containsArgPair(args, "-vf", wantVF) {
		t.Fatalf("ожидался фильтр %q: %v", wantVF, args)
	}

	captureWindowLookup = func(string) (captureWindowGeometry, bool) {
		return captureWindowGeometry{}, false
	}
	_, _, err = buildFFmpegArgs(StreamSettings{
		FPS:     30,
		Bitrate: 2500,
		Encoder: "x264",
		Source:  "window:Closed Game",
		MediaIP: "127.0.0.1",
		Nick:    "user1",
	})
	if err == nil || !strings.Contains(err.Error(), "не найдено") {
		t.Fatalf("ожидалась понятная ошибка для закрытого окна, получено: %v", err)
	}
}

func TestBuildFFmpegArgsStreamAudio(t *testing.T) {
	forceDDAGrab(t, true)
	args, _, err := buildFFmpegArgs(StreamSettings{
		FPS:         30,
		Bitrate:     2500,
		Encoder:     "x264",
		Source:      StreamSourceDesktop,
		AudioDevice: "Stereo Mix (Realtek(R) Audio)",
		MediaIP:     "127.0.0.1",
		Nick:        "user1",
	})
	if err != nil {
		t.Fatalf("buildFFmpegArgs со звуком: %v", err)
	}
	if !containsArgPair(args, "-i", "ddagrab=output_idx=0:framerate=30:draw_mouse=1") {
		t.Fatalf("со звуком видео должно идти через ddagrab: %v", args)
	}
	for _, want := range [][2]string{
		{"-f", "dshow"},
		{"-i", "audio=Stereo Mix (Realtek(R) Audio)"},
		{"-c:a", "aac"},
	} {
		if !containsArgPair(args, want[0], want[1]) {
			t.Fatalf("нет аргумента звука %v: %v", want, args)
		}
	}
	if !containsArgPair(args, "-map", "0:v:0") || !containsArgPair(args, "-map", "1:a:0") {
		t.Fatalf("нет -map для видео и звука: %v", args)
	}
}

func TestBuildWGCFFmpegArgs(t *testing.T) {
	args, target, err := buildWGCFFmpegArgs(StreamSettings{
		FPS:         30,
		Bitrate:     2500,
		Encoder:     "x264",
		Resolution:  "1280x720",
		Source:      "window:Test Game",
		AudioDevice: "Stereo Mix (Realtek(R) Audio)",
		MediaIP:     "127.0.0.1",
		Nick:        "user1",
	}, 1600, 900)
	if err != nil {
		t.Fatalf("buildWGCFFmpegArgs: %v", err)
	}
	if target != "rtsp://127.0.0.1:8554/user1_screen" {
		t.Fatalf("некорректный RTSP-адрес WGC: %s", target)
	}
	for _, want := range [][2]string{
		{"-f", "rawvideo"},
		{"-pix_fmt", "bgra"},
		{"-s", "1600x900"},
		{"-framerate", "30"},
		{"-i", "pipe:0"},
		{"-f", "dshow"},
		{"-i", "audio=Stereo Mix (Realtek(R) Audio)"},
		{"-vf", "scale=1280:720:flags=fast_bilinear,format=yuv420p"},
		{"-map", "0:v:0"},
		{"-map", "1:a:0"},
		{"-c:a", "aac"},
	} {
		if !containsArgPair(args, want[0], want[1]) {
			t.Fatalf("в аргументах WGC нет %v: %v", want, args)
		}
	}

	args, _, err = buildWGCFFmpegArgs(StreamSettings{
		FPS:     30,
		Bitrate: 2500,
		Encoder: "AMF H.264",
		Source:  "window:Test Game",
		MediaIP: "127.0.0.1",
		Nick:    "user1",
	}, 1280, 720)
	if err != nil {
		t.Fatalf("buildWGCFFmpegArgs AMF: %v", err)
	}
	if !containsArgPair(args, "-vf", "format=nv12") {
		t.Fatalf("для AMF WGC нужен format=nv12: %v", args)
	}
	if _, _, err := buildWGCFFmpegArgs(StreamSettings{
		FPS:     30,
		Bitrate: 2500,
		Encoder: "x264",
		Source:  "window:Test Game",
		MediaIP: "127.0.0.1",
		Nick:    "user1",
	}, 0, 720); err == nil {
		t.Fatalf("ожидалась ошибка для нулевого размера окна WGC")
	}
}

func TestParseDshowAudioDevices(t *testing.T) {
	output := strings.Join([]string{
		`[dshow @ 000] "Microphone (Realtek(R) Audio)" (audio)`,
		`[dshow @ 000]   Alternative name "@device_cm_{123}"`,
		`[dshow @ 000] "USB Camera" (video)`,
		`[dshow @ 000]   Alternative name "@device_pv_{456}"`,
		`[dshow @ 000] "Stereo Mix (Realtek(R) Audio)" (audio)`,
		`[dshow @ 000] "Stereo Mix (Realtek(R) Audio)" (audio)`,
	}, "\n")
	got := parseDshowAudioDevices(output)
	want := []string{"Microphone (Realtek(R) Audio)", "Stereo Mix (Realtek(R) Audio)"}
	if !slices.Equal(got, want) {
		t.Fatalf("устройства dshow = %v, ожидалось %v", got, want)
	}
}

func containsArgPair(args []string, name, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name && args[i+1] == value {
			return true
		}
	}
	return false
}
