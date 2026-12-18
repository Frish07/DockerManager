package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxUpload = 64 << 20
	maxFiles  = 4000
)

var (
	envKey   = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	safeName = regexp.MustCompile(`^[\pL\pN][\pL\pN ._-]{0,59}$`)
)

type project struct {
	Name       string
	Entrypoint string
	Env        string
	Port       string
}

func (p *project) validate() error {
	p.Name = strings.TrimSpace(p.Name)
	p.Entrypoint = strings.TrimSpace(p.Entrypoint)
	p.Env = strings.ReplaceAll(p.Env, "\r\n", "\n")
	p.Port = strings.TrimSpace(p.Port)
	if !safeName.MatchString(p.Name) {
		return errors.New("введите имя до 60 символов: буквы, цифры, пробелы, точки, дефисы и подчёркивания")
	}
	if len(p.Env) > 16<<10 || strings.ContainsAny(p.Env, "\r\x00") {
		return errors.New("недопустимые переменные окружения")
	}
	for i, line := range strings.Split(p.Env, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		key, _, ok := strings.Cut(line, "=")
		if !ok || !envKey.MatchString(key) {
			return fmt.Errorf("строка %d: ожидается ИМЯ=значение", i+1)
		}
	}

	if p.Port != "" {
		port, err := strconv.Atoi(p.Port)
		if err != nil || port < 1 || port > 65535 {
			return errors.New("укажите номер порта от 1 до 65535")
		}
		p.Port = strconv.Itoa(port)
	}
	return nil
}

func readUpload(w http.ResponseWriter, r *http.Request, dir string) (project, error) {
	var p project
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		return p, fmt.Errorf("не удалось прочитать загрузку (лимит 64 МБ): %w", err)
	}
	defer r.MultipartForm.RemoveAll()

	p = project{
		Name:       r.FormValue("name"),
		Entrypoint: r.FormValue("entrypoint"),
		Env:        r.FormValue("env"),
		Port:       r.FormValue("port"),
	}

	files, paths := r.MultipartForm.File["files"], r.MultipartForm.Value["paths"]
	if len(files) == 0 || len(files) > maxFiles || len(files) != len(paths) {
		return p, errors.New("загрузите от 1 до 4000 файлов проекта")
	}
	if len(files) == 1 && strings.EqualFold(path.Ext(paths[0]), ".zip") {
		file, err := files[0].Open()
		if err != nil {
			return p, err
		}
		defer file.Close()
		z, err := zip.NewReader(file, files[0].Size)
		if err != nil {
			return p, fmt.Errorf("не удалось открыть ZIP: %w", err)
		}
		if err := extractZIP(z, dir); err != nil {
			return p, err
		}
		return p, nil
	}

	remaining := int64(maxUpload)
	for i, file := range files {
		err := saveFile(dir, paths[i], &remaining, func() (io.ReadCloser, error) { return file.Open() })
		if err != nil {
			return p, err
		}
	}
	return p, nil
}

func extractZIP(z *zip.Reader, dir string) error {
	if len(z.File) > maxFiles {
		return errors.New("в ZIP больше 4000 записей")
	}
	remaining := int64(maxUpload)
	for _, f := range z.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if !f.Mode().IsRegular() {
			return fmt.Errorf("в ZIP есть специальный файл: %s", f.Name)
		}
		if err := saveFile(dir, f.Name, &remaining, f.Open); err != nil {
			return err
		}
	}
	return nil
}

func validPath(name string) bool {
	return name != "." && len(name) <= 1024 && !strings.ContainsAny(name, "\\:\x00\r\n") &&
		filepath.IsLocal(filepath.FromSlash(name)) && path.Clean(name) == name
}

func skipProjectEntry(name string) bool {
	switch strings.ToLower(name) {
	case ".git", "node_modules", "__macosx", ".ds_store", "__pycache__", ".venv", ".env":
		return true
	}
	return false
}

func saveFile(dir, name string, remaining *int64, open func() (io.ReadCloser, error)) error {
	if !validPath(name) {
		return fmt.Errorf("недопустимый путь: %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if skipProjectEntry(part) {
			return nil
		}
	}
	dst := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	in, err := open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return fmt.Errorf("не удалось сохранить %q: %w", name, err)
	}
	n, writeErr := io.Copy(out, io.LimitReader(in, *remaining+1))
	closeErr := out.Close()
	if writeErr != nil {
		return writeErr
	}
	*remaining -= n
	if *remaining < 0 {
		return errors.New("распакованные файлы превышают 64 МБ")
	}
	return closeErr
}

func projectRoot(dir string) (string, error) {
	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return "", err
		}
		if len(entries) != 1 || !entries[0].IsDir() {
			return dir, nil
		}
		dir = filepath.Join(dir, entries[0].Name())
	}
}

func dockerfile(root, entrypoint string) (string, error) {
	exists := func(name string) bool {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(name)))
		return err == nil && info.Mode().IsRegular()
	}
	if exists("Dockerfile") {
		if entrypoint != "" {
			return "", errors.New("для проекта с Dockerfile задайте команду запуска в самом Dockerfile")
		}
		return "", nil
	}
	if entrypoint != "" && (!validPath(entrypoint) || !exists(entrypoint)) {
		return "", errors.New("точка входа должна указывать на файл внутри проекта")
	}
	if entrypoint == "" && !exists("package.json") && !exists("go.mod") &&
		!exists("main.py") && !exists("bot.py") && !exists("app.py") &&
		!exists("index.js") && !exists("main.go") {
		entries, err := os.ReadDir(root)
		if err != nil {
			return "", err
		}
		for _, file := range entries {
			switch path.Ext(file.Name()) {
			case ".py", ".js", ".mjs", ".cjs", ".go":
				if file.Type().IsRegular() {
					if entrypoint != "" {
						return "", errors.New("найдено несколько скриптов, укажите точку входа")
					}
					entrypoint = file.Name()
				}
			}
		}
	}

	var base, setup string
	var command []string
	switch {
	case strings.HasSuffix(entrypoint, ".py"), entrypoint == "" &&
		(exists("main.py") || exists("bot.py") || exists("app.py")):
		base = "python:3.13-slim"
		if entrypoint == "" {
			for _, name := range []string{"main.py", "bot.py", "app.py"} {
				if exists(name) {
					entrypoint = name
					break
				}
			}
		}
		if exists("requirements.txt") {
			setup = "RUN pip install --no-cache-dir -r requirements.txt\n"
		}
		command = []string{"python", "-u", "--", "./" + entrypoint}
	case strings.HasSuffix(entrypoint, ".js"), strings.HasSuffix(entrypoint, ".mjs"),
		strings.HasSuffix(entrypoint, ".cjs"), entrypoint == "" && (exists("package.json") || exists("index.js")):
		base = "node:22-bookworm-slim"
		if exists("package-lock.json") || exists("npm-shrinkwrap.json") {
			setup = "RUN npm ci\n"
		} else if exists("package.json") {
			setup = "RUN npm install\n"
		}
		command = []string{"node", "--", "./" + entrypoint}
		if entrypoint == "" {
			command = []string{"node", "index.js"}
			if exists("package.json") {
				data, err := os.ReadFile(filepath.Join(root, "package.json"))
				if err != nil {
					return "", err
				}
				var pkg struct {
					Main    string
					Scripts map[string]string
				}
				if err := json.Unmarshal(data, &pkg); err != nil {
					return "", fmt.Errorf("не удалось прочитать package.json: %w", err)
				}
				switch {
				case pkg.Scripts["start"] != "":
					command = []string{"npm", "start"}
				case validPath(pkg.Main) && exists(pkg.Main):
					command = []string{"node", "--", "./" + pkg.Main}
				case exists("index.js"):
					// Keep the default command.
				case exists("server.js"):
					command = []string{"node", "server.js"}
				default:
					return "", errors.New("добавьте scripts.start в package.json или укажите точку входа")
				}
			}
		}
	case strings.HasSuffix(entrypoint, ".go"), entrypoint == "" && (exists("go.mod") || exists("main.go")):
		target := "."
		if entrypoint != "" {
			target = "./" + entrypoint
		} else if !exists("go.mod") {
			target = "./main.go"
		}
		args, err := json.Marshal([]string{"go", "build", "-o", "/usr/local/bin/app", target})
		if err != nil {
			return "", err
		}
		return "FROM golang:1.25-alpine AS build\nWORKDIR /app\nCOPY . .\n" +
			"ENV CGO_ENABLED=0\nRUN " + string(args) + "\n" +
			"FROM alpine:3.22\nWORKDIR /app\nCOPY --from=build /app/ /app/\n" +
			"COPY --from=build /usr/local/bin/app /usr/local/bin/app\n" +
			"CMD [\"/usr/local/bin/app\"]\n", nil
	default:
		return "", errors.New("укажите точку входа .py, .js, .mjs, .cjs или .go либо загрузите Dockerfile")
	}

	cmd, err := json.Marshal(command)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("FROM %s\nWORKDIR /app\nCOPY . .\n%sCMD %s\n", base, setup, cmd), nil
}
