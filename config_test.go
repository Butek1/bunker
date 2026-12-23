package main

import "testing"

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
