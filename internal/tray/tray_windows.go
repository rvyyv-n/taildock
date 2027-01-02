package tray

import (
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32      = windows.NewLazySystemDLL("user32.dll")
	notify      = windows.NewLazySystemDLL("shell32.dll").NewProc("Shell_NotifyIconW")
	defWindow   = user32.NewProc("DefWindowProcW")
	postMessage = user32.NewProc("PostMessageW")
	destroyIcon = user32.NewProc("DestroyIcon")
)

const (
	wmClose      = 0x10
	wmEndSession = 0x16
	wmTray       = 0x8001
	wmRefresh    = 0x8002
	wmStop       = 0x8003
)

// Win32 WNDCLASSW, MSG and NOTIFYICONDATAW use pointer-sized handles.
type windowClass struct {
	style                              uint32
	proc                               uintptr
	classExtra, windowExtra            int32
	instance, icon, cursor, background uintptr
	menu, name                         *uint16
}
type point struct{ x, y int32 }
type message struct {
	window         uintptr
	id             uint32
	wParam, lParam uintptr
	time           uint32
	pt             point
	private        uint32
}
type notification struct {
	size                uint32
	window              uintptr
	id, flags, callback uint32
	icon                uintptr
	tip                 [128]uint16
	state, mask         uint32
	info                [256]uint16
	version             uint32
	title               [64]uint16
	infoFlags           uint32
	guid                windows.GUID
	balloon             uintptr
}

type winTray struct {
	endSession func()
	current    atomic.Pointer[menu]
	dispatch   func(item)
	data       notification
	done       chan struct{}
}

// WatchSession also runs in dashboard-only mode, when no tray icon exists.
func WatchSession(end func()) (func(), error) {
	t := &winTray{endSession: end, done: make(chan struct{})}
	ready := make(chan error)
	go t.run(ready)
	if err := <-ready; err != nil {
		<-t.done
		return nil, err
	}
	return t.close, nil
}

func newDesktop(m menu, dispatch func(item)) (desktop, error) {
	t := &winTray{dispatch: dispatch, done: make(chan struct{})}
	t.current.Store(&m)
	ready := make(chan error)
	go t.run(ready)
	if err := <-ready; err != nil {
		<-t.done
		return nil, err
	}
	return t, nil
}
func (t *winTray) update(m menu) {
	t.current.Store(&m)
	postMessage.Call(t.data.window, wmRefresh, 0, 0)
}
func (t *winTray) close() {
	postMessage.Call(t.data.window, wmStop, 0, 0)
	<-t.done
}

func (t *winTray) run(ready chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(t.done)
	taskbar, _, _ := user32.NewProc("RegisterWindowMessageW").Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("TaskbarCreated"))))
	name := "taildock.tray"
	if t.endSession != nil {
		name = "taildock.session"
	}
	callback := windows.NewCallback(func(hwnd, msg, w, l uintptr) uintptr {
		if msg == wmStop {
			user32.NewProc("PostQuitMessage").Call(0)
			return 0
		}
		if t.endSession != nil {
			// Windows can terminate the process as soon as WM_ENDSESSION returns.
			if msg == wmEndSession && w != 0 {
				t.endSession()
				return 0
			}
			if msg == wmClose {
				return 0
			}
			result, _, _ := defWindow.Call(hwnd, msg, w, l)
			return result
		}
		switch msg {
		case wmTray:
			switch l {
			case 0x202:
				t.dispatch(open) // WM_LBUTTONUP
			case 0x205:
				t.popup() // WM_RBUTTONUP
			}
		case wmClose:
			t.dispatch(quit)
		case wmRefresh:
			t.show(1)
		case taskbar:
			if taskbar != 0 {
				t.show(0)
			}
		default:
			result, _, _ := defWindow.Call(hwnd, msg, w, l)
			return result
		}
		return 0
	})
	instance, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW").Call(0)
	class := windowClass{proc: callback, instance: instance, name: windows.StringToUTF16Ptr(name)}
	atom, _, err := user32.NewProc("RegisterClassW").Call(uintptr(unsafe.Pointer(&class)))
	if atom == 0 {
		ready <- err
		return
	}
	defer user32.NewProc("UnregisterClassW").Call(atom, instance)
	// A hidden top-level window receives Explorer restarts and session shutdown.
	hwnd, _, err := user32.NewProc("CreateWindowExW").Call(0, atom, 0, 0, 0, 0, 0, 0, 0, 0, instance, 0)
	if hwnd == 0 {
		ready <- err
		return
	}
	defer user32.NewProc("DestroyWindow").Call(hwnd)
	t.data = notification{size: uint32(unsafe.Sizeof(notification{})), window: hwnd, id: 1, flags: 7, callback: wmTray}
	if t.endSession == nil {
		if !t.show(0) {
			ready <- errors.New("could not register Windows tray icon")
			return
		}
		defer func() { notify.Call(2, uintptr(unsafe.Pointer(&t.data))); destroyIcon.Call(t.data.icon) }()
	}
	ready <- nil
	var msg message
	get := user32.NewProc("GetMessageW")
	dispatch := user32.NewProc("DispatchMessageW")
	for {
		r, _, _ := get.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		dispatch.Call(uintptr(unsafe.Pointer(&msg)))
	}
}

func (t *winTray) show(op uintptr) bool {
	status := t.current.Load().status
	pixels := icon(status)
	var mask [128]byte
	for i := 0; i < len(pixels); i += 4 {
		pixels[i], pixels[i+1], pixels[i+2], pixels[i+3] = pixels[i+3], pixels[i+2], pixels[i+1], pixels[i]
	}
	h, _, _ := user32.NewProc("CreateIcon").Call(0, 32, 32, 1, 32, uintptr(unsafe.Pointer(&mask[0])), uintptr(unsafe.Pointer(&pixels[0])))
	if h == 0 {
		return false
	}
	old := t.data.icon
	t.data.icon = h
	copy(t.data.tip[:], windows.StringToUTF16("taildock · "+status))
	ok, _, _ := notify.Call(op, uintptr(unsafe.Pointer(&t.data)))
	if ok == 0 {
		t.data.icon = old
		destroyIcon.Call(h)
		return false
	}
	if old != 0 {
		destroyIcon.Call(old)
	}
	return true
}

func (t *winTray) popup() {
	m := t.current.Load()
	h, _, _ := user32.NewProc("CreatePopupMenu").Call()
	if h == 0 {
		return
	}
	defer user32.NewProc("DestroyMenu").Call(h)
	appendMenu := user32.NewProc("AppendMenuW")
	appendMenu.Call(h, 1, 0, uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("taildock · "+m.status))))
	for idx, i := range m.items {
		if idx == 1 || i == quit {
			appendMenu.Call(h, 0x800, 0, 0)
		}
		var flags uintptr
		if i.checked {
			flags = 8
		}
		label := windows.StringToUTF16Ptr(strings.ReplaceAll(i.label, "&", "&&"))
		appendMenu.Call(h, flags, uintptr(idx+1), uintptr(unsafe.Pointer(label)))
	}
	var pos point
	user32.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&pos)))
	user32.NewProc("SetForegroundWindow").Call(t.data.window)
	id, _, _ := user32.NewProc("TrackPopupMenu").Call(h, 0x102, uintptr(pos.x), uintptr(pos.y), 0, t.data.window, 0)
	postMessage.Call(t.data.window, 0, 0, 0)
	if id > 0 && id <= uintptr(len(m.items)) {
		t.dispatch(m.items[id-1])
	}
}
