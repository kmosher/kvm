package native

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/erikdubbelboer/gspt"
	"github.com/rs/zerolog"
)

// Native Process
// stdout - exchange messages with the parent process
// stderr - logging and error messages

var (
	procPrefix    string = "jetkvm: [native]"
	lastProcTitle string
)

const (
	DebugModeFile = "/userdata/jetkvm/.native-debug-mode"
)

func setProcTitle(status string) {
	lastProcTitle = status
	if status != "" {
		status = " " + status
	}
	title := fmt.Sprintf("%s%s", procPrefix, status)
	gspt.SetProcTitle(title)
}

func monitorCrashSignal(ctx context.Context, logger *zerolog.Logger, nativeInstance NativeInterface) {
	logger.Info().Msg("DEBUG mode: will crash the process on SIGHUP signal")

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGHUP)

	for {
		select {
		case sig := <-sigChan:
			logger.Info().Str("signal", sig.String()).Msg("received termination signal")
			nativeInstance.DoNotUseThisIsForCrashTestingOnly()
		case <-ctx.Done():
			logger.Info().Msg("context done, stopping monitor process")
			return
		}
	}
}

func updateProcessTitle(state *VideoState) {
	if state == nil {
		procPrefix = "jetkvm: [native]"
	} else {
		var status string
		if state.Streaming == VideoStreamingStatusInactive {
			status = "inactive"
		} else if !state.Ready {
			status = "not ready"
		} else if state.Error != "" {
			status = state.Error
		} else {
			status = fmt.Sprintf("%s,%dx%d,%.1ffps", state.Streaming.String(), state.Width, state.Height, state.FramePerSecond)
		}
		procPrefix = fmt.Sprintf("jetkvm: [native+video{%s}]", status)
	}
	setProcTitle(lastProcTitle)
}

// RunNativeProcess runs the native process mode
func RunNativeProcess(binaryName string) {
	appCtx, appCtxCancel := context.WithCancel(context.Background())
	defer appCtxCancel()

	logger := nativeLogger.With().Int("pid", os.Getpid()).Logger()
	setProcTitle("starting")

	// Parse native options
	var proxyOptions nativeProxyOptions
	if err := env.Parse(&proxyOptions); err != nil {
		logger.Fatal().Err(err).Msg("failed to parse native proxy options")
	}

	// Connect to video stream socket
	conn, err := net.Dial("unix", proxyOptions.VideoStreamUnixSocket)
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to connect to video stream socket")
	}
	logger.Info().Str("videoStreamSocketPath", proxyOptions.VideoStreamUnixSocket).Msg("connected to video stream socket")

	nativeOptions := proxyOptions.toNativeOptions()
	nativeOptions.OnVideoFrameReceived = func(frame []byte, duration time.Duration) {
		// Write 4-byte frame length prefix, then frame data
		var frameSizeBuffer [4]byte
		binary.LittleEndian.PutUint32(frameSizeBuffer[:], uint32(len(frame)))

		if _, err := conn.Write(frameSizeBuffer[:]); err != nil {
			logger.Fatal().Err(err).Msg("failed to write frame size to video stream socket")
		}
		if _, err := conn.Write(frame); err != nil {
			logger.Fatal().Err(err).Msg("failed to write frame to video stream socket")
		}
	}
	nativeOptions.OnVideoStateChange = func(state VideoState) {
		updateProcessTitle(&state)
	}

	// Create native instance
	nativeInstance := NewNative(*nativeOptions)
	gspt.SetProcTitle("jetkvm: [native] initializing")

	// Start native instance
	if err := nativeInstance.Start(); err != nil {
		logger.Fatal().Err(err).Msg("failed to start native instance")
	}

	grpcLogger := logger.With().Str("socketPath", fmt.Sprintf("@%v", proxyOptions.CtrlUnixSocket)).Logger()
	setProcTitle("starting gRPC server")
	// Create gRPC server
	grpcServer := NewGRPCServer(nativeInstance, &grpcLogger)

	logger.Info().Msg("starting gRPC server")
	// Start gRPC server
	server, lis, err := StartGRPCServer(grpcServer, fmt.Sprintf("@%v", proxyOptions.CtrlUnixSocket), &logger)
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to start gRPC server")
	}
	setProcTitle("ready")

	if _, err := os.Stat(DebugModeFile); err == nil {
		logger.Info().Msg("DEBUG mode: enabled")
		go monitorCrashSignal(appCtx, &logger, nativeInstance)
	}

	// SIGUSR1 → trigger a single JPEG snapshot via the parallel VENC
	// channel. Lets external tooling (ssh in, `kill -USR1 $(pidof ...)`)
	// grab a hardware-encoded JPEG of the current HDMI output without
	// going through the WebRTC video path.
	//
	// If the V4L2 capture loop is idle (no WebRTC subscribers, so
	// streaming_flag is false), kick it alive for this one shot: the
	// MJPEG channel piggybacks on the same per-frame dispatch as H.264,
	// so without the loop running no JPEG ever gets encoded. We start
	// video, arm the request, wait for the snapshot file to be replaced
	// (or 2s timeout for "no HDMI signal"), then stop the loop again.
	const snapshotPath = "/userdata/jetkvm/snapshots/latest.jpg"
	go func() {
		snapChan := make(chan os.Signal, 1)
		signal.Notify(snapChan, syscall.SIGUSR1)
		for {
			select {
			case <-snapChan:
				var beforeMtime time.Time
				if st, err := os.Stat(snapshotPath); err == nil {
					beforeMtime = st.ModTime()
				}

				kicked := false
				if nativeInstance.VideoGetStreamingStatus() != VideoStreamingStatusActive {
					if err := nativeInstance.VideoStart(); err != nil {
						logger.Warn().Err(err).Msg("snapshot: VideoStart for one-shot failed")
						continue
					}
					kicked = true
				}

				// After a kick the JPEG VENC channel (initialized inside
				// the streaming thread, video.c:513) may not be ready yet —
				// retry briefly so we don't race the channel init.
				var armErr error
				armRetries := 1
				if kicked {
					armRetries = 20
				}
				for i := 0; i < armRetries; i++ {
					armErr = nativeInstance.VideoRequestSnapshot()
					if armErr == nil {
						break
					}
					if i < armRetries-1 {
						time.Sleep(50 * time.Millisecond)
					}
				}
				if armErr != nil {
					logger.Warn().Err(armErr).Msg("snapshot request failed")
				} else {
					logger.Info().Bool("kicked", kicked).Msg("snapshot armed for next frame")
				}

				if kicked {
					deadline := time.Now().Add(2 * time.Second)
					for time.Now().Before(deadline) {
						time.Sleep(50 * time.Millisecond)
						st, err := os.Stat(snapshotPath)
						if err == nil && st.ModTime().After(beforeMtime) {
							break
						}
					}
					if err := nativeInstance.VideoStop(); err != nil {
						logger.Warn().Err(err).Msg("snapshot: VideoStop after one-shot failed")
					}
				}
			case <-appCtx.Done():
				return
			}
		}
	}()

	// Signal that we're ready by writing handshake message to stdout (for parent to read)
	// Stdout.Write is used to avoid buffering the message
	_, err = os.Stdout.Write([]byte(proxyOptions.HandshakeMessage + "\n"))
	if err != nil {
		logger.Fatal().Err(err).Msg("failed to write handshake message to stdout")
	}

	// Set up signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)

	// Wait for signal
	sig := <-sigChan
	logger.Info().
		Str("signal", sig.String()).
		Msg("received termination signal")

	// Graceful shutdown might stuck forever,
	// we will use Stop() instead to force quit the gRPC server,
	// we can implement a graceful shutdown with a timeout in the future if needed
	server.Stop()
	lis.Close()

	logger.Info().Msg("native process exiting")
}
