package main

import (
	"strings"
	"testing"
)

func TestIsMumbleAuthFailure(t *testing.T) {
	yes := []string{
		"Не удалось подключиться к 127.0.0.1:64738: Invalid server password",
		"Wrong password",
		"incorrect server password: попробуйте позже",
		"incorrect user credentials",
		"PermissionDenied: сервер отклонил действие",
		"Вы забанены: Global ban",
	}
	for _, reason := range yes {
		if !isMumbleAuthFailure(reason) {
			t.Errorf("ожидалась фатальная ошибка для %q", reason)
		}
	}

	no := []string{
		"Не удалось подключиться к 127.0.0.1:64738: dial tcp: connection refused",
		"Соединение с сервером потеряно",
		"",
	}
	for _, reason := range no {
		if isMumbleAuthFailure(reason) {
			t.Errorf("не ожидалась фатальная ошибка для %q", reason)
		}
	}
}

func TestMumbleAuthFailureStatus(t *testing.T) {
	if got := mumbleAuthFailureStatus("Wrong password"); !strings.Contains(got, "пароль") {
		t.Fatalf("неожиданный статус для неверного пароля: %q", got)
	}
	if got := mumbleAuthFailureStatus("PermissionDenied"); !strings.Contains(got, "PermissionDenied") {
		t.Fatalf("неожиданный статус для PermissionDenied: %q", got)
	}
	if got := mumbleAuthFailureStatus("Global ban"); !strings.Contains(got, "Global ban") {
		t.Fatalf("неожиданный статус для Global ban: %q", got)
	}
}
