package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// Event represents a single NDJSON message written to stdout for Electron.
type Event struct {
	Type    string `json:"type"`
	Backend string `json:"backend,omitempty"`
	OK      bool   `json:"ok,omitempty"`
	Error   string `json:"error,omitempty"`
	X       int    `json:"x,omitempty"`
	Y       int    `json:"y,omitempty"`
	DX      int    `json:"dx,omitempty"`
	DY      int    `json:"dy,omitempty"`
}

type Emitter struct {
	mu  sync.Mutex
	out *bufio.Writer
}

func NewEmitter(w io.Writer) *Emitter {
	return &Emitter{out: bufio.NewWriterSize(w, 4096)}
}

func (e *Emitter) Send(ev Event) {
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	data = append(data, '\n')

	e.mu.Lock()
	_, _ = e.out.Write(data)
	_ = e.out.Flush()
	e.mu.Unlock()
}

func main() {
	rate := flag.Int("rate", 60, "maximum coordinate emission rate in Hz")
	flag.Parse()

	if *rate < 1 {
		*rate = 1
	} else if *rate > 240 {
		*rate = 240
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Exit immediately when parent Electron process closes stdin (including crash/SIGKILL).
	go func() {
		buf := make([]byte, 64)
		for {
			_, err := os.Stdin.Read(buf)
			if err != nil {
				cancel()
				return
			}
		}
	}()

	emitter := NewEmitter(os.Stdout)
	if err := runTracker(ctx, *rate, emitter); err != nil && ctx.Err() == nil {
		emitter.Send(Event{
			Type:    "status",
			Backend: "none",
			OK:      false,
			Error:   err.Error(),
		})
	}
}
