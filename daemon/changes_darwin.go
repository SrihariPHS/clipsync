package main

import (
	"github.com/ebitengine/purego/objc"
	"runtime"
)

var changes = poll
var general = objc.RegisterName("generalPasteboard")
var count = objc.RegisterName("changeCount")

func sequence() uintptr {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
	defer pool.Send(objc.RegisterName("drain"))
	return uintptr(objc.ID(objc.GetClass("NSPasteboard")).Send(general).Send(count))
}
