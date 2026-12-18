package main

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32        = syscall.NewLazyDLL("kernel32.dll")
	systemDirectory = windowsSystemDirectory()
	user32          = syscall.NewLazyDLL(filepath.Join(systemDirectory, "user32.dll"))
	shell32         = syscall.NewLazyDLL(filepath.Join(systemDirectory, "shell32.dll"))
	comdlg32        = syscall.NewLazyDLL(filepath.Join(systemDirectory, "comdlg32.dll"))
	gdi32           = syscall.NewLazyDLL(filepath.Join(systemDirectory, "gdi32.dll"))

	createWindow  = user32.NewProc("CreateWindowExW")
	defWindow     = user32.NewProc("DefWindowProcW")
	sendMessage   = user32.NewProc("SendMessageW")
	setWindowText = user32.NewProc("SetWindowTextW")
	getWindowText = user32.NewProc("GetWindowTextW")
	getTextLength = user32.NewProc("GetWindowTextLengthW")
	enableWindow  = user32.NewProc("EnableWindow")
	moveWindow    = user32.NewProc("MoveWindow")
	getClientRect = user32.NewProc("GetClientRect")
	messageBox    = user32.NewProc("MessageBoxW")
)

const (
	windowClass     = "DockerManagerNativeWindow"
	windowTitle     = "DockerManager"
	wsChild         = 0x40000000
	wsVisible       = 0x10000000
	wsTabStop       = 0x00010000
	wsVScroll       = 0x00200000
	wsClientEdge    = 0x00000200
	wmSetFont       = 0x0030
	wmCommand       = 0x0111
	wmTimer         = 0x0113
	wmDropFiles     = 0x0233
	wmClose         = 0x0010
	wmDestroy       = 0x0002
	wmSize          = 0x0005
	wmGetMinMaxInfo = 0x0024
)

type winClass struct {
	Size, Style                        uint32
	WndProc                            uintptr
	ClassExtra, WindowExtra            int32
	Instance, Icon, Cursor, Background uintptr
	Menu, Name                         *uint16
	SmallIcon                          uintptr
}

type point struct{ X, Y int32 }
type winRect struct{ Left, Top, Right, Bottom int32 }

type winMessage struct {
	Window         uintptr
	Message        uint32
	WParam, LParam uintptr
	Time           uint32
	Point          point
	Private        uint32
}

type minMaxInfo struct {
	Reserved, MaxSize, MaxPosition, MinTrack, MaxTrack point
}

func windowsSystemDirectory() string {
	var path [syscall.MAX_PATH + 1]uint16
	n, _, _ := kernel32.NewProc("GetSystemDirectoryW").Call(uintptr(unsafe.Pointer(&path[0])), uintptr(len(path)))
	return syscall.UTF16ToString(path[:n])
}

func setMinimumWindowSize(info uintptr, size point) {
	kernel32.NewProc("RtlMoveMemory").Call(info+unsafe.Offsetof(minMaxInfo{}.MinTrack),
		uintptr(unsafe.Pointer(&size)), unsafe.Sizeof(size))
}

type openFileName struct {
	Size                         uint32
	Owner, Instance              uintptr
	Filter, CustomFilter         *uint16
	MaxCustomFilter, FilterIndex uint32
	File                         *uint16
	MaxFile                      uint32
	FileTitle                    *uint16
	MaxFileTitle                 uint32
	InitialDir, Title            *uint16
	Flags                        uint32
	FileOffset, FileExtension    uint16
	DefExt                       *uint16
	Data, Hook                   uintptr
	Template                     *uint16
	Reserved                     uintptr
	ReservedFlags, FlagsEx       uint32
}

func winText(text string) *uint16 {
	value, _ := syscall.UTF16PtrFromString(strings.ReplaceAll(text, "\x00", "�"))
	return value
}

func textOf(window uintptr) string {
	n, _, _ := getTextLength.Call(window)
	value := make([]uint16, n+1)
	getWindowText.Call(window, uintptr(unsafe.Pointer(&value[0])), uintptr(len(value)))
	return syscall.UTF16ToString(value)
}

func showText(window uintptr, value string) {
	setWindowText.Call(window, uintptr(unsafe.Pointer(winText(value))))
}

func message(window uintptr, text string, flags uintptr) uintptr {
	result, _, _ := messageBox.Call(window, uintptr(unsafe.Pointer(winText(text))), uintptr(unsafe.Pointer(winText(windowTitle))), flags)
	return result
}

func setEnabled(window uintptr, enabled bool) {
	var value uintptr
	if enabled {
		value = 1
	}
	enableWindow.Call(window, value)
}

func openFiles(owner uintptr) ([]string, error) {
	buf := make([]uint16, 32768)
	options := openFileName{
		Owner:   owner,
		File:    &buf[0],
		MaxFile: uint32(len(buf)),
		Title:   winText("Выберите файлы проекта или ZIP"),
		Flags:   0x00080000 | 0x00000200 | 0x00001000 | 0x00000800 | 0x00000008, // Explorer, multiselect, existing files and paths, preserve working dir.
	}
	options.Size = uint32(unsafe.Sizeof(options))
	ok, _, _ := comdlg32.NewProc("GetOpenFileNameW").Call(uintptr(unsafe.Pointer(&options)))
	runtime.KeepAlive(&options)
	if ok == 0 {
		code, _, _ := comdlg32.NewProc("CommDlgExtendedError").Call()
		if code != 0 {
			return nil, fmt.Errorf("не удалось открыть диалог выбора файлов (0x%x)", code)
		}
		return nil, nil
	}
	var parts []string
	for len(buf) > 0 && buf[0] != 0 {
		n := 0
		for n < len(buf) && buf[n] != 0 {
			n++
		}
		if n == len(buf) {
			return nil, fmt.Errorf("не удалось прочитать список файлов")
		}
		parts = append(parts, syscall.UTF16ToString(buf[:n]))
		buf = buf[n+1:]
	}
	if len(parts) < 2 {
		return parts, nil
	}
	folder := parts[0]
	for i := 1; i < len(parts); i++ {
		parts[i] = filepath.Join(folder, parts[i])
	}
	return parts[1:], nil
}

func droppedFiles(handle uintptr) ([]string, error) {
	defer shell32.NewProc("DragFinish").Call(handle)
	query := shell32.NewProc("DragQueryFileW")
	count, _, _ := query.Call(handle, 0xffffffff, 0, 0)
	if count > maxFiles {
		return nil, fmt.Errorf("можно выбрать до %d файлов", maxFiles)
	}
	files := make([]string, 0, count)
	for i := range count {
		size, _, _ := query.Call(handle, i, 0, 0)
		path := make([]uint16, size+1)
		query.Call(handle, i, uintptr(unsafe.Pointer(&path[0])), size+1)
		files = append(files, syscall.UTF16ToString(path))
	}
	return files, nil
}
