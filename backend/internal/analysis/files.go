package analysis

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Files 管理私有正文文件（Brief v2 §5；Codex 评审 R1 后修订）：
//   - 路径只能由后端 UUID 生成；文件键形如 "inputs/<uuid>.json" 或
//     "reports/<uuid>.<lease前8hex>.<digest前16hex>.json"，任何含分隔符/".."/
//     非法字符的键拒绝。
//   - 报告键包含**内容摘要**：同一 (task, lease) 下不同内容落到不同文件，并发
//     提交互不覆盖；同内容落同一文件，字节相同，重复写无害。
//   - 写入：临时文件 → fsync → 原子改名；目录 0700，文件 0600。
//     Windows ACL 由部署验收另行核对（POSIX 位不是 Windows 权限验收的替代）。
//   - 已存在同键文件：内容摘要一致 → 视为已发布（幂等）；不一致 → 存储错误
//     （键含摘要，正常路径不可能发生）。
//   - 读取必须核对 sha256 摘要；不符 → ErrDigestMismatch，调用方显示存储错误，
//     绝不把可疑内容当报告展示。
type Files struct {
	root string
}

var (
	ErrDigestMismatch = errors.New("analysis: 文件摘要不符（存储错误）")
	ErrBadFileKey     = errors.New("analysis: 非法文件键")
	ErrTooLarge       = errors.New("analysis: 超过大小上限")
)

// NewFiles 建立 root 下的 inputs/ reports/ inbox/ 子目录。
func NewFiles(root string) (*Files, error) {
	if root == "" {
		return nil, errors.New("analysis: 目录为空")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{"inputs", "reports", "inbox", filepath.Join("inbox", "processed"), filepath.Join("inbox", "rejected")} {
		if err := os.MkdirAll(filepath.Join(abs, d), 0o700); err != nil {
			return nil, fmt.Errorf("analysis: mkdir %s: %w", d, err)
		}
	}
	return &Files{root: abs}, nil
}

// Root 返回绝对根目录（日志/验收用）。
func (f *Files) Root() string { return f.root }

// InboxDir 是文件模式回传目录：<root>/inbox。
func (f *Files) InboxDir() string { return filepath.Join(f.root, "inbox") }

// Digest 返回 sha256 hex。
func Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// InputKey / ReportKey 由 UUID 与租约前缀构造；不接受外部输入。
func InputKey(taskID string) (string, error) {
	if !isUUID(taskID) {
		return "", ErrBadFileKey
	}
	return "inputs/" + taskID + ".json", nil
}

// ReportKey 由任务 ID、租约前缀与内容摘要前缀构成（R1：内容身份进文件名）。
func ReportKey(taskID, leaseToken, digest string) (string, error) {
	if !isUUID(taskID) || len(leaseToken) < 8 || len(digest) < 16 || !isHex(leaseToken) || !isHex(digest) {
		return "", ErrBadFileKey
	}
	return "reports/" + taskID + "." + leaseToken[:8] + "." + digest[:16] + ".json", nil
}

func isHex(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// resolve 把文件键映射到 root 下的绝对路径，拒绝一切逃逸。
func (f *Files) resolve(key string) (string, error) {
	if key == "" || strings.ContainsAny(key, `\:`) || strings.Contains(key, "..") {
		return "", ErrBadFileKey
	}
	parts := strings.Split(key, "/")
	if len(parts) != 2 || (parts[0] != "inputs" && parts[0] != "reports") {
		return "", ErrBadFileKey
	}
	name := parts[1]
	if !strings.HasSuffix(name, ".json") {
		return "", ErrBadFileKey
	}
	base := strings.TrimSuffix(name, ".json")
	// inputs/<uuid> 或 reports/<uuid>.<8 hex>.<16 hex>
	segs := strings.Split(base, ".")
	if !isUUID(segs[0]) {
		return "", ErrBadFileKey
	}
	switch parts[0] {
	case "inputs":
		if len(segs) != 1 {
			return "", ErrBadFileKey
		}
	case "reports":
		if len(segs) != 3 || len(segs[1]) != 8 || len(segs[2]) != 16 || !isHex(segs[1]) || !isHex(segs[2]) {
			return "", ErrBadFileKey
		}
	}
	p := filepath.Join(f.root, parts[0], name)
	if !strings.HasPrefix(p, f.root+string(filepath.Separator)) {
		return "", ErrBadFileKey
	}
	return p, nil
}

// Write 原子写入不可变文件。已存在同键文件时：内容一致 → 幂等返回（不重写）；
// 不一致 → 错误（键含摘要时不可能，出现即存储损坏）。返回摘要与字节数。
func (f *Files) Write(key string, raw []byte, maxBytes int) (digest string, size int64, err error) {
	if len(raw) > maxBytes {
		return "", 0, ErrTooLarge
	}
	p, err := f.resolve(key)
	if err != nil {
		return "", 0, err
	}
	digest = Digest(raw)
	if existing, rerr := os.ReadFile(p); rerr == nil {
		if Digest(existing) == digest {
			return digest, int64(len(raw)), nil // 已发布同一内容
		}
		return "", 0, fmt.Errorf("analysis: 文件已存在且内容不同，拒绝覆盖: %s", key)
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return "", 0, fmt.Errorf("analysis: create temp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = tmp.Close(); _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, os.ErrPermission) {
		// Windows 上 Chmod 只影响只读位；忽略不支持的情况
		_ = err
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return "", 0, fmt.Errorf("analysis: write temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return "", 0, fmt.Errorf("analysis: fsync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", 0, fmt.Errorf("analysis: close temp: %w", err)
	}
	if err := os.Rename(tmpName, p); err != nil {
		_ = os.Remove(tmpName)
		return "", 0, fmt.Errorf("analysis: rename: %w", err)
	}
	return digest, int64(len(raw)), nil
}

// Read 读取并核对摘要。
func (f *Files) Read(key, expectDigest string, maxBytes int) ([]byte, error) {
	p, err := f.resolve(key)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(p)
	if err != nil {
		return nil, fmt.Errorf("analysis: 引用文件缺失: %w", err)
	}
	if info.Size() > int64(maxBytes) {
		return nil, ErrTooLarge
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	if Digest(raw) != expectDigest {
		return nil, ErrDigestMismatch
	}
	return raw, nil
}

// Exists 报告引用文件是否存在（备份/恢复时的引用完整性检查）。
func (f *Files) Exists(key string) bool {
	p, err := f.resolve(key)
	if err != nil {
		return false
	}
	_, err = os.Stat(p)
	return err == nil
}

// Remove 删除孤儿文件（数据库未引用的旧租约报告）。只接受合法键。
func (f *Files) Remove(key string) error {
	p, err := f.resolve(key)
	if err != nil {
		return err
	}
	return os.Remove(p)
}
