package main

import (
	"slices"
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
	pipe := `\\.\pipe\minidiscord_stream_test_1`
	args, target := buildMPVArgs("user1", "127.0.0.1", "user:pass", pipe)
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

func TestBuildFFmpegArgsUsesRTSPOverTCP(t *testing.T) {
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
	if slices.Contains(args, "-video_size") {
		t.Fatalf("gdigrab не должен получать жёсткий -video_size: %v", args)
	}
	if slices.Contains(args, "-vf") {
		t.Fatalf("для auto-разрешения фильтр масштабирования не нужен: %v", args)
	}
}

func TestAMFEncodersAndPixelFormat(t *testing.T) {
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
		if !containsArgPair(args, "-vf", "format=nv12") {
			t.Fatalf("для %s нужен -vf format=nv12: %v", tc.encoder, args)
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
		if !containsArgPair(args, "-vf", "scale=1280:720:flags=fast_bilinear,format=nv12") {
			t.Fatalf("для %s с 720p нужен scale+format=nv12: %v", tc.encoder, args)
		}
	}
}

func TestBuildFFmpegArgsResolution(t *testing.T) {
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
	if !containsArgPair(args, "-vf", "scale=1600:900:flags=fast_bilinear") {
		t.Fatalf("нет фильтра масштабирования для 1600x900: %v", args)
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
