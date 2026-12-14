//go:build linux

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

func runTracker(ctx context.Context, rate int, emitter *Emitter) error {
	isWayland := os.Getenv("WAYLAND_DISPLAY") != "" || os.Getenv("XDG_SESSION_TYPE") == "wayland"
	hasDisplay := os.Getenv("DISPLAY") != ""

	var errs []string

	if !isWayland && hasDisplay {
		if err := runX11Tracker(ctx, rate, emitter); err == nil || ctx.Err() != nil {
			return ctx.Err()
		} else {
			errs = append(errs, "x11: "+err.Error())
		}
	}

	if err := runEvdevTracker(ctx, rate, emitter); err == nil || ctx.Err() != nil {
		return ctx.Err()
	} else {
		errs = append(errs, "evdev: "+err.Error())
	}

	if os.Getenv("HYPRLAND_INSTANCE_SIGNATURE") != "" {
		if err := runHyprlandTracker(ctx, rate, emitter); err == nil || ctx.Err() != nil {
			return ctx.Err()
		} else {
			errs = append(errs, "hyprland: "+err.Error())
		}
	}

	if isWayland && hasDisplay {
		if err := runX11Tracker(ctx, rate, emitter); err == nil || ctx.Err() != nil {
			return ctx.Err()
		} else {
			errs = append(errs, "x11: "+err.Error())
		}
	}

	return errors.New(strings.Join(errs, "; "))
}

// === Linux evdev backend (Wayland + X11) =====================================

const (
	evSyn     = 0x00
	evRel     = 0x02
	synReport = 0x00
	relX      = 0x00
	relY      = 0x01
)

type inputEvent struct {
	Time  syscall.Timeval
	Type  uint16
	Code  uint16
	Value int32
}

func eviocgbit(ev, length uintptr) uintptr {
	const iocRead = 2
	return (iocRead << 30) | (length << 16) | (uintptr('E') << 8) | (0x20 + ev)
}

func ioctlBytes(fd uintptr, req uintptr, buf []byte) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return errno
	}
	return nil
}

func isRelativeMouse(fd uintptr) bool {
	var evBits [8]byte
	if err := ioctlBytes(fd, eviocgbit(0, uintptr(len(evBits))), evBits[:]); err != nil {
		return false
	}
	if evBits[0]&(1<<evRel) == 0 {
		return false
	}

	var relBits [8]byte
	if err := ioctlBytes(fd, eviocgbit(evRel, uintptr(len(relBits))), relBits[:]); err != nil {
		return false
	}
	return (relBits[0] & ((1 << relX) | (1 << relY))) == ((1 << relX) | (1 << relY))
}

func openMouseDevices() ([]*os.File, bool) {
	matches, err := filepath.Glob("/dev/input/event*")
	if err != nil || len(matches) == 0 {
		return nil, false
	}
	sort.Strings(matches)

	var devices []*os.File
	sawPermDenied := false

	for _, path := range matches {
		fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) {
				sawPermDenied = true
			}
			continue
		}
		if isRelativeMouse(uintptr(fd)) {
			devices = append(devices, os.NewFile(uintptr(fd), path))
		} else {
			_ = syscall.Close(fd)
		}
	}
	return devices, sawPermDenied
}

func fdSet(fd int, set *syscall.FdSet) {
	set.Bits[fd/64] |= 1 << (uint(fd) % 64)
}

func fdIsSet(fd int, set *syscall.FdSet) bool {
	return set.Bits[fd/64]&(1<<(uint(fd)%64)) != 0
}

func runEvdevTracker(ctx context.Context, rate int, emitter *Emitter) error {
	devices, sawPermDenied := openMouseDevices()
	if len(devices) == 0 {
		if sawPermDenied {
			return errors.New("permission denied on /dev/input/event* (add user to 'input' group)")
		}
		return errors.New("no relative mouse devices found in /dev/input/event*")
	}
	defer func() {
		for _, dev := range devices {
			_ = dev.Close()
		}
	}()

	emitter.Send(Event{
		Type:    "status",
		Backend: "evdev",
		OK:      true,
	})

	var mu sync.Mutex
	var pendingDX, pendingDY int
	var wg sync.WaitGroup

	eventSize := int(unsafe.Sizeof(inputEvent{}))

	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, eventSize*32)
		type devState struct {
			fd    int
			curDX int
			curDY int
		}
		states := make([]devState, 0, len(devices))
		maxFD := 0
		for _, dev := range devices {
			fd := int(dev.Fd())
			if fd >= 1024 {
				continue
			}
			if fd > maxFD {
				maxFD = fd
			}
			states = append(states, devState{fd: fd})
		}
		if len(states) == 0 {
			return
		}

		for ctx.Err() == nil {
			var readSet syscall.FdSet
			for _, st := range states {
				fdSet(st.fd, &readSet)
			}
			tv := syscall.Timeval{Sec: 0, Usec: 50000} // 50ms timeout so ctx cancellation exits promptly
			nReady, err := syscall.Select(maxFD+1, &readSet, nil, nil, &tv)
			if err != nil {
				if errors.Is(err, syscall.EINTR) {
					continue
				}
				return
			}
			if nReady == 0 {
				continue
			}

			for i := range states {
				st := &states[i]
				if !fdIsSet(st.fd, &readSet) {
					continue
				}
				for {
					n, err := syscall.Read(st.fd, buf)
					if err != nil {
						if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
							break
						}
						break
					}
					if n <= 0 {
						break
					}
					for offset := 0; offset+eventSize <= n; offset += eventSize {
						ev := *(*inputEvent)(unsafe.Pointer(&buf[offset]))
						switch ev.Type {
						case evRel:
							if ev.Code == relX {
								st.curDX += int(ev.Value)
							} else if ev.Code == relY {
								st.curDY += int(ev.Value)
							}
						case evSyn:
							if ev.Code == synReport && (st.curDX != 0 || st.curDY != 0) {
								mu.Lock()
								pendingDX += st.curDX
								pendingDY += st.curDY
								mu.Unlock()
								st.curDX, st.curDY = 0, 0
							}
						}
					}
				}
			}
		}
	}()

	ticker := time.NewTicker(time.Second / time.Duration(rate))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		case <-ticker.C:
			mu.Lock()
			dx, dy := pendingDX, pendingDY
			pendingDX, pendingDY = 0, 0
			mu.Unlock()

			if dx != 0 || dy != 0 {
				emitter.Send(Event{
					Type: "rel",
					DX:   dx,
					DY:   dy,
				})
			}
		}
	}
}

// === Hyprland IPC backend ====================================================

func runHyprlandTracker(ctx context.Context, rate int, emitter *Emitter) error {
	sig := os.Getenv("HYPRLAND_INSTANCE_SIGNATURE")
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if sig == "" || runtimeDir == "" {
		return errors.New("hyprland env not set")
	}
	sockPath := filepath.Join(runtimeDir, "hypr", sig, ".socket.sock")
	if _, err := os.Stat(sockPath); err != nil {
		return err
	}

	query := func() (int, int, error) {
		conn, err := net.DialTimeout("unix", sockPath, 200*time.Millisecond)
		if err != nil {
			return 0, 0, err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(200 * time.Millisecond))
		if _, err := conn.Write([]byte("j/cursorpos")); err != nil {
			return 0, 0, err
		}
		resp, err := io.ReadAll(conn)
		if err != nil {
			return 0, 0, err
		}
		var pos struct {
			X int `json:"x"`
			Y int `json:"y"`
		}
		if err := json.Unmarshal(resp, &pos); err != nil {
			return 0, 0, err
		}
		return pos.X, pos.Y, nil
	}

	x, y, err := query()
	if err != nil {
		return err
	}

	emitter.Send(Event{Type: "status", Backend: "hyprland", OK: true})
	emitter.Send(Event{Type: "abs", X: x, Y: y})
	lastX, lastY := x, y

	ticker := time.NewTicker(time.Second / time.Duration(rate))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			nx, ny, err := query()
			if err != nil {
				return err
			}
			if nx != lastX || ny != lastY {
				lastX, lastY = nx, ny
				emitter.Send(Event{Type: "abs", X: nx, Y: ny})
			}
		}
	}
}

// === Pure-Go X11 QueryPointer backend ========================================

func parseX11Display(display string) (string, string, error) {
	// Handles ":0", ":0.0", "unix/:0"
	d := strings.TrimPrefix(display, "unix/")
	idx := strings.LastIndex(d, ":")
	if idx == -1 {
		return "", "", fmt.Errorf("invalid DISPLAY %q", display)
	}
	numPart := d[idx+1:]
	if dot := strings.IndexByte(numPart, '.'); dot != -1 {
		numPart = numPart[:dot]
	}
	if _, err := strconv.Atoi(numPart); err != nil {
		return "", "", fmt.Errorf("invalid display number %q", numPart)
	}
	return filepath.Join("/tmp/.X11-unix", "X"+numPart), numPart, nil
}

func readXAuthority(displayNum string) (string, []byte) {
	authPath := os.Getenv("XAUTHORITY")
	if authPath == "" {
		if home, err := os.UserHomeDir(); err == nil {
			authPath = filepath.Join(home, ".Xauthority")
		}
	}
	data, err := os.ReadFile(authPath)
	if err != nil {
		return "", nil
	}

	hostname, _ := os.Hostname()
	readStr := func(pos int) (string, int, bool) {
		if pos+2 > len(data) {
			return "", pos, false
		}
		n := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		if pos+n > len(data) {
			return "", pos, false
		}
		return string(data[pos : pos+n]), pos + n, true
	}

	pos := 0
	for pos+2 <= len(data) {
		family := binary.BigEndian.Uint16(data[pos : pos+2])
		pos += 2
		addr, p1, ok := readStr(pos)
		if !ok {
			break
		}
		disp, p2, ok := readStr(p1)
		if !ok {
			break
		}
		name, p3, ok := readStr(p2)
		if !ok {
			break
		}
		cookie, p4, ok := readStr(p3)
		if !ok {
			break
		}
		pos = p4

		// FamilyLocal (256) or FamilyWild (65535)
		if (family == 256 && (addr == hostname || addr == "")) || family == 65535 {
			if disp == "" || disp == displayNum {
				return name, []byte(cookie)
			}
		}
	}
	return "", nil
}

func pad4(n int) int {
	return (n + 3) &^ 3
}

func runX11Tracker(ctx context.Context, rate int, emitter *Emitter) error {
	sockPath, dispNum, err := parseX11Display(os.Getenv("DISPLAY"))
	if err != nil {
		return err
	}

	conn, err := net.DialTimeout("unix", sockPath, 500*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()

	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	authName, authData := readXAuthority(dispNum)
	reqLen := 12 + pad4(len(authName)) + pad4(len(authData))
	setup := make([]byte, reqLen)
	setup[0] = 'l' // little-endian
	binary.LittleEndian.PutUint16(setup[2:4], 11)
	binary.LittleEndian.PutUint16(setup[4:6], 0)
	binary.LittleEndian.PutUint16(setup[6:8], uint16(len(authName)))
	binary.LittleEndian.PutUint16(setup[8:10], uint16(len(authData)))
	copy(setup[12:], authName)
	copy(setup[12+pad4(len(authName)):], authData)

	if _, err := conn.Write(setup); err != nil {
		return err
	}

	var hdr [8]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return err
	}
	if hdr[0] != 1 {
		return fmt.Errorf("x11 auth/setup failed (status=%d)", hdr[0])
	}

	addLen := int(binary.LittleEndian.Uint16(hdr[6:8])) * 4
	body := make([]byte, addLen)
	if _, err := io.ReadFull(conn, body); err != nil {
		return err
	}
	if len(body) < 32 {
		return errors.New("x11 setup response too short")
	}

	vendorLen := int(binary.LittleEndian.Uint16(body[16:18]))
	numFormats := int(body[21])
	screenOffset := 32 + pad4(vendorLen) + numFormats*8
	if screenOffset+4 > len(body) {
		return errors.New("x11 screen offset out of range")
	}
	rootWin := binary.LittleEndian.Uint32(body[screenOffset : screenOffset+4])

	queryPointer := func() (int, int, error) {
		var req [8]byte
		req[0] = 38 // QueryPointer
		binary.LittleEndian.PutUint16(req[2:4], 2)
		binary.LittleEndian.PutUint32(req[4:8], rootWin)
		if _, err := conn.Write(req[:]); err != nil {
			return 0, 0, err
		}
		var rep [32]byte
		if _, err := io.ReadFull(conn, rep[:]); err != nil {
			return 0, 0, err
		}
		if rep[0] != 1 {
			return 0, 0, fmt.Errorf("unexpected x11 reply type %d", rep[0])
		}
		rx := int(int16(binary.LittleEndian.Uint16(rep[16:18])))
		ry := int(int16(binary.LittleEndian.Uint16(rep[18:20])))
		return rx, ry, nil
	}

	x, y, err := queryPointer()
	if err != nil {
		return err
	}

	emitter.Send(Event{Type: "status", Backend: "x11", OK: true})
	emitter.Send(Event{Type: "abs", X: x, Y: y})
	lastX, lastY := x, y

	ticker := time.NewTicker(time.Second / time.Duration(rate))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			nx, ny, err := queryPointer()
			if err != nil {
				return err
			}
			if nx != lastX || ny != lastY {
				lastX, lastY = nx, ny
				emitter.Send(Event{Type: "abs", X: nx, Y: ny})
			}
		}
	}
}
