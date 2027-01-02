package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStreamCaptureWindowAudioDefaultsAndPersistence(t *testing.T) {
	if !DefaultConfig().StreamCaptureWindowAudio {
		t.Fatal("по умолчанию StreamCaptureWindowAudio должен быть true")
	}

	// Старый config.json без ключа должен получить значение по умолчанию true.
	old := DefaultConfig()
	if err := json.Unmarshal([]byte(`{"Nickname":"old"}`), old); err != nil {
		t.Fatalf("unmarshal старого конфига: %v", err)
	}
	if !old.StreamCaptureWindowAudio {
		t.Fatal("в старом config.json без ключа захват звука окна должен быть включён")
	}

	// Явно снятая галочка (false) должна сохраняться и восстанавливаться.
	cfg := DefaultConfig()
	cfg.StreamCaptureWindowAudio = false
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal конфига: %v", err)
	}
	if !strings.Contains(string(data), `"stream_capture_window_audio":false`) {
		t.Fatalf("false-значение должно записываться в JSON: %s", data)
	}
	loaded := DefaultConfig()
	if err := json.Unmarshal(data, loaded); err != nil {
		t.Fatalf("unmarshal конфига: %v", err)
	}
	if loaded.StreamCaptureWindowAudio {
		t.Fatal("после загрузки сохранённое значение false должно остаться false")
	}
}

func TestTorrentMaxDownloadKBpsConfig(t *testing.T) {
	if got := DefaultConfig().TorrentMaxDownloadKBps; got != 0 {
		t.Fatalf("по умолчанию лимит торрентов должен быть 0, получено %d", got)
	}
	cfg := &Config{TorrentMaxDownloadKBps: -10}
	normalizeConfig(cfg)
	if cfg.TorrentMaxDownloadKBps != 0 {
		t.Fatalf("отрицательный лимит торрентов должен стать 0, получено %d", cfg.TorrentMaxDownloadKBps)
	}
	cfg.TorrentMaxDownloadKBps = 20_000_000
	normalizeConfig(cfg)
	if cfg.TorrentMaxDownloadKBps != 10_000_000 {
		t.Fatalf("слишком большой лимит торрентов должен ограничиться, получено %d", cfg.TorrentMaxDownloadKBps)
	}

	saved := DefaultConfig()
	saved.TorrentMaxDownloadKBps = 512
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatalf("marshal конфига: %v", err)
	}
	if !strings.Contains(string(data), `"torrent_max_download_kbps":512`) {
		t.Fatalf("лимит торрентов должен сохраняться в JSON: %s", data)
	}
	loaded := DefaultConfig()
	if err := json.Unmarshal(data, loaded); err != nil {
		t.Fatalf("unmarshal конфига: %v", err)
	}
	if loaded.TorrentMaxDownloadKBps != 512 {
		t.Fatalf("после загрузки лимит торрентов = %d, ожидалось 512", loaded.TorrentMaxDownloadKBps)
	}
}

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
	if def.AudioStreamDevice != "" {
		t.Fatalf("по умолчанию AudioStreamDevice должен быть пустым, получено %q", def.AudioStreamDevice)
	}

	cfg := &Config{StreamSource: "", StreamAudioDevice: "  Stereo Mix  ", AudioStreamDevice: "  VB-Cable  "}
	normalizeConfig(cfg)
	if cfg.StreamSource != StreamSourceDesktop {
		t.Fatalf("пустой StreamSource должен стать desktop, получено %q", cfg.StreamSource)
	}
	if cfg.StreamAudioDevice != "Stereo Mix" {
		t.Fatalf("StreamAudioDevice должен быть обрезан от пробелов, получено %q", cfg.StreamAudioDevice)
	}
	if cfg.AudioStreamDevice != "VB-Cable" {
		t.Fatalf("AudioStreamDevice должен быть обрезан от пробелов, получено %q", cfg.AudioStreamDevice)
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

func TestNormalizeJitterAndStreamBufferConfig(t *testing.T) {
	def := DefaultConfig()
	if def.JitterBufferMs != 50 {
		t.Fatalf("по умолчанию JitterBufferMs должен быть 50, получено %d", def.JitterBufferMs)
	}
	if def.StreamBufferSec != 0.5 {
		t.Fatalf("по умолчанию StreamBufferSec должен быть 0.5, получено %v", def.StreamBufferSec)
	}

	cfg := &Config{JitterBufferMs: 2500, StreamBufferSec: 2.5}
	normalizeConfig(cfg)
	if cfg.JitterBufferMs != 2500 {
		t.Fatalf("JitterBufferMs 2500 должен сохраниться, получено %d", cfg.JitterBufferMs)
	}
	if cfg.StreamBufferSec != 2.5 {
		t.Fatalf("StreamBufferSec 2.5 должен сохраниться, получено %v", cfg.StreamBufferSec)
	}
	cfg.JitterBufferMs = 3000
	cfg.StreamBufferSec = 10
	normalizeConfig(cfg)
	if cfg.JitterBufferMs != maxJitterBufferMs {
		t.Fatalf("JitterBufferMs должен ограничиться %d, получено %d", maxJitterBufferMs, cfg.JitterBufferMs)
	}
	if cfg.StreamBufferSec != maxStreamBufferSec {
		t.Fatalf("StreamBufferSec должен ограничиться %v, получено %v", maxStreamBufferSec, cfg.StreamBufferSec)
	}
	cfg.JitterBufferMs = 1
	cfg.StreamBufferSec = -1
	normalizeConfig(cfg)
	if cfg.JitterBufferMs != minJitterBufferMs {
		t.Fatalf("JitterBufferMs должен ограничиться %d, получено %d", minJitterBufferMs, cfg.JitterBufferMs)
	}
	if cfg.StreamBufferSec != 0 {
		t.Fatalf("отрицательный StreamBufferSec должен стать 0, получено %v", cfg.StreamBufferSec)
	}
	cfg = &Config{}
	normalizeConfig(cfg)
	if cfg.StreamBufferSec != def.StreamBufferSec {
		t.Fatalf("пустой StreamBufferSec должен стать %v, получено %v", def.StreamBufferSec, cfg.StreamBufferSec)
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
