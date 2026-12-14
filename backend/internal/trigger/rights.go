package trigger

import "sync"

// QualifyToken 是持读锁时拍下的资格快照。CAS 前必须再比对，且比对函数内部不得加锁。
type QualifyToken struct {
	Generation     uint64
	RightsRevision uint64
	UsQotRight     int32
	UsKnown        bool
	QotLogined     bool
	Evaluate       bool
}

func (t QualifyToken) AllowsTrigger() bool {
	return t.Evaluate && t.QotLogined && AllowsUSRealtime(t.UsQotRight, t.UsKnown)
}

// Rights 把 generation / rights_revision / us_qot_right / qot_logined / evaluate
// 放在同一把 RWMutex 后面。写锁：重连、1003、应用引导、evaluate 开关。
// 读锁贯穿 EvaluateAndCommitQualified。
type Rights struct {
	mu         sync.RWMutex
	generation uint64
	revision   uint64
	usRight    int32
	usKnown    bool
	qotLogined bool
	evaluate   bool
}

func NewRights(evaluate bool) *Rights {
	return &Rights{evaluate: evaluate}
}

func (r *Rights) RLock()   { r.mu.RLock() }
func (r *Rights) RUnlock() { r.mu.RUnlock() }

// BeginGeneration 重连时调用：世代+1、权限未知、revision+1。
func (r *Rights) BeginGeneration() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.generation++
	r.usKnown = false
	r.usRight = 0
	r.qotLogined = false
	r.revision++
	return r.generation
}

func (r *Rights) SnapshotLocked() QualifyToken {
	return QualifyToken{
		Generation:     r.generation,
		RightsRevision: r.revision,
		UsQotRight:     r.usRight,
		UsKnown:        r.usKnown,
		QotLogined:     r.qotLogined,
		Evaluate:       r.evaluate,
	}
}

func (r *Rights) MatchesLocked(tok QualifyToken) bool {
	return r.SnapshotLocked() == tok
}

func (r *Rights) Snapshot() QualifyToken {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.SnapshotLocked()
}

func (r *Rights) ApplyQotRight(raw int32) {
	r.ApplyQotRightFor(r.Snapshot().Generation, raw)
}

func (r *Rights) ApplyQotRightFor(gen uint64, raw int32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation != gen {
		return false
	}
	r.usRight = raw
	r.usKnown = true
	r.revision++
	return true
}

func (r *Rights) ApplyConnStatus(qotLogined bool) {
	r.ApplyConnStatusFor(r.Snapshot().Generation, qotLogined)
}

func (r *Rights) ApplyConnStatusFor(gen uint64, qotLogined bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation != gen {
		return false
	}
	r.qotLogined = qotLogined
	r.revision++
	return true
}

func (r *Rights) SnapshotForBootstrap() (gen, rev uint64) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.generation, r.revision
}

// ApplyBootstrap 仅当 (generation, revision) 仍等于发出引导时的快照才写入。
func (r *Rights) ApplyBootstrap(gen, rev uint64, raw int32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation != gen || r.revision != rev {
		return false
	}
	r.usRight = raw
	r.usKnown = true
	r.revision++
	return true
}

func (r *Rights) SetEvaluate(v bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evaluate = v
}

func (r *Rights) SetQotLogined(v bool) {
	r.SetQotLoginedFor(r.Snapshot().Generation, v)
}

func (r *Rights) SetQotLoginedFor(gen uint64, v bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation != gen {
		return false
	}
	if r.qotLogined == v {
		return true
	}
	r.qotLogined = v
	r.revision++
	return true
}
