package main

import (
	"math"
	"net/http"
	"testing"
	"time"
)

func TestNormalizeWatchPartySpeed(t *testing.T) {
	if got := normalizeWatchPartySpeed(0); got != 1 {
		t.Fatalf("0 должна давать 1, получено %v", got)
	}
	if got := normalizeWatchPartySpeed(math.NaN()); got != 1 {
		t.Fatalf("NaN должна давать 1, получено %v", got)
	}
	if got := normalizeWatchPartySpeed(0.01); got != wpSpeedMin {
		t.Fatalf("малая скорость должна ограничиваться %v, получено %v", wpSpeedMin, got)
	}
	if got := normalizeWatchPartySpeed(100); got != wpSpeedMax {
		t.Fatalf("большая скорость должна ограничиваться %v, получено %v", wpSpeedMax, got)
	}
	if got := normalizeWatchPartySpeed(1.256); got != 1.26 {
		t.Fatalf("скорость должна округляться до 2 знаков: %v", got)
	}
}

func TestWatchPartyHTTPSpeedSync(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	meta := api.upload("/api/upload?name=movie.mp4&channel=7&sender=user1", []byte("video-payload"))
	id := meta.ID
	wpPath := "/api/wp/" + id

	createSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "create", Progress: 100,
	})
	if math.Abs(createSnap.Speed-1) > 1e-6 {
		t.Fatalf("после create скорость должна быть 1, получено %v", createSnap.Speed)
	}

	speedSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "speed", Progress: 100, Position: 10, Speed: 2,
	})
	if math.Abs(speedSnap.Speed-2) > 1e-6 {
		t.Fatalf("после speed скорость должна быть 2, получено %v", speedSnap.Speed)
	}
	if speedSnap.Position < 10 || speedSnap.Position > 11 {
		t.Fatalf("позиция после speed некорректна: %v", speedSnap.Position)
	}

	// Скорость вне диапазона нормализуется, позиция экстраполируется с её учётом.
	clamped := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "speed", Progress: 100, Position: 20, Speed: 99,
	})
	if math.Abs(clamped.Speed-wpSpeedMax) > 1e-6 {
		t.Fatalf("скорость должна ограничиться %v, получено %v", wpSpeedMax, clamped.Speed)
	}

	playSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "play", Progress: 100, Position: 0,
	})
	if math.Abs(playSnap.Speed-wpSpeedMax) > 1e-6 {
		t.Fatalf("play не должен сбрасывать скорость: %v", playSnap.Speed)
	}
	time.Sleep(150 * time.Millisecond)
	after := api.snapshot(http.MethodGet, wpPath, nil)
	// При скорости 4 за ~0.15 с позиция должна уйти существенно дальше 0.15 с.
	if after.Position < 0.4 {
		t.Fatalf("позиция не учитывает скорость 4x: %v", after.Position)
	}

	// Повторный join в активной комнате сохраняет скорость.
	joinSnap := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "butek", Action: "join", Progress: 100,
	})
	if math.Abs(joinSnap.Speed-wpSpeedMax) > 1e-6 {
		t.Fatalf("join должен сохранять скорость комнаты: %v", joinSnap.Speed)
	}

	// После выхода всех участников новая комната стартует со скоростью 1.
	api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "user1", Action: "leave"})
	api.snapshot(http.MethodPost, wpPath, wpRequest{Nick: "butek", Action: "leave"})
	recreate := api.snapshot(http.MethodPost, wpPath, wpRequest{
		Nick: "user1", Action: "create", Progress: 100,
	})
	if math.Abs(recreate.Speed-1) > 1e-6 {
		t.Fatalf("новая комната должна иметь скорость 1, получено %v", recreate.Speed)
	}
}
