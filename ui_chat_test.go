package main

import (
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
)

func TestChatTextWrappingHeights(t *testing.T) {
	fyneApp := test.NewApp()
	defer fyneApp.Quit()

	a := &App{chatMeasurer: newChatTextMeasurer()}
	shortH := a.measureChatTextHeight("Привет", 400)

	longText := strings.Repeat("Добавь в раздел «Стрим экрана» галочку захвата звука напрямую из выбранного окна. ", 6)
	longH := a.measureChatTextHeight(longText, 400)
	if longH <= shortH*4 {
		t.Fatalf("длинное сообщение не переносится по словам: short=%.2f long=%.2f", shortH, longH)
	}

	narrowH := a.measureChatTextHeight(longText, 220)
	if narrowH <= longH {
		t.Fatalf("при уменьшении ширины высота должна расти: wide=%.2f narrow=%.2f", longH, narrowH)
	}
	againH := a.measureChatTextHeight(longText, 400)
	if againH != longH {
		t.Fatalf("повторный замер при той же ширине нестабилен: %.2f != %.2f", againH, longH)
	}

	longWord := "https://example.com/" + strings.Repeat("verylongpathsegment", 30)
	wordNarrowH := a.measureChatTextHeight(longWord, 240)
	wordWideH := a.measureChatTextHeight(longWord, 600)
	if wordNarrowH <= shortH*4 {
		t.Fatalf("длинное слово без пробелов не переносится: short=%.2f longWord=%.2f", shortH, wordNarrowH)
	}
	if wordNarrowH <= wordWideH {
		t.Fatalf("длинное слово должно занимать больше строк на узкой ширине: narrow=%.2f wide=%.2f", wordNarrowH, wordWideH)
	}
}

func TestChatRowHeightUsesWrappedText(t *testing.T) {
	fyneApp := test.NewApp()
	defer fyneApp.Quit()

	now := time.Now()
	a := &App{chatMeasurer: newChatTextMeasurer()}
	shortMsg := ChatMessage{Kind: "text", Sender: "butek", Text: "Короткое", Time: now}
	longMsg := ChatMessage{
		Kind:   "text",
		Sender: "butek",
		Text:   strings.Repeat("Длинное сообщение для проверки высоты строки. ", 10),
		Time:   now,
	}

	shortRowH := a.chatRowHeight(shortMsg, 500)
	longRowH := a.chatRowHeight(longMsg, 500)
	if longRowH <= shortRowH {
		t.Fatalf("высота строки длинного сообщения должна быть больше: short=%.2f long=%.2f", shortRowH, longRowH)
	}
	if longRowH < a.measureChatTextHeight(longMsg.Text, 500-2*chatRowPadX) {
		t.Fatalf("высота строки меньше высоты текста: row=%.2f text=%.2f", longRowH, a.measureChatTextHeight(longMsg.Text, 500-2*chatRowPadX))
	}
	narrowRowH := a.chatRowHeight(longMsg, 260)
	if narrowRowH <= longRowH {
		t.Fatalf("на узкой ширине строка должна быть выше: wide=%.2f narrow=%.2f", longRowH, narrowRowH)
	}

	row := newChatMessageRow(a)
	row.Resize(fyne.NewSize(500, longRowH))
	row.SetMessage(longMsg)
	if got, want := row.text.Size().Width, float32(500-2*chatRowPadX); got != want {
		t.Fatalf("ширина текста строки = %.2f, ожидалось %.2f", got, want)
	}
	if row.text.MinSize().Height < a.measureChatTextHeight(longMsg.Text, 500-2*chatRowPadX)-1 {
		t.Fatalf("текст строки не переносится после SetMessage: %.2f", row.text.MinSize().Height)
	}
}
