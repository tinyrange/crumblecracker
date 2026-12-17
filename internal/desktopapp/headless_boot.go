package desktopapp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"time"

	"github.com/tinyrange/crumblecracker/internal/core/virgl"
)

// The Neurodesk setup script reserves these statuses. Never forward arbitrary
// output from guest commands or VM transcripts to API clients or logs.
type guestSetupExitError int

func (e guestSetupExitError) diagnostic() (code, message string) {
	switch e {
	case 40:
		return "gpu_virgl_server_missing", "The guest image lacks virgl_test_server. Use a GPU-enabled image or disable acceleration."
	case 41:
		return "gpu_container_runtime_missing", "The guest image lacks an executable Neurodesktop container runtime."
	case 42:
		return "gpu_manifest_unavailable", "The guest cannot read /etc/neurodesktop/gpu-containers.tsv."
	case 43:
		return "gpu_binfmt_failed", "The guest could not register the x86-64 emulator."
	case 44:
		return "gpu_guest_render_node_missing", "The guest did not create /dev/dri/renderD128."
	case 45:
		return "gpu_render_group_failed", "The guest could not assign the render device to the render group."
	case 46:
		return "gpu_render_permissions_failed", "The guest could not enable group access to the render device."
	case 47:
		return "gpu_socket_cleanup_failed", "The guest could not remove old VirGL sockets."
	case 48:
		return "gpu_environment_reset_failed", "Guest systemd could not clear the previous graphics environment."
	case 49:
		return "gpu_environment_enable_failed", "Guest systemd could not enable Neurodesktop GPU acceleration."
	default:
		return "gpu_setup_failed", fmt.Sprintf("Guest graphics setup exited with status %d.", int(e))
	}
}

func (e guestSetupExitError) Error() string {
	_, message := e.diagnostic()
	return message
}

func rendererFailure(err error) *headlessError {
	switch {
	case errors.Is(err, virgl.ErrRenderNode):
		if errors.Is(err, os.ErrPermission) {
			return headlessFailure("gpu_host_render_node_denied", "The backend lacks permission to open the host DRM render node.")
		}
		return headlessFailure("gpu_host_render_node_unavailable", "The backend could not open a host DRM render node.")
	case errors.Is(err, virgl.ErrOpenGLProfile):
		return headlessFailure("gpu_opengl_unsupported", "The host OpenGL driver does not meet the VirGL requirements.")
	default:
		return headlessFailure("gpu_renderer_failed", "The backend could not initialize the host GPU renderer.")
	}
}

// Only a renderer failure or a completed graphics script with a nonzero
// status permits retry. A transport error during setup can mean the VM exited.
func bootFailure(err error, phase string, gpu bool) (failure *headlessError, retryGPU bool) {
	failure = asHeadlessError(err, "boot_failed")
	if failure.Code == "boot_failed" {
		var exit guestSetupExitError
		switch {
		case errors.Is(err, virgl.ErrRendererInit):
			failure = rendererFailure(err)
			retryGPU = true
		case phase == "configuring_graphics" && errors.As(err, &exit):
			failure = headlessFailure(exit.diagnostic())
			failure.Details["exit_code"] = int(exit)
			retryGPU = true
		case phase == "configuring_graphics":
			failure = headlessFailure("gpu_setup_command_failed", "The backend could not complete the guest graphics setup command.")
		case phase == "preparing_storage":
			failure = headlessFailure("storage_setup_failed", "The backend could not prepare VM storage or shared folders.")
		case phase == "connecting_cvmfs":
			failure = headlessFailure("cvmfs_connection_failed", "The backend could not connect to a CVMFS mirror.")
		case phase == "starting_jupyter":
			failure = headlessFailure("jupyter_start_failed", "The backend could not complete Jupyter startup.")
		default:
			failure = headlessFailure("boot_failed", "The VM failed to boot before guest setup.")
		}
	}
	// A driver can return an existing error. Attach per-attempt details to a copy.
	report := *failure
	report.Details = make(map[string]any)
	maps.Copy(report.Details, failure.Details)
	report.Details["phase"] = phase
	report.Details["gpu_acceleration"] = gpu
	return &report, retryGPU
}

func (s *headlessServer) startVM(ctx context.Context, vm *headlessVM, op *headlessOperation, autoGPU bool) (released bool, fallback *headlessError, err error) {
	req := vm.Config
	log := s.config.log
	log.event("vm_start", "operation_id", op.ID, "vm_id", vm.ID, "image_id", req.ImageID, "gpu_auto", autoGPU, "gpu_enabled", req.Display.GPU,
		"width", req.Display.Width, "height", req.Display.Height, "cpus", req.CPUs, "memory_mib", req.Memory, "home_mode", req.Home.Mode,
		"additional_shares", len(req.Shares), "network", req.Network.Enabled, "internet", req.Network.Internet, "cvmfs", req.CVMFS.Enabled,
		"cvmfs_auto", req.CVMFS.Mirror == "auto", "jupyter", req.Jupyter != nil, "timeout_s", req.BootTimeout)
	progress := s.phaseReporter(op)
	if autoGPU && !req.Display.GPU {
		fallback = s.gpuProbeErr
	}
	for attempt := 1; ; attempt++ {
		start := time.Now()
		log.event("boot_attempt", "vm_id", vm.ID, "attempt", attempt, "gpu", req.Display.GPU)
		progress("preparing_storage")
		err := s.driver.Start(ctx, vm.ID, req, progress)
		if err == nil {
			log.event("vm_running", "vm_id", vm.ID, "attempt", attempt, "gpu", req.Display.GPU, "duration_ms", time.Since(start).Milliseconds(), "fallback", fallback != nil)
			return false, fallback, nil
		}
		s.mu.Lock()
		phase := op.Phase
		s.mu.Unlock()
		failure, retryGPU := bootFailure(err, phase, req.Display.GPU)
		log.event("boot_failed", "vm_id", vm.ID, "attempt", attempt, "gpu", req.Display.GPU, "phase", phase, "duration_ms", time.Since(start).Milliseconds(),
			"code", failure.Code, "message", failure.Message, "cause", logCause(err), "exit_code", failure.Details["exit_code"])
		fmt.Fprintf(os.Stderr, "NeurodeskAppX: vm_start phase=%s gpu=%t code=%s: %s\n", phase, req.Display.GPU, failure.Code, failure.Message)
		if fallback != nil {
			failure.Details["gpu_fallback"] = fallback
		}

		// A failed graphics script can leave a running guest. Never reuse its
		// home, shares or forwarded ports until it has shut down.
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		cleanupStart := time.Now()
		log.event("boot_cleanup_start", "vm_id", vm.ID, "attempt", attempt)
		stopErr := s.driver.Stop(cleanup, vm.ID)
		cancel()
		log.event("boot_cleanup_finished", "vm_id", vm.ID, "attempt", attempt, "duration_ms", time.Since(cleanupStart).Milliseconds(), "cause", logCause(stopErr))
		if stopErr != nil {
			failure.Details["cleanup_error"] = asHeadlessError(stopErr, "shutdown_failed")
			return false, nil, failure
		}
		if !autoGPU || !req.Display.GPU || !retryGPU {
			return true, nil, failure
		}

		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			cancelled := asHeadlessError(err, "boot_failed")
			cancelled.Details["phase"] = "retrying_without_gpu"
			cancelled.Details["gpu_fallback"] = failure
			return true, nil, cancelled
		}
		fallback = failure
		req.Display.GPU = false
		vm.Config.Display.GPU = false
		s.mu.Unlock()
		log.event("retry_without_gpu", "vm_id", vm.ID, "code", failure.Code)
		fmt.Fprintln(os.Stderr, "NeurodeskAppX: retrying with software rendering")
	}
}
