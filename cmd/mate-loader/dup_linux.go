package main

import "syscall"

// dupTo places fd at to (Dup3: linux/arm64 has no dup2).
func dupTo(fd, to int) error { return syscall.Dup3(fd, to, 0) }
