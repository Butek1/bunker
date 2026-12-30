//go:build !windows

package main

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// hiddenProcessAttr на Unix-платформах запускает процесс в собственной
// группе, чтобы при остановке завершать его вместе с дочерними процессами.
func hiddenProcessAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

func signalProcessTree(proc *os.Process, sig syscall.Signal) error {
	if proc == nil {
		return nil
	}
	if proc.Pid > 0 {
		err := syscall.Kill(-proc.Pid, sig)
		if err == nil || errors.Is(err, syscall.ESRCH) {
			return nil
		}
	}
	err := proc.Signal(sig)
	if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// terminateProcess завершает процесс и его группу через SIGTERM,
// а если они не завершились за отведённое время — через SIGKILL.
func terminateProcess(proc *os.Process, done <-chan struct{}) error {
	if proc == nil {
		return nil
	}
	if err := signalProcessTree(proc, syscall.SIGTERM); err != nil {
		return err
	}
	if done != nil {
		select {
		case <-done:
			return nil
		case <-time.After(2 * time.Second):
		}
	} else {
		time.Sleep(100 * time.Millisecond)
	}
	if err := signalProcessTree(proc, syscall.SIGKILL); err != nil {
		return err
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	}
	return nil
}
