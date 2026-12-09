//go:build windows

package main

import (
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Windows 桌面外壳：一个轻量原生窗口 + 托盘图标。
//
// 之所以不用控制台关闭事件：Windows Terminal 下关闭标签页会直接结束进程，
// SetConsoleCtrlHandler 的返回值不被采纳（实测退出码 0xC000013A）。
// 因此默认以 GUI 子系统运行，关闭按钮由本窗口处理：
//   - 关闭窗口：询问「退出 / 最小化到后台」
//   - 最小化到后台：隐藏窗口，托盘保留入口
//   - 托盘：显示窗口 / 最小化 / 打开日志 / 退出
//
// 需要看控制台日志时使用 -console，会额外分配一个控制台窗口。

const (
	mainClassName = "LexiangSyncMainWnd"
	mainTitle     = "乐享同步"

	wmNull        = 0x0000
	wmDestroy     = 0x0002
	wmClose       = 0x0010
	wmCommand     = 0x0111
	wmSetFont     = 0x0030
	wmApp         = 0x8000
	wmTray        = wmApp + 1
	wmQuit        = wmApp + 2
	wmLButtonDbl  = 0x0203
	wmRButtonUp   = 0x0205
	wmContextMenu = 0x007B

	wsChild      = 0x40000000
	wsVisible    = 0x10000000
	wsTabStop    = 0x00010000
	wsOverlapped = 0x00000000
	wsCaption    = 0x00C00000
	wsSysMenu    = 0x00080000
	wsMinimize   = 0x00020000

	ssLeft         = 0x00000000
	ssPathEllipsis = 0x00008000
	ssEtchedHorz   = 0x00000010
	bsPushButton   = 0x00000000

	swHide     = 0
	swShow     = 5
	swMinimize = 6
	swRestore  = 9
	swNormal   = 1

	mbOK              = 0x00000000
	mbYesNo           = 0x00000004
	mbIconError       = 0x00000010
	mbIconQuestion    = 0x00000020
	mbIconInformation = 0x00000040
	mbDefButton2      = 0x00000100
	mbSetForeground   = 0x00010000
	mbTopmost         = 0x00040000
	idYes             = 6

	nimAdd    = 0
	nimModify = 1
	nimDelete = 2

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004
	nifInfo    = 0x00000010

	niifInfo = 0x00000001

	mfString    = 0x00000000
	mfSeparator = 0x00000800

	tpmLeftAlign   = 0x0000
	tpmRightButton = 0x0002
	tpmBottomAlign = 0x0004

	cmdOpenLog = 3001
	cmdHide    = 3002
	cmdExit    = 3003
	cmdShow    = 3004

	idTitle  = 2001
	idStatus = 2002
	idDetail = 2003
	idConfig = 2004
	idLog    = 2005
	idHint   = 2006

	idiApplication = 32512
	idcArrow       = 32512
	colorWindow    = 1
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")

	pGetModuleHandleW   = kernel32.NewProc("GetModuleHandleW")
	pCreateMutexW       = kernel32.NewProc("CreateMutexW")
	pCloseHandle        = kernel32.NewProc("CloseHandle")
	pAllocConsole       = kernel32.NewProc("AllocConsole")
	pSetConsoleOutputCP = kernel32.NewProc("SetConsoleOutputCP")
	pSetConsoleTitleW   = kernel32.NewProc("SetConsoleTitleW")

	pRegisterClassExW    = user32.NewProc("RegisterClassExW")
	pCreateWindowExW     = user32.NewProc("CreateWindowExW")
	pDefWindowProcW      = user32.NewProc("DefWindowProcW")
	pDestroyWindow       = user32.NewProc("DestroyWindow")
	pPostMessageW        = user32.NewProc("PostMessageW")
	pGetMessageW         = user32.NewProc("GetMessageW")
	pTranslateMessage    = user32.NewProc("TranslateMessage")
	pDispatchMessageW    = user32.NewProc("DispatchMessageW")
	pPostQuitMessage     = user32.NewProc("PostQuitMessage")
	pShowWindow          = user32.NewProc("ShowWindow")
	pIsWindowVisible     = user32.NewProc("IsWindowVisible")
	pSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	pMessageBoxW         = user32.NewProc("MessageBoxW")
	pLoadIconW           = user32.NewProc("LoadIconW")
	pLoadCursorW         = user32.NewProc("LoadCursorW")
	pCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	pAppendMenuW         = user32.NewProc("AppendMenuW")
	pTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	pDestroyMenu         = user32.NewProc("DestroyMenu")
	pGetCursorPos        = user32.NewProc("GetCursorPos")
	pSendMessageW        = user32.NewProc("SendMessageW")
	pSetProcessDPIAware  = user32.NewProc("SetProcessDPIAware")
	pGetDpiForSystem     = user32.NewProc("GetDpiForSystem")
	pGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	pAdjustWindowRect    = user32.NewProc("AdjustWindowRect")

	pCreateFontW  = gdi32.NewProc("CreateFontW")
	pDeleteObject = gdi32.NewProc("DeleteObject")

	pShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	pShellExecuteW    = shell32.NewProc("ShellExecuteW")

	wndProcCB     uintptr
	instanceMutex uintptr

	uiHWND    uintptr
	uiExit    func()
	uiDone    chan struct{}
	uiMu      sync.Mutex
	uiNID     notifyIconData
	uiTrayOK  bool
	uiInfoVal desktopInfo
	uiFonts   []uintptr
	uiReady   bool

	consoleModeActive bool
)

type desktopInfo struct {
	ConfigPath string
	LogPath    string
	Jobs       int
}

type point struct {
	X int32
	Y int32
}

type rect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type msg struct {
	HWnd     uintptr
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       point
	LPrivate uint32
}

type wndClassEx struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

type backgroundMode struct{}

// attachConsole 为 -console 模式分配控制台并接管标准输出。
func attachConsole(title string) {
	if r, _, _ := pAllocConsole.Call(); r == 0 {
		return
	}
	if f, err := os.OpenFile("CONOUT$", os.O_RDWR, 0); err == nil {
		os.Stdout = f
		os.Stderr = f
		log.SetOutput(f)
	}
	pSetConsoleOutputCP.Call(65001)
	setConsoleTitle(title)
}

func setConsoleTitle(title string) {
	p, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return
	}
	pSetConsoleTitleW.Call(uintptr(unsafe.Pointer(p)))
}

func reportError(title, msg string) {
	fmt.Fprintf(os.Stderr, "%s: %s\n", title, msg)
	if !consoleModeActive {
		showMessage(title, msg, mbOK|mbIconError)
	}
}

func reportInfo(title, msg string) {
	fmt.Println(msg)
	if !consoleModeActive {
		showMessage(title, msg, mbOK|mbIconInformation)
	}
}

func showMessage(title, text string, flags uint32) uintptr {
	return showMessageFor(0, title, text, flags)
}

func showMessageFor(owner uintptr, title, text string, flags uint32) uintptr {
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	r, _, _ := pMessageBoxW.Call(owner,
		uintptr(unsafe.Pointer(m)),
		uintptr(unsafe.Pointer(t)),
		uintptr(flags|mbTopmost|mbSetForeground))
	return r
}

// acquireSingleInstance 用命名互斥量保证同一个配置文件只有一个进程在跑。
func acquireSingleInstance(key string) bool {
	name := "Local\\lexiang-sync-" + shortHash(key)
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return true
	}
	h, _, callErr := pCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(p)))
	if h == 0 {
		return true
	}
	if errno, ok := callErr.(syscall.Errno); ok && errno == 183 { // ERROR_ALREADY_EXISTS
		pCloseHandle.Call(h)
		return false
	}
	instanceMutex = h
	return true
}

func shortHash(s string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return fmt.Sprintf("%08x", h.Sum32())
}

func notifyAlreadyRunning() {
	showMessage("乐享同步", "乐享同步已在运行。\r\n\r\n请从任务栏通知区域双击图标恢复窗口，或在托盘菜单中选择退出。", mbOK|mbIconInformation)
}

// initDesktopUI 创建主窗口与托盘图标，并启动消息循环。
func initDesktopUI(info desktopInfo, onExit func()) *backgroundMode {
	if pSetProcessDPIAware.Find() == nil {
		pSetProcessDPIAware.Call()
	}
	uiExit = onExit
	uiInfoVal = info
	uiDone = make(chan struct{})
	ready := make(chan bool, 1)
	go uiMessageLoop(ready)
	if !<-ready {
		logf("桌面窗口初始化失败，程序将在无界面状态下继续运行")
		return nil
	}
	uiReady = true
	logf("桌面窗口已就绪：关闭窗口可选择退出或最小化到后台")
	return &backgroundMode{}
}

func (b *backgroundMode) Stop() {
	if b == nil || !uiReady || uiHWND == 0 {
		return
	}
	pPostMessageW.Call(uiHWND, wmQuit, 0, 0)
	select {
	case <-uiDone:
	case <-time.After(2 * time.Second):
	}
}

func uiMessageLoop(ready chan<- bool) {
	runtime.LockOSThread()

	hInst, _, _ := pGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString(mainClassName)
	title, _ := syscall.UTF16PtrFromString(mainTitle)
	wndProcCB = syscall.NewCallback(uiWndProc)

	icon := loadAppIcon()
	wc := wndClassEx{
		LpfnWndProc:   wndProcCB,
		HInstance:     hInst,
		HIcon:         icon,
		HCursor:       loadArrowCursor(),
		HbrBackground: colorWindow,
		LpszClassName: className,
	}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	if r, _, err := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		logf("注册窗口类失败: %v", err)
		ready <- false
		return
	}

	width, height := uiWindowSize()
	sw, _, _ := pGetSystemMetrics.Call(0) // SM_CXSCREEN
	sh, _, _ := pGetSystemMetrics.Call(1) // SM_CYSCREEN
	x := (int32(sw) - int32(width)) / 2
	y := (int32(sh) - int32(height)) / 2

	style := uintptr(wsOverlapped | wsCaption | wsSysMenu | wsMinimize)
	hwnd, _, err := pCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(title)),
		style,
		uintptr(x), uintptr(y), uintptr(width), uintptr(height),
		0, 0, hInst, 0)
	if hwnd == 0 {
		logf("创建主窗口失败: %v", err)
		ready <- false
		return
	}
	uiHWND = hwnd
	buildControls(hwnd, hInst)
	uiTrayOK = addTrayIcon(hwnd, mainTitle)
	if !uiTrayOK {
		logf("托盘图标添加失败，最小化后只能从任务栏恢复")
	}
	pShowWindow.Call(hwnd, swShow)
	pSetForegroundWindow.Call(hwnd)
	ready <- true

	var m msg
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	close(uiDone)
}

func uiWindowSize() (int32, int32) {
	dpi := uiDPI()
	cw, ch := scale(620, dpi), scale(320, dpi)
	r := rect{0, 0, cw, ch}
	style := uintptr(wsOverlapped | wsCaption | wsSysMenu | wsMinimize)
	pAdjustWindowRect.Call(uintptr(unsafe.Pointer(&r)), style, 0)
	return r.Right - r.Left, r.Bottom - r.Top
}

func uiDPI() int32 {
	if pGetDpiForSystem.Find() == nil {
		if d, _, _ := pGetDpiForSystem.Call(); d >= 96 {
			return int32(d)
		}
	}
	return 96
}

func scale(v, dpi int32) int32 {
	return int32(int64(v) * int64(dpi) / 96)
}

func buildControls(hwnd, hInst uintptr) {
	dpi := uiDPI()
	titleFont := createUIFont(scale(22, dpi), 650)
	bodyFont := createUIFont(scale(14, dpi), 600)
	smallFont := createUIFont(scale(12, dpi), 400)
	hintFont := createUIFont(scale(11, dpi), 400)
	uiFonts = []uintptr{titleFont, bodyFont, smallFont, hintFont}

	margin := scale(28, dpi)
	w := scale(564, dpi)

	createControl(hwnd, hInst, "STATIC", "乐享同步",
		wsChild|wsVisible|ssLeft, margin, scale(22, dpi), w, scale(30, dpi), idTitle, titleFont)
	createControl(hwnd, hInst, "STATIC", "目录同步正在后台运行",
		wsChild|wsVisible|ssLeft, margin, scale(62, dpi), w, scale(22, dpi), idStatus, bodyFont)
	createControl(hwnd, hInst, "STATIC",
		fmt.Sprintf("正在监控 %d 个任务 · 关闭窗口可选择退出或最小化到后台", uiInfoVal.Jobs),
		wsChild|wsVisible|ssLeft, margin, scale(90, dpi), w, scale(20, dpi), idDetail, smallFont)

	createControl(hwnd, hInst, "STATIC", "配置文件："+uiInfoVal.ConfigPath,
		wsChild|wsVisible|ssLeft|ssPathEllipsis, margin, scale(132, dpi), w, scale(18, dpi), idConfig, hintFont)
	createControl(hwnd, hInst, "STATIC", "日志文件："+uiInfoVal.LogPath,
		wsChild|wsVisible|ssLeft|ssPathEllipsis, margin, scale(156, dpi), w, scale(18, dpi), idLog, hintFont)

	createControl(hwnd, hInst, "STATIC", "",
		wsChild|wsVisible|ssEtchedHorz, margin, scale(192, dpi), w, scale(1, dpi), 0, 0)

	createControl(hwnd, hInst, "BUTTON", "打开日志",
		wsChild|wsVisible|wsTabStop|bsPushButton, margin, scale(214, dpi), scale(110, dpi), scale(34, dpi), cmdOpenLog, smallFont)
	createControl(hwnd, hInst, "BUTTON", "最小化到后台",
		wsChild|wsVisible|wsTabStop|bsPushButton, margin+scale(122, dpi), scale(214, dpi), scale(140, dpi), scale(34, dpi), cmdHide, smallFont)
	createControl(hwnd, hInst, "BUTTON", "退出程序",
		wsChild|wsVisible|wsTabStop|bsPushButton, margin+scale(274, dpi), scale(214, dpi), scale(110, dpi), scale(34, dpi), cmdExit, smallFont)

	createControl(hwnd, hInst, "STATIC", "关闭窗口不会停止同步：选择最小化后可从任务栏通知区域恢复。",
		wsChild|wsVisible|ssLeft, margin, scale(266, dpi), w, scale(18, dpi), idHint, hintFont)
}

func createControl(parent, hInst uintptr, class, text string, style uint32, x, y, w, h int32, id uintptr, font uintptr) uintptr {
	cls, _ := syscall.UTF16PtrFromString(class)
	txt, _ := syscall.UTF16PtrFromString(text)
	hwnd, _, _ := pCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(cls)),
		uintptr(unsafe.Pointer(txt)),
		uintptr(style),
		uintptr(x), uintptr(y), uintptr(w), uintptr(h),
		parent, id, hInst, 0)
	if hwnd != 0 && font != 0 {
		pSendMessageW.Call(hwnd, wmSetFont, font, 1)
	}
	return hwnd
}

func createUIFont(height int32, weight uintptr) uintptr {
	face, _ := syscall.UTF16PtrFromString("Microsoft YaHei UI")
	h, _, _ := pCreateFontW.Call(
		uintptr(-height), 0, 0, 0,
		weight, 0, 0, 0,
		1, // DEFAULT_CHARSET
		0, 0, 0, 0,
		uintptr(unsafe.Pointer(face)))
	return h
}

func uiWndProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	switch message {
	case wmClose:
		askCloseChoice(hwnd)
		return 0
	case wmCommand:
		switch uint32(wParam & 0xFFFF) {
		case cmdOpenLog:
			openLogFile()
		case cmdHide:
			hideMainWindow(true)
		case cmdExit:
			if uiExit != nil {
				uiExit()
			}
		case cmdShow:
			showMainWindow()
		}
		return 0
	case wmTray:
		switch lParam {
		case wmLButtonDbl:
			showMainWindow()
		case wmRButtonUp, wmContextMenu:
			showTrayMenu(hwnd)
		}
		return 0
	case wmQuit:
		pDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		removeTrayIcon()
		for _, f := range uiFonts {
			if f != 0 {
				pDeleteObject.Call(f)
			}
		}
		pPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return r
}

func askCloseChoice(hwnd uintptr) {
	r := showMessageFor(hwnd, "乐享同步", "是否退出乐享同步？\r\n\r\n是：退出程序\r\n否：最小化到后台继续同步",
		mbYesNo|mbIconQuestion|mbDefButton2)
	if r == idYes {
		if uiExit != nil {
			uiExit()
		}
		return
	}
	hideMainWindow(true)
}

func showMainWindow() {
	if uiHWND == 0 {
		return
	}
	pShowWindow.Call(uiHWND, swRestore)
	pShowWindow.Call(uiHWND, swShow)
	pSetForegroundWindow.Call(uiHWND)
}

func hideMainWindow(userInitiated bool) {
	if uiHWND == 0 {
		return
	}
	if uiTrayOK {
		pShowWindow.Call(uiHWND, swHide)
	} else {
		// 托盘不可用时退化为最小化，仍能从任务栏恢复
		pShowWindow.Call(uiHWND, swMinimize)
	}
	if userInitiated {
		notifyBalloon("乐享同步", "已最小化到后台，双击任务栏通知区域的图标可恢复窗口。")
		logf("窗口已隐藏，程序继续在后台运行")
	}
}

func openLogFile() {
	if uiInfoVal.LogPath == "" {
		return
	}
	op, _ := syscall.UTF16PtrFromString("open")
	path, err := syscall.UTF16PtrFromString(uiInfoVal.LogPath)
	if err != nil {
		return
	}
	pShellExecuteW.Call(0,
		uintptr(unsafe.Pointer(op)),
		uintptr(unsafe.Pointer(path)),
		0, 0, swNormal)
}

func showTrayMenu(hwnd uintptr) {
	menu, _, _ := pCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer pDestroyMenu.Call(menu)

	appendMenu(menu, cmdShow, "显示主窗口")
	appendMenu(menu, cmdHide, "最小化到后台")
	appendMenu(menu, cmdOpenLog, "打开日志")
	pAppendMenuW.Call(menu, mfSeparator, 0, 0)
	appendMenu(menu, cmdExit, "退出程序")

	var pt point
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForegroundWindow.Call(hwnd)
	pTrackPopupMenu.Call(menu, tpmRightButton|tpmBottomAlign|tpmLeftAlign,
		uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	pPostMessageW.Call(hwnd, wmNull, 0, 0)
}

func appendMenu(menu uintptr, id uintptr, text string) {
	p, err := syscall.UTF16PtrFromString(text)
	if err != nil {
		return
	}
	pAppendMenuW.Call(menu, mfString, id, uintptr(unsafe.Pointer(p)))
}

func addTrayIcon(hwnd uintptr, tip string) bool {
	nid := notifyIconData{
		HWnd:             hwnd,
		UID:              1,
		UFlags:           nifMessage | nifIcon | nifTip,
		UCallbackMessage: wmTray,
		HIcon:            loadAppIcon(),
	}
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	copyUTF16(nid.SzTip[:], tip)

	uiMu.Lock()
	uiNID = nid
	uiMu.Unlock()

	r, _, err := pShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	if r == 0 {
		logf("Shell_NotifyIcon 添加失败: %v", err)
		return false
	}
	return true
}

func removeTrayIcon() {
	uiMu.Lock()
	nid := uiNID
	uiMu.Unlock()
	if nid.HWnd == 0 {
		return
	}
	pShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
}

func notifyBalloon(title, text string) {
	uiMu.Lock()
	nid := uiNID
	uiMu.Unlock()
	if nid.HWnd == 0 {
		return
	}
	nid.UFlags = nifInfo
	nid.UVersion = 10000
	copyUTF16(nid.SzInfoTitle[:], title)
	copyUTF16(nid.SzInfo[:], text)
	nid.DwInfoFlags = niifInfo
	pShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func copyUTF16(dst []uint16, s string) {
	src := syscall.StringToUTF16(s)
	n := copy(dst, src)
	if n < len(dst) {
		dst[n] = 0
	} else if len(dst) > 0 {
		dst[len(dst)-1] = 0
	}
}

func loadAppIcon() uintptr {
	h, _, _ := pLoadIconW.Call(0, idiApplication)
	return h
}

func loadArrowCursor() uintptr {
	h, _, _ := pLoadCursorW.Call(0, idcArrow)
	return h
}
