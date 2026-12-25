//go:build !windows

package main

import "syscall"

// hiddenProcessAttr на не-Windows платформах не требует специальных флагов.
func hiddenProcessAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{}
}
