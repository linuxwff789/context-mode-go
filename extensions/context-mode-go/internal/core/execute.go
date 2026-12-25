package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type execOutcome struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	Killed   string // "", "timeout", "cancel", "signal"
	Signal   string
	StartErr error
}

type cappedBuffer struct {
	buf bytes.Buffer
	max int
	n   int64
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.n+int64(len(p)) > int64(b.max) {
		room := int64(b.max) - b.n
		if room > 0 {
			b.buf.Write(p[:room])
			b.n += room
		}
		// Report full length so the child does not see a short write.
		return len(p), nil
	}
	b.buf.Write(p)
	b.n += int64(len(p))
	return len(p), nil
}

// strippedEnvKeys mirrors the official child environment scrub.
func strippedEnvKey(key string) bool {
	up := strings.ToUpper(key)
	if up == "NODE_OPTIONS" || up == "NODE_REPL_EXTERNAL_MODULE" || up == "NODE_V8_COVERAGE" || up == "BUN_OPTIONS" || up == "DENO_OPTIONS" {
		return true
	}
	return strings.HasPrefix(up, "NODE_") && strings.HasSuffix(up, "_OPTIONS")
}

func buildChildEnv(extra map[string]string) []string {
	var out []string
	hasPythonUTF8 := false
	for _, kv := range os.Environ() {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		key := kv[:i]
		if strippedEnvKey(key) {
			continue
		}
		if strings.EqualFold(key, "PYTHONUTF8") {
			hasPythonUTF8 = true
		}
		out = append(out, kv)
	}
	if !hasPythonUTF8 {
		out = append(out, "PYTHONUTF8=1")
	}
	merged := map[string]string{"NO_COLOR": "1", "FORCE_COLOR": "0"}
	for k, v := range extra {
		merged[k] = v
	}
	for k, v := range merged {
		out = setEnv(out, k, v)
	}
	return out
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func runtimeFor(lang string) string {
	candidates := func(l string) []string {
		switch l {
		case "shell":
			return []string{"bash", "sh"}
		case "powershell":
			return []string{"pwsh", "powershell"}
		case "javascript", "typescript":
			return []string{"node"}
		case "python":
			return []string{"python3", "python"}
		default:
			return []string{l}
		}
	}
	for _, name := range candidates(lang) {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func takesDashC(lang, runtime string) bool {
	if lang == "shell" {
		return true
	}
	base := strings.ToLower(filepath.Base(runtime))
	switch base {
	case "sh", "bash", "zsh", "dash", "ksh", "fish":
		return true
	}
	return false
}

func scriptExt(lang string) string {
	switch lang {
	case "javascript":
		return ".js"
	case "typescript":
		return ".ts"
	case "python":
		return ".py"
	case "powershell":
		return ".ps1"
	case "ruby":
		return ".rb"
	case "perl":
		return ".pl"
	case "php":
		return ".php"
	case "lua":
		return ".lua"
	case "r":
		return ".r"
	}
	return ""
}

func scriptText(lang, code string) string {
	if lang == "powershell" {
		return "\uFEFF[Console]::OutputEncoding = [System.Text.Encoding]::UTF8\n" + code
	}
	return code
}

// runProcess runs argv in cwd and captures stdout/stderr. On timeout it kills
// the whole process group.
func runProcess(ctx context.Context, argv []string, cwd string, env []string, timeout time.Duration) execOutcome {
	if len(argv) == 0 {
		return execOutcome{StartErr: errors.New("empty argv")}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout := &cappedBuffer{max: 128 << 20}
	stderr := &cappedBuffer{max: 16 << 20}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return execOutcome{StartErr: err}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var timer <-chan time.Time
	var tm *time.Timer
	if timeout > 0 {
		tm = time.NewTimer(timeout)
		defer tm.Stop()
		timer = tm.C
	}
	killed := ""
	select {
	case err := <-done:
		return finishOutcome(cmd, stdout, stderr, err, "")
	case <-timer:
		killed = "timeout"
		killGroup(cmd)
		err := <-done
		return finishOutcome(cmd, stdout, stderr, err, killed)
	case <-ctx.Done():
		killed = "cancel"
		killGroup(cmd)
		err := <-done
		return finishOutcome(cmd, stdout, stderr, err, killed)
	}
}

func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err == nil && pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	} else {
		_ = cmd.Process.Kill()
	}
}

func finishOutcome(cmd *exec.Cmd, stdout, stderr *cappedBuffer, err error, killed string) execOutcome {
	out := execOutcome{Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes(), Killed: killed}
	if err == nil {
		out.ExitCode = 0
		return out
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
			if ws.Exited() {
				out.ExitCode = ws.ExitStatus()
			} else if ws.Signaled() {
				out.ExitCode = -1
				out.Signal = ws.Signal().String()
			}
		} else {
			out.ExitCode = ee.ExitCode()
		}
		return out
	}
	out.StartErr = err
	return out
}

func capBytes(s string, cap int) string {
	if len(s) <= cap {
		return s
	}
	end := cap
	for end > 0 && end < len(s) && !utf8Start(s[end]) {
		end--
	}
	return s[:end]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// ignore unused import guard for context (used by Execute)
var _ = context.Background
var _ = fmt.Sprintf
