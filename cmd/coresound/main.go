// Command coresound is a lightweight self-test and room harness for the CoResound core.
// It uses only the Go standard library.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"coresound/core"
)

func main() {
	setupConsole()
	if len(os.Args) < 2 {
		// Double-clicked in Explorer: there is no console command to type, so
		// start the normal desktop session instead of printing usage and dying.
		desktop()
		return
	}
	switch os.Args[1] {
	case "selftest":
		selftest()
	case "serve":
		serve()
	case "room":
		room()
	case "sink":
		sink()
	case "version":
		fmt.Println("CoResound core 0.2.0")
		fmt.Println("作者：楚明昊   官网：https://serve.kesug.com")
	default:
		usage()
	}
}

func usage() {
	fmt.Println("用法:")
	fmt.Println("  coresound                                   双击模式：打开即入房，本机出声时自动当源")
	fmt.Println("  coresound room    [-mode sync|quality] [-name PC] [-capture] [-play]")
	fmt.Println("                                          零配置房间，谁播放谁成为同步源")
	fmt.Println("  coresound serve   [-addr :8900]              固定主机（旧模式）")
	fmt.Println("  coresound sink    [-addr 127.0.0.1:8900] [-id sink-1]")
	fmt.Println("  coresound selftest                          时钟同步仿真")
	fmt.Println("  coresound version")
	fmt.Println()
	fmt.Println("模式: sync     同步优先  30ms lead / 2 缓冲 / 60ms 丢弃窗，延迟最低")
	fmt.Println("      quality  音质优先 120ms lead / 5 缓冲 / 250ms 丢弃窗，抖动不卡顿")
	fmt.Println("源端会按接收端上报自动调整 lead 与丢弃窗；-lead / -trim / -capture-lag 可手动覆盖。")
}

// detectPython finds an interpreter that can actually import PyAudioWPatch.
// The machine may have several Pythons and the package usually lives in only
// one of them, so probing matters more than trusting PATH order.
func detectPython(preferred string) (string, bool) {
	type cand struct {
		exe  string
		args []string
	}
	var candidates []cand

	add := func(exe string, args ...string) {
		if exe != "" {
			candidates = append(candidates, cand{exe, args})
		}
	}
	add(preferred)
	add("python")
	add("python3")
	add("py", "-3") // launcher picks the newest 3.x install
	if out, err := exec.Command("where", "python").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			if line != "" {
				add(line)
			}
		}
	}
	// Pythons installed outside PATH are common on Windows; look in the usual
	// places so a package installed for one of them still gets found.
	roots := []string{
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Python"),
		`C:\Python`,
		`C:\Program Files\Python`,
		`D:\python`,
		`D:\Python`,
	}
	for _, root := range roots {
		if matches, err := filepath.Glob(filepath.Join(root, "Python*", "python.exe")); err == nil {
			for _, m := range matches {
				add(m)
			}
		}
	}

	seen := make(map[string]bool)
	for _, c := range candidates {
		key := c.exe + "|" + strings.Join(c.args, " ")
		if seen[key] {
			continue
		}
		seen[key] = true
		path, err := exec.LookPath(c.exe)
		if err != nil {
			continue
		}
		args := append(append([]string{}, c.args...), "-c", "import pyaudiowpatch")
		if exec.Command(path, args...).Run() == nil {
			return path, true
		}
	}
	return "", false
}

// exeDir is where the binary lives, so double-clicking works no matter what
// the working directory is.
func exeDir() string {
	p, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(p)
}

// toolPath locates a helper script next to the binary or in a nearby tools dir.
func toolPath(name string) string {
	candidates := []string{
		filepath.Join(exeDir(), "tools", name),
		filepath.Join(exeDir(), "..", "tools", name),
		filepath.Join("tools", name),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return filepath.Join(exeDir(), "tools", name)
}

func pause() {
	fmt.Print("\n按回车键关闭窗口…")
	var s string
	_, _ = fmt.Scanln(&s)
}

// desktop is the double-click entry point: join the room, capture this PC's
// sound, and keep the console open so the user can actually read the state.
func desktop() {
	fmt.Println("==============================================")
	fmt.Println(" 音源共响 CoResound · 桌面模式")
	fmt.Println(" 作者：楚明昊   官网：https://serve.kesug.com")
	fmt.Println("==============================================")
	fmt.Println("设备会在同一局域网内自动互相发现，不需要填 IP。")
	fmt.Println("谁在播放声音，谁就自动成为同步源；其他设备自动跟着播放。")
	fmt.Println("本机关闭窗口或按 Ctrl+C 即退出。")
	fmt.Println()

	os.Args = []string{os.Args[0], "room", "-capture=true", "-play=true"}
	room()

	pause()
}

func room() {
	fs := flag.NewFlagSet("room", flag.ExitOnError)
	addr := fs.String("addr", ":8900", "TCP listen address")
	name := fs.String("name", "", "device name shown to other devices")
	id := fs.String("id", "", "device id (default: hostname)")
	capture := fs.Bool("capture", false, "capture system audio and become the source when sound plays")
	play := fs.Bool("play", true, "play the followed stream on this device")
	lead := fs.Int64("lead", 0, "playback lead in ms; 0 = take it from -mode")
	mode := fs.String("mode", "sync", "sync = tightest alignment, quality = bigger buffer against network jitter")
	trim := fs.Int64("trim", 0, "shift this device's playback in ms (negative = earlier, to cancel source capture latency)")
	captureLag := fs.Int64("capture-lag", 30, "how old captured audio already is when read, in ms")
	codec := fs.String("codec", "pcm", "stream codec: pcm (no decoder needed) or opus")
	discPort := fs.Int("disc-port", 0, "UDP discovery port (default 8901)")
	bridge := fs.String("bridge", "", "follow addr override host:port (when LAN blocks direct traffic, e.g. adb forward)")
	script := fs.String("capture-script", toolPath("capture_win.py"), "capture helper path")
	playScript := fs.String("play-script", toolPath("play_win.py"), "playback helper path")
	python := fs.String("python", "python", "python executable")
	_ = fs.Parse(os.Args[2:])

	hostName, _ := os.Hostname()
	if *name == "" {
		*name = hostName
	}
	devID := *id
	if devID == "" {
		// Include the port so two instances on one machine are distinct peers
		// instead of silently ignoring each other as "self".
		port := 8900
		if _, p, err := net.SplitHostPort(*addr); err == nil {
			if v, convErr := strconv.Atoi(p); convErr == nil {
				port = v
			}
		}
		devID = fmt.Sprintf("%s-%d", strings.ToLower(hostName), port)
	}

	r := core.NewRoom(core.RoomConfig{
		ID: devID, Name: *name, Addr: *addr, LeadMS: *lead, TrimMS: *trim, Mode: *mode,
		CaptureLagMS: *captureLag, Codec: *codec, DiscPort: *discPort,
		Bridge: *bridge, Playback: *play, Python: *python, PlayScript: *playScript,
		Log: func(f string, a ...any) { fmt.Printf("[room] "+f+"\n", a...) },
	})
	if err := r.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "启动失败：", err)
		fmt.Fprintln(os.Stderr, "常见原因：已有一个实例在运行、8900 端口被占用，或防火墙拦截。")
		return
	}
	fmt.Printf("device %q (%s) listening on %s, discovery on udp/%d, local ip %s\n",
		*name, devID, *addr, core.DiscoveryPort, core.AddrOf())

	var captureCmd *exec.Cmd
	if *capture {
		pyPath, ok := detectPython(*python)
		if !ok {
			fmt.Fprintln(os.Stderr, "")
			fmt.Fprintln(os.Stderr, "提示：没有找到装了 PyAudioWPatch 的 Python，本机暂时无法采集系统声音。")
			fmt.Fprintln(os.Stderr, "      此时仍可当接收端播放其他设备的声音。")
			fmt.Fprintln(os.Stderr, "      需要采集的话执行：python -m pip install PyAudioWPatch")
			fmt.Fprintln(os.Stderr, "")
		} else {
			captureCmd = exec.Command(pyPath, *script)
			captureCmd.Stderr = os.Stderr
			stdout, err := captureCmd.StdoutPipe()
			if err != nil {
				fmt.Fprintln(os.Stderr, "capture pipe failed:", err)
			} else if err := captureCmd.Start(); err != nil {
				fmt.Fprintln(os.Stderr, "capture start failed:", err)
				captureCmd = nil
			} else {
				go func() {
					err := r.RunAutoSource(stdout)
					if err == nil || errors.Is(err, io.EOF) {
						return // normal shutdown: the helper or the app went away
					}
					fmt.Fprintln(os.Stderr, "")
					fmt.Fprintln(os.Stderr, "采集中断：", err)
					fmt.Fprintln(os.Stderr, "若报找不到 PyAudioWPatch，请执行：python -m pip install PyAudioWPatch")
				}()
				fmt.Println("已开始采集系统声音：本机出声时会自动接管房间。")
			}
		}
	}

	statusTicker := time.NewTicker(2 * time.Second)
	defer statusTicker.Stop()
	done := make(chan os.Signal, 1)

	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		done <- <-sig
	}()

	for {
		select {
		case <-done:
			if captureCmd != nil && captureCmd.Process != nil {
				_ = captureCmd.Process.Kill()
				_ = captureCmd.Wait()
			}
			r.Stop()
			fmt.Println("room stopped")
			return
		case <-statusTicker.C:
			role := "idle"
			if r.Playing() {
				role = "SOURCE"
			} else {
				for _, p := range r.Peers() {
					if p.Playing {
						role = "following " + p.Name
						break
					}
				}
			}
			fmt.Printf("[room] role=%s peers=%d\n", role, len(r.Peers()))
		}
	}
}

func serve() {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8900", "listen address")
	capture := fs.Bool("capture", false, "use Windows loopback capture helper")
	relay := fs.Bool("relay", false, "wait for an external PCM source (e.g. Android)")
	script := fs.String("capture-script", toolPath("capture_win.py"), "capture helper path")
	python := fs.String("python", "python", "python executable")
	_ = fs.Parse(os.Args[2:])

	host := core.NewHost(*addr)
	if err := host.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "listen failed:", err)
		os.Exit(1)
	}

	stopSource := make(chan struct{})
	var captureCmd *exec.Cmd

	if *relay {
		fmt.Println("host listening on", *addr, "waiting for external PCM source")
	} else if *capture {
		pyPath, ok := detectPython(*python)
		if !ok {
			fmt.Fprintln(os.Stderr, "no Python with PyAudioWPatch found; run: python -m pip install PyAudioWPatch")
			os.Exit(1)
		}
		captureCmd = exec.Command(pyPath, *script)
		captureCmd.Stderr = os.Stderr
		stdout, err := captureCmd.StdoutPipe()
		if err != nil {
			fmt.Fprintln(os.Stderr, "capture pipe failed:", err)
			os.Exit(1)
		}
		if err := captureCmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "capture start failed:", err)
			os.Exit(1)
		}
		fmt.Println("host listening on", *addr, "with Windows loopback capture")
		go func() {
			if err := host.StreamFromReader(stdout); err != nil {
				fmt.Fprintln(os.Stderr, "capture stream ended:", err)
			}
		}()
	} else {
		fmt.Println("host listening on", *addr, "with synthetic 440Hz Opus source")
		go func() {
			if err := host.RunSyntheticSource(stopSource); err != nil {
				fmt.Fprintln(os.Stderr, "source stopped:", err)
			}
		}()
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	close(stopSource)
	if captureCmd != nil && captureCmd.Process != nil {
		_ = captureCmd.Process.Kill()
		_ = captureCmd.Wait()
	}
	host.Stop()
	fmt.Println("host stopped")
}

func sink() {
	fs := flag.NewFlagSet("sink", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8900", "host address")
	id := fs.String("id", "sink-1", "device id")
	play := fs.Bool("play", true, "play decoded audio through the default output")
	script := fs.String("play-script", toolPath("play_win.py"), "playback helper path")
	python := fs.String("python", "python", "python executable")
	_ = fs.Parse(os.Args[2:])

	s := core.NewSink(*addr, *id, "CoResound Sink")
	if *play {
		// Two 20ms buffers is the sync profile; the source may still widen the
		// drop window at runtime through stream_start.
		if err := s.EnableNativePlayback(2); err != nil {
			if err2 := s.EnablePlayback(*python, *script); err2 != nil {
				fmt.Fprintln(os.Stderr, "playback disabled:", err, "/", err2)
			}
		}
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		s.Stop()
	}()
	fmt.Println("sink connecting to", *addr)
	if err := s.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "sink stopped:", err)
	}
}

func selftest() {
	const trueOffsetUS = 1500.0
	const drift = 0.00006 // 60 ppm
	const stepUS = int64(10_000)
	const burstEvery = 10

	f := core.NewClockFilter(core.DefaultClockConfig())
	planner := core.DefaultCorrectionPlanner()

	fmt.Println("CoResound clock self-test")
	fmt.Println("sample_ms  offset_us  error_us  drift_ppm  correction")

	for i := 1; i <= 400; i++ {
		local := stepUS * int64(i)
		if i%burstEvery == 0 {
			bestMeasurement, bestMaxError := int64(0), int64(math.MaxInt64)
			for b := 0; b < 8; b++ {
				rtt := int64(120 + 40*b%7)
				noise := 8.0 * math.Sin(float64(i*7+b)*0.31)
				measurement := int64(trueOffsetUS + drift*float64(local) + noise)
				if rtt < bestMaxError {
					bestMaxError = rtt
					bestMeasurement = measurement
				}
			}
			f.Update(bestMeasurement, bestMaxError, local)
		}
		if i%100 == 0 {
			expected := local + int64(trueOffsetUS+drift*float64(local))
			diff := f.ServerTime(local) - expected
			sched := planner.Plan(diff*1000, 48000, false)
			correction := 0
			if sched.DropEveryNFrames > 0 {
				correction = -int(sched.DropEveryNFrames)
			} else if sched.InsertEveryNFrames > 0 {
				correction = int(sched.InsertEveryNFrames)
			}
			fmt.Printf("%8d  %9.1f  %8d  %9.2f  %d\n",
				i*10, float64(trueOffsetUS)+drift*float64(local), f.ErrorUS(), f.DriftPPM(), correction)
		}
	}
}
