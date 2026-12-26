//go:build !windows

package terminal

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// closeGracePeriod 是 Close 等待 shell 挂断的最长时间，超时后只对会话首进程升级
// 到 SIGKILL。留成变量，测试不必真等 5 秒。
var closeGracePeriod = 5 * time.Second

// newTerminalImpl 创建一个新的终端实例。
// 它会尝试根据用户配置文件查找默认 shell，如果失败则回退到常见 shell。
// 优先以交互模式启动 shell，如果不支持则回退到非交互模式。
func newTerminalImpl() (*terminalImpl, error) {
	shell := ""
	// 从 /etc/passwd 获取用户默认 shell
	userHomeDir, err := os.UserHomeDir() // 获取当前用户的主目录
	if err == nil {
		passwdContent, err := os.ReadFile("/etc/passwd")
		if err == nil {
			for _, line := range strings.Split(string(passwdContent), "\n") {
				if strings.Contains(line, userHomeDir) {
					parts := strings.Split(line, ":")
					if len(parts) >= 7 && parts[6] != "" {
						shell = parts[6]
						//log.Printf("Found shell from /etc/passwd: %s for user home: %s\n", shell, userHomeDir)
						break
					}
				}
			}
		} else {
			log.Printf("Error reading /etc/passwd: %v\n", err)
		}
	} else {
		log.Printf("Error getting user home directory: %v\n", err)
	}

	// 验证从 /etc/passwd 获取的 shell 是否可用
	if shell != "" {
		if _, err := exec.LookPath(shell); err != nil {
			log.Printf("Shell '%s' from /etc/passwd not found in PATH, falling back.\n", shell)
			shell = "" // 默认 shell 不可用，清空以进入回退逻辑
		}
	}

	// 回退到默认 shell 列表
	defaultShells := []string{"zsh", "bash", "sh"}
	if shell == "" {
		log.Println("Shell not found or invalid, trying default shells.")
		for _, s := range defaultShells {
			if _, err := exec.LookPath(s); err == nil {
				shell = s
				log.Printf("Using default shell: %s\n", shell)
				break
			}
		}
	}

	if shell == "" {
		return nil, fmt.Errorf("no supported shell found among %v", defaultShells)
	}

	cmd := buildMotdShellCommand(shell)
	cmd.Env = append(os.Environ(), // 继承系统环境变量
		"TERM=xterm-256color", // 设置终端类型，提高兼容性
		"LANG=C.UTF-8",        // 设置语言环境为 UTF-8
		"LC_ALL=C.UTF-8",      // 强制所有本地化变量为 UTF-8
	)

	tty, err := pty.Start(cmd)
	if err != nil {
		// 回退到原始启动逻辑（直接启动 shell，再无参数）
		cmd = exec.Command(shell)
		cmd.Env = append(os.Environ(),
			"TERM=xterm-256color",
			"LANG=C.UTF-8",
			"LC_ALL=C.UTF-8",
		)
		tty, err = pty.Start(cmd)
		if err != nil {
			return nil, fmt.Errorf("failed to start pty with argv0 prelude and plain shell: %v", err)
		}
	}

	// 设置初始终端大小
	pty.Setsize(tty, &pty.Winsize{Rows: 24, Cols: 80})

	return &terminalImpl{
		shell: shell,
		term: &unixTerminal{
			tty: tty,
			cmd: cmd,
		},
	}, nil
}

const motdShellPrelude = "for f in /etc/update-motd.d/*; do [ -e \"$f\" ] && [ -x \"$f\" ] && \"$f\"; done; [ -r /etc/motd ] && cat /etc/motd; exec \"$1\""

func buildMotdShellCommand(shell string) *exec.Cmd {
	return exec.Command("/bin/sh", "-c", motdShellPrelude, "komari-motd", shell)
}

// unixTerminal 实现了 Unix 系统下的终端接口。
type unixTerminal struct {
	tty *os.File  // 伪终端设备文件
	cmd *exec.Cmd // 启动的 shell 进程命令

	closeOnce sync.Once
	closeErr  error
}

// Close 关闭终端：只挂断持有该 PTY 的 shell（会话首进程），不向整个进程组发信号。
//
// 旧实现对 -pgid 依次发 SIGTERM/SIGKILL，会把从 Web SSH 里启动的后台任务（nohup、
// 守护进程，以及部分多路复用器的子进程）一并杀掉，而这些进程跟浏览器标签页无关。
// 现在跟真实终端关窗一致：先给会话首进程 SIGHUP，超时后只对这一个 PID 升级到
// SIGKILL，最后关闭 PTY master——内核会向该终端的前台进程组补发 SIGHUP，前台程序
// （vim、sleep 之类）照常退出，忽略 SIGHUP 的后台任务继续存活。
func (t *unixTerminal) Close() error {
	t.closeOnce.Do(func() { t.closeErr = t.close() })
	return t.closeErr
}

func (t *unixTerminal) close() error {
	if t.cmd == nil || t.cmd.Process == nil {
		return fmt.Errorf("terminal process is already nil or not started")
	}
	pid := t.cmd.Process.Pid

	log.Printf("Sending SIGHUP to web ssh session leader %d...\n", pid)
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil && !errors.Is(err, syscall.ESRCH) {
		log.Printf("Failed to send SIGHUP to PID %d: %v\n", pid, err)
	}

	done := make(chan error, 1)
	go func() {
		// 等待命令退出。如果命令已经退出，Wait()会立即返回。
		done <- t.cmd.Wait()
	}()

	var waitErr error
	select {
	case waitErr = <-done:
		// 进程已退出
	case <-time.After(closeGracePeriod):
		// 超时未退出，只对会话首进程升级为 SIGKILL，不动进程组里的其它进程
		log.Printf("Web ssh session leader %d ignored SIGHUP, sending SIGKILL\n", pid)
		_ = syscall.Kill(pid, syscall.SIGKILL)
		waitErr = <-done
	}

	// 关闭 PTY master：释放 fd，让 readOutput 的阻塞读立刻返回，
	// 同时由内核向前台进程组补发 SIGHUP。
	if t.tty != nil {
		_ = t.tty.Close()
	}

	// 进程已经退出就算正常关闭，无论是正常退出还是被信号终止。
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return nil
	}
	if waitErr != nil {
		log.Printf("Failed to reap web ssh session leader %d: %v\n", pid, waitErr)
		return fmt.Errorf("failed to close web ssh session leader %d: %w", pid, waitErr)
	}
	return nil
}

// Read 从伪终端读取数据。
func (t *unixTerminal) Read(p []byte) (int, error) {
	if t.tty == nil {
		return 0, fmt.Errorf("tty is nil")
	}
	return t.tty.Read(p)
}

// Write 向伪终端写入数据。
func (t *unixTerminal) Write(p []byte) (int, error) {
	if t.tty == nil {
		return 0, fmt.Errorf("tty is nil")
	}
	return t.tty.Write(p)
}

// Resize 调整伪终端的大小。
func (t *unixTerminal) Resize(cols, rows int) error {
	if t.tty == nil {
		return fmt.Errorf("tty is nil")
	}
	return pty.Setsize(t.tty, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
}

// Wait 等待 shell 进程退出。
func (t *unixTerminal) Wait() error {
	if t.cmd == nil {
		return fmt.Errorf("command is nil")
	}
	return t.cmd.Wait()
}
