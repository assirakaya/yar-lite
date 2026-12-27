package player

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// MPV manages a lightweight audio-only mpv subprocess via its Unix IPC socket.
type MPV struct {
	mu       sync.Mutex
	cmd      *exec.Cmd
	sockPath string
	volume   int
	paused   bool
	playing  bool
	onExit   func(error)
}

// NewMPV creates a new mpv controller with an initial volume (0..130).
func NewMPV(initialVolume int) *MPV {
	if initialVolume < 0 || initialVolume > 130 {
		initialVolume = 80
	}
	return &MPV{volume: initialVolume}
}

// SetOnExit registers a callback fired if the active mpv process exits unexpectedly.
func (m *MPV) SetOnExit(fn func(error)) {
	m.mu.Lock()
	m.onExit = fn
	m.mu.Unlock()
}

// Play stops any current playback and starts streaming streamURL via mpv.
func (m *MPV) Play(streamURL, mediaTitle string) error {
	m.Stop()

	mpvBin, err := exec.LookPath("mpv")
	if err != nil {
		return fmt.Errorf("mpv bulunamadı (lütfen mpv kurun): %w", err)
	}

	sockPath := filepath.Join(os.TempDir(), fmt.Sprintf("yar-lite-mpv-%d-%d.sock", os.Getpid(), time.Now().UnixNano()))

	m.mu.Lock()
	vol := m.volume
	m.mu.Unlock()

	args := []string{
		"--no-video",
		"--no-terminal",
		"--really-quiet",
		"--no-ytdl",
		"--cache=yes",
		"--demuxer-max-bytes=2MiB",
		"--demuxer-max-back-bytes=1MiB",
		fmt.Sprintf("--volume=%d", vol),
		"--input-ipc-server=" + sockPath,
	}
	if mediaTitle != "" {
		args = append(args, "--force-media-title="+mediaTitle)
	}
	args = append(args, streamURL)

	cmd := exec.Command(mpvBin, args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("mpv başlatılamadı: %w", err)
	}

	m.mu.Lock()
	m.cmd = cmd
	m.sockPath = sockPath
	m.paused = false
	m.playing = true
	m.mu.Unlock()

	go func(c *exec.Cmd, sp string) {
		waitErr := c.Wait()
		_ = os.Remove(sp)

		m.mu.Lock()
		isCurrent := m.cmd == c
		var cb func(error)
		if isCurrent {
			m.cmd = nil
			m.sockPath = ""
			m.playing = false
			m.paused = false
			cb = m.onExit
		}
		m.mu.Unlock()

		if isCurrent && cb != nil {
			cb(waitErr)
		}
	}(cmd, sockPath)

	return nil
}

// Stop terminates the running mpv process cleanly.
func (m *MPV) Stop() {
	m.mu.Lock()
	cmd := m.cmd
	sp := m.sockPath
	m.cmd = nil
	m.sockPath = ""
	m.playing = false
	m.paused = false
	m.mu.Unlock()

	if sp != "" {
		_ = sendIPC(sp, map[string]any{"command": []any{"quit"}})
	}
	if cmd != nil && cmd.Process != nil {
		done := make(chan struct{})
		go func() {
			_, _ = cmd.Process.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(400 * time.Millisecond):
			_ = cmd.Process.Kill()
		}
	}
	if sp != "" {
		_ = os.Remove(sp)
	}
}

// TogglePause toggles pause state over mpv IPC.
func (m *MPV) TogglePause() (bool, error) {
	m.mu.Lock()
	sp := m.sockPath
	playing := m.playing
	nextPaused := !m.paused
	m.mu.Unlock()

	if !playing || sp == "" {
		return false, fmt.Errorf("aktif yayın yok")
	}
	if err := sendIPC(sp, map[string]any{"command": []any{"set_property", "pause", nextPaused}}); err != nil {
		return false, err
	}

	m.mu.Lock()
	m.paused = nextPaused
	m.mu.Unlock()
	return nextPaused, nil
}

// SetVolume sets volume to an exact percentage (clamped 0..130).
func (m *MPV) SetVolume(target int) int {
	m.mu.Lock()
	if target < 0 {
		target = 0
	}
	if target > 130 {
		target = 130
	}
	m.volume = target
	sp := m.sockPath
	playing := m.playing
	m.mu.Unlock()

	if playing && sp != "" {
		_ = sendIPC(sp, map[string]any{"command": []any{"set_property", "volume", target}})
	}
	return target
}

// ChangeVolume adjusts volume by delta (clamped 0..130).
func (m *MPV) ChangeVolume(delta int) int {
	return m.SetVolume(m.Volume() + delta)
}

// Volume returns the current volume percentage.
func (m *MPV) Volume() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.volume
}

// State returns whether playback is active and whether it is paused.
func (m *MPV) State() (playing bool, paused bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.playing, m.paused
}

func sendIPC(sockPath string, payload map[string]any) error {
	conn, err := net.DialTimeout("unix", sockPath, 300*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(400 * time.Millisecond))

	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = conn.Write(data)
	return err
}
