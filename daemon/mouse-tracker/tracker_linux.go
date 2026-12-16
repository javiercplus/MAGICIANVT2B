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
	evSyn           = 0x00
	evKey           = 0x01
	evRel           = 0x02
	evAbs           = 0x03
	synReport       = 0x00
	relX            = 0x00
	relY            = 0x01
	absX            = 0x00
	absY            = 0x01
	absMtSlot       = 0x2f
	absMtPosX       = 0x35
	absMtPosY       = 0x36
	absMtTrackingID = 0x39
	btnTouch        = 0x14a
)

type inputAbsInfo struct {
	Value      int32
	Minimum    int32
	Maximum    int32
	Fuzz       int32
	Flat       int32
	Resolution int32
}

func eviocgabs(abs uint32) uintptr {
	const iocRead = 2
	size := unsafe.Sizeof(inputAbsInfo{})
	return (iocRead << 30) | (size << 16) | (uintptr('E') << 8) | uintptr(0x40+abs)
}

func getAbsSpan(fd uintptr, abs uint32) float64 {
	var info inputAbsInfo
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, eviocgabs(abs), uintptr(unsafe.Pointer(&info)))
	if errno != 0 {
		return 0
	}
	span := float64(info.Maximum - info.Minimum)
	if span <= 0 {
		return 0
	}
	return span
}

func hasBit(bits []byte, bit uint) bool {
	idx := bit / 8
	if int(idx) >= len(bits) {
		return false
	}
	return bits[idx]&(1<<(bit%8)) != 0
}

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

func isAbsoluteTouchpad(fd uintptr) (ok bool, hasMT bool, spanX float64, spanY float64) {
	var evBits [8]byte
	if err := ioctlBytes(fd, eviocgbit(0, uintptr(len(evBits))), evBits[:]); err != nil {
		return false, false, 0, 0
	}
	if !hasBit(evBits[:], evAbs) || !hasBit(evBits[:], evKey) {
		return false, false, 0, 0
	}

	var absBits [8]byte
	if err := ioctlBytes(fd, eviocgbit(evAbs, uintptr(len(absBits))), absBits[:]); err != nil {
		return false, false, 0, 0
	}
	if hasBit(absBits[:], absMtPosX) && hasBit(absBits[:], absMtPosY) {
		return true, true, getAbsSpan(fd, absMtPosX), getAbsSpan(fd, absMtPosY)
	}
	if hasBit(absBits[:], absX) && hasBit(absBits[:], absY) {
		return true, false, getAbsSpan(fd, absX), getAbsSpan(fd, absY)
	}
	return false, false, 0, 0
}

type evdevDevice struct {
	path   string
	file   *os.File
	isAbs  bool
	hasMT  bool
	scaleX float64
	scaleY float64
}

func tryOpenMouseDevice(path string) (evdevDevice, bool, bool) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		permDenied := errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES)
		return evdevDevice{}, false, permDenied
	}
	if isRelativeMouse(uintptr(fd)) {
		return evdevDevice{path: path, file: os.NewFile(uintptr(fd), path)}, true, false
	}
	if ok, hasMT, spanX, spanY := isAbsoluteTouchpad(uintptr(fd)); ok {
		sx := 1.0
		sy := 1.0
		if spanX > 0 {
			sx = 1200.0 / spanX
		}
		if spanY > 0 {
			sy = 800.0 / spanY
		}
		return evdevDevice{
			path:   path,
			file:   os.NewFile(uintptr(fd), path),
			isAbs:  true,
			hasMT:  hasMT,
			scaleX: sx,
			scaleY: sy,
		}, true, false
	}
	_ = syscall.Close(fd)
	return evdevDevice{}, false, false
}

func openMouseDevices() ([]evdevDevice, bool) {
	matches, err := filepath.Glob("/dev/input/event*")
	if err != nil || len(matches) == 0 {
		return nil, false
	}
	sort.Strings(matches)

	var devices []evdevDevice
	sawPermDenied := false

	for _, path := range matches {
		dev, ok, permDenied := tryOpenMouseDevice(path)
		if permDenied {
			sawPermDenied = true
		}
		if ok {
			devices = append(devices, dev)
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
		return errors.New("no mouse or touchpad devices found in /dev/input/event*")
	}
	defer func() {
		for _, dev := range devices {
			_ = dev.file.Close()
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
			path       string
			file       *os.File
			fd         int
			dead       bool
			isAbs      bool
			hasMT      bool
			scaleX     float64
			scaleY     float64
			curDX      int
			curDY      int
			slot       int
			hasPrev    bool
			prevX      int32
			prevY      int32
			absX       int32
			absY       int32
			dirtyX     bool
			dirtyY     bool
			fracX      float64
			fracY      float64
		}
		states := make([]devState, 0, len(devices))
		knownPaths := make(map[string]bool, len(devices))
		maxFD := 0
		addDevice := func(dev evdevDevice) {
			fd := int(dev.file.Fd())
			if fd >= 1024 {
				_ = dev.file.Close()
				return
			}
			if fd > maxFD {
				maxFD = fd
			}
			knownPaths[dev.path] = true
			states = append(states, devState{
				path:   dev.path,
				file:   dev.file,
				fd:     fd,
				isAbs:  dev.isAbs,
				hasMT:  dev.hasMT,
				scaleX: dev.scaleX,
				scaleY: dev.scaleY,
			})
		}
		for _, dev := range devices {
			addDevice(dev)
		}
		if len(states) == 0 {
			return
		}
		defer func() {
			for _, st := range states {
				if !st.dead && st.file != nil {
					_ = st.file.Close()
				}
			}
		}()

		lastScan := time.Now()
		for ctx.Err() == nil {
			// Periodically rescan for hot-plugged USB / Bluetooth mice.
			if time.Since(lastScan) >= 2*time.Second {
				lastScan = time.Now()
				if matches, err := filepath.Glob("/dev/input/event*"); err == nil {
					for _, path := range matches {
						if knownPaths[path] {
							continue
						}
						if dev, ok, _ := tryOpenMouseDevice(path); ok {
							addDevice(dev)
						} else {
							knownPaths[path] = true
						}
					}
				}
			}

			var readSet syscall.FdSet
			activeCount := 0
			for _, st := range states {
				if !st.dead {
					fdSet(st.fd, &readSet)
					activeCount++
				}
			}
			if activeCount == 0 {
				time.Sleep(200 * time.Millisecond)
				continue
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
				if st.dead || !fdIsSet(st.fd, &readSet) {
					continue
				}
				for {
					n, err := syscall.Read(st.fd, buf)
					if err != nil {
						if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
							break
						}
						st.dead = true
						delete(knownPaths, st.path)
						if st.file != nil {
							_ = st.file.Close()
							st.file = nil
						}
						break
					}
					if n <= 0 {
						break
					}
					for offset := 0; offset+eventSize <= n; offset += eventSize {
						ev := *(*inputEvent)(unsafe.Pointer(&buf[offset]))
						switch ev.Type {
						case evKey:
							if st.isAbs && !st.hasMT && ev.Code == btnTouch && ev.Value == 0 {
								st.hasPrev = false
								st.dirtyX = false
								st.dirtyY = false
								st.fracX = 0
								st.fracY = 0
							}
						case evRel:
							if ev.Code == relX {
								st.curDX += int(ev.Value)
							} else if ev.Code == relY {
								st.curDY += int(ev.Value)
							}
						case evAbs:
							if st.isAbs {
								if st.hasMT {
									switch ev.Code {
									case absMtSlot:
										st.slot = int(ev.Value)
									case absMtTrackingID:
										if st.slot == 0 && ev.Value < 0 {
											st.hasPrev = false
											st.dirtyX = false
											st.dirtyY = false
											st.fracX = 0
											st.fracY = 0
										}
									case absMtPosX:
										if st.slot == 0 {
											st.absX = ev.Value
											st.dirtyX = true
										}
									case absMtPosY:
										if st.slot == 0 {
											st.absY = ev.Value
											st.dirtyY = true
										}
									}
								} else {
									if ev.Code == absX {
										st.absX = ev.Value
										st.dirtyX = true
									} else if ev.Code == absY {
										st.absY = ev.Value
										st.dirtyY = true
									}
								}
							}
						case evSyn:
							if ev.Code == synReport {
								if st.isAbs && (st.dirtyX || st.dirtyY) {
									if st.hasPrev {
										rawDX := float64(st.absX-st.prevX) * st.scaleX
										rawDY := float64(st.absY-st.prevY) * st.scaleY
										// Ignore large jumps from palm rejection or finger swaps.
										if rawDX > -250 && rawDX < 250 && rawDY > -250 && rawDY < 250 {
											st.fracX += rawDX
											st.fracY += rawDY
											idx := int(st.fracX)
											idy := int(st.fracY)
											st.fracX -= float64(idx)
											st.fracY -= float64(idy)
											st.curDX += idx
											st.curDY += idy
										}
									}
									st.prevX = st.absX
									st.prevY = st.absY
									st.hasPrev = true
									st.dirtyX = false
									st.dirtyY = false
								}
								if st.curDX != 0 || st.curDY != 0 {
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
