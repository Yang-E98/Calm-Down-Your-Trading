package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
)

const maxStderrBytes = 64 << 10 // stderr 截断上限 64 KiB（BRIEF-20261207 v2 §2.1-C）

// RunInput 是传递给模型 Runner 的全部纯数据输入，绝不含任何凭据或租约。
type RunInput struct {
	Prompt          string
	SchemaFile      string
	WorkDir         string
	MaxBytes        int
	ReasoningEffort string // 可选按次覆盖（仅允许 low/medium/high，空串沿用 config.toml）
}

// Runner 抽象模型调用后端（首版 Codex CLI，预留 Cursor CLI 等二期扩展点）。
type Runner interface {
	Run(ctx context.Context, in RunInput) (reportJSON []byte, stderr string, err error)
}

// CodexRunner 以只读沙箱 + 严格 JSON Schema 调用官方 Codex CLI（ChatGPT Plus 订阅）。
type CodexRunner struct {
	Bin       string
	CodexHome string
	Model     string
}

func (r *CodexRunner) Run(ctx context.Context, in RunInput) ([]byte, string, error) {
	outPath := filepath.Join(in.WorkDir, "report.json")
	args := []string{
		"exec",
		"--ephemeral",
		"--skip-git-repo-check",
		"--ignore-rules",
		"--strict-config",
		"--sandbox", "read-only",
		"--cd", in.WorkDir,
		"--output-schema", in.SchemaFile,
		"--output-last-message", outPath,
	}
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	switch in.ReasoningEffort {
	case "low", "medium", "high":
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", in.ReasoningEffort))
	}
	args = append(args, "-")

	cmd := exec.CommandContext(ctx, r.Bin, args...)
	cmd.Dir = in.WorkDir
	cmd.Env = sanitizeEnv(os.Environ(), r.CodexHome)
	cmd.Stdin = strings.NewReader(in.Prompt)
	var stdoutBuf, stderrBuf cappedBuffer
	stdoutBuf.limit = maxStderrBytes
	stderrBuf.limit = maxStderrBytes
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, stderrBuf.String(), fmt.Errorf("codex exec failed (%w): %v", ctxErr, err)
		}
		return nil, stderrBuf.String(), fmt.Errorf("codex exec failed: %w", err)
	}
	raw, err := readFileCapped(outPath, in.MaxBytes)
	if err != nil {
		return nil, stderrBuf.String(), fmt.Errorf("read output-last-message: %w", err)
	}
	return raw, stderrBuf.String(), nil
}

// sanitizeEnv 仅白名单保留最小运行环境，显式剥离 executor_token、API Key、代理及未知变量。
func sanitizeEnv(base []string, codexHome string) []string {
	allow := map[string]bool{
		"PATH":   true,
		"HOME":   true,
		"USER":   true,
		"LANG":   true,
		"LC_ALL": true,
		"TZ":     true,
		"TMPDIR": true,
	}
	out := make([]string, 0, len(allow)+1)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok && allow[k] {
			out = append(out, kv)
		}
	}
	if codexHome != "" {
		out = append(out, "CODEX_HOME="+codexHome)
	}
	return out
}

// classifyCLIError 把 CLI 错误映射为后端接受的受限 ErrorKind。
func classifyCLIError(err error, stderr string) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return analysis.ErrorKindTimeout
	}
	low := strings.ToLower(err.Error() + "\n" + stderr)
	for _, kw := range []string{"rate limit", "usage limit", "quota", "too many requests", "429"} {
		if strings.Contains(low, kw) {
			return analysis.ErrorKindQuotaExhausted
		}
	}
	for _, kw := range []string{"not logged in", "unauthorized", "token expired", "invalid_grant", "authentication", "please log in", "401"} {
		if strings.Contains(low, kw) {
			return analysis.ErrorKindAuthExpired
		}
	}
	return analysis.ErrorKindTransient
}

func readFileCapped(path string, maxBytes int) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > int64(maxBytes) {
		return nil, analysis.ErrTooLarge
	}
	return os.ReadFile(path)
}

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	rem := c.limit - c.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			c.buf.Write(p)
		} else {
			c.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string { return c.buf.String() }
