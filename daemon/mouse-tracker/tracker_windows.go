//go:build windows

package main

import (
	"context"
	"syscall"
	"time"
	"unsafe"
)

type point struct {
	X int32
	Y int32
}

func runTracker(ctx context.Context, rate int, emitter *Emitter) error {
	user32 := syscall.NewLazyDLL("user32.dll")
	getCursorPos := user32.NewProc("GetCursorPos")
	if err := getCursorPos.Find(); err != nil {
		return err
	}

	emitter.Send(Event{
		Type:    "status",
		Backend: "win32",
		OK:      true,
	})

	var pt point
	lastX, lastY := int32(-999999), int32(-999999)

	ticker := time.NewTicker(time.Second / time.Duration(rate))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			ret, _, _ := getCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			if ret != 0 && (pt.X != lastX || pt.Y != lastY) {
				lastX, lastY = pt.X, pt.Y
				emitter.Send(Event{
					Type: "abs",
					X:    int(pt.X),
					Y:    int(pt.Y),
				})
			}
		}
	}
}
