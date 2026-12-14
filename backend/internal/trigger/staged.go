package trigger

import "sync"

// stagedRights 是 1003 在 readLoop 上的非阻塞暂存。
// 不得在回调里拿 Rights 写锁：评估持读锁做 SQLite CAS 时，写锁会卡住读循环。
// 同连接后续 3005 通过 overlay 看到暂存，保持「先 1003 再 3005」的帧序。
type stagedRights struct {
	mu         sync.Mutex
	gen        uint64
	hasLogin   bool
	qotLogined bool
	hasRight   bool
	usRight    int32
}

func (s *stagedRights) reset(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen = gen
	s.hasLogin = false
	s.qotLogined = false
	s.hasRight = false
	s.usRight = 0
}

func (s *stagedRights) stageLogin(gen uint64, v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		return
	}
	s.hasLogin = true
	s.qotLogined = v
}

func (s *stagedRights) stageRight(gen uint64, raw int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		return
	}
	s.hasRight = true
	s.usRight = raw
}

func (s *stagedRights) overlay(tok QualifyToken) QualifyToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != tok.Generation {
		return tok
	}
	if s.hasLogin {
		tok.QotLogined = s.qotLogined
	}
	if s.hasRight {
		tok.UsQotRight = s.usRight
		tok.UsKnown = true
	}
	return tok
}

func (s *stagedRights) take(gen uint64) (login *bool, right *int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		return nil, nil
	}
	if s.hasLogin {
		v := s.qotLogined
		login = &v
		s.hasLogin = false
	}
	if s.hasRight {
		v := s.usRight
		right = &v
		s.hasRight = false
	}
	return login, right
}
