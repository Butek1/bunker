//go:build windows

package main

import "syscall"

const createNoWindowFlag = 0x08000000

// hiddenProcessAttr скрывает консольное окно дочернего процесса.
func hiddenProcessAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindowFlag,
	}
}
