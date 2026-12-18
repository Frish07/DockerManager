package main

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	idName = 100 + iota
	idEntry
	idPort
	idEnv
	idPick
	idDeploy
	idList
	idRefresh
	idStart
	idStop
	idRestart
	idDelete
	idLogs
	idConsole
	idOutput
	idCommand
	idExec
	idSelection
	idDocker
	idNotice
	labelBuild
	labelName
	labelEntry
	labelPort
	labelEnv
	labelDrop
	labelApps
)

const (
	lbAddString    = 0x0180
	lbSetCurSel    = 0x0186
	lbGetCurSel    = 0x0188
	lbResetContent = 0x0184
	esAutoHScroll  = 0x0080
	esMultiline    = 0x0004
	esAutoVScroll  = 0x0040
)

type desktop struct {
	window, instance, font                               uintptr
	controls                                             map[int]uintptr
	manager                                              *manager
	ctx                                                  context.Context
	updates                                              chan func()
	files                                                []string
	apps                                                 []app
	selected, listKey                                    string
	pendingSelection                                     string
	lastRefresh                                          time.Time
	fetching, dockerReady, deploying, console, executing bool
	acting                                               string
	output                                               *tailBuffer
	rendered, logKey                                     string
	stopLogs                                             context.CancelFunc
}

func init() {
	runDesktop = startDesktop
	configureDockerProcess = func(cmd *exec.Cmd) {
		const createNoWindow = 0x08000000
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	}
}

func startDesktop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	d := &desktop{
		ctx:      ctx,
		controls: make(map[int]uintptr),
		manager:  &manager{jobs: make(map[string]*buildJob)},
		updates:  make(chan func(), 16),
	}
	d.instance, _, _ = kernel32.NewProc("GetModuleHandleW").Call(0)
	cursor, _, _ := user32.NewProc("LoadCursorW").Call(0, 32512)
	icon, _, _ := user32.NewProc("LoadIconW").Call(0, 32512)
	class := winClass{
		WndProc:  syscall.NewCallback(d.windowProc),
		Instance: d.instance,
		Icon:     icon, SmallIcon: icon, Cursor: cursor,
		Background: 16, // COLOR_BTNFACE + 1
		Name:       winText(windowClass),
	}
	class.Size = uint32(unsafe.Sizeof(class))
	registered, _, err := user32.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(&class)))
	if registered == 0 {
		message(0, "Не удалось зарегистрировать главное окно. "+err.Error(), 0x10)
		return
	}
	const useDefault = 0x80000000
	const overlappedWindow = 0x00cf0000
	d.window, _, err = createWindow.Call(0x00010000, uintptr(unsafe.Pointer(class.Name)),
		uintptr(unsafe.Pointer(winText(windowTitle))), overlappedWindow, useDefault, useDefault,
		1040, 750, 0, 0, d.instance, 0)
	runtime.KeepAlive(&class)
	if d.window == 0 {
		message(0, "Не удалось открыть главное окно. "+err.Error(), 0x10)
		return
	}

	if err := d.addControls(); err != nil {
		message(d.window, err.Error(), 0x10)
		return
	}
	d.layout()
	d.useOutput("Выберите приложение, чтобы увидеть его вывод.")
	d.renderButtons()
	shell32.NewProc("DragAcceptFiles").Call(d.window, 1)
	user32.NewProc("ShowWindow").Call(d.window, 1)
	user32.NewProc("SetTimer").Call(d.window, 1, 150, 0)
	d.refresh()

	getMessage := user32.NewProc("GetMessageW")
	isDialogMessage := user32.NewProc("IsDialogMessageW")
	translate := user32.NewProc("TranslateMessage")
	dispatch := user32.NewProc("DispatchMessageW")
	var msg winMessage
	for {
		result, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(result) <= 0 {
			return
		}
		if msg.Message == 0x0100 && msg.WParam == 0x0d && msg.Window == d.controls[idCommand] {
			d.execute()
			continue
		}
		dialog, _, _ := isDialogMessage.Call(d.window, uintptr(unsafe.Pointer(&msg)))
		if dialog == 0 {
			translate.Call(uintptr(unsafe.Pointer(&msg)))
			dispatch.Call(uintptr(unsafe.Pointer(&msg)))
		}
	}
}

func (d *desktop) windowProc(window uintptr, msg uint32, wparam, lparam uintptr) uintptr {
	switch msg {
	case wmGetMinMaxInfo:
		setMinimumWindowSize(lparam, point{850, 670})
		return 0
	case wmSize:
		if len(d.controls) != 0 {
			d.layout()
		}
		return 0
	case wmTimer:
		d.tick()
		return 0
	case wmDropFiles:
		files, err := droppedFiles(wparam)
		if err != nil {
			d.notice(err.Error())
		} else if !d.deploying {
			d.setFiles(files)
		}
		return 0
	case wmCommand:
		id, code := int(wparam&0xffff), wparam>>16
		if id == idList && code == 1 {
			d.choose(int(int32(windowsMessage(d.controls[idList], lbGetCurSel, 0, 0))))
		} else if code == 0 {
			d.click(id)
		}
		return 0
	case wmClose:
		d.manager.mu.Lock()
		building := d.deploying
		for _, job := range d.manager.jobs {
			building = building || job.State == "building"
		}
		d.manager.mu.Unlock()
		if building {
			message(window, "Дождитесь окончания сборки перед закрытием панели.", 0x40)
			return 0
		}
	case wmDestroy:
		user32.NewProc("KillTimer").Call(window, 1)
		user32.NewProc("PostQuitMessage").Call(0)
		return 0
	}
	result, _, _ := defWindow.Call(window, uintptr(msg), wparam, lparam)
	return result
}

func windowsMessage(window, msg, wparam, lparam uintptr) uintptr {
	result, _, _ := sendMessage.Call(window, msg, wparam, lparam)
	return result
}

func (d *desktop) addControls() error {
	const edit = wsTabStop | esAutoHScroll
	const multiline = wsTabStop | wsVScroll | esMultiline | esAutoVScroll
	specs := []struct {
		id          int
		kind, title string
		style, edge uintptr
	}{
		{labelBuild, "STATIC", "НОВОЕ ПРИЛОЖЕНИЕ", 0, 0},
		{labelName, "STATIC", "Название", 0, 0},
		{idName, "EDIT", "", edit, wsClientEdge},
		{labelEntry, "STATIC", "Точка входа (необязательно)", 0, 0},
		{idEntry, "EDIT", "", edit, wsClientEdge},
		{labelPort, "STATIC", "TCP-порт контейнера (необязательно)", 0, 0},
		{idPort, "EDIT", "", edit | 0x2000, wsClientEdge},
		{labelEnv, "STATIC", "Переменные окружения (ИМЯ=значение)", 0, 0},
		{idEnv, "EDIT", "", multiline, wsClientEdge},
		{labelDrop, "STATIC", "Перетащите файлы, папку или ZIP в окно", 0, 0},
		{idSelection, "STATIC", "Файлы не выбраны", 0x4000, 0},
		{idPick, "BUTTON", "Выбрать файлы", wsTabStop, 0},
		{idDeploy, "BUTTON", "Собрать и запустить", wsTabStop, 0},
		{labelApps, "STATIC", "ПРИЛОЖЕНИЯ", 0, 0},
		{idRefresh, "BUTTON", "Обновить", wsTabStop, 0},
		{idList, "LISTBOX", "", wsTabStop | wsVScroll | 1 | 0x0100, wsClientEdge},
		{idStart, "BUTTON", "Запустить", wsTabStop, 0},
		{idStop, "BUTTON", "Остановить", wsTabStop, 0},
		{idRestart, "BUTTON", "Перезапустить", wsTabStop, 0},
		{idDelete, "BUTTON", "Удалить", wsTabStop, 0},
		{idLogs, "BUTTON", "Логи", wsTabStop, 0},
		{idConsole, "BUTTON", "Консоль", wsTabStop, 0},
		{idOutput, "EDIT", "", multiline | 0x0800, wsClientEdge},
		{idCommand, "EDIT", "", edit, wsClientEdge},
		{idExec, "BUTTON", "Выполнить", wsTabStop, 0},
		{idDocker, "STATIC", "Проверяем Docker…", 0x4000, 0},
		{idNotice, "STATIC", "", 0, 0},
	}
	d.font, _, _ = gdi32.NewProc("GetStockObject").Call(17) // DEFAULT_GUI_FONT
	for _, c := range specs {
		h, _, err := createWindow.Call(c.edge, uintptr(unsafe.Pointer(winText(c.kind))),
			uintptr(unsafe.Pointer(winText(c.title))), wsChild|wsVisible|c.style,
			0, 0, 0, 0, d.window, uintptr(c.id), d.instance, 0)
		if h == 0 {
			return fmt.Errorf("не удалось создать элемент интерфейса %d: %w", c.id, err)
		}
		d.controls[c.id] = h
		windowsMessage(h, wmSetFont, d.font, 1)
	}
	for id, limit := range map[int]uintptr{idName: 60, idEntry: 1024, idPort: 5, idEnv: 16384, idCommand: 4000, idOutput: 131072} {
		windowsMessage(d.controls[id], 0x00c5, limit, 0) // EM_SETLIMITTEXT
	}
	sendMessage.Call(d.controls[idCommand], 0x1501, 0, uintptr(unsafe.Pointer(winText("Введите команду, например pwd")))) // EM_SETCUEBANNER
	return nil
}

func (d *desktop) layout() {
	var client winRect
	getClientRect.Call(d.window, uintptr(unsafe.Pointer(&client)))
	w, h := int(client.Right), int(client.Bottom)
	if w < 800 || h < 570 {
		return
	}
	const pad, leftWidth, gap = 18, 293, 18
	middle := pad + leftWidth + gap
	rightWidth := w - middle - pad
	place := func(id, x, y, width, height int) {
		moveWindow.Call(d.controls[id], uintptr(x), uintptr(y), uintptr(width), uintptr(height), 1)
	}
	place(labelBuild, pad, 18, leftWidth, 24)
	place(labelName, pad, 55, leftWidth, 18)
	place(idName, pad, 76, leftWidth, 26)
	place(labelEntry, pad, 119, leftWidth, 18)
	place(idEntry, pad, 140, leftWidth, 26)
	place(labelPort, pad, 183, leftWidth, 18)
	place(idPort, pad, 204, leftWidth, 26)
	place(labelEnv, pad, 247, leftWidth, 18)
	place(idEnv, pad, 268, leftWidth, 101)
	place(labelDrop, pad, 395, leftWidth, 22)
	place(idSelection, pad, 422, leftWidth, 23)
	place(idPick, pad, 451, leftWidth, 30)
	place(idDeploy, pad, 492, leftWidth, 35)

	listHeight := min(190, h/4)
	place(labelApps, middle, 18, rightWidth-104, 24)
	place(idRefresh, w-pad-95, 14, 95, 29)
	place(idList, middle, 52, rightWidth, listHeight)
	y := 60 + listHeight
	for i, id := range []int{idStart, idStop, idRestart, idDelete} {
		width := (rightWidth - 18) / 4
		place(id, middle+i*(width+6), y, width, 29)
	}
	y += 45
	place(idLogs, middle, y, 92, 28)
	place(idConsole, middle+98, y, 92, 28)
	place(idOutput, middle, y+34, rightWidth, h-y-118)
	place(idCommand, middle, h-76, rightWidth-101, 28)
	place(idExec, w-pad-95, h-76, 95, 28)
	place(idDocker, pad, h-36, leftWidth, 21)
	place(idNotice, middle, h-38, rightWidth, 36)
}

func (d *desktop) notice(text string) { showText(d.controls[idNotice], text) }

func (d *desktop) post(update func()) {
	select {
	case d.updates <- update:
	case <-d.ctx.Done():
	}
}

func (d *desktop) tick() {
	for {
		select {
		case update := <-d.updates:
			update()
		default:
			if time.Since(d.lastRefresh) >= 2*time.Second {
				d.refresh()
			}
			value := d.output.String()
			if value != d.rendered {
				d.rendered = value
				text := strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\n", "\r\n")
				showText(d.controls[idOutput], text)
				end, _, _ := getTextLength.Call(d.controls[idOutput])
				windowsMessage(d.controls[idOutput], 0x00b1, end, end) // EM_SETSEL
				windowsMessage(d.controls[idOutput], 0x00b7, 0, 0)     // EM_SCROLLCARET
			}
			return
		}
	}
}

func (d *desktop) refresh() {
	if d.fetching {
		return
	}
	d.fetching = true
	d.lastRefresh = time.Now()
	go func() {
		apps, problem := d.manager.applications(d.ctx)
		d.post(func() {
			d.fetching = false
			wasReady := d.dockerReady
			d.dockerReady = problem == ""
			if d.dockerReady {
				showText(d.controls[idDocker], "Docker подключён")
				if !wasReady {
					d.notice("")
				}
			} else {
				showText(d.controls[idDocker], "Docker недоступен")
				d.notice(problem)
			}
			d.apps = apps
			d.renderApps()
		})
	}()
}

func appState(state string) string {
	switch state {
	case "building":
		return "Сборка"
	case "failed":
		return "Ошибка сборки"
	case "running":
		return "Работает"
	case "created", "exited":
		return "Остановлен"
	case "restarting":
		return "Перезапуск"
	case "paused":
		return "Приостановлен"
	}
	return state
}

func (d *desktop) current() app {
	for _, a := range d.apps {
		if a.ID == d.selected {
			return a
		}
	}
	return app{}
}

func (d *desktop) choose(index int) {
	if index < 0 || index >= len(d.apps) {
		return
	}
	d.selected = d.apps[index].ID
	d.pendingSelection = ""
	d.console = false
	d.logKey = ""
	d.renderButtons()
	d.refreshOutput()
}

func (d *desktop) renderApps() {
	var key strings.Builder
	index := -1
	for i, a := range d.apps {
		fmt.Fprintf(&key, "%s\t%s\t%s\t%s\n", a.ID, a.Name, a.State, a.Ports)
		if a.ID == d.pendingSelection {
			d.pendingSelection = ""
			d.selected = a.ID
			d.console = false
		}
		if a.ID == d.selected {
			index = i
		}
	}
	list := d.controls[idList]
	if key.String() != d.listKey {
		d.listKey = key.String()
		windowsMessage(list, lbResetContent, 0, 0)
		for _, a := range d.apps {
			item := a.Name + "  ·  " + appState(a.State)
			if a.Ports != "" {
				item += "  ·  " + a.Ports
			}
			sendMessage.Call(list, lbAddString, 0, uintptr(unsafe.Pointer(winText(item))))
		}
	}
	if index >= 0 {
		windowsMessage(list, lbSetCurSel, uintptr(index), 0)
	} else if d.dockerReady && d.selected != "" {
		d.selected = ""
		d.console = false
	}
	d.renderButtons()
	d.refreshOutput()
}

func (d *desktop) renderButtons() {
	a := d.current()
	running := d.dockerReady && a.State == "running"
	actionReady := d.dockerReady && d.acting == ""
	setEnabled(d.controls[idPick], !d.deploying)
	setEnabled(d.controls[idDeploy], d.dockerReady && !d.deploying && len(d.files) != 0)
	setEnabled(d.controls[idStart], actionReady && (a.State == "exited" || a.State == "created"))
	setEnabled(d.controls[idStop], actionReady && (a.State == "running" || a.State == "restarting"))
	setEnabled(d.controls[idRestart], actionReady && a.State == "running")
	setEnabled(d.controls[idDelete], d.acting == "" && (a.State == "failed" || (d.dockerReady && a.ID != "" && a.State != "building")))
	setEnabled(d.controls[idLogs], a.ID != "" && d.console)
	setEnabled(d.controls[idConsole], running && !d.console)
	setEnabled(d.controls[idCommand], running && d.console)
	setEnabled(d.controls[idExec], running && d.console && !d.executing)
}

func (d *desktop) setFiles(files []string) {
	if len(files) == 0 {
		return
	}
	d.files = files
	title := filepath.Base(files[0])
	if len(files) > 1 {
		title = fmt.Sprintf("Выбрано файлов: %d", len(files))
	}
	showText(d.controls[idSelection], title)
	if textOf(d.controls[idName]) == "" && len(files) == 1 {
		name := strings.TrimSuffix(title, filepath.Ext(title))
		if safeName.MatchString(name) {
			showText(d.controls[idName], name)
		}
	}
	d.renderButtons()
}

func (d *desktop) click(id int) {
	switch id {
	case idPick:
		if !d.deploying {
			files, err := openFiles(d.window)
			if err != nil {
				d.notice(err.Error())
			} else {
				d.setFiles(files)
			}
		}
	case idDeploy:
		d.deploy()
	case idRefresh:
		d.refresh()
	case idStart, idStop, idRestart, idDelete:
		d.action(map[int]string{idStart: "start", idStop: "stop", idRestart: "restart", idDelete: "delete"}[id])
	case idLogs:
		d.console = false
		d.refreshOutput()
		d.renderButtons()
	case idConsole:
		if d.current().State == "running" && d.dockerReady {
			d.cancelLogs()
			d.console = true
			d.useOutput("Введите команду для запуска внутри контейнера.\n")
			d.renderButtons()
			user32.NewProc("SetFocus").Call(d.controls[idCommand])
		}
	case idExec:
		d.execute()
	}
}

func (d *desktop) deploy() {
	if !d.dockerReady || d.deploying || len(d.files) == 0 {
		return
	}
	p := project{
		Name: textOf(d.controls[idName]), Entrypoint: textOf(d.controls[idEntry]),
		Env: textOf(d.controls[idEnv]), Port: textOf(d.controls[idPort]),
	}
	files := d.files
	d.deploying = true
	d.notice("Подготавливаем файлы проекта…")
	d.renderButtons()
	go func() {
		id, err := d.manager.deployLocal(files, p)
		d.post(func() {
			d.deploying = false
			if err != nil {
				d.notice(err.Error())
			} else {
				d.notice("")
				d.pendingSelection = id
				d.files = nil
				showText(d.controls[idSelection], "Файлы не выбраны")
				for _, field := range []int{idName, idEntry, idEnv, idPort} {
					showText(d.controls[field], "")
				}
				d.refresh()
			}
			d.renderButtons()
		})
	}()
}

func (d *desktop) action(action string) {
	a := d.current()
	if a.ID == "" || d.acting != "" {
		return
	}
	if action == "delete" && message(d.window, "Удалить «"+a.Name+"»?", 0x24) != 6 {
		return
	}
	d.acting = a.ID
	d.renderButtons()
	go func() {
		ctx, cancel := context.WithTimeout(d.ctx, 35*time.Second)
		defer cancel()
		var warning string
		var err error
		if action == "delete" {
			warning, err = d.manager.deleteApp(ctx, a.ID)
		} else {
			var container string
			container, err = containerID(ctx, a.ID)
			if err == nil {
				_, err = dockerResult(ctx, action, container)
			}
		}
		d.post(func() {
			d.acting = ""
			if err != nil {
				d.notice(err.Error())
			} else {
				d.notice(warning)
				d.logKey = ""
				d.refresh()
			}
			d.renderButtons()
		})
	}()
}

func (d *desktop) useOutput(text string) *tailBuffer {
	d.output = &tailBuffer{}
	fmt.Fprint(d.output, text)
	return d.output
}

func (d *desktop) cancelLogs() {
	if d.stopLogs != nil {
		d.stopLogs()
		d.stopLogs = nil
	}
	d.logKey = ""
}

func (d *desktop) refreshOutput() {
	a := d.current()
	if d.console && a.State == "running" && d.dockerReady {
		return
	}
	if d.console {
		d.console = false
		d.renderButtons()
	}
	key := a.ID + "/" + a.State
	if a.State == "building" || a.State == "failed" {
		d.cancelLogs()
		d.useOutput(a.Build)
		return
	}
	if d.logKey == key {
		return
	}
	d.cancelLogs()
	d.logKey = key
	if a.ID == "" {
		d.useOutput("Выберите приложение, чтобы увидеть его вывод.")
		return
	}
	if !d.dockerReady {
		d.useOutput("Docker недоступен.")
		return
	}
	out := d.useOutput("")
	ctx, cancel := context.WithCancel(d.ctx)
	d.stopLogs = cancel
	go func() {
		inspect, stop := context.WithTimeout(ctx, 5*time.Second)
		container, err := containerID(inspect, a.ID)
		stop()
		if err == nil {
			err = dockerRun(ctx, out, "logs", "--timestamps", "--tail", "300", "--follow", container)
		}
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(out, "\nОшибка: %v\n", err)
		} else if ctx.Err() == nil && out.String() == "" {
			fmt.Fprintln(out, "Приложение пока ничего не записало в лог.")
		}
	}()
}

func (d *desktop) execute() {
	a := d.current()
	command := strings.TrimSpace(textOf(d.controls[idCommand]))
	if !d.console || !d.dockerReady || a.State != "running" || command == "" || d.executing {
		return
	}
	out := d.output
	fmt.Fprintf(out, "\n$ %s\n", command)
	showText(d.controls[idCommand], "")
	d.executing = true
	d.renderButtons()
	go func() {
		ctx, cancel := context.WithTimeout(d.ctx, 45*time.Second)
		defer cancel()
		container, err := containerID(ctx, a.ID)
		if err == nil {
			err = dockerRun(ctx, out, "exec", container, "/bin/sh", "-c", command)
		}
		if err != nil {
			fmt.Fprintf(out, "\nОшибка: %v\n", err)
		}
		d.post(func() {
			d.executing = false
			d.renderButtons()
		})
	}()
}
