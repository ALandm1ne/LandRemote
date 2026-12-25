//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	trayCallback = 0x8001
	trayQuit     = 0x8002
	idCopy       = 101 + iota
	idAllow
	idLogin
	idDisconnect
	idPairHost
	idList
	idConnect
	idRate
	idRefresh
	idPairCtrl
	idOpen
	idExit
	idCode
	idSubmit
	idCancel
	idManagerClose
)
const (
	child   = 0x50000000
	tabstop = 0x10000
)

type trayControl struct {
	class, text string
	id          int
	style       uintptr
	x, y, w, h  int
}

const trayHeight = 530

var layout = []trayControl{
	{"BUTTON", "本机状态（被控端常驻）", 0, 7, 14, 10, 616, 170},
	{"STATIC", "", 1, 0, 30, 36, 472, 21},
	{"BUTTON", "复制 ID", idCopy, tabstop, 503, 32, 108, 27},
	{"STATIC", "", 2, 0, 30, 64, 570, 23},
	{"STATIC", "", 3, 0, 30, 89, 570, 21},
	{"BUTTON", "允许远程控制", idAllow, tabstop | 3, 30, 115, 136, 24},
	{"BUTTON", "登录时后台启动", idLogin, tabstop | 3, 177, 115, 150, 24},
	{"BUTTON", "断开当前会话", idDisconnect, tabstop, 339, 113, 128, 31},
	{"BUTTON", "生成配对码", idPairHost, tabstop, 480, 113, 132, 31},
	{"STATIC", "关闭远程控制后，已配对设备仍可查看屏幕，但不能操作键鼠。", 0, 0, 30, 150, 574, 23},
	{"BUTTON", "远程设备（主控端发起连接）", 0, 7, 14, 189, 616, 204},
	{"LISTBOX", "", idList, tabstop | 0x00800000 | 0x00200000 | 1 | 0x100, 30, 218, 582, 104},
	{"BUTTON", "连接选中设备", idConnect, tabstop, 30, 340, 123, 30},
	{"COMBOBOX", "", idRate, tabstop | 3 | 0x00200000, 162, 341, 112, 180},
	{"BUTTON", "刷新状态", idRefresh, tabstop, 284, 340, 108, 30},
	{"BUTTON", "输入配对码配对", idPairCtrl, tabstop, 404, 340, 208, 30},
	{"STATIC", "", 4, 0, 24, 404, 593, 37},
	{"STATIC", "关闭主窗口时", 0, 0, 24, 451, 110, 24},
	{"COMBOBOX", "", idManagerClose, tabstop | 3 | 0x00200000, 144, 446, 300, 100},
}

type trayWindow struct {
	m                                              *trayModel
	instance, hwnd, dialog, font, showMsg, taskbar uintptr
	dpi                                            int
	wndClass                                       *uint16
	controls                                       map[int]uintptr
	positions                                      []uintptr
	icons                                          [3]uintptr
	n                                              notifyData
	iconIndex                                      int
	iconTip                                        string
	iconOK                                         bool
	controlsReachable                              atomic.Bool // published from the window thread to the capture source
	skipButtonUp                                   bool
	login                                          bool
	auto                                           string
	reg                                            autostartStore
	display                                        map[int]string
	rows                                           []string
	ids                                            []string
	codeEdit                                       uintptr
	closeMode                                      managerCloseMode
	closing                                        bool
}

func (w *trayWindow) scale(v int) uintptr { return uintptr((v*w.dpi + 48) / 96) }
func (w *trayWindow) create(class, title *uint16, style uintptr, x, y, width, height, parent, id uintptr) uintptr {
	h, _, _ := trayUser.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)), style, x, y, width, height, parent, id, w.instance, 0)
	return h
}

func (w *trayWindow) add(parent uintptr, c trayControl) uintptr {
	h := w.create(wide(c.class), wide(c.text), child|c.style, w.scale(c.x), w.scale(c.y), w.scale(c.w), w.scale(c.h), parent, uintptr(c.id))
	send(h, wmSetFont, w.font, 1)
	return h
}

func (w *trayWindow) rescale() {
	dpi := trayUser.NewProc("GetDpiForWindow")
	if dpi.Find() == nil {
		v, _, _ := dpi.Call(w.hwnd)
		if v != 0 {
			w.dpi = int(v)
		}
	}
	old := w.font
	f, _, _ := trayGDI.NewProc("CreateFontW").Call(uintptr(-int(w.scale(16))), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(wide("Microsoft YaHei UI"))))
	w.font = f
	for i, h := range w.positions {
		c := layout[i]
		trayUser.NewProc("MoveWindow").Call(h, w.scale(c.x), w.scale(c.y), w.scale(c.w), w.scale(c.h), 1)
		send(h, wmSetFont, f, 1)
	}
	if old != 0 {
		deleteObject.Call(old)
	}
	trayUser.NewProc("SetWindowPos").Call(w.hwnd, 0, 0, 0, w.scale(665), w.scale(trayHeight), wmEndSession)
}

func (w *trayWindow) label(id int, s string) {
	if w.display[id] != s {
		setText(w.controls[id], s)
		w.display[id] = s
	}
}

func (w *trayWindow) selection() string {
	i := int32(send(w.controls[idList], lbGetCurSel, 0, 0))
	if i < 0 || int(i) >= len(w.ids) {
		return ""
	}
	return w.ids[i]
}

func (w *trayWindow) render() {
	s := w.m.snapshot()
	w.label(1, "本机设备 ID："+shortDevice(s.id))
	w.label(2, "信令："+s.signal+"       局域网 IP："+s.ip)
	w.label(3, "主机状态："+s.host)
	w.label(4, s.msg)
	checked(w.controls[idAllow], s.allow)
	checked(w.controls[idLogin], w.login)
	enableWindow.Call(w.controls[idDisconnect], boolWord(s.busy))
	rows := make([]string, len(s.peers))
	ids := make([]string, len(rows))
	for i, p := range s.peers {
		rows[i] = peerSummary(p, w.m.o.redact)
		ids[i] = p.ID
	}
	if !reflect.DeepEqual(w.rows, rows) || !reflect.DeepEqual(w.ids, ids) {
		sel := w.selection()
		h := w.controls[idList]
		send(h, wmSetRedraw, 0, 0)
		send(h, lbResetContent, 0, 0)
		for i, text := range rows {
			send(h, lbAddString, 0, uintptr(unsafe.Pointer(wide(text))))
			if ids[i] == sel || sel == "" && i == 0 {
				send(h, lbSetCurSel, uintptr(i), 0)
			}
		}
		send(h, wmSetRedraw, 1, 0)
		trayUser.NewProc("InvalidateRect").Call(h, 0, 1)
		w.ids, w.rows = ids, rows
	}
	idx := 0
	if s.ready {
		idx = 1
	}
	if s.busy {
		idx = 2
	}
	tip := "LandRemote - " + s.host
	bar, _, _ := findTaskbar.Call(uintptr(unsafe.Pointer(taskbarClass)), 0)
	if bar == 0 {
		w.iconOK = false
	} else if idx != w.iconIndex || tip != w.iconTip || !w.iconOK {
		w.iconIndex = idx
		w.iconTip = tip
		w.n.Icon = w.icons[idx]
		w.n.text(tip)
		op := uintptr(1)
		if !w.iconOK {
			op = 0
		}
		ok, _, _ := notifyIcon.Call(op, uintptr(unsafe.Pointer(&w.n)))
		w.iconOK = ok != 0
	}
	if !w.iconOK && !windows.IsWindowVisible(windows.HWND(w.hwnd)) && !w.closing {
		showWindow.Call(w.hwnd, 8) // SW_SHOWNA: no tray, keep local controls reachable without taking focus
	}
	w.controlsReachable.Store(!w.closing && (w.iconOK || windows.IsWindowVisible(windows.HWND(w.hwnd))))
}

func shortDevice(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func (w *trayWindow) open() {
	h := w.hwnd
	if w.dialog != 0 {
		h = w.dialog
	}
	showWindow.Call(h, 9)
	foreground.Call(h)
}

func (w *trayWindow) menu() {
	s := w.m.snapshot()
	menu, _, _ := trayUser.NewProc("CreatePopupMenu").Call()
	if menu == 0 {
		return
	}
	defer trayUser.NewProc("DestroyMenu").Call(menu)
	add := func(id int, name string, flags uintptr) {
		trayUser.NewProc("AppendMenuW").Call(menu, flags, uintptr(id), uintptr(unsafe.Pointer(wide(name))))
	}
	add(0, s.host, 1)
	add(idOpen, "打开主界面", 0)
	add(0, "", 0x800)
	add(idAllow, "允许远程控制", boolWord(s.allow)*8)
	add(idDisconnect, "断开当前控制", boolWord(!s.busy))
	add(idLogin, "登录时后台启动", boolWord(w.login)*8)
	add(0, "", 0x800)
	add(idExit, "退出 LandRemote（停止所有远控）", 0)
	var p trayPoint
	trayUser.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&p)))
	foreground.Call(w.hwnd)
	id, _, _ := trayUser.NewProc("TrackPopupMenu").Call(menu, 0x102, uintptr(p.X), uintptr(p.Y), 0, w.hwnd, 0)
	postMessage.Call(w.hwnd, 0, 0, 0)
	w.command(int(id), 0)
}

func (w *trayWindow) prompt() {
	if w.dialog != 0 {
		w.open()
		return
	}
	w.dialog = w.create(w.wndClass, wide("输入一次性配对码"), 0x80c80000, 0x80000000, 0x80000000, w.scale(395), w.scale(160), w.hwnd, 0)
	if w.dialog == 0 {
		return
	}
	w.codeEdit = w.add(w.dialog, trayControl{"EDIT", "", idCode, tabstop | 0x00800000 | 0x80, 16, 18, 340, 28})
	send(w.codeEdit, emSetLimitText, 64, 0)
	w.add(w.dialog, trayControl{"BUTTON", "配对", idSubmit, tabstop | 1, 144, 62, 100, 30})
	w.add(w.dialog, trayControl{"BUTTON", "取消", idCancel, tabstop, 254, 62, 102, 30})
	enableWindow.Call(w.hwnd, 0)
	showWindow.Call(w.dialog, 5)
	trayUser.NewProc("SetFocus").Call(w.codeEdit)
}

func (w *trayWindow) endPrompt() {
	if w.dialog == 0 {
		return
	}
	h := w.dialog
	w.dialog = 0
	enableWindow.Call(w.hwnd, 1)
	destroyWindow.Call(h)
	w.open()
}

func (w *trayWindow) command(id, notice int) {
	switch id {
	case idOpen:
		w.open()
	case idCopy:
		if copyDeviceID(w.hwnd, w.m.id.DeviceID) == nil {
			w.m.message("完整设备 ID 已复制")
		} else {
			w.m.message("剪贴板不可用")
		}
	case idAllow:
		w.m.policy(!w.m.snapshot().allow)
	case idLogin:
		if setAuto(w.reg, w.auto, !w.login) == nil {
			w.login = !w.login
		} else {
			w.m.message("无法更改登录启动设置")
		}
	case idDisconnect:
		w.m.disconnect()
	case idPairHost:
		w.m.pair(true, "")
	case idPairCtrl:
		w.prompt()
	case idSubmit:
		var buf [65]uint16
		trayUser.NewProc("GetWindowTextW").Call(w.codeEdit, uintptr(unsafe.Pointer(&buf[0])), 65)
		w.endPrompt()
		w.m.pair(false, windows.UTF16ToString(buf[:]))
	case idCancel:
		w.endPrompt()
	case idRefresh:
		w.m.refresh()
	case idList:
		if notice != 2 {
			return
		}
		fallthrough
	case idConnect:
		i := int32(send(w.controls[idRate], cbGetCurSel, 0, 0))
		rates := []string{"auto", "8", "15", "30", "60"}
		if i < 0 || int(i) >= len(rates) {
			i = 0
		}
		w.m.view(w.selection(), rates[i])
	case idManagerClose:
		if notice != 1 { // CBN_SELCHANGE
			return
		}
		h := w.controls[idManagerClose]
		choice := send(h, cbGetCurSel, 0, 0)
		if choice > uintptr(quitManager) {
			return
		}
		if err := setManagerCloseSetting(w.m.o.dir, managerCloseMode(choice)); err != nil {
			send(h, cbSetCurSel, uintptr(w.closeMode), 0)
			w.m.message("未能保存关闭主窗口的设置，仍按原设置处理")
			return
		}
		w.closeMode = managerCloseMode(choice)
	case idExit:
		w.shutdown()
	}
}

// All explicit quit actions cancel and join the resident host and viewer before
// removing the icon. Hiding the manager never enters this path.
func (w *trayWindow) shutdown() {
	if w.closing {
		return
	}
	w.closing = true
	w.m.close()
	w.controlsReachable.Store(false)
	notifyIcon.Call(2, uintptr(unsafe.Pointer(&w.n)))
	destroyWindow.Call(w.hwnd)
}

func (w *trayWindow) proc(h uintptr, msg uint32, wp, lp uintptr) uintptr {
	switch {
	case w.dialog != 0 && h == w.dialog:
		switch msg {
		case wmClose:
			w.endPrompt()
			return 0
		case wmCommand:
			id := int(wp & 0xffff)
			if id == 1 {
				id = idSubmit
			}
			if id == 2 {
				id = idCancel
			}
			w.command(id, int(wp>>16))
			return 0
		}
	case h == w.hwnd && h != 0:
		switch uintptr(msg) {
		case w.showMsg:
			w.open()
			return 0
		case w.taskbar:
			w.iconOK = false
			w.render()
			return 0
		case wmTimer:
			w.render()
			return 0
		case wmCommand:
			w.command(int(wp&0xffff), int(wp>>16))
			return 0
		case trayCallback:
			switch lp {
			case wmLeftButtonUp:
				if w.skipButtonUp {
					w.skipButtonUp = false
					break
				}
				fg, _, _ := trayUser.NewProc("GetForegroundWindow").Call()
				if fg == w.hwnd && w.dialog == 0 {
					showWindow.Call(w.hwnd, 0)
				} else {
					w.open()
				}
			case wmLeftDoubleClick:
				w.open()
				w.skipButtonUp = true
			case wmRightButtonUp:
				w.menu()
			}
			return 0
		case wmDPIChanged:
			w.rescale()
			return 0
		case wmClose:
			if w.closeMode.exits(w.iconOK) {
				w.shutdown()
			} else {
				showWindow.Call(h, 0)
			}
			return 0
		case wmQueryEndSession:
			return 1
		case wmEndSession:
			if wp == 0 {
				return 0
			}
			fallthrough
		case trayQuit:
			w.shutdown()
			return 0
		case wmDestroy:
			trayUser.NewProc("PostQuitMessage").Call(0)
			return 0
		}
	}
	r, _, _ := defProc.Call(h, uintptr(msg), wp, lp)
	return r
}

func runTray(ctx context.Context, o residentOptions) error {
	return runTrayWindow(ctx, o, loginRegistry{}, nil)
}

func runTrayWindow(ctx context.Context, o residentOptions, reg autostartStore, ready func(uintptr)) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	release, exists, e := residentLock(o.dir, true)
	if e != nil || exists {
		return e
	}
	defer release()
	aw := trayUser.NewProc("SetProcessDpiAwarenessContext")
	if aw.Find() == nil {
		aw.Call(^uintptr(3))
	}
	w := &trayWindow{dpi: 96, wndClass: wide("LandRemoteTrayApp"), reg: reg, display: map[int]string{}, controls: map[int]uintptr{}, iconIndex: -1}
	o.hostControlsAvailable = w.controlsReachable.Load
	m, e := newTrayModel(ctx, o)
	if e != nil {
		return e
	}
	w.m = m
	defer func() {
		if !w.closing {
			m.close()
		}
	}()
	stopPipe, e := serveResidentStatus(ctx, o.dir, m.tracker)
	if e != nil {
		return e
	}
	defer stopPipe()
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	w.auto, e = autoCommand(exe, o.dir, defaultGUIMode)
	if e != nil {
		return e
	}
	w.login, _ = autoEnabled(w.reg, w.auto)
	w.instance, _, _ = trayKernel.NewProc("GetModuleHandleW").Call(0)
	cursor, _, _ := trayUser.NewProc("LoadCursorW").Call(0, 32512)
	wc := trayClass{Proc: syscall.NewCallback(w.proc), Instance: w.instance, Name: w.wndClass, Cursor: cursor, Brush: 16}
	wc.Size = uint32(unsafe.Sizeof(wc))
	v, _, e := trayUser.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(&wc)))
	if v == 0 {
		return e
	}
	defer trayUser.NewProc("UnregisterClassW").Call(uintptr(unsafe.Pointer(w.wndClass)), w.instance)
	w.showMsg = registerMsg("LandRemoteShowMainWindow_" + stateHash(o.dir))
	w.taskbar = registerMsg("TaskbarCreated")
	w.hwnd = w.create(w.wndClass, wide("LandRemote"), 0x00ca0000, 0x80000000, 0x80000000, 665, trayHeight, 0, 0)
	if w.hwnd == 0 {
		return errors.New("cannot create tray window")
	}
	defer func() {
		if !w.closing {
			destroyWindow.Call(w.hwnd)
		}
	}()
	w.rescale()
	defer func() { deleteObject.Call(w.font) }()
	for _, c := range layout {
		h := w.add(w.hwnd, c)
		if h == 0 {
			return fmt.Errorf("cannot create %s control", c.class)
		}
		w.controls[c.id] = h
		w.positions = append(w.positions, h)
	}
	for _, text := range []string{"自动码率", "8 Mbps", "15 Mbps", "30 Mbps", "60 Mbps"} {
		send(w.controls[idRate], cbAddString, 0, uintptr(unsafe.Pointer(wide(text))))
	}
	send(w.controls[idRate], cbSetCurSel, 0, 0)
	w.closeMode, e = managerCloseSetting(o.dir)
	if e != nil {
		m.message("无法读取主窗口关闭设置；关闭时将退出应用")
	}
	for _, text := range []string{"隐藏到托盘（保持可连接）", "退出应用（停止所有远控）"} {
		send(w.controls[idManagerClose], cbAddString, 0, uintptr(unsafe.Pointer(wide(text))))
	}
	send(w.controls[idManagerClose], cbSetCurSel, uintptr(w.closeMode), 0)
	size := 16
	if w.dpi > 96 {
		size = 32
	}
	for i, color := range []uint32{0x838991, 0x279557, 0x387ac5} {
		w.icons[i], e = makeTrayIcon(size, color)
		if e != nil {
			return e
		}
		defer trayUser.NewProc("DestroyIcon").Call(w.icons[i])
	}
	w.n = notifyData{Window: w.hwnd, ID: 1, Flags: 7, Callback: trayCallback}
	w.n.Size = uint32(unsafe.Sizeof(w.n))
	w.render()
	if ready != nil {
		ready(w.hwnd)
	}
	if !o.background {
		w.open()
	}
	trayUser.NewProc("SetTimer").Call(w.hwnd, 1, 350, 0)
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		select {
		case <-ctx.Done():
			postMessage.Call(w.hwnd, trayQuit, 0, 0)
		case <-quit:
		}
	}()
	var msg trayMsg
	for {
		v, _, e := trayUser.NewProc("GetMessageW").Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(v) == -1 {
			return e
		}
		if v == 0 {
			break
		}
		h := w.hwnd
		if w.dialog != 0 {
			h = w.dialog
		}
		used, _, _ := trayUser.NewProc("IsDialogMessageW").Call(h, uintptr(unsafe.Pointer(&msg)))
		if used == 0 {
			trayUser.NewProc("TranslateMessage").Call(uintptr(unsafe.Pointer(&msg)))
			trayUser.NewProc("DispatchMessageW").Call(uintptr(unsafe.Pointer(&msg)))
		}
	}
	return nil
}
