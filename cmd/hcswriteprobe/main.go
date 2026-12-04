//go:build windows

// hcswriteprobe measures the HCS guest-write phases inside a RUNNING bevin
// container, so a slow edit_file write can be attributed to a phase:
//
//	create — hcsshim CreateProcess (a synchronous vmcompute call)
//	stdin  — feeding the base64 content into the guest process's stdin pipe
//	wait   — the exit notification (+ hcsshim's post-exit properties call)
//
// The write test reproduces bevin's WriteFileAtomic 1:1 (same PowerShell
// command line, same script shape, same stdin feed, same stage+rename),
// writing a throwaway file; -datamount points it at the production volume
// (the C:\data mapped dir) so AV/I-O behavior there is measured too.
//
// Run elevated (HCS needs admin) with bevin running, e.g.:
//
//	hcswriteprobe.exe -user xin -count 10 -sizes 4kb,256kb
//	hcswriteprobe.exe -user xin -datamount C:\data
package main

import (
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	hcsshim "github.com/Microsoft/hcsshim"
	"golang.org/x/sys/windows"
)

const (
	dataMount = `C:\data`
	waitGuard = 120 * time.Second // a wedged wait is REPORTED, not waited on
	probeDir  = `.hcswriteprobe`
	psExe     = `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("hcswriteprobe: ")
	user := flag.String("user", "xin", "bevin user (the container id is bevin-<user>)")
	count := flag.Int("count", 10, "iterations per size")
	sizes := flag.String("sizes", "4kb,256kb", "comma list of payload sizes (4kb,256kb,2mb)")
	dataAmount := flag.String("datamount", "", `if set, the probe file is written under <dir>\.hcswriteprobe (the production volume); default C:\Windows\Temp`)
	flag.Parse()
	if *count < 1 {
		*count = 1
	}
	if !isAdmin() {
		fmt.Println("hcswriteprobe needs to run AS ADMINISTRATOR (HCS access).")
		fmt.Println("Right-click the exe and choose 'Run as administrator', or run it from an elevated prompt.")
		fmt.Println()
		fmt.Print("press Enter to exit")
		_, _ = io.ReadAll(os.Stdin)
		return
	}
	probed := filepath.Join(target(*dataAmount), probeDir)
	if err := run(*user, *count, parseSizes(*sizes), probed); err != nil {
		log.Fatalf("%v", err)
	}
	_ = os.RemoveAll(probed) // throwaway; best effort
}

func target(d string) string {
	if d != "" {
		return d
	}
	return `C:\Windows\Temp`
}

func parseSizes(s string) []int {
	var out []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "" {
			continue
		}
		var n int
		switch {
		case strings.HasSuffix(part, "mb"):
			n, _ = strconv.Atoi(strings.TrimSuffix(part, "mb"))
			n *= 1024 * 1024
		case strings.HasSuffix(part, "kb"):
			n, _ = strconv.Atoi(strings.TrimSuffix(part, "kb"))
			n *= 1024
		default:
			n, _ = strconv.Atoi(part)
		}
		if n > 0 {
			out = append(out, n)
		}
	}
	return out
}

func label(n int) string {
	if n >= 1024*1024 {
		return fmt.Sprintf("%dmb", n/(1024*1024))
	}
	return fmt.Sprintf("%dkb", n/1024)
}

type phase struct {
	name string
	durs []time.Duration
}

func (p phase) line() string {
	if len(p.durs) == 0 {
		return ""
	}
	s := append([]time.Duration(nil), p.durs...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return fmt.Sprintf("  %-6s min=%-8s med=%-8s max=%-8s", p.name, fmtMs(s[0]), fmtMs(s[len(s)/2]), fmtMs(s[len(s)-1]))
}

func fmtMs(d time.Duration) string {
	if d >= time.Second {
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

func medianMs(durs []time.Duration) float64 {
	if len(durs) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), durs...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return float64(s[len(s)/2]) / float64(time.Millisecond)
}

func run(user string, count int, sizes []int, probed string) error {
	id := "bevin-" + user
	c, err := hcsshim.OpenContainer(id)
	if err != nil {
		return fmt.Errorf("opening container %s failed: %w (is bevin running? the container belongs to bevin)", id, err)
	}
	defer c.Close()
	fmt.Printf("container %s: open\n\n", id)

	if err := baseline(c, count); err != nil {
		log.Printf("baseline: %v", err)
	}

	var allCreate, allStdin, allWait []time.Duration
	perSize := map[string][3]float64{}
	for _, n := range sizes {
		create, stdin, wait, wedged, err := writeRun(c, n, count, probed)
		if err != nil {
			log.Printf("write %s: %v", label(n), err)
			continue
		}
		allCreate = append(allCreate, create...)
		allStdin = append(allStdin, stdin...)
		allWait = append(allWait, wait...)
		perSize[label(n)] = [3]float64{medianMs(create), medianMs(stdin), medianMs(wait)}
		wd := ""
		if wedged > 0 {
			wd = fmt.Sprintf("  *** %d WEDGED WAIT(S) (hit the 120s guard)", wedged)
		}
		fmt.Printf("write %s: n=%d%s\n", label(n), count, wd)
		for _, ph := range []phase{{"create", create}, {"stdin", stdin}, {"wait", wait}} {
			if l := ph.line(); l != "" {
				fmt.Println(l)
			}
		}
		fmt.Println()
	}
	verdict(allCreate, perSize, sizes)
	return nil
}

func verdict(create []time.Duration, perSize map[string][3]float64, sizes []int) {
	fmt.Println("verdict (medians):")
	if len(create) > 0 {
		fmt.Printf("  create  med=%.0fms → %s\n", medianMs(create), noteCreate(medianMs(create)))
	}
	if len(sizes) >= 2 {
		small, large := perSize[label(sizes[0])], perSize[label(sizes[len(sizes)-1])]
		fmt.Printf("  stdin   med=%s → %s (median %.0fms; large-size median %.0fms)\n",
			label(sizes[0]), noteStdin(small[1]), small[1], large[1])
	}
	if len(sizes) > 0 {
		large := perSize[label(sizes[len(sizes)-1])]
		fmt.Printf("  wait    med=%.0fms → includes the post-exit vmcompute properties call; subtract the baseline wait above to see the guest's own file work\n", large[2])
	}
	fmt.Println()
	fmt.Println("reading the numbers:")
	fmt.Println("  large create → the HCS/vmcompute service itself is slow or wedged")
	fmt.Println("  large stdin  → the guest is slow to READ the pipe (PowerShell start or a loaded guest)")
	fmt.Println("  large wait   → in-guest cost: PowerShell startup, file I/O, or Defender on that volume")
	fmt.Println("  baseline wait ≫ 0 with everything else small → vmcompute round-trip overhead")
}

func noteCreate(ms float64) string {
	if ms > 500 {
		return "abnormal (a healthy CreateProcess is tens of ms)"
	}
	return "healthy (tens of ms)"
}

func noteStdin(ms float64) string {
	if ms > 5000 {
		return "abnormal — the guest feed is the slow phase"
	}
	return "healthy"
}

// baseline times a bare powershell 'exit 0' (no stdin pipe, no file work):
// the pure create + guest-start + wait-notification cost.
func baseline(c hcsshim.Container, count int) error {
	create, wait := []time.Duration{}, []time.Duration{}
	for i := 0; i < count; i++ {
		pc := &hcsshim.ProcessConfig{
			CommandLine:      psExe + ` -NoProfile -NonInteractive -Command "exit 0"`,
			WorkingDirectory: dataMount,
		}
		t0 := time.Now()
		p, err := c.CreateProcess(pc)
		if err != nil {
			return err
		}
		create = append(create, time.Since(t0))
		waitCh := make(chan error, 1)
		go func() { waitCh <- p.Wait() }()
		tw := time.Now()
		werr := <-waitCh
		wait = append(wait, time.Since(tw))
		_ = p.Close()
		if werr != nil {
			return fmt.Errorf("baseline iteration %d wait: %w", i+1, werr)
		}
	}
	fmt.Printf("baseline (powershell 'exit 0', no stdin, no file): n=%d\n", count)
	for _, ph := range []phase{{"create", create}, {"wait", wait}} {
		fmt.Println(ph.line())
	}
	fmt.Println()
	return nil
}

// writeRun reproduces bevin's WriteFileAtomic guest script for the given
// payload size, count times, and returns the per-phase durations.
func writeRun(c hcsshim.Container, size, count int, probed string) (create, stdin, wait []time.Duration, wedged int, err error) {
	content := make([]byte, size)
	for i := range content {
		content[i] = byte('a' + i%26)
	}
	b64 := base64.StdEncoding.EncodeToString(content)
	staged := probed + `\probe.staged`
	final := probed + `\probe.bin`
	if err := os.MkdirAll(probed, 0o755); err != nil {
		return nil, nil, nil, wedged, err
	}
	script := fmt.Sprintf(
		"try { $p='%s'; $s='%s'; $d=Split-Path -Parent $p; if (!(Test-Path -LiteralPath $d)) { New-Item -ItemType Directory -Path $d -Force | Out-Null }; [IO.File]::WriteAllBytes($s, [Convert]::FromBase64String([Console]::In.ReadToEnd().Trim())); Move-Item -LiteralPath $s -Destination $p -Force; exit 0 } catch { [Console]::Error.Write($_.Exception.Message); exit 1 } finally { if (Test-Path -LiteralPath $s) { Remove-Item -LiteralPath $s -Force -ErrorAction SilentlyContinue } }",
		psQuote(final), psQuote(staged))

	for i := 0; i < count; i++ {
		pc := &hcsshim.ProcessConfig{
			CommandLine:      psExe + ` -NoProfile -NonInteractive -Command "` + script + `"`,
			WorkingDirectory: dataMount,
			CreateStdInPipe:  true,
			CreateStdErrPipe: true,
		}
		t0 := time.Now()
		p, err := c.CreateProcess(pc)
		if err != nil {
			return create, stdin, wait, wedged, err
		}
		create = append(create, time.Since(t0))
		tCreate := time.Now()
		stdinW, _, stderr, err := p.Stdio()
		if err != nil {
			_ = p.Kill()
			_ = p.Close()
			return create, stdin, wait, wedged, err
		}
		_, werr := io.WriteString(stdinW, b64)
		cerr := stdinW.Close()
		if werr == nil {
			werr = cerr
		}
		stdin = append(stdin, time.Since(tCreate))
		var errBuf strings.Builder
		go func() { _, _ = io.Copy(&errBuf, io.LimitReader(stderr, 8192)) }()
		waitCh := make(chan error, 1)
		go func() { waitCh <- p.Wait() }()
		tw := time.Now()
		var werrWait error
		select {
		case werrWait = <-waitCh:
		case <-time.After(waitGuard):
			// WEDGED — the exit notification never came. Inspect FIRST:
			// if the guest process is still alive (stuck), it is visible
			// to the guest's own process table right now.
			inspect(c, p.Pid(), final, staged)
			_ = p.Kill()
			werrWait = fmt.Errorf("wait guard hit (120s) — WEDGED")
			wedged++
		}
		wait = append(wait, time.Since(tw))
		code, cerrExit := p.ExitCode()
		_ = p.Close()
		if werr != nil {
			return create, stdin, wait, wedged, fmt.Errorf("iteration %d: stdin feed: %v (stderr: %s)", i+1, werr, strings.TrimSpace(errBuf.String()))
		}
		if werrWait != nil {
			// Wedged: inspected + killed. Keep the (120s) sample and go
			// on — the distribution says whether it recurs.
			log.Printf("iteration %d: WEDGED (exit state: code=%d err=%v) — continuing", i+1, code, cerrExit)
			continue
		}
		if cerrExit != nil || code != 0 {
			return create, stdin, wait, wedged, fmt.Errorf("iteration %d: wait=%v exit=%d err=%v (stderr: %s)", i+1, werrWait, code, cerrExit, strings.TrimSpace(errBuf.String()))
		}
	}
	_ = os.Remove(final)
	return create, stdin, wait, wedged, nil
}

// inspect runs a diagnostic process in the container while the wedged
// process is still (probably) alive. It answers the one question the
// wait alone cannot: alive-and-stuck (a guest startup/I-O stall) vs
// gone-but-undelivered (a lost exit notification).
func inspect(c hcsshim.Container, wedgedPid int, final, staged string) {
	fmt.Printf("---- container inspect (wedged pid %d) ----\n", wedgedPid)
	script := fmt.Sprintf(
		"$w=%d; $f='%s'; $s='%s'; try { Write-Output ('total-processes=' + (Get-Process).Count); Get-Process | Where-Object { $_.ProcessName -match 'powershell|cmd' } | Select-Object Id,ProcessName,Responding | Format-Table -AutoSize | Out-String; Write-Output ('wedged-pid-alive=' + [bool](Get-Process -Id $w -ErrorAction SilentlyContinue)); Write-Output ('final-exists=' + (Test-Path -LiteralPath $f)); Write-Output ('staged-exists=' + (Test-Path -LiteralPath $s)) } catch { [Console]::Error.Write($_.Exception.Message) }",
		wedgedPid, psQuote(final), psQuote(staged))
	pc := &hcsshim.ProcessConfig{
		CommandLine:      psExe + ` -NoProfile -NonInteractive -Command "` + script + `"`,
		WorkingDirectory: dataMount,
		CreateStdOutPipe: true,
		CreateStdErrPipe: true,
	}
	p, err := c.CreateProcess(pc)
	if err != nil {
		fmt.Printf("inspect: create failed: %v\n", err)
		return
	}
	defer p.Close()
	_, stdout, stderr, _ := p.Stdio()
	var out, errb strings.Builder
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(&out, io.LimitReader(stdout, 65536)); done <- struct{}{} }()
	go func() { _, _ = io.Copy(&errb, io.LimitReader(stderr, 8192)); done <- struct{}{} }()
	waitCh := make(chan error, 1)
	go func() { waitCh <- p.Wait() }()
	select {
	case <-waitCh:
	case <-time.After(30 * time.Second):
		fmt.Println("inspect: timed out (30s) — killing the inspector")
		_ = p.Kill()
		<-waitCh
	}
	_ = p.Close()
	fmt.Print(out.String())
	if errb.Len() > 0 {
		fmt.Println("inspect stderr:", errb.String())
	}
	fmt.Println("---- inspect done")
}

func psQuote(s string) string { return strings.ReplaceAll(s, "'", "''") }

func isAdmin() bool {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return false
	}
	defer windows.CloseHandle(windows.Handle(tok))
	return tok.IsElevated()
}
