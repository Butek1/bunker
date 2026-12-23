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
		{"-timeout", "3000000"},
	} {
		if !containsArgPair(args, want[0], want[1]) {
			t.Fatalf("в аргументах ffplay нет %v: %v", want, args)
		}
	}
	if slices.Contains(args, "-rw_timeout") {
		t.Fatalf("ffplay не поддерживает -rw_timeout для RTSP: %v", args)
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
}

func containsArgPair(args []string, name, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name && args[i+1] == value {
			return true
		}
	}
	return false
}
