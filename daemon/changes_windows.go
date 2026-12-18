package main

import "golang.org/x/sys/windows"

var changes = poll
var counter = windows.NewLazySystemDLL("user32.dll").NewProc("GetClipboardSequenceNumber")

func sequence() uintptr { n, _, _ := counter.Call(); return n }
