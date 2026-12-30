//go:build !windows

package main

func readClipboardPaste() (clipboardPasteData, bool) {
	return clipboardPasteData{}, false
}
