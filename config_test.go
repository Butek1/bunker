package main

import (
	"strings"
	"testing"
)

func TestNormalizeVideoWatchModeConfig(t *testing.T) {
	if got := normalizeVideoWatchMode(""); got != VideoWatchModeStream {
		t.Fatalf("пустой режим должен быть stream, получено %q", got)
	}
	if got := normalizeVideoWatchMode("DOWNLOAD"); got != VideoWatchModeDownload {
		t.Fatalf("DOWNLOAD должен нормализоваться в download, получено %q", got)
	}
	if got := normalizeVideoWatchMode("bad"); got != VideoWatchModeStream {
		t.Fatalf("неизвестный режим должен быть stream, получено %q", got)
	}
	if DefaultConfig().VideoWatchMode != VideoWatchModeStream {
		t.Fatal("по умолчанию VideoWatchMode должен быть stream")
	}
	cfg := &Config{VideoWatchMode: "download"}
	normalizeConfig(cfg)
	if cfg.VideoWatchMode != VideoWatchModeDownload {
		t.Fatalf("normalizeConfig должна сохранить download, получено %q", cfg.VideoWatchMode)
	}
	cfg.VideoWatchMode = "unknown"
	normalizeConfig(cfg)
	if cfg.VideoWatchMode != VideoWatchModeStream {
		t.Fatalf("normalizeConfig должна сбросить неизвестный режим в stream, получено %q", cfg.VideoWatchMode)
	}
}

func TestNormalizeStreamPlayerConfig(t *testing.T) {
	if got := normalizeStreamPlayer(""); got != StreamPlayerMPV {
		t.Fatalf("пустой StreamPlayer должен стать mpv, получено %q", got)
	}
	if got := normalizeStreamPlayer("FFPLAY"); got != StreamPlayerFFplay {
		t.Fatalf("FFPLAY должен нормализоваться в ffplay, получено %q", got)
	}
	if got := normalizeStreamPlayer("unknown"); got != StreamPlayerMPV {
		t.Fatalf("неизвестный StreamPlayer должен стать mpv, получено %q", got)
	}

	cfg := &Config{StreamPlayer: "ffplay"}
	normalizeConfig(cfg)
	if cfg.StreamPlayer != StreamPlayerFFplay {
		t.Fatalf("normalizeConfig должен сохранить ffplay, получено %q", cfg.StreamPlayer)
	}
	cfg.StreamPlayer = "bad"
	normalizeConfig(cfg)
	if cfg.StreamPlayer != StreamPlayerMPV {
		t.Fatalf("normalizeConfig должен заменить неизвестный плеер на mpv, получено %q", cfg.StreamPlayer)
	}
	if DefaultConfig().StreamPlayer != StreamPlayerMPV {
		t.Fatalf("по умолчанию StreamPlayer должен быть mpv")
	}
}

func TestNormalizeStreamSourceAndAudioConfig(t *testing.T) {
	def := DefaultConfig()
	if def.StreamSource != StreamSourceDesktop {
		t.Fatalf("по умолчанию StreamSource должен быть desktop, получено %q", def.StreamSource)
	}
	if def.StreamAudioDevice != "" {
		t.Fatalf("по умолчанию StreamAudioDevice должен быть пустым, получено %q", def.StreamAudioDevice)
	}

	cfg := &Config{StreamSource: "", StreamAudioDevice: "  Stereo Mix  "}
	normalizeConfig(cfg)
	if cfg.StreamSource != StreamSourceDesktop {
		t.Fatalf("пустой StreamSource должен стать desktop, получено %q", cfg.StreamSource)
	}
	if cfg.StreamAudioDevice != "Stereo Mix" {
		t.Fatalf("StreamAudioDevice должен быть обрезан от пробелов, получено %q", cfg.StreamAudioDevice)
	}

	cfg.StreamSource = "window:Test Game"
	normalizeConfig(cfg)
	if cfg.StreamSource != "window:Test Game" {
		t.Fatalf("StreamSource окна не должен меняться: %q", cfg.StreamSource)
	}
	cfg.StreamSource = "monitor:1"
	normalizeConfig(cfg)
	if cfg.StreamSource != "monitor:1" {
		t.Fatalf("StreamSource монитора не должен меняться: %q", cfg.StreamSource)
	}
	cfg.StreamSource = "invalid"
	normalizeConfig(cfg)
	if cfg.StreamSource != StreamSourceDesktop {
		t.Fatalf("неизвестный StreamSource должен стать desktop, получено %q", cfg.StreamSource)
	}
}

func TestStreamSourceLabels(t *testing.T) {
	if got := captureSourceLabelForID(StreamSourceDesktop); !strings.Contains(got, "Весь экран") {
		t.Fatalf("неожиданная подпись desktop: %q", got)
	}
	if got := captureSourceLabelForID("monitor:2"); !strings.Contains(got, "Монитор 3") {
		t.Fatalf("неожиданная подпись monitor:2: %q", got)
	}
	if got := captureSourceLabelForID("window:Game"); !strings.Contains(got, "Окно: Game") {
		t.Fatalf("неожиданная подпись window:Game: %q", got)
	}
}

func TestNormalizeStreamResolutionConfig(t *testing.T) {
	if got := normalizeStreamResolution(""); got != StreamResolutionAuto {
		t.Fatalf("пустое разрешение должно стать auto, получено %q", got)
	}
	if got := normalizeStreamResolution("1920X1080"); got != StreamResolution1080p {
		t.Fatalf("1920X1080 должно нормализоваться в 1920x1080, получено %q", got)
	}
	if got := normalizeStreamResolution("unknown"); got != StreamResolutionAuto {
		t.Fatalf("неизвестное разрешение должно стать auto, получено %q", got)
	}

	cfg := &Config{StreamResolution: "1280x720"}
	normalizeConfig(cfg)
	if cfg.StreamResolution != StreamResolution720p {
		t.Fatalf("normalizeConfig должен сохранить 1280x720, получено %q", cfg.StreamResolution)
	}
	cfg.StreamResolution = "1600x900"
	normalizeConfig(cfg)
	if cfg.StreamResolution != StreamResolution900p {
		t.Fatalf("normalizeConfig должен сохранить 1600x900, получено %q", cfg.StreamResolution)
	}
	if DefaultConfig().StreamResolution != StreamResolutionAuto {
		t.Fatalf("по умолчанию StreamResolution должен быть auto")
	}
}
