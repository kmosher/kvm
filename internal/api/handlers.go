package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---------- GET /api/v1/health, /version ---------------------------------

func (s *Server) handleGetHealth(w http.ResponseWriter, r *http.Request) {
	// Healthy = API is responding (trivially true if we got here) and the
	// native subprocess is alive. We don't require streaming because the
	// host may be powered off — that's a valid steady state.
	nativeAlive := false
	if _, err := findNativePID(); err == nil {
		nativeAlive = true
	}
	status := http.StatusOK
	if !nativeAlive {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{
		"ok":            nativeAlive,
		"native_alive":  nativeAlive,
		"api_uptime_s":  time.Since(s.startedAt).Seconds(),
	})
}

func (s *Server) handleGetVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"app_version": s.cfg.Version,
		"api_version": "v1",
	})
}

// ---------- GET /api/v1/state --------------------------------------------

func (s *Server) handleGetState(w http.ResponseWriter, r *http.Request) {
	mounted, _ := readMountedImage()
	cdrom, _ := readCDROMMode()

	mount := map[string]any{"cdrom": cdrom}
	if mounted != "" {
		mount["filename"] = filepath.Base(mounted)
		mount["path"] = mounted
	}

	state := map[string]any{
		"video":    readVideoStreamState(),
		"mount":    mount,
		"uptime_s": readUptimeSeconds(),
	}
	writeJSON(w, http.StatusOK, state)
}

// ---------- POST /api/v1/snapshot ----------------------------------------

// snapshotTimeout is generous enough to absorb a few V4L2 frames plus the
// hardware JPEG encode + atomic rename. ~1.5s should be plenty even when
// the host is at 30fps. Allow callers to override via the `timeout_ms`
// query param.
const defaultSnapshotTimeoutMs = 1500

func (s *Server) handlePostSnapshot(w http.ResponseWriter, r *http.Request) {
	timeout := time.Duration(defaultSnapshotTimeoutMs) * time.Millisecond
	if v := r.URL.Query().Get("timeout_ms"); v != "" {
		var ms int
		if _, err := fmt.Sscanf(v, "%d", &ms); err == nil && ms > 0 && ms < 10000 {
			timeout = time.Duration(ms) * time.Millisecond
		}
	}

	// Pre-flight: surface the most useful failure mode (no video signal)
	// with a clear error instead of waiting out the timeout. The native
	// subprocess won't produce a JPEG if V4L2 isn't delivering frames.
	if vs := readVideoStreamState(); vs != nil {
		if ready, _ := vs["ready"].(bool); !ready {
			writeError(w, http.StatusServiceUnavailable,
				"no video signal — HDMI input not active (check `GET /api/v1/state` for details)")
			return
		}
	}

	data, mtime, err := triggerSnapshot(timeout)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.Header().Set("Last-Modified", mtime.UTC().Format(http.TimeFormat))
	w.Header().Set("X-Snapshot-Bytes", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// ---------- POST /api/v1/key ---------------------------------------------

type keyRequest struct {
	Key       string   `json:"key"`
	Modifiers []string `json:"modifiers,omitempty"`
}

func (s *Server) handlePostKey(w http.ResponseWriter, r *http.Request) {
	var req keyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	code, ok := lookupKey(req.Key)
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown key: %q", req.Key))
		return
	}
	mod, unknown := lookupModifiers(req.Modifiers)
	if len(unknown) > 0 {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown modifiers: %v", unknown))
		return
	}
	if err := tapKey(code, mod); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeNoContent(w)
}

// ---------- POST /api/v1/key-sequence ------------------------------------

type keySequenceRequest struct {
	Steps   []keyRequest `json:"steps"`
	DelayMs int          `json:"delay_ms,omitempty"`
}

func (s *Server) handlePostKeySequence(w http.ResponseWriter, r *http.Request) {
	var req keySequenceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if len(req.Steps) == 0 {
		writeError(w, http.StatusBadRequest, "steps cannot be empty")
		return
	}
	delay := 50 * time.Millisecond
	if req.DelayMs > 0 {
		delay = time.Duration(req.DelayMs) * time.Millisecond
	}

	// Validate the whole sequence before sending any keystrokes, so a
	// typo in step 5 doesn't leave the host with steps 1-4 already typed.
	type resolved struct{ code, mod byte }
	plan := make([]resolved, 0, len(req.Steps))
	for i, step := range req.Steps {
		c, ok := lookupKey(step.Key)
		if !ok {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("step %d: unknown key %q", i, step.Key))
			return
		}
		m, unknown := lookupModifiers(step.Modifiers)
		if len(unknown) > 0 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("step %d: unknown modifiers %v", i, unknown))
			return
		}
		plan = append(plan, resolved{code: c, mod: m})
	}

	for i, p := range plan {
		if i > 0 {
			time.Sleep(delay)
		}
		if err := tapKey(p.code, p.mod); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("step %d: %v", i, err))
			return
		}
	}
	writeNoContent(w)
}

// ---------- POST /api/v1/text --------------------------------------------

type textRequest struct {
	Text    string `json:"text"`
	DelayMs int    `json:"delay_ms,omitempty"`
}

func (s *Server) handlePostText(w http.ResponseWriter, r *http.Request) {
	var req textRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if req.Text == "" {
		writeError(w, http.StatusBadRequest, "text cannot be empty")
		return
	}
	delay := 15 * time.Millisecond
	if req.DelayMs > 0 {
		delay = time.Duration(req.DelayMs) * time.Millisecond
	}

	// Validate first.
	type charPlan struct {
		code  byte
		shift bool
	}
	plan := make([]charPlan, 0, len(req.Text))
	for i, r := range req.Text {
		key, shift, ok := asciiToHID(r)
		if !ok {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("character %d (%q) not typeable on US keyboard", i, r))
			return
		}
		plan = append(plan, charPlan{code: key, shift: shift})
	}

	for i, p := range plan {
		if i > 0 {
			time.Sleep(delay)
		}
		var mod byte
		if p.shift {
			mod = modifierBits["shift"]
		}
		if err := tapKey(p.code, mod); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeNoContent(w)
}

// ---------- GET / POST /api/v1/power -------------------------------------

func (s *Server) handleGetPower(w http.ResponseWriter, r *http.Request) {
	// Live voltage/current/state come from the dc-power extension firmware
	// over /dev/ttyS3 — the native subprocess holds the read side, so
	// exposing them here would need IPC (gRPC) or a status file. Until
	// that lands, report only what we know with confidence.
	_, serialErr := os.Stat(powerSerialDev)
	writeJSON(w, http.StatusOK, map[string]any{
		"serial_dev":   powerSerialDev,
		"serial_ready": serialErr == nil,
		"live_metrics": false,
		"comment":      "voltage/current/state require IPC to the native subprocess; not implemented yet",
	})
}

type powerRequest struct {
	Action string `json:"action"`
}

func (s *Server) handlePostPower(w http.ResponseWriter, r *http.Request) {
	var req powerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if req.Action == "" {
		writeError(w, http.StatusBadRequest, "action required (on|off|reset)")
		return
	}
	if err := sendPowerCommand(PowerAction(strings.ToLower(req.Action))); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeNoContent(w)
}

// ---------- Images and mount ---------------------------------------------

func (s *Server) handleGetImages(w http.ResponseWriter, r *http.Request) {
	names, err := listImages()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, names)
}

// handlePostImages accepts EITHER:
//   - multipart/form-data with a "file" field (browser-style upload)
//   - application/octet-stream raw body with ?filename=foo.iso (curl-style)
//
// Streaming the body to disk avoids buffering the whole ISO in RAM.
func (s *Server) handlePostImages(w http.ResponseWriter, r *http.Request) {
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("mkdir images: %v", err))
		return
	}

	var (
		dst      string
		src      io.Reader
		closer   io.Closer
		filename string
	)

	ct := r.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(ct, "multipart/form-data"):
		// 16 MiB before spilling to tempfile inside MultipartReader.
		f, header, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("expected 'file' form field: %v", err))
			return
		}
		filename = filepath.Base(header.Filename)
		src = f
		closer = f
	default:
		filename = r.URL.Query().Get("filename")
		if filename == "" {
			writeError(w, http.StatusBadRequest, "?filename=... required for raw body upload")
			return
		}
		filename = filepath.Base(filename)
		src = r.Body
		closer = r.Body
	}

	if filename == "" || strings.ContainsAny(filename, "/\x00") {
		writeError(w, http.StatusBadRequest, "invalid filename")
		return
	}
	dst = filepath.Join(imagesDir, filename)

	// Stream to a sibling tmp then atomic-rename — same fs so no EXDEV.
	tmp := dst + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("create %s: %v", tmp, err))
		return
	}
	written, copyErr := io.Copy(out, src)
	_ = closer.Close()
	closeErr := out.Close()

	if copyErr != nil {
		_ = os.Remove(tmp)
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("write: %v", copyErr))
		return
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("close: %v", closeErr))
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("rename: %v", err))
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"filename": filename, "bytes": written})
}

func (s *Server) handleDeleteImage(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.PathValue("name"))
	if name == "" || name == "." || strings.ContainsAny(name, "/\x00") {
		writeError(w, http.StatusBadRequest, "invalid filename")
		return
	}
	if err := os.Remove(filepath.Join(imagesDir, name)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "no such image")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeNoContent(w)
}

type mountRequest struct {
	Filename string `json:"filename"`
	Mode     string `json:"mode,omitempty"` // "cdrom" (default) or "disk"
}

func (s *Server) handlePostMount(w http.ResponseWriter, r *http.Request) {
	var req mountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if req.Filename == "" {
		writeError(w, http.StatusBadRequest, "filename required")
		return
	}
	if req.Mode == "" {
		req.Mode = "cdrom"
	}
	if err := mountImage(filepath.Base(req.Filename), req.Mode); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeNoContent(w)
}

func (s *Server) handlePostUnmount(w http.ResponseWriter, r *http.Request) {
	if err := unmountImage(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeNoContent(w)
}
