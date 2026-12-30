//go:build windows

package main

import (
	"errors"
	"os"
	"syscall"
)

const createNoWindowFlag = 0x08000000

// hiddenProcessAttr скрывает консольное окно дочернего процесса.
func hiddenProcessAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindowFlag,
	}
}

// terminateProcess завершает дочерний процесс на Windows.
func terminateProcess(proc *os.Process, _ <-chan struct{}) error {
	if proc == nil {
		return nil
	}
	err := proc.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
