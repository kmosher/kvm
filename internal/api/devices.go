// Device-file helpers used by the API handlers. All of these run inside
// the "app" subprocess of jetkvm_app, which is root and can write to the
// HID/serial/configfs paths even though the "native" subprocess also
// holds them open — kernel HID gadget and configfs accept concurrent
// writers; serial writes interleave at the byte level but are protected
// here by a process-local mutex to avoid corrupting power commands.

package api

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// StorageMount and StorageUnmount are wired in from package kvm at
// startup (see cmd/jetkvm_app/main.go). We avoid importing kvm here
// directly because kvm imports this package.
var (
	StorageMount   func(filename, mode string) error
	StorageUnmount func() error
)

const (
	hidKeyboardDev = "/dev/hidg0"
	powerSerialDev = "/dev/ttyS3"

	massStorageLUN     = "/sys/kernel/config/usb_gadget/jetkvm/functions/mass_storage.usb0/lun.0/file"
	massStorageCDROM   = "/sys/kernel/config/usb_gadget/jetkvm/functions/mass_storage.usb0/lun.0/cdrom"
	imagesDir          = "/userdata/jetkvm/images"
	snapshotPath       = "/userdata/jetkvm/snapshots/latest.jpg"
	snapshotTmpPattern = "latest.jpg"
)

// serialMu serializes writes to /dev/ttyS3 so concurrent power commands
// don't interleave their bytes mid-string.
var serialMu sync.Mutex

// ---------- HID keyboard --------------------------------------------------

// HIDReport is the 8-byte USB HID keyboard report: [mod, reserved, k0..k5].
type HIDReport struct {
	Modifier byte
	Keys     [6]byte
}

func writeHIDReport(r HIDReport) error {
	buf := []byte{r.Modifier, 0, r.Keys[0], r.Keys[1], r.Keys[2], r.Keys[3], r.Keys[4], r.Keys[5]}
	f, err := os.OpenFile(hidKeyboardDev, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", hidKeyboardDev, err)
	}
	defer f.Close()
	if _, err := f.Write(buf); err != nil {
		return fmt.Errorf("write hidg0: %w", err)
	}
	return nil
}

// tapKey sends a press then release for one keycode + modifier combo.
// The press-release pair is fast enough that BIOSes / boot menus register
// it as a single tap.
func tapKey(key byte, modifier byte) error {
	if err := writeHIDReport(HIDReport{Modifier: modifier, Keys: [6]byte{key}}); err != nil {
		return err
	}
	// Brief hold so receivers detect the keypress. 20ms is well above the
	// USB HID polling interval (1ms) but well below human perception.
	time.Sleep(20 * time.Millisecond)
	return writeHIDReport(HIDReport{})
}

// ---------- Power (DC extension via /dev/ttyS3) ---------------------------

// PowerAction is one of the values accepted by POST /api/v1/power.
type PowerAction string

const (
	PowerOn    PowerAction = "on"
	PowerOff   PowerAction = "off"
	PowerReset PowerAction = "reset"
)

func sendPowerCommand(action PowerAction) error {
	var cmds []string
	switch action {
	case PowerOn:
		cmds = []string{"PWR_ON\n"}
	case PowerOff:
		cmds = []string{"PWR_OFF\n"}
	case PowerReset:
		// Off-wait-on. 5s matches the dc-extension-firmware's expectation
		// for a clean restart cycle on most ATX-style PSUs.
		cmds = []string{"PWR_OFF\n", "__SLEEP__", "PWR_ON\n"}
	default:
		return fmt.Errorf("unknown power action: %s", action)
	}

	serialMu.Lock()
	defer serialMu.Unlock()

	for _, c := range cmds {
		if c == "__SLEEP__" {
			// Release the mutex during the wait so other callers (state
			// queries etc.) aren't blocked for 5s.
			serialMu.Unlock()
			time.Sleep(5 * time.Second)
			serialMu.Lock()
			continue
		}
		f, err := os.OpenFile(powerSerialDev, os.O_WRONLY, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", powerSerialDev, err)
		}
		_, err = f.WriteString(c)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("write %s: %w", powerSerialDev, err)
		}
	}
	return nil
}

// ---------- Mass storage (configfs) ---------------------------------------

func readMountedImage() (string, error) {
	b, err := os.ReadFile(massStorageLUN)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(b), "\x00\n "), nil
}

func readCDROMMode() (bool, error) {
	b, err := os.ReadFile(massStorageCDROM)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(b)) == "1", nil
}

// mountImage hands off to the kvm-package wrapper that runs the full
// storage transition: set CDROM mode (rebinding the gadget + recovering
// HID handles when the mode actually changes) and then perform the
// eject-first + double-set image swap. Naively writing the LUN file once
// from here (the previous implementation) left the host without a
// re-enumeration so BIOS never saw the new media.
func mountImage(filename string, mode string) error {
	full := filepath.Join(imagesDir, filename)
	if _, err := os.Stat(full); err != nil {
		return fmt.Errorf("image not staged: %w", err)
	}
	if StorageMount == nil {
		return errors.New("storage mount not wired (StorageMount nil)")
	}
	return StorageMount(filename, mode)
}

func unmountImage() error {
	if StorageUnmount == nil {
		return errors.New("storage unmount not wired (StorageUnmount nil)")
	}
	return StorageUnmount()
}

func listImages() ([]string, error) {
	entries, err := os.ReadDir(imagesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []string{}, nil
		}
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// ---------- Snapshot (signal native subprocess + read file) ---------------

var nativeTitleRE = regexp.MustCompile(`^jetkvm: \[native`)

// findNativePID scans /proc for the JetKVM native subprocess. We can't
// import a "native pid" from the app subcomponent's state because the
// supervisor forks both as siblings; the cheapest reliable identifier is
// the gspt-set proc title, exposed via /proc/<pid>/cmdline.
func findNativePID() (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err != nil {
			continue
		}
		// gspt rewrites the argv buffer; bytes after the new title may be
		// NULs left from the original argv0. ReplaceAll → trim → match.
		s := strings.ReplaceAll(string(cmdline), "\x00", " ")
		if nativeTitleRE.MatchString(s) {
			return pid, nil
		}
	}
	return 0, errors.New("native subprocess not found")
}

// triggerSnapshot signals the native subprocess and waits up to `timeout`
// for /userdata/jetkvm/snapshots/latest.jpg to be replaced. Returns the
// fresh JPEG bytes and the timestamp of the new file.
func triggerSnapshot(timeout time.Duration) ([]byte, time.Time, error) {
	pid, err := findNativePID()
	if err != nil {
		return nil, time.Time{}, err
	}

	// Record the existing file mtime (if any) so we can detect when the
	// native subprocess actually writes a new one. Avoids returning a
	// stale image if the previous snapshot is still on disk.
	var beforeMtime time.Time
	if st, err := os.Stat(snapshotPath); err == nil {
		beforeMtime = st.ModTime()
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("find pid %d: %w", pid, err)
	}
	// FindProcess on Linux never fails for a valid integer; the real
	// failure is delivered by Signal if the pid is gone.
	if err := proc.Signal(usrSignal()); err != nil {
		return nil, time.Time{}, fmt.Errorf("signal pid %d: %w", pid, err)
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		st, err := os.Stat(snapshotPath)
		if err != nil {
			continue
		}
		if !st.ModTime().After(beforeMtime) {
			continue
		}
		data, err := os.ReadFile(snapshotPath)
		if err != nil {
			return nil, time.Time{}, err
		}
		return data, st.ModTime(), nil
	}
	// Most likely cause of timeout: no V4L2 frame arrived during the
	// window, i.e. the HDMI input has no active signal. Distinguishing
	// that from a JPEG-channel failure would need IPC to the native
	// subprocess; for now the user-actionable hint is good enough.
	return nil, time.Time{}, fmt.Errorf(
		"snapshot timeout after %s — most likely no HDMI signal (host off, suspended, or cable loose); "+
			"check `GET /api/v1/state` for the latest reported video state", timeout)
}

// ---------- video state (read from /sys, /proc) ---------------------------

// readVideoStreamState peeks at the native subprocess's proc title for
// the streaming summary (set via gspt when the encoder is producing
// frames). It's a string format like:
//     jetkvm: [native+video{active,1920x1080,60.0fps}] connected
// We just parse the {...} block.
func readVideoStreamState() map[string]any {
	out := map[string]any{
		"ready": false,
	}
	pid, err := findNativePID()
	if err != nil {
		return out
	}
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return out
	}
	s := strings.ReplaceAll(string(cmdline), "\x00", " ")
	// Find the {...} payload.
	open := strings.Index(s, "{")
	close := strings.Index(s, "}")
	if open < 0 || close < 0 || close <= open {
		return out
	}
	parts := strings.Split(s[open+1:close], ",")
	if len(parts) >= 1 {
		out["streaming"] = parts[0]
		out["ready"] = parts[0] == "active"
	}
	if len(parts) >= 2 {
		dims := strings.SplitN(parts[1], "x", 2)
		if len(dims) == 2 {
			if w, err := strconv.Atoi(dims[0]); err == nil {
				out["width"] = w
			}
			if h, err := strconv.Atoi(dims[1]); err == nil {
				out["height"] = h
			}
		}
	}
	if len(parts) >= 3 {
		fps := strings.TrimSuffix(parts[2], "fps")
		if f, err := strconv.ParseFloat(fps, 64); err == nil {
			out["fps"] = f
		}
	}
	return out
}

// readUptimeSeconds parses /proc/uptime's first field.
func readUptimeSeconds() float64 {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) < 1 {
		return 0
	}
	f, _ := strconv.ParseFloat(fields[0], 64)
	return f
}

// runHelper is a small wrapper for /bin/sh -c invocations that need to
// happen on the device but aren't worth special-casing. Currently unused
// here but kept as scaffolding for any future endpoints that need it.
func runHelper(cmd string) ([]byte, error) {
	c := exec.Command("/bin/sh", "-c", cmd)
	return c.CombinedOutput()
}
