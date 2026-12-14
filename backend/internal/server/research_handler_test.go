package server

import (
	"context"
	"encoding/json"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/research"
	"net/http"
	"testing"
)

type researchFake struct{ fail bool }

func (*researchFake) ConnectionID() uint64  { return 1 }
func (*researchFake) Done() <-chan struct{} { return nil }
func (*researchFake) Accounts(context.Context) ([]provider.Account, error) {
	return []provider.Account{{AccountID: "101", TrdEnv: "REAL", AccStatus: "ACTIVE", AccStatusPresent: true, AccType: "CASH", TrdMarketAuth: []string{"US"}}}, nil
}
func (*researchFake) ResearchFunds(context.Context, string) (provider.ResearchFunds, error) {
	return provider.ResearchFunds{}, provider.ErrResearchUnavailable
}
func (b *researchFake) ResearchPositions(context.Context, string) ([]provider.ResearchPosition, error) {
	if b.fail {
		return nil, provider.ErrResearchUnavailable
	}
	return []provider.ResearchPosition{}, nil
}
func (*researchFake) ResearchInstruments(context.Context, []string) ([]provider.ResearchInstrument, error) {
	panic("empty holdings must not query static")
}
func TestResearchAuthAndResponse(t *testing.T) {
	for _, tc := range []struct {
		name, admin, executor, token string
		want                         int
	}{{"admin", adminTok, execTok, adminTok, 200}, {"executor", adminTok, execTok, execTok, 401}, {"missing", adminTok, execTok, "", 401}, {"equal", adminTok, adminTok, adminTok, 200}, {"disabled", "", execTok, "", 503}} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(nil, nil, nil, nil, nil, tc.admin, ExecutorAuth{ID: "test", Token: tc.executor})
			b := &researchFake{}
			s.research = research.New("", func() (provider.ResearchBroker, func() bool) { return b, func() bool { return true } })
			r := do(s.Handler(), "GET", "/api/v1/research/context", tc.token, "", nil)
			if r.Code != tc.want || r.Header().Get("Cache-Control") != "no-store" {
				t.Fatal(r.Code, r.Body.String())
			}
			if tc.want == 200 {
				var o map[string]any
				_ = json.Unmarshal(r.Body.Bytes(), &o)
				if o["status"] != "partial" || len(o["items"].([]any)) != 0 {
					t.Fatal(o)
				}
				r = do(s.Handler(), "GET", "/api/v1/research/context", tc.token, "", nil)
				if r.Code != 429 || r.Header().Get("Retry-After") != "30" {
					t.Fatal(r.Code)
				}
			}
		})
	}
	s := New(nil, nil, nil, nil, nil, adminTok, ExecutorAuth{})
	r := do(s.Handler(), "GET", "/api/v1/research/context", "", "", map[string]string{"Authorization": adminTok})
	if r.Code != http.StatusUnauthorized {
		t.Fatal("bare token accepted")
	}
	b := &researchFake{fail: true}
	s.research = research.New("", func() (provider.ResearchBroker, func() bool) { return b, func() bool { return true } })
	r = do(s.Handler(), "GET", "/api/v1/research/context", adminTok, "", nil)
	var o map[string]any
	_ = json.Unmarshal(r.Body.Bytes(), &o)
	if r.Code != 503 || o["items"] != nil || o["error_code"] != "no_position_data" {
		t.Fatal(r.Body.String())
	}
}
