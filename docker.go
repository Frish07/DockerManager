package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const managedLabel = "io.dockermanager.managed"
const nameLabel = "io.dockermanager.name"

var validID = regexp.MustCompile(`^[a-f0-9]{24}$`)

type app struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Status string `json:"status,omitempty"`
	Ports  string `json:"ports,omitempty"`
	Build  string `json:"build,omitempty"`
}

type buildJob struct {
	app
	output tailBuffer
}

type tailBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	const limit = 64 << 10
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= limit {
		b.data = append(b.data[:0], p[len(p)-limit:]...)
	} else {
		overflow := len(b.data) + len(p) - limit
		if overflow > 0 {
			b.data = b.data[:copy(b.data, b.data[overflow:])]
		}
		b.data = append(b.data, p...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

type manager struct {
	mu   sync.Mutex
	jobs map[string]*buildJob
}

func containerName(id string) string { return "dm-" + id }
func imageName(id string) string     { return "dockermanager/app:" + id }

func docker(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func dockerRun(ctx context.Context, out io.Writer, args ...string) error {
	cmd := docker(ctx, args...)
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

func dockerResult(ctx context.Context, args ...string) ([]byte, error) {
	out, err := docker(ctx, args...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil, fmt.Errorf("Docker: %s (%w)", strings.TrimSpace(string(exit.Stderr)), err)
	}
	return out, err
}

func reply(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func fail(w http.ResponseWriter, status int, message string) {
	reply(w, status, map[string]string{"error": message})
}

func (m *manager) list(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	apps := make([]app, 0, len(m.jobs))
	pending := make(map[string]bool, len(m.jobs))
	for id, job := range m.jobs {
		snapshot := job.app
		snapshot.Build = job.output.String()
		apps = append(apps, snapshot)
		pending[id] = true
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	format := `{"Names":{{json .Names}},"Name":{{json (.Label "io.dockermanager.name")}},"State":{{json .State}},"Status":{{json .Status}},"Ports":{{json .Ports}}}`
	raw, err := dockerResult(ctx, "ps", "-a", "--filter", "label="+managedLabel+"=true", "--format", format)
	errorText := ""
	if err != nil {
		errorText = "Docker недоступен. " + err.Error()
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	for d.More() {
		var row struct{ Names, Name, State, Status, Ports string }
		if err := d.Decode(&row); err != nil {
			errorText = "Не удалось прочитать список контейнеров: " + err.Error()
			break
		}
		id, ok := strings.CutPrefix(row.Names, "dm-")
		if ok && validID.MatchString(id) && !pending[id] {
			apps = append(apps, app{ID: id, Name: row.Name, State: row.State, Status: row.Status, Ports: row.Ports})
		}
	}
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].Name == apps[j].Name {
			return apps[i].ID < apps[j].ID
		}
		return apps[i].Name < apps[j].Name
	})
	reply(w, http.StatusOK, map[string]any{"apps": apps, "dockerError": errorText})
}

func (m *manager) deploy(w http.ResponseWriter, r *http.Request) {
	// Limit body time independently of builds and log streams.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(2 * time.Minute))
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	_, err := dockerResult(ctx, "version", "--format", "{{.Server.Version}}")
	cancel()
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "Docker недоступен. "+err.Error())
		return
	}

	dir, err := os.MkdirTemp("", "dockermanager-")
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	queued := false
	defer func() {
		if !queued {
			_ = os.RemoveAll(dir)
		}
	}()
	source := filepath.Join(dir, "source")
	if err := os.Mkdir(source, 0700); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	p, err := readUpload(w, r, source)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if p.Port != "" {
		port, err := strconv.Atoi(p.Port)
		if err != nil || port < 1 || port > 65535 {
			fail(w, http.StatusBadRequest, "укажите номер порта от 1 до 65535")
			return
		}
		p.Port = strconv.Itoa(port)
	}

	root, err := projectRoot(source)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	generated, err := dockerfile(root, p.Entrypoint)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	file := filepath.Join(root, "Dockerfile")
	if generated != "" {
		file = filepath.Join(dir, "Dockerfile")
		if err := os.WriteFile(file, []byte(generated), 0600); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	var key [12]byte
	if _, err := rand.Read(key[:]); err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	id := hex.EncodeToString(key[:])
	job := &buildJob{app: app{ID: id, Name: p.Name, State: "building"}}
	m.mu.Lock()
	active := 0
	for _, j := range m.jobs {
		if j.State == "building" {
			active++
		}
	}
	if active >= 4 || len(m.jobs) >= 24 {
		m.mu.Unlock()
		fail(w, http.StatusConflict, "дождитесь сборки или удалите завершившиеся ошибкой задачи")
		return
	}
	m.jobs[id] = job
	m.mu.Unlock()
	queued = true
	go m.build(job, dir, root, file, p)
	reply(w, http.StatusAccepted, map[string]string{"id": id})
}

func (m *manager) build(job *buildJob, dir, root, file string, p project) {
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	id := job.ID
	out := &job.output
	fmt.Fprintln(out, "Сборка образа…")
	err := dockerRun(ctx, out, "build", "--progress=plain", "-f", file, "-t", imageName(id), root)
	if err == nil {
		fmt.Fprintln(out, "\nЗапуск контейнера…")
		args := []string{"run", "-d", "--init", "--restart", "unless-stopped",
			"--log-driver", "local", "--name", containerName(id),
			"--label", managedLabel + "=true", "--label", nameLabel + "=" + p.Name}
		if p.Env != "" {
			envFile := filepath.Join(dir, "runtime.env")
			err = os.WriteFile(envFile, []byte(p.Env+"\n"), 0600)
			args = append(args, "--env-file", envFile)
		}
		if p.Port != "" {
			args = append(args, "-p", "127.0.0.1::"+p.Port)
		}
		if err == nil {
			err = dockerRun(ctx, out, append(args, imageName(id))...)
		}
	}
	if err != nil {
		fmt.Fprintf(out, "\nОшибка: %v\n", err)
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = dockerResult(cleanup, "rm", "-f", containerName(id))
		_, _ = dockerResult(cleanup, "image", "rm", imageName(id))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		job.State = "failed"
	} else {
		delete(m.jobs, id)
	}
}

func (m *manager) resolve(w http.ResponseWriter, r *http.Request, ctx context.Context) string {
	id := r.PathValue("id")
	if !validID.MatchString(id) {
		fail(w, http.StatusNotFound, "контейнер не найден")
		return ""
	}
	format := `{{if eq (index .Config.Labels "io.dockermanager.managed") "true"}}{{.Id}}{{end}}`
	raw, err := dockerResult(ctx, "container", "inspect", "--format", format, containerName(id))
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return ""
	}
	if result := strings.TrimSpace(string(raw)); result != "" {
		return result
	}
	fail(w, http.StatusNotFound, "контейнер не найден")
	return ""
}

func (m *manager) remove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m.mu.Lock()
	if job := m.jobs[id]; job != nil {
		if job.State == "building" {
			m.mu.Unlock()
			fail(w, http.StatusConflict, "сборка ещё идёт")
			return
		}
		delete(m.jobs, id)
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	container := m.resolve(w, r, ctx)
	if container == "" {
		return
	}
	if _, err := dockerResult(ctx, "rm", "-f", container); err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	if _, err := dockerResult(ctx, "image", "rm", imageName(id)); err != nil {
		reply(w, http.StatusOK, map[string]string{"warning": "Контейнер удалён. Не удалось удалить образ. " + err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *manager) action(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	switch action {
	case "start", "stop", "restart":
		container := m.resolve(w, r, ctx)
		if container == "" {
			return
		}
		if _, err := dockerResult(ctx, action, container); err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case "exec":
		var input struct{ Command string }
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || strings.TrimSpace(input.Command) == "" ||
			strings.ContainsRune(input.Command, 0) {
			fail(w, http.StatusBadRequest, "введите команду")
			return
		}
		container := m.resolve(w, r, ctx)
		if container != "" {
			stream(w, ctx, "exec", container, "/bin/sh", "-c", input.Command)
		}
	default:
		fail(w, http.StatusNotFound, "неизвестное действие")
	}
}

func (m *manager) logs(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	container := m.resolve(w, r, ctx)
	if container != "" {
		stream(w, r.Context(), "logs", "--timestamps", "--tail", "300", "--follow", container)
	}
}

type streamWriter struct {
	w http.ResponseWriter
}

func (s streamWriter) Write(data []byte) (int, error) {
	controller := http.NewResponseController(s.w)
	_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
	n, err := s.w.Write(data)
	if err == nil {
		err = controller.Flush()
	}
	_ = controller.SetWriteDeadline(time.Time{})
	return n, err
}

func stream(w http.ResponseWriter, ctx context.Context, args ...string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	writer := streamWriter{w}
	if _, err := writer.Write(nil); err != nil {
		return
	}
	err := dockerRun(ctx, writer, args...)
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fmt.Fprintln(writer, "\nВремя ожидания команды истекло.")
		} else {
			fmt.Fprintf(writer, "\nDocker: %v\n", err)
		}
	}
}
