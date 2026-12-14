//go:build !linux

package main

import "syscall"

// dupTo places fd at to (the laptop build; the loader runs on linux).
func dupTo(fd, to int) error { return syscall.Dup2(fd, to) }
