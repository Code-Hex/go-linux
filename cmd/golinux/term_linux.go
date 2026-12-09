package main

import "syscall"

// The requests that read and write a terminal's settings.
const (
	getTermios = syscall.TCGETS
	setTermios = syscall.TCSETS
)
