package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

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
