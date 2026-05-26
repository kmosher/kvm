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

	// No pre-flight on the proc-title-derived `video.ready` flag: that's
	// event-driven from the native subprocess and can briefly lag the
	// real camera state (e.g. during HDMI re-negotiation). Just attempt
	// the snapshot; if no V4L2 frame lands inside `timeout`, the
	// triggerSnapshot timeout is the authoritative "no signal" answer.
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
//
// A sequence is a list of steps run in order. Each step is one of:
//   - key: tap a key (existing shape; optionally with modifiers)
//   - text: type a literal string
//   - sleep_ms: wait
// A key step may include a `repeat` sub-object to tap on a cadence until
// a screen-state condition fires or the deadline passes — the boot-menu
// catcher pattern. Backward-compatible: old payloads with bare key+mods
// per step still decode and run unchanged.

type repeatSpec struct {
	// IntervalMs between taps. Defaults to 100ms.
	IntervalMs int `json:"interval_ms,omitempty"`
	// MaxMs is the hard deadline for the repeat. Required.
	MaxMs int `json:"max_ms"`
	// Until is the stop condition. One of:
	//   "screen_change" — exit when a fresh snapshot's perceptual hash
	//     diverges from the start-of-step reference by more than
	//     change_threshold bits (default 12 out of 64).
	//   "screen_stable" — exit when consecutive snapshots stay within
	//     stable_threshold bits of each other for stable_window samples
	//     (default threshold 3, window 3).
	Until string `json:"until"`
	// Optional tuning knobs.
	ChangeThreshold int `json:"change_threshold,omitempty"`
	StableThreshold int `json:"stable_threshold,omitempty"`
	StableWindow    int `json:"stable_window,omitempty"`
}

type sequenceStep struct {
	Key       string      `json:"key,omitempty"`
	Modifiers []string    `json:"modifiers,omitempty"`
	Text      string      `json:"text,omitempty"`
	SleepMs   int         `json:"sleep_ms,omitempty"`
	Repeat    *repeatSpec `json:"repeat,omitempty"`
}

type keySequenceRequest struct {
	Steps   []sequenceStep `json:"steps"`
	DelayMs int            `json:"delay_ms,omitempty"`
}

// Step kinds (post-validation).
type stepKind int

const (
	stepKindKey stepKind = iota
	stepKindText
	stepKindSleep
	stepKindRepeat
)

type stepPlan struct {
	kind     stepKind
	code     byte // for key / repeat
	mod      byte // for key / repeat
	text     []charPlan
	sleep    time.Duration
	repeat   *repeatSpec
	stepIdx  int
}

type charPlan struct {
	code  byte
	shift bool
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

	// Validate the whole sequence up front so a typo in step 5 doesn't
	// leave the host with steps 1-4 already typed.
	plan := make([]stepPlan, 0, len(req.Steps))
	for i, step := range req.Steps {
		sp := stepPlan{stepIdx: i}
		// Classify by which field is set. Mutually exclusive.
		switch {
		case step.Text != "":
			if step.Key != "" || step.SleepMs != 0 || step.Repeat != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("step %d: text step must not set key/sleep_ms/repeat", i))
				return
			}
			sp.kind = stepKindText
			cp, err := planText(step.Text)
			if err != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("step %d: %v", i, err))
				return
			}
			sp.text = cp
		case step.SleepMs > 0:
			if step.Key != "" || step.Repeat != nil {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("step %d: sleep_ms step must not set key/repeat", i))
				return
			}
			sp.kind = stepKindSleep
			sp.sleep = time.Duration(step.SleepMs) * time.Millisecond
		case step.Key != "":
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
			sp.code = c
			sp.mod = m
			if step.Repeat != nil {
				if err := validateRepeat(step.Repeat); err != nil {
					writeError(w, http.StatusBadRequest, fmt.Sprintf("step %d: repeat: %v", i, err))
					return
				}
				sp.kind = stepKindRepeat
				sp.repeat = step.Repeat
			} else {
				sp.kind = stepKindKey
			}
		default:
			writeError(w, http.StatusBadRequest, fmt.Sprintf("step %d: must set one of key/text/sleep_ms", i))
			return
		}
		plan = append(plan, sp)
	}

	for i, p := range plan {
		if i > 0 && p.kind != stepKindSleep {
			time.Sleep(delay)
		}
		switch p.kind {
		case stepKindKey:
			if err := tapKey(p.code, p.mod); err != nil {
				writeError(w, http.StatusInternalServerError, fmt.Sprintf("step %d: %v", p.stepIdx, err))
				return
			}
		case stepKindText:
			for j, cp := range p.text {
				if j > 0 {
					time.Sleep(15 * time.Millisecond)
				}
				var mod byte
				if cp.shift {
					mod = modifierBits["shift"]
				}
				if err := tapKey(cp.code, mod); err != nil {
					writeError(w, http.StatusInternalServerError, fmt.Sprintf("step %d: %v", p.stepIdx, err))
					return
				}
			}
		case stepKindSleep:
			time.Sleep(p.sleep)
		case stepKindRepeat:
			if err := runRepeat(p.code, p.mod, p.repeat); err != nil {
				writeError(w, http.StatusInternalServerError, fmt.Sprintf("step %d: %v", p.stepIdx, err))
				return
			}
		}
	}
	writeNoContent(w)
}

// planText is the validation half of handlePostText, extracted so the
// sequence handler can pre-validate text steps too.
func planText(text string) ([]charPlan, error) {
	plan := make([]charPlan, 0, len(text))
	for i, r := range text {
		key, shift, ok := asciiToHID(r)
		if !ok {
			return nil, fmt.Errorf("character %d (%q) not typeable on US keyboard", i, r)
		}
		plan = append(plan, charPlan{code: key, shift: shift})
	}
	return plan, nil
}

func validateRepeat(rep *repeatSpec) error {
	if rep.MaxMs <= 0 {
		return fmt.Errorf("max_ms must be > 0")
	}
	switch rep.Until {
	case "screen_change", "screen_stable":
	default:
		return fmt.Errorf("until must be one of screen_change|screen_stable (got %q)", rep.Until)
	}
	return nil
}

// runRepeat taps `key+mod` on `interval_ms` cadence until either the
// until-condition fires or max_ms elapses. Returns nil on either exit
// path — a timeout is not an error, it's a "didn't see what we hoped
// for in time" outcome that callers may legitimately retry or give up on.
func runRepeat(key, mod byte, rep *repeatSpec) error {
	interval := 100 * time.Millisecond
	if rep.IntervalMs > 0 {
		interval = time.Duration(rep.IntervalMs) * time.Millisecond
	}
	deadline := time.Now().Add(time.Duration(rep.MaxMs) * time.Millisecond)

	changeThreshold := rep.ChangeThreshold
	if changeThreshold <= 0 {
		changeThreshold = 12
	}
	stableThreshold := rep.StableThreshold
	if stableThreshold <= 0 {
		stableThreshold = 3
	}
	stableWindow := rep.StableWindow
	if stableWindow <= 0 {
		stableWindow = 3
	}

	// Reference frame for screen_change; or initial sample for stable.
	ref, err := frameRefresh(1 * time.Second)
	if err != nil {
		// No usable frame — can't run a vision-conditional repeat.
		// Fall back to "just tap until deadline".
		return runRepeatNoVision(key, mod, interval, deadline)
	}

	stableCount := 0
	prev := ref

	for time.Now().Before(deadline) {
		if err := tapKey(key, mod); err != nil {
			return err
		}
		time.Sleep(interval)

		curr, ferr := frameRefresh(1 * time.Second)
		if ferr != nil {
			// Transient capture failure — keep tapping, try again next tick.
			continue
		}

		switch rep.Until {
		case "screen_change":
			if imageDistance(curr, ref) > changeThreshold {
				return nil
			}
		case "screen_stable":
			if imageDistance(curr, prev) <= stableThreshold {
				stableCount++
				if stableCount >= stableWindow {
					return nil
				}
			} else {
				stableCount = 0
			}
			prev = curr
		}
	}
	return nil
}

func runRepeatNoVision(key, mod byte, interval time.Duration, deadline time.Time) error {
	for time.Now().Before(deadline) {
		if err := tapKey(key, mod); err != nil {
			return err
		}
		time.Sleep(interval)
	}
	return nil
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

	plan, err := planText(req.Text)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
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
