//go:build e2eparity

package e2eparity

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/chromedp/chromedp"
)

type browserSession struct {
	ctx         context.Context
	cancel      context.CancelFunc
	userDataDir string
}

func chromePath() string {
	for _, envKey := range []string{"CHROME_BIN", "CHROME_PATH"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			if path, err := exec.LookPath(v); err == nil {
				return path
			}
		}
	}
	for _, candidate := range []string{
		"google-chrome",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"chromium",
	} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
	}
	return ""
}

func startBrowser(parent context.Context) (*browserSession, error) {
	path := chromePath()
	if path == "" {
		return nil, errors.New("chrome not found")
	}
	userDataDir, err := os.MkdirTemp("", "e2eparity-chrome-*")
	if err != nil {
		return nil, err
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(path),
		chromedp.UserDataDir(userDataDir),
		chromedp.Flag("disable-features", "WebRtcHideLocalIpsWithMdns"),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("no-sandbox", true),
	)
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(parent, opts...)
	ctx, cancel := chromedp.NewContext(allocCtx)
	return &browserSession{
		ctx:         ctx,
		userDataDir: userDataDir,
		cancel: func() {
			cancel()
			cancelAlloc()
			_ = os.RemoveAll(userDataDir)
		},
	}, nil
}

func (b *browserSession) close() {
	if b != nil && b.cancel != nil {
		b.cancel()
	}
}

func (b *browserSession) chromeCPUSeconds() float64 {
	if b == nil {
		return 0
	}
	return chromeTreeCPUSeconds(b.userDataDir)
}

// chromeTreeCPUSeconds returns cumulative CPU seconds across the spawned
// headless Chrome process tree identified by its unique user-data-dir, falling
// back to all Chrome/Chromium processes if none matched by user-data-dir.
func chromeTreeCPUSeconds(userDataDir string) float64 {
	out, err := exec.Command("/bin/ps", "-Ao", "pid=,ppid=,cputime=,args=").Output()
	if err != nil {
		return 0
	}

	type proc struct {
		pid  int
		ppid int
		cpu  float64
		args string
	}
	var procs []proc
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			continue
		}
		cpu := parseCPUTime(fields[2])
		args := strings.Join(fields[3:], " ")
		procs = append(procs, proc{pid: pid, ppid: ppid, cpu: cpu, args: args})
	}

	selected := make(map[int]bool)
	if userDataDir != "" {
		for _, p := range procs {
			if strings.Contains(p.args, userDataDir) {
				selected[p.pid] = true
			}
		}
		changed := true
		for changed {
			changed = false
			for _, p := range procs {
				if !selected[p.pid] && selected[p.ppid] {
					selected[p.pid] = true
					changed = true
				}
			}
		}
	}

	var total float64
	if len(selected) > 0 {
		for _, p := range procs {
			if selected[p.pid] {
				total += p.cpu
			}
		}
		return total
	}

	for _, p := range procs {
		if strings.Contains(p.args, "Google Chrome") || strings.Contains(p.args, "Chromium") {
			total += p.cpu
		}
	}
	return total
}

// parseCPUTime parses ps cputime formats: SS.ss, MM:SS.ss or HH:MM:SS.ss.
func parseCPUTime(s string) float64 {
	var total float64
	for _, part := range strings.Split(strings.TrimSpace(s), ":") {
		v, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0
		}
		total = total*60 + v
	}
	return total
}

func selfCPUSeconds() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 +
		float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
}
