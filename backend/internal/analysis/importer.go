package analysis

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

// ImportInbox 把文件模式回传（<root>/inbox/*.json）导入同一 Complete 校验器。
//
// 文件名不可信：任务 ID 与租约只从文件内容读取；文件存在不等于完成，只有
// Complete 事务成功才算完成。处理后文件移入 processed/ 或 rejected/（附
// .err 说明）；写锁忙时原地保留等待下一轮。
func (s *Service) ImportInbox(ctx context.Context, exec Executor) {
	dir := s.files.InboxDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.log.Warn("analysis: 读 inbox 失败", "err", err)
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.Size() > int64(MaxResultBytes)+64<<10 {
			s.reject(p, e.Name(), "file exceeds result size limit")
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			s.log.Warn("analysis: 读回传文件失败", "file", e.Name(), "err", err)
			continue
		}
		var req CompleteRequest
		if err := strictDecode(raw, &req); err != nil {
			s.reject(p, e.Name(), "invalid json: "+err.Error())
			continue
		}
		if _, err := s.Complete(ctx, exec, req); err != nil {
			if errors.Is(err, store.ErrAnalysisBusy) {
				continue // 下一轮再试
			}
			s.reject(p, e.Name(), err.Error())
			continue
		}
		dst := filepath.Join(dir, "processed", e.Name())
		if err := os.Rename(p, dst); err != nil {
			s.log.Warn("analysis: 移动已处理文件失败", "file", e.Name(), "err", err)
		}
	}
}

func (s *Service) reject(p, name, reason string) {
	dst := filepath.Join(filepath.Dir(p), "rejected", name)
	if err := os.Rename(p, dst); err != nil {
		s.log.Warn("analysis: 移动被拒文件失败", "file", name, "err", err)
		return
	}
	_ = os.WriteFile(dst+".err", []byte(reason+"\n"), 0o600)
	s.log.Warn("analysis: 回传文件被拒", "file", name, "reason", reason)
}
