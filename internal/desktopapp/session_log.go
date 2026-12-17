package desktopapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/tinyrange/crumblecracker/internal/core/virgl"
	"github.com/tinyrange/crumblecracker/internal/core/vmruntime"
	"github.com/tinyrange/crumblecracker/internal/version"
)

// Each process owns a new, private log. The launcher may discard stderr and
// start another backend before the previous process finishes shutting down.
type sessionLog struct {
	file   *os.File
	logger *slog.Logger
	start  time.Time
}

func sessionLogDir() (string, error) {
	if override := os.Getenv("NEURODESK_CC_LOG_DIR"); override != "" {
		return filepath.Abs(override)
	}
	if runtime.GOOS == "linux" {
		if state := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(state) {
			return filepath.Join(state, "NeurodeskAppX", "logs"), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "linux":
		return filepath.Join(home, ".local", "state", "NeurodeskAppX", "logs"), nil
	case "darwin":
		return filepath.Join(home, "Library", "Logs", "NeurodeskAppX"), nil
	default:
		cache, err := os.UserCacheDir()
		return filepath.Join(cache, "NeurodeskAppX", "logs"), err
	}
}

var sessionLogName = regexp.MustCompile(`^ndappx-[0-9]{8}T[0-9]{6}Z-[0-9]+-[0-9]+\.log$`)

func openSessionLog() (*sessionLog, error) {
	dir, err := sessionLogDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	now := time.Now()
	pattern := fmt.Sprintf("ndappx-%s-%d-*.log", now.UTC().Format("20060102T150405Z"), os.Getpid())
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	// Limit retention to our own old log files. Never prune a user-selected
	// directory, which may contain files collected for a support request.
	if os.Getenv("NEURODESK_CC_LOG_DIR") == "" {
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !sessionLogName.MatchString(entry.Name()) {
				continue
			}
			if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > 14*24*time.Hour {
				_ = os.Remove(filepath.Join(dir, entry.Name()))
			}
		}
	}
	writer := &sessionLogWriter{file: file, start: now, remaining: 8 << 20}
	return &sessionLog{file: file, logger: slog.New(slog.NewJSONHandler(writer, nil)), start: now}, nil
}

// The slog handler serializes writes. Write each record immediately so a
// crashed backend leaves a usable file, with no partial records at the limit.
type sessionLogWriter struct {
	file      *os.File
	start     time.Time
	remaining int
}

func (w *sessionLogWriter) Write(data []byte) (int, error) {
	if w.remaining < 0 {
		return len(data), nil
	}
	// Reserve enough room for the last diagnostic even when a record
	// would fill the file exactly.
	if len(data)+160 > w.remaining {
		w.remaining = -1
		_, err := fmt.Fprintf(w.file, `{"time":%q,"msg":"log_size_limit","elapsed_ms":%d}`+"\n", time.Now().UTC().Format(time.RFC3339Nano), time.Since(w.start).Milliseconds())
		return len(data), err
	}
	w.remaining -= len(data)
	n, err := w.file.Write(data)
	if err != nil {
		w.remaining = -1
		fmt.Fprintln(os.Stderr, "NeurodeskAppX: cannot write session log:", err)
	}
	return n, err
}

func startSessionLog(headless, vnc, customCache bool) *sessionLog {
	l, err := openSessionLog()
	if err != nil {
		fmt.Fprintln(os.Stderr, "NeurodeskAppX: cannot create session log:", err)
		return nil
	}
	fmt.Fprintln(os.Stderr, "NeurodeskAppX: session log:", l.file.Name())
	l.event("process_start", "pid", os.Getpid(), "build", version.Current(), "headless", headless, "vnc", vnc,
		"custom_cache", customCache, "host_cpus", runtime.NumCPU(), "host_memory_mib", hostMemoryMB())
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/ebitengine/purego" || dep.Path == "github.com/tinyrange/gowin" {
				l.event("graphics_dependency", "module", dep.Path, "version", dep.Version)
			}
		}
		for _, setting := range info.Settings {
			if setting.Key == "CGO_ENABLED" {
				l.event("build_options", "cgo_enabled", setting.Value == "1")
			}
		}
	}
	if runtime.GOOS == "linux" {
		kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
		nodes, _ := filepath.Glob("/dev/dri/renderD[0-9]*")
		l.event("linux_host", "kernel", strings.TrimSpace(string(kernel)), "render_nodes", len(nodes),
			"wayland", os.Getenv("WAYLAND_DISPLAY") != "", "x11", os.Getenv("DISPLAY") != "")
	}
	return l
}

func (l *sessionLog) close(err error) {
	if l == nil {
		return
	}
	l.event("process_exit", "success", err == nil, "cause", logCause(err))
	_ = l.file.Close()
}

func (l *sessionLog) event(name string, fields ...any) {
	if l == nil {
		return
	}
	l.logger.Info(name, append(fields, "elapsed_ms", time.Since(l.start).Milliseconds())...)
}

// Runtime errors can include transcripts, environment values, URLs and tokens.
// Keep typed causes and system error numbers without serializing error strings.
func logCause(err error) any {
	if err == nil {
		return nil
	}
	fields := map[string]any{"type": fmt.Sprintf("%T", err)}
	var errno syscall.Errno
	var pathErr *os.PathError
	var exit guestSetupExitError
	var driver *virgl.ContextError
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		fields["json_error_offset"] = syntax.Offset
	}
	if errors.As(err, &driver) {
		detail := driver.Error()
		if node := os.Getenv("VMSH_VIRGL_RENDER_NODE"); node != "" {
			detail = strings.ReplaceAll(detail, node, "<render node>")
		}
		fields["driver_error"] = detail[:min(len(detail), 4096)]
	}
	if vmruntime.HasFatalBootText(err.Error()) {
		fields["guest_fatal_marker"] = true
	}
	if errors.As(err, &errno) {
		fields["errno"] = int(errno)
		fields["reason"] = errno.Error()
	}
	if errors.As(err, &pathErr) {
		fields["file_operation"] = pathErr.Op
	}
	if errors.As(err, &exit) {
		fields["exit_code"] = int(exit)
		fields["code"], _ = exit.diagnostic()
	} else if errors.Is(err, virgl.ErrRendererInit) {
		fields["code"] = rendererFailure(err).Code
	} else if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		fields["reason"] = "end_of_stream"
	} else if e := asHeadlessError(err, "unknown"); e.Code != "unknown" {
		fields["code"] = e.Code
	}
	return fields
}

func probeAppRenderer(log *sessionLog) error {
	start := time.Now()
	log.event("gpu_probe_start", "render_node_override", os.Getenv("VMSH_VIRGL_RENDER_NODE") != "")
	renderer, err := virgl.ProbeHostRendererInfo()
	if err != nil {
		log.event("gpu_probe_failed", "duration_ms", time.Since(start).Milliseconds(), "code", rendererFailure(err).Code,
			"cause", logCause(err))
	} else {
		log.event("gpu_probe_ready", "duration_ms", time.Since(start).Milliseconds(), "opengl", renderer)
	}
	return err
}
