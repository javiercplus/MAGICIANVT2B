//go:build !linux && !windows

package main

import (
	"context"
	"errors"
)

func runTracker(ctx context.Context, rate int, emitter *Emitter) error {
	return errors.New("global mouse daemon not required on this platform; using Electron screen API")
}
