package main

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A no-argument terminal invocation still means the default CLI proxy.
func explorerLaunch() bool {
	parent, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(os.Getppid()))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(parent)
	var path [windows.MAX_PATH]uint16
	n := uint32(len(path))
	return windows.QueryFullProcessImageName(parent, 0, &path[0], &n) == nil && strings.EqualFold(filepath.Base(windows.UTF16ToString(path[:n])), "explorer.exe")
}

func hideOwnConsole() {
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	var pid uint32
	count, _, _ := kernel.NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&pid)), 1)
	if count == 1 && pid == uint32(os.Getpid()) {
		hwnd, _, _ := kernel.NewProc("GetConsoleWindow").Call()
		if hwnd != 0 {
			windows.NewLazySystemDLL("user32.dll").NewProc("ShowWindow").Call(hwnd, windows.SW_HIDE)
		}
	}
}

func desktopError(summary string, err error) {
	msg, _ := windows.UTF16PtrFromString(summary + "\n\n" + err.Error())
	windows.MessageBox(0, msg, windows.StringToUTF16Ptr("taildock"), windows.MB_ICONERROR)
}
