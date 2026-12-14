package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/portfolio"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

func newTestServer(t *testing.T, st *store.Store) (*Server, *rules.Engine) {
	t.Helper()
	srv, eng, _ := newTestServerWithAuth(t, st, "", ExecutorAuth{})
	return srv, eng
}

// newTestServerWithAuth 构造带管理/执行器凭据的测试服务（3A 路由矩阵测试用）。
func newTestServerWithAuth(t *testing.T, st *store.Store, adminToken string, exec ExecutorAuth) (*Server, *rules.Engine, *analysis.Service) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	files, err := analysis.NewFiles(filepath.Join(t.TempDir(), "analysis"))
	if err != nil {
		t.Fatal(err)
	}
	var an *analysis.Service
	if st != nil {
		an = analysis.NewService(log, st, files)
	}
	eng := rules.NewEngine()
	return New(log, eng, portfolio.NewService(log, st, ""), an, st, adminToken, exec), eng, an
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// 正常路径：落库→发布，列表可见，price 为十进制字符串。
func TestAddRulePersistsThenPublishes(t *testing.T) {
	st := openTestStore(t)
	srv, eng := newTestServer(t, st)
	h := srv.Handler()

	body := `{"code":"US.AAPL","direction":"below","price":"180.25","note":"跌破止损"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/rules", strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"price":"180.25"`) {
		t.Errorf("响应 price 应为十进制字符串: %s", rec.Body.String())
	}
	if got := len(eng.List()); got != 1 {
		t.Fatalf("引擎应有 1 条规则，got %d", got)
	}
	persisted, err := st.ListRules()
	if err != nil || len(persisted) != 1 {
		t.Fatalf("库中应有 1 条规则: %v %d", err, len(persisted))
	}
}

// 验收条款：注入 DB 写失败 → API 报 500，引擎无幽灵规则。
func TestAddRuleDBFailureLeavesNoGhost(t *testing.T) {
	st := openTestStore(t)
	_ = st.Close() // 注入失败：库已关闭，写入必败
	srv, eng := newTestServer(t, st)
	h := srv.Handler()

	body := `{"code":"US.AAPL","direction":"below","price":"180.25","note":"x"}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/rules", strings.NewReader(body)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("DB 失败应 500，got %d: %s", rec.Code, rec.Body.String())
	}
	if got := len(eng.List()); got != 0 {
		t.Fatalf("引擎不应有幽灵规则，got %d 条", got)
	}
}

// 输入校验：>6 位小数、科学计数法、裸 number 一律 400。
func TestAddRuleRejectsInvalidPrice(t *testing.T) {
	st := openTestStore(t)
	srv, _ := newTestServer(t, st)
	h := srv.Handler()
	for name, body := range map[string]string{
		"7位小数":     `{"code":"US.AAPL","direction":"below","price":"180.1234567","note":"x"}`,
		"科学计数法":    `{"code":"US.AAPL","direction":"below","price":"1e2","note":"x"}`,
		"裸 number": `{"code":"US.AAPL","direction":"below","price":180.25,"note":"x"}`,
		"负价":       `{"code":"US.AAPL","direction":"below","price":"-1","note":"x"}`,
		"零价":       `{"code":"US.AAPL","direction":"below","price":"0","note":"x"}`,
		"方向非法":     `{"code":"US.AAPL","direction":"sideways","price":"1","note":"x"}`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/rules", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s 应 400，got %d", name, rec.Code)
		}
	}
}

func TestAddRuleRejectsEmptyNote(t *testing.T) {
	st := openTestStore(t)
	srv, eng := newTestServer(t, st)
	h := srv.Handler()
	for name, body := range map[string]string{
		"缺 note":  `{"code":"US.AAPL","direction":"below","price":"180.25"}`,
		"空白 note": `{"code":"US.AAPL","direction":"below","price":"180.25","note":"   "}`,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/rules", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s 应 400，got %d: %s", name, rec.Code, rec.Body.String())
		}
	}
	if len(eng.List()) != 0 {
		t.Fatal("空 note 不得入库")
	}
	// 原文空白保留（trim 只用于判空）
	body := `{"code":"US.AAPL","direction":"below","price":"180.25","note":"  留空白  "}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/rules", strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("带空白的原文 note 应 201，got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"note":"  留空白  "`) {
		t.Errorf("应保留原文空白: %s", rec.Body.String())
	}
}
