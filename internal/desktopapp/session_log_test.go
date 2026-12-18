package desktopapp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

type loggedJupyterDriver struct{ *failingGPUDriver }

func (d *loggedJupyterDriver) Jupyter(string) *headlessJupyterResult {
	return &headlessJupyterResult{URL: "http://localhost/private-notebook", Token: "private-token"}
}

func TestSessionLogRecordsGPURecoveryWithoutCredentials(t *testing.T) {
	if !headlessGPUSupported() {
		t.Skip("GPU startup is unsupported on this platform")
	}
	t.Setenv("NEURODESK_CC_LOG_DIR", t.TempDir())
	log, err := openSessionLog()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.close(nil) })
	s, fake := testHeadlessServer(t)
	s.config.log = log
	s.defaults.Display.GPU = true
	s.images["img_test"] = headlessImage{ID: "img_test"}
	s.driver = &loggedJupyterDriver{&failingGPUDriver{headlessFake: fake, phase: "configuring_graphics",
		failure: fmt.Errorf("private-transcript: %w", guestSetupExitError(44))}}
	storage, _ := json.Marshal(filepath.Join(t.TempDir(), "private-storage"))
	body := fmt.Sprintf(`{"image_id":"img_test","env":{"KEY":"private-env"},"storage":{"host_path":%s}}`, storage)
	op := waitHeadlessOperation(t, s, testHeadlessRequest(s, "POST", "/v1/vms", body, ""))
	if op.State != "succeeded" || op.Result.(map[string]any)["jupyter"] == nil {
		t.Fatalf("boot failed: %+v", op)
	}
	// The parent can retrieve the diagnostic while the child is still running.
	data, err := os.ReadFile(log.file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(s.token)) || bytes.Contains(data, []byte("private-")) {
		t.Fatal("session log contains private request, error or response data")
	}
	var attempts []bool
	var failure, finished bool
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		switch record["msg"] {
		case "boot_attempt":
			attempts = append(attempts, record["gpu"].(bool))
		case "boot_failed":
			failure = record["vm_id"] == *op.Resource && record["phase"] == "configuring_graphics" &&
				record["code"] == "gpu_guest_render_node_missing" && record["exit_code"] == float64(44)
		case "operation_finished":
			finished = record["operation_id"] == op.ID && record["state"] == "succeeded" && record["duration_ms"] != nil
		}
	}
	if !failure || !finished || len(attempts) != 2 || !attempts[0] || attempts[1] {
		t.Fatalf("missing failure or retry records: failure=%t finished=%t attempts=%v", failure, finished, attempts)
	}
}

func TestSessionLogsAreSeparateAndPrivate(t *testing.T) {
	t.Setenv("NEURODESK_CC_LOG_DIR", filepath.Join(t.TempDir(), "logs"))
	paths := map[string]bool{}
	for range 2 {
		log, err := openSessionLog()
		if err != nil {
			t.Fatal(err)
		}
		log.close(&os.PathError{Op: "open", Path: "private-filename", Err: syscall.EACCES})
		path := log.file.Name()
		if paths[path] {
			t.Fatal("session reused a previous log")
		}
		paths[path] = true
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
			t.Fatal("session log is accessible to other users")
		}
		data, err := os.ReadFile(path)
		if err != nil || !json.Valid(data) || strings.Contains(string(data), "private-filename") || !strings.Contains(string(data), `"errno"`) {
			t.Fatalf("expected a system error without its path: %v", err)
		}
	}
}

func TestSessionLogLimitKeepsCompleteRecords(t *testing.T) {
	t.Setenv("NEURODESK_CC_LOG_DIR", t.TempDir())
	log, err := openSessionLog()
	if err != nil {
		t.Fatal(err)
	}
	log.event("first")
	log.event("oversize", "data", strings.Repeat("x", 8<<20))
	log.close(nil)
	data, err := os.ReadFile(log.file.Name())
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(data) > 8<<20 || len(lines) != 2 || !json.Valid(lines[0]) || !json.Valid(lines[1]) || !bytes.Contains(lines[1], []byte("log_size_limit")) {
		t.Fatalf("incomplete or unbounded log: %d bytes in %d lines", len(data), len(lines))
	}
}
