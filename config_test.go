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
