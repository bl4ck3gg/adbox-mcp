package screen

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"adbox-mcp/internal/adb"
	"adbox-mcp/internal/embedded"
)

// Session manages one live scrcpy streaming instance for a device.
// Frame fanout and state use channels and atomics: no mutex touches the delivery path.
type Session struct {
	dev            *adb.Device
	serial         string
	scid           uint32
	remoteJar      string
	maxSize        int
	bitRate        int
	viewerPort     int
	enableVideoSrc bool
	enableAudioSrc bool
	onEnded        func(reason string)
	uhidOn         atomic.Bool
	audioActive    atomic.Bool
	audioConn      atomic.Pointer[net.Conn]
	firstFrame     chan struct{}
	frameOnce      sync.Once
	videoOn        atomic.Bool
	audioOn        atomic.Bool

	running atomic.Bool
	hub     *Hub

	controlConn   atomic.Pointer[net.Conn]
	lastClipboard atomic.Pointer[string]
	clipSeq       atomic.Uint64
}

var (
	upgrader = websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	scidCounter atomic.Uint32
)

// heartbeatFrame is the device-info message (tag 2) the page receives when there
// is no video to send. It carries nothing the page needs to act on; its only job
// is to prove the socket is still carrying bytes.
var heartbeatFrame = append([]byte{2}, []byte(`{"type":"hb"}`)...)

func init() {
	scidCounter.Store(0x12340000)
}

// Options are launch-time choices for the on-device server.
//
// These are not the same switches as SetVideoEnabled/SetAudioEnabled. Launching
// with Video=false allocates no encoder and opens no video socket at all; a
// stream that was never started cannot be turned on later. The runtime messages
// stop and resume an encoder that already exists. Both layers are useful: the
// first saves the expensive resource outright, the second toggles without a
// reconnect.
type Options struct {
	MaxSize    int
	BitRate    int
	ViewerPort int
	// Video and Audio are pointers so "not specified" stays distinguishable from
	// "explicitly false", which is what the MCP layer needs.
	Video *bool
	Audio *bool
}

func (o Options) videoEnabled() bool { return o.Video == nil || *o.Video }
func (o Options) audioEnabled() bool { return o.Audio == nil || *o.Audio }

func NewSession(dev *adb.Device, serial string, opts Options) *Session {
	maxSize := opts.MaxSize
	if maxSize <= 0 {
		maxSize = 1080
	}
	bitRate := opts.BitRate
	if bitRate <= 0 {
		bitRate = 4000000
	}
	scid := scidCounter.Add(1) & 0x7fffffff
	se := &Session{
		dev:            dev,
		serial:         serial,
		scid:           scid,
		remoteJar:      embedded.ScrcpyRemotePath,
		maxSize:        maxSize,
		bitRate:        bitRate,
		viewerPort:     opts.ViewerPort,
		enableVideoSrc: opts.videoEnabled(),
		enableAudioSrc: opts.audioEnabled(),
		hub:            newHub(),
	}
	se.videoOn.Store(opts.videoEnabled())
	se.audioOn.Store(opts.audioEnabled())
	se.firstFrame = make(chan struct{})

	// The encoder is the expensive part of a mirror. When the last viewer goes
	// away there is nobody to send frames to, so stop encoding; resume when
	// somebody attaches, as a viewer count rather than a consumer counter.
	//
	// Only meaningful when video was enabled at launch: a session started with
	// video=false has no encoder to stop or start.
	if opts.videoEnabled() {
		se.hub.onFirstViewer = func() {
			if !se.videoOn.Load() {
				slog.Info("screen: viewer attached, resuming encoder", "device", se.serial)
				se.SetVideoEnabled(true)
			}
			// Resume lands wherever the scene is: a P-frame here is undecodable by
			// a viewer that just opened the page, and waiting for the one-second GOP
			// would show a still picture long enough to look broken.
			se.RequestKeyFrame()
		}
		se.hub.onLastViewer = func() {
			if se.videoOn.Load() {
				slog.Info("screen: last viewer left, pausing encoder", "device", se.serial)
				se.SetVideoEnabled(false)
			}
		}
	}
	return se
}

func (s *Session) Start() (webUrl string, err error) {
	// 1. Push scrcpy-server.jar if size differs
	needPush := true
	out, _ := s.dev.RunCommand("stat -c %s " + s.remoteJar + " 2>/dev/null")
	if strings.TrimSpace(out) == strconv.Itoa(len(embedded.ScrcpyServer)) {
		needPush = false
	}
	if needPush {
		w, err := s.dev.OpenWrite(s.remoteJar, 0644, time.Now())
		if err != nil {
			return "", fmt.Errorf("open jar writer: %w", err)
		}
		if _, err = w.Write(embedded.ScrcpyServer); err != nil {
			_ = w.Close()
			return "", fmt.Errorf("write jar: %w", err)
		}
		_ = w.Close()
	}

	// 2. Kill stale instances
	_, _ = s.dev.RunCommand("pkill -f " + embedded.ScrcpyMainClass)
	time.Sleep(200 * time.Millisecond)

	// 3. Launch scrcpy-server via app_process.
	//
	// Audio is requested unconditionally and the socket layout is discovered
	// afterwards rather than predicted from the API level.
	//
	// Scrcpy disables audio capture below Android 11 (API 30) -- the
	// AudioPlaybackCapture API is not usable there -- and the accept order is
	// fixed at video, audio, control. So on a device that silently dropped audio
	// the server accepts only TWO sockets, and a client that assumed three
	// would park its control channel in the audio slot and its enable-video
	// message would land nowhere: sockets all connect, nothing streams.
	//
	// Guessing from ro.build.version.sdk fixes that for the versions we know
	// about and breaks for every other reason audio can fail (a build with audio
	// stripped, a codec the device lacks, a future API bump). So request it,
	// then probe which layout actually happened and adapt.
	socketName := fmt.Sprintf("scrcpy_%08x", s.scid)
	maxLong := s.maxSize &^ 7

	// Assemble launch flags according to the requested streams.
	var args []string
	if !s.enableVideoSrc {
		args = append(args, "video=false")
	} else {
		args = append(args, fmt.Sprintf("max_size=%d", maxLong), fmt.Sprintf("video_bit_rate=%d", s.bitRate), "max_fps=30", "video_codec_options=i-frame-interval=1")
	}
	if !s.enableAudioSrc {
		args = append(args, "audio=false")
	} else {
		args = append(args, "audio=true", "audio_codec=opus", "audio_source=output")
	}
	launchCmd := fmt.Sprintf("/system/bin/nohup env CLASSPATH=%s app_process / %s %s scid=%08x log_level=debug tunnel_forward=true %s >/dev/null 2>&1 </dev/null &",
		s.remoteJar, embedded.ScrcpyMainClass, embedded.ScrcpyVersion, s.scid, strings.Join(args, " "))

	if err := s.dev.RunInteractiveShellLinesFireAndClose([]string{launchCmd, "sleep 1"}); err != nil {
		return "", fmt.Errorf("spawn scrcpy: %w", err)
	}

	time.Sleep(300 * time.Millisecond)

	// 4. Dial the sockets the server just opened on the device.
	//
	// The adb transport carries them: "localabstract:<name>" is the very service a
	// `adb forward` listener resolves to, so no port is created on the host. A
	// forward would be bound on whichever machine runs the adb server, which is not
	// this process's machine whenever the endpoint is a rack, a container or an SSH
	// tunnel -- there the forward exists, `adb forward --list` shows it, and every
	// dial from here is refused, so the whole start used to fail before a single
	// frame arrived.
	s.running.Store(true)
	go s.hub.Run()

	// A failed start owns everything it allocated: the on-device server, the hub
	// goroutine and any socket already dialed. Without this the error path leaves
	// an encoder running on the phone and a session nobody can reach.
	defer func() {
		if err != nil {
			s.Close()
		}
	}()

	var videoConn net.Conn
	if s.enableVideoSrc {
		// Video socket. Always first when video is enabled, and the only one that
		// receives the dummy byte.
		videoConn, err = dialDummy(s.dev, socketName, 12*time.Second)
		if err != nil {
			return "", fmt.Errorf("dial video socket: %w", err)
		}
		go s.readVideoLoop(videoConn)
	}

	// 7. Discover the control socket.
	//
	// In control-only mode (video=false, audio=false) there is exactly ONE socket
	// and it gets the dummy byte because sendDummyByte is once per server run.
	if !s.enableVideoSrc && !s.enableAudioSrc {
		control, err := dialDummy(s.dev, socketName, 12*time.Second)
		if err != nil {
			return "", fmt.Errorf("dial control-only socket: %w", err)
		}
		s.controlConn.Store(&control)
		go s.readControlLoop(control)
		slog.Info("screen: control-only session started", "device", s.serial)
		return "", nil // no web viewer URL; caller gets pure control
	}
	//
	// The server accepts sockets in a fixed order that the launch flags decide:
	// video, then audio when audio=true, then control. DesktopConnection.open
	// accepts exactly as many as the flags promise and writes the dummy byte on
	// the first one, so the layout is known and there is nothing to probe.
	//
	// Dialing a spare candidate "just in case" is what used to break this: the
	// extra connection parks in the listen backlog, the accept order stops
	// matching the order we dialed, and the control stream lands on the wrong
	// socket and dies.
	var audioConn net.Conn
	if s.enableAudioSrc {
		audioConn = dialSocket(s.dev, socketName)
		if audioConn == nil {
			if videoConn != nil {
				_ = videoConn.Close()
			}
			return "", fmt.Errorf("dial audio socket")
		}
		s.audioConn.Store(&audioConn)
		s.audioActive.Store(true)
		go s.readAudioLoop(audioConn)
		slog.Info("screen: three-socket layout (video, audio, control)", "device", s.serial)
	} else {
		s.audioActive.Store(false)
		slog.Info("screen: two-socket layout (video, control)", "device", s.serial)
	}

	control := dialSocket(s.dev, socketName)
	if control == nil {
		if audioConn != nil {
			_ = audioConn.Close()
		}
		if videoConn != nil {
			_ = videoConn.Close()
		}
		return "", fmt.Errorf("dial control socket")
	}
	s.controlConn.Store(&control)

	// Enable video now that the control channel is known.
	_, _ = control.Write([]byte{18, 1})
	if !s.waitForFirstFrame(2500 * time.Millisecond) {
		_, _ = control.Write([]byte{18, 1})
	}

	// 9. No listener of its own.
	//
	// ONE PORT, MANY DEVICES. A listener per session means a port per phone, and a
	// port that changes on every restart is a number nobody can keep. The gateway
	// (portal.go) is the only listener; it routes /device/<serial>/ to handleIndex
	// and /device/<serial>/ws to handleWS on this session, in this process. Nothing
	// is proxied over a socket, so a viewer costs one goroutine and no port.
	slog.Info("screen session started", "device", s.serial, "socket", socketName)
	return "", nil
}

func (s *Session) Close() {
	s.running.Store(false)
	s.hub.Stop()

	if c := s.controlConn.Load(); c != nil {
		_ = (*c).Close()
	}
	_, _ = s.dev.RunCommand("pkill -f " + embedded.ScrcpyMainClass)
}

func (s *Session) handleWS(w http.ResponseWriter, r *http.Request) {
	// A session that already ended answers GONE instead of upgrading: an upgraded
	// socket that will never carry a frame leaves the page showing "live" over a
	// still picture, and only a reload gets it out of that state.
	if !s.Running() {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "screen session ended; start one with device_screen_start", http.StatusGone)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	c := newClient(conn)
	// Registering must never block: when the hub has stopped (the video socket
	// died, the encoder ended the session) nobody is reading this channel, and a
	// plain send would park this handler forever with the socket open and silent --
	// the exact "frozen page that only a refresh fixes" this handler used to cause.
	select {
	case s.hub.register <- c:
	case <-s.hub.stop:
		_ = conn.Close()
		return
	}

	// Dedicated per-client writer: pulls frames from bounded channel
	done := make(chan struct{})
	go func() {
		defer close(done)
		// HEARTBEAT. A still screen produces no frames -- the encoder has nothing to
		// send -- so a viewer cannot tell "the phone is idle" from "this socket is
		// half-open and dead". Two bytes of JSON every few seconds make silence
		// unambiguous, and the page can then reconnect on silence that is real.
		hb := time.NewTicker(3 * time.Second)
		defer hb.Stop()
		for {
			select {
			case frame, ok := <-c.frames:
				if !ok {
					return
				}
				if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
					return
				}
			case <-hb.C:
				if err := conn.WriteMessage(websocket.BinaryMessage, heartbeatFrame); err != nil {
					return
				}
			}
		}
	}()

	// Reader: pipes browser touch/key packets to control socket
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}
		s.InjectRawControl(msg)
	}

	select {
	case s.hub.unregister <- c:
	case <-s.hub.stop:
	}
	_ = conn.Close()
	<-done
}

func (s *Session) readVideoLoop(conn net.Conn) {
	defer conn.Close()
	// Video EOF means the on-device server stopped encoding: the app rotated
	// into a state it could not capture, the process was killed, or the device
	// went away. Either way this session is dead and must be reported, or every
	// later call fails on a socket nobody is behind.
	defer func() { s.notifyEnded("video stream ended") }()

	// 1. Consume device name (64B) or direct 12B codec header
	first4 := make([]byte, 4)
	if _, err := io.ReadFull(conn, first4); err != nil {
		return
	}
	codecID := binary.BigEndian.Uint32(first4)
	if codecID != 0x68323634 {
		remain := make([]byte, 60)
		_, _ = io.ReadFull(conn, remain)
		vhdr := make([]byte, 12)
		if _, err := io.ReadFull(conn, vhdr); err != nil {
			return
		}
		s.hub.width.Store(int32(binary.BigEndian.Uint32(vhdr[4:8])))
		s.hub.height.Store(int32(binary.BigEndian.Uint32(vhdr[8:12])))
	} else {
		rest8 := make([]byte, 8)
		_, _ = io.ReadFull(conn, rest8)
		s.hub.width.Store(int32(binary.BigEndian.Uint32(rest8[0:4])))
		s.hub.height.Store(int32(binary.BigEndian.Uint32(rest8[4:8])))
	}

	headerBuf := make([]byte, 12)

	for s.running.Load() {
		if _, err := io.ReadFull(conn, headerBuf); err != nil {
			break
		}
		ptsValue := binary.BigEndian.Uint64(headerBuf[0:8])
		frameLen := binary.BigEndian.Uint32(headerBuf[8:12])
		if frameLen == 0 || frameLen > 10*1024*1024 {
			continue
		}

		frame := make([]byte, frameLen)
		if _, err := io.ReadFull(conn, frame); err != nil {
			break
		}

		isConfig := (ptsValue & (1 << 63)) != 0
		isKey := (ptsValue & (1 << 62)) != 0

		// Identify NAL unit type directly
		hasConfig := isConfig
		hasSlice := false
		for i := 0; i+4 < len(frame); i++ {
			if frame[i] == 0 && frame[i+1] == 0 && (frame[i+2] == 1 || (frame[i+2] == 0 && frame[i+3] == 1)) {
				offset := i + 3
				if frame[i+2] == 0 {
					offset = i + 4
				}
				nalType := frame[offset] & 0x1f
				if nalType == 7 || nalType == 8 {
					hasConfig = true
				}
				// NAL types 1..5 are the coded slices, i.e. the picture itself.
				if nalType >= 1 && nalType <= 5 {
					hasSlice = true
				}
				if nalType == 5 {
					isKey = true
				}
			}
		}

		if hasConfig {
			cp := append([]byte(nil), frame...)
			s.hub.spsPps.Store(&cp)
		}

		// A packet that carries only parameter sets (SPS/PPS) has no picture in it.
		// Some encoders emit one before every keyframe, and handing it to a decoder
		// as if it were a frame wedges the decoder: it produces nothing, and the
		// frames that follow error out. The parameter sets are not lost -- they are
		// cached above and prepended to every keyframe -- so there is nothing here
		// for a viewer to render.
		if !hasSlice {
			continue
		}

		out := frame
		if isKey {
			// Prepend SPS/PPS to every IDR keyframe so new viewers can start instantly
			if p := s.hub.spsPps.Load(); p != nil && len(*p) > 0 {
				combined := make([]byte, 0, len(*p)+len(frame))
				combined = append(combined, *p...)
				combined = append(combined, frame...)
				out = combined
			}
			cpKey := append([]byte(nil), out...)
			s.hub.lastKey.Store(&cpKey)
		}

		// Non-blocking fanout to all active browser channels
		s.markFirstFrame()
		s.hub.Broadcast(TagVideo(out), isKey || hasConfig)
	}
}

func (s *Session) InjectRawControl(data []byte) {
	if c := s.controlConn.Load(); c != nil && len(data) > 0 {
		_, _ = (*c).Write(data)
	}
}

// geometry is the last display geometry the device reported. Rotation changes
// what the video's width/height mean, so it has to be tracked.
type geometry struct {
	rotation int32
	width    int32
	height   int32
}

// readControlLoop consumes device messages. The server writes clipboard contents
// and display-geometry changes here, and a socket nobody reads eventually backs
// up and stalls the control channel -- so this runs for the session's whole life
// even when no client asks for anything.
func (s *Session) readControlLoop(conn net.Conn) {
	// The control channel ending is equally fatal: it is the only path to the
	// device, so input would silently stop working while the page kept showing
	// a frozen frame.
	defer func() { s.notifyEnded("control stream ended") }()
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 2048)
	for s.running.Load() {
		n, err := conn.Read(chunk)
		if err != nil {
			slog.Debug("screen: control read err", "err", err)
			return
		}
		buf = append(buf, chunk[:n]...)

		for {
			ev, consumed, perr := ParseDeviceEvent(buf)
			if perr != nil {
				buf = buf[:0]
				break
			}
			if ev == nil {
				break // need more bytes
			}
			buf = buf[consumed:]

			switch ev.Type {
			case devClipboard:
				s.lastClipboard.Store(&ev.Text)
				if info, err := json.Marshal(map[string]any{
					"type": "clipboard",
					"text": ev.Text,
				}); err == nil {
					s.hub.Broadcast(TagInfo(info), true)
				}
			case devDisplayGeometry:
				s.hub.rotation.Store(int32(ev.Rotation))
				if ev.Width > 0 && ev.Height > 0 {
					s.hub.width.Store(int32(ev.Width))
					s.hub.height.Store(int32(ev.Height))
				}
				// Tell viewers so the page can adjust its aspect box immediately
				// instead of waiting for the next SPS with a new resolution.
				if info, err := json.Marshal(map[string]any{
					"type":     "geometry",
					"rotation": ev.Rotation,
					"width":    ev.Width,
					"height":   ev.Height,
				}); err == nil {
					s.hub.Broadcast(TagInfo(info), true)
				}
			}
		}
	}
}

// InjectTouch sends a touch event in VIDEO pixel coordinates, which the device
// maps onto its real display using the width and height carried in the packet.
func (s *Session) InjectTouch(action, x, y int) {
	s.InjectTouchPointer(action, 0, x, y, 0xFFFF)
}

// InjectTouchPointer is InjectTouch with an explicit pointer id and pressure.
//
// Multi-touch is what makes pinch-to-zoom possible: two fingers are two pointer
// ids moving at once, and the device only recognises a pinch when both are down
// in the same gesture. Sending them as one pointer just pans.
func (s *Session) InjectTouchPointer(action, pointerID, x, y, pressure int) {
	w := int(s.hub.width.Load())
	h := int(s.hub.height.Load())
	if w <= 0 || h <= 0 {
		return // dimensions unknown yet; a wrong-size packet taps the wrong place
	}
	buttons := ButtonPrimary
	if action == ActionUp {
		buttons = ButtonNone
	}
	s.InjectRawControl(InjectTouch(action, pointerID, x, y, w, h, pressure, buttons, buttons))
}

// InjectSwipe drives a complete down-move-up gesture.
func (s *Session) InjectSwipe(x1, y1, x2, y2 int, durationMs int) {
	if durationMs <= 0 {
		durationMs = 200
	}
	const steps = 12
	s.InjectTouch(ActionDown, x1, y1)
	for i := 1; i <= steps; i++ {
		f := float64(i) / float64(steps)
		x := x1 + int(float64(x2-x1)*f)
		y := y1 + int(float64(y2-y1)*f)
		s.InjectTouch(ActionMove, x, y)
		time.Sleep(time.Duration(durationMs/steps) * time.Millisecond)
	}
	s.InjectTouch(ActionUp, x2, y2)
}

// InjectKeycode sends a full press (down then up).
func (s *Session) InjectKeycode(keycode int) {
	s.InjectRawControl(InjectKeycode(0, keycode, 0, 0))
	s.InjectRawControl(InjectKeycode(1, keycode, 0, 0))
}

// InjectText types text through the device, which is how non-ASCII works: the
// keystroke path only carries keycodes.
func (s *Session) InjectText(text string) {
	s.InjectRawControl(InjectText(text))
}

// InjectScroll sends a scroll event at a position, in video coordinates.
func (s *Session) InjectScroll(x, y int, hScroll, vScroll float64) {
	w := int(s.hub.width.Load())
	h := int(s.hub.height.Load())
	if w <= 0 || h <= 0 {
		return
	}
	s.InjectRawControl(InjectScroll(x, y, w, h, hScroll, vScroll, 0))
}

// SetClipboard pushes text to the device clipboard. paste also pastes it.
func (s *Session) SetClipboard(text string, paste bool) {
	seq := s.clipSeq.Add(1)
	s.InjectRawControl(SetClipboard(seq, text, paste))
}

// Clipboard returns the last clipboard text the device reported.
func (s *Session) Clipboard() string {
	if p := s.lastClipboard.Load(); p != nil {
		return *p
	}
	return ""
}

// RefreshClipboard asks the device to send its current clipboard.
func (s *Session) RefreshClipboard() {
	s.InjectRawControl(GetClipboard(0))
}

// Tap is a complete down-up at one point, in video pixel coordinates.
func (s *Session) Tap(x, y int) {
	s.InjectTouch(ActionDown, x, y)
	s.InjectTouch(ActionUp, x, y)
}

// readAudioLoop consumes the audio stream and fans it out tagged as audio.
//
// The header is identical in shape to video: 8 bytes of PTS/flags then a 4-byte
// size. The very first 4 bytes of the connection are the codec id, sent once.
func (s *Session) readAudioLoop(conn net.Conn) {
	defer conn.Close()

	codecBuf := make([]byte, 4)
	if _, err := io.ReadFull(conn, codecBuf); err != nil {
		return
	}
	codec := audioCodecFromID(binary.BigEndian.Uint32(codecBuf))
	s.hub.audioCodec.Store(int32(codec))
	slog.Info("screen audio codec", "codec", codec.String(), "device", s.serial)

	// Tell viewers which codec to configure their AudioDecoder with.
	if info, err := json.Marshal(map[string]any{
		"type":  "audio-codec",
		"codec": codec.String(),
	}); err == nil {
		s.hub.Broadcast(TagInfo(info), true)
	}

	header := make([]byte, 12)
	for s.running.Load() {
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		size := binary.BigEndian.Uint32(header[8:12])
		if size == 0 || size > 64*1024 {
			continue
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(conn, payload); err != nil {
			return
		}
		s.hub.Broadcast(TagAudio(payload), true)
	}
}

// ---- UHID ----------------------------------------------------------------

// UhidIDs are the virtual device ids we register. They only need to be unique
// within this connection.
// KeyEvent actions, shared with MotionEvent: 0 down, 1 up.
const (
	keyActionDown = 0
	keyActionUp   = 1
)

const (
	uhidKeyboard = 1
	uhidMouse    = 2
)

// EnableUhid registers a virtual keyboard and mouse on the device. This is the
// path that works when injected InputEvents do not: screen off, hardware-keyboard
// fields, and apps that filter synthetic input.
func (s *Session) EnableUhid() error {
	if s.uhidOn.Load() {
		return nil
	}
	if err := s.probeUhid(); err != nil {
		return err
	}
	s.InjectRawControl(UhidCreate(uhidKeyboard, 0x1234, 0x5678, "adbox keyboard", KeyboardReportDescriptor))
	time.Sleep(80 * time.Millisecond)
	s.InjectRawControl(UhidCreate(uhidMouse, 0x1234, 0x5679, "adbox mouse", MouseReportDescriptor))
	time.Sleep(80 * time.Millisecond)
	s.uhidOn.Store(true)
	slog.Info("uhid devices registered", "device", s.serial)
	return nil
}

// probeUhid checks the device actually exposes /dev/uhid to the shell user
// before pretending the capability exists.
func (s *Session) probeUhid() error {
	out, err := s.dev.RunCommand("test -r /dev/uhid && echo OK || echo NO")
	if err != nil {
		return fmt.Errorf("probe /dev/uhid: %w", err)
	}
	if !strings.Contains(out, "OK") {
		return fmt.Errorf("/dev/uhid is not readable by the shell user on this device")
	}
	return nil
}

// UhidKeyPress sends a key as a real HID scancode, down then up.
// Returns false when the key has no scancode mapping, so the caller can fall
// back to the keycode path.
func (s *Session) UhidKeyPress(androidKeycode int) bool {
	scan, ok := KeycodeToScancode[androidKeycode]
	if !ok || !s.uhidOn.Load() {
		return false
	}
	// 8-byte boot keyboard report: modifier, reserved, 6 scancodes
	down := make([]byte, 8)
	down[2] = scan
	s.InjectRawControl(UhidInput(uhidKeyboard, down))
	up := make([]byte, 8)
	s.InjectRawControl(UhidInput(uhidKeyboard, up))
	return true
}

// UhidTypeText sends text as HID scancodes, for fields that reject inject-text.
func (s *Session) UhidTypeText(text string) bool {
	if !s.uhidOn.Load() {
		return false
	}
	for _, r := range text {
		scan, ok := asciiToScancode(r)
		if !ok {
			return false
		}
		report := make([]byte, 8)
		if r >= 'A' && r <= 'Z' {
			report[0] = 0x02 // left shift
		}
		report[2] = scan
		s.InjectRawControl(UhidInput(uhidKeyboard, report))
		time.Sleep(12 * time.Millisecond)
		s.InjectRawControl(UhidInput(uhidKeyboard, make([]byte, 8)))
		time.Sleep(8 * time.Millisecond)
	}
	return true
}

// UhidMouseMove sends a relative mouse move with optional button state.
func (s *Session) UhidMouseMove(dx, dy int, buttons byte) bool {
	if !s.uhidOn.Load() {
		return false
	}
	report := []byte{buttons, byte(int8(clampInt(dx, -127, 127))), byte(int8(clampInt(dy, -127, 127))), 0}
	s.InjectRawControl(UhidInput(uhidMouse, report))
	return true
}

// UhidMouseClick clicks at the current pointer position.
func (s *Session) UhidMouseClick() bool {
	if !s.uhidOn.Load() {
		return false
	}
	s.InjectRawControl(UhidInput(uhidMouse, []byte{0x01, 0, 0, 0}))
	time.Sleep(20 * time.Millisecond)
	s.InjectRawControl(UhidInput(uhidMouse, []byte{0x00, 0, 0, 0}))
	return true
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// asciiToScancode maps printable ASCII to USB HID usage ids (0x04..0x38 range).
func asciiToScancode(r rune) (byte, bool) {
	switch {
	case r >= 'a' && r <= 'z':
		return byte(0x04 + (r - 'a')), true
	case r >= 'A' && r <= 'Z':
		return byte(0x04 + (r - 'A')), true
	case r >= '1' && r <= '9':
		return byte(0x1e + (r - '1')), true
	case r == '0':
		return 0x27, true
	case r == '\n':
		return 0x28, true
	case r == ' ':
		return 0x2c, true
	case r == '-':
		return 0x2d, true
	case r == '=':
		return 0x2e, true
	case r == '[':
		return 0x2f, true
	case r == ']':
		return 0x30, true
	case r == '\\':
		return 0x31, true
	case r == ';':
		return 0x33, true
	case r == '\'':
		return 0x34, true
	case r == '`':
		return 0x35, true
	case r == ',':
		return 0x36, true
	case r == '.':
		return 0x37, true
	case r == '/':
		return 0x38, true
	}
	return 0, false
}

// SetVideoEnabled stops or resumes encoding without restarting the process.
// Useful when a viewer goes away and the device should stop burning power on an
// encoder nobody is watching.
func (s *Session) SetVideoEnabled(on bool) {
	s.InjectRawControl(SetVideoEnabled(on))
	s.videoOn.Store(on)
}

// VideoEnabled reports the last state we asked the encoder for.
func (s *Session) VideoEnabled() bool { return s.videoOn.Load() }

// UhidEnabled reports whether virtual HID devices are registered.
func (s *Session) UhidEnabled() bool { return s.uhidOn.Load() }

// Back presses BACK, or turns the screen on when it is off.
//
// A back press is two messages, not one: the device injects KEYCODE_BACK with
// whatever action we send, so a lone ACTION_DOWN leaves the key logically held
// and the next back does nothing. The screen-off branch ignores ACTION_UP, which
// is why sending both is safe in either state.
func (s *Session) Back() {
	s.InjectRawControl(BackOrScreenOn(keyActionDown))
	s.InjectRawControl(BackOrScreenOn(keyActionUp))
}

// RequestKeyFrame asks the encoder to emit an IDR now. A viewer that fell behind
// or a decoder that lost state recovers on the next keyframe rather than waiting
// for the one-second GOP to come around.
func (s *Session) RequestKeyFrame() {
	s.InjectRawControl(ResetVideo())
}

// waitForFirstFrame blocks until the demuxer has produced a frame, which is the
// only honest proof that the socket we sent enable-video on is the control one.
func (s *Session) waitForFirstFrame(d time.Duration) bool {
	select {
	case <-s.firstFrame:
		return true
	case <-time.After(d):
		return false
	}
}

// markFirstFrame is called once by the demuxer.
func (s *Session) markFirstFrame() {
	s.frameOnce.Do(func() {
		if s.firstFrame != nil {
			close(s.firstFrame)
		}
	})
}

// AudioActive reports whether the device actually accepted an audio socket.
// It is discovered at start time, not predicted from the API level.
func (s *Session) AudioActive() bool { return s.audioActive.Load() }

// HasVideoSrc reports whether this session was launched with a video encoder at
// all, which is what a viewer can open. VideoEnabled is the encoder's CURRENT
// state, and it drops to false whenever the last viewer leaves -- a device list
// built from that would say "no video" for a phone whose desktop is openable.
func (s *Session) HasVideoSrc() bool { return s.enableVideoSrc }

// HasAudioSrc is HasVideoSrc for the audio stream.
func (s *Session) HasAudioSrc() bool { return s.enableAudioSrc }

func dialSocket(dev *adb.Device, socketName string) net.Conn {
	c, err := dev.DialDeviceSocket(socketName)
	if err != nil {
		slog.Warn("screen: dial device socket failed", "socket", socketName, "err", err)
		return nil
	}
	return c
}

// dialDummy connects to the device socket and consumes the server's dummy byte,
// retrying until the deadline.
//
// The server is an app_process child. On a cold ART start it is not listening yet,
// and adb answers a connection to a socket that does not exist with an immediate
// failure rather than a refusal -- so a single attempt fails the whole mirror on any
// device slow enough to lose the race, which is most of them. Retry the pair
// (connect, read one byte) until the server is actually up.
func dialDummy(dev *adb.Device, socketName string, timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		c, err := dev.DialDeviceSocket(socketName)
		if err == nil {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, 1)
			if _, err = io.ReadFull(c, buf); err == nil {
				_ = c.SetReadDeadline(time.Time{})
				return c, nil
			}
			_ = c.Close()
		}
		lastErr = err
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = fmt.Errorf("timeout after %s", timeout)
			}
			return nil, lastErr
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// SetAudioEnabled dynamically toggles audio encoding via control message 19.
func (s *Session) SetAudioEnabled(on bool) {
	s.InjectRawControl(SetAudioEnabled(on))
	s.audioOn.Store(on)
}

// AudioEnabled reports the last runtime audio state requested.
func (s *Session) AudioEnabled() bool { return s.audioOn.Load() }

// ControlOnly reports whether this session was launched without video/audio.
func (s *Session) ControlOnly() bool { return !s.enableVideoSrc && !s.enableAudioSrc }

// Width reports the decoded video width in pixels, or 0 if unknown yet.
func (s *Session) Width() int { return int(s.hub.width.Load()) }

// Height reports the decoded video height in pixels, or 0 if unknown yet.
func (s *Session) Height() int { return int(s.hub.height.Load()) }

// SetOnEnded registers a callback for when the session terminates from the
// device side (scrcpy crashed, USB yanked, screen encoder aborted).
func (s *Session) SetOnEnded(cb func(reason string)) { s.onEnded = cb }

func (s *Session) notifyEnded(reason string) {
	if s.running.CompareAndSwap(true, false) {
		slog.Warn("screen session ended by device", "device", s.serial, "reason", reason)
		if s.onEnded != nil {
			go s.onEnded(reason)
		}
		s.hub.Stop()
	}
}

// Running reports whether the session is still alive on the device side.
func (s *Session) Running() bool { return s.running.Load() }

// ServeHTTP renders the device's control page.
func (s *Session) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handleIndex(w, r)
}

// ServeWS upgrades the connection and starts streaming video/audio and reading input.
func (s *Session) ServeWS(w http.ResponseWriter, r *http.Request) {
	s.handleWS(w, r)
}
