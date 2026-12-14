package server

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
	"github.com/futuopen/ftapi4go/pb/initconnect"
	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotgetstaticinfo"
	"github.com/futuopen/ftapi4go/pb/trdcommon"
	"github.com/futuopen/ftapi4go/pb/trdgetacclist"
	"github.com/futuopen/ftapi4go/pb/trdgetfunds"
	"github.com/futuopen/ftapi4go/pb/trdgetpositionlist"
	"google.golang.org/protobuf/proto"
)

type m5StaleMismatchBrokerCfg struct {
	accountID              uint64
	posCode                string
	fundsReceived          chan struct{}
	releaseFunds           chan struct{}
	secondAccountsReceived chan struct{}
	releaseSecondAccounts  chan struct{}
}

func dialM5StaleMismatchBroker(t *testing.T, cfg m5StaleMismatchBrokerCfg) *opend.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		header := &trdcommon.TrdHeader{
			TrdEnv:    proto.Int32(int32(trdcommon.TrdEnv_TrdEnv_Real)),
			TrdMarket: proto.Int32(int32(trdcommon.TrdMarket_TrdMarket_US)),
			AccID:     proto.Uint64(cfg.accountID),
		}
		usd := proto.Int32(int32(trdcommon.Currency_Currency_USD))
		accountsCalls := 0
		for {
			var frame [44]byte
			if _, err := io.ReadFull(conn, frame[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, conn, int64(binary.LittleEndian.Uint32(frame[12:16]))); err != nil {
				return
			}
			id := binary.LittleEndian.Uint32(frame[2:6])
			var reply proto.Message
			switch id {
			case opend.ProtoIDInitConnect:
				reply = &initconnect.Response{
					RetType: proto.Int32(0),
					S2C: &initconnect.S2C{
						ServerVer: proto.Int32(1), LoginUserID: proto.Uint64(1), ConnID: proto.Uint64(1),
						ConnAESKey: proto.String("0000000000000000"), KeepAliveInterval: proto.Int32(60),
					},
				}
			case opend.ProtoIDTrdGetAccList:
				accountsCalls++
				reply = &trdgetacclist.Response{
					RetType: proto.Int32(0),
					S2C: &trdgetacclist.S2C{AccList: []*trdcommon.TrdAcc{{
						AccID:             proto.Uint64(cfg.accountID),
						TrdEnv:            header.TrdEnv,
						AccType:           proto.Int32(int32(trdcommon.TrdAccType_TrdAccType_Margin)),
						TrdMarketAuthList: []int32{header.GetTrdMarket()},
						AccStatus:         proto.Int32(int32(trdcommon.TrdAccStatus_TrdAccStatus_Active)),
					}}},
				}
			case opend.ProtoIDTrdGetFunds:
				fundsHeader := proto.Clone(header).(*trdcommon.TrdHeader)
				fundsHeader.AccID = proto.Uint64(cfg.accountID + 1) // 触发 Stage-2 ErrResearchIdentity
				reply = &trdgetfunds.Response{
					RetType: proto.Int32(0),
					S2C: &trdgetfunds.S2C{
						Header: fundsHeader,
						Funds: &trdcommon.Funds{
							Cash: proto.Float64(1000), TotalAssets: proto.Float64(2000),
							MarketVal: proto.Float64(1000), Currency: usd,
						},
					},
				}
			case opend.ProtoIDTrdGetPositions:
				reply = &trdgetpositionlist.Response{
					RetType: proto.Int32(0),
					S2C: &trdgetpositionlist.S2C{
						Header: header,
						PositionList: []*trdcommon.Position{{
							PositionID: proto.Uint64(1), PositionSide: proto.Int32(0),
							Code: proto.String(cfg.posCode), Name: proto.String(cfg.posCode),
							Qty: proto.Float64(5), CanSellQty: proto.Float64(5),
							Price: proto.Float64(200), Val: proto.Float64(1000),
							PlVal: proto.Float64(0), SecMarket: proto.Int32(int32(trdcommon.TrdSecMarket_TrdSecMarket_US)),
							Currency: usd,
						}},
					},
				}
			case opend.ProtoIDQotGetStaticInfo:
				reply = &qotgetstaticinfo.Response{
					RetType: proto.Int32(0),
					S2C: &qotgetstaticinfo.S2C{StaticInfoList: []*qotcommon.SecurityStaticInfo{{
						Basic: &qotcommon.SecurityStaticBasic{
							Security: &qotcommon.Security{
								Market: proto.Int32(int32(qotcommon.QotMarket_QotMarket_US_Security)),
								Code:   proto.String(cfg.posCode),
							},
							SecType: proto.Int32(int32(qotcommon.SecurityType_SecurityType_Eqty)),
						},
					}}},
				}
			default:
				return
			}
			body, err := (proto.MarshalOptions{AllowPartial: true}).Marshal(reply)
			if err != nil {
				return
			}
			binary.LittleEndian.PutUint32(frame[12:16], uint32(len(body)))
			sum := sha1.Sum(body)
			copy(frame[16:36], sum[:])
			msg := append(frame[:], body...)

			if id == opend.ProtoIDTrdGetFunds && cfg.fundsReceived != nil {
				close(cfg.fundsReceived)
				go func() {
					<-cfg.releaseFunds
					_, _ = conn.Write(msg)
				}()
				continue
			}
			if id == opend.ProtoIDTrdGetAccList && accountsCalls == 2 && cfg.secondAccountsReceived != nil {
				close(cfg.secondAccountsReceived)
				go func() {
					<-cfg.releaseSecondAccounts
					_, _ = conn.Write(msg)
				}()
				continue
			}
			if _, err := conn.Write(msg); err != nil {
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cli, err := opend.Dial(ctx, ln.Addr().String(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cli.Close)
	return cli
}

// TestM5StaleStage2MismatchPreservesNewerVerifiedHoldings 验证（F5 观察票据对称性）：
// 1. 当较新的同账户 REAL 观察已完成并写入持仓后，较早请求的 Stage-2 ErrResearchIdentity 绝不清掉较新已验证持仓；
// 2. 当较新的目录查询仍在途时，当前观察的 Stage-2 ErrResearchIdentity 立即阻断历史快照，且不重新取号阻断已在途新查询的恢复。
func TestM5StaleStage2MismatchPreservesNewerVerifiedHoldings(t *testing.T) {
	for _, pending := range []bool{false, true} {
		name := "newer-prewarm-applied"
		if pending {
			name = "newer-directory-still-in-flight"
		}
		t.Run(name, func(t *testing.T) {
			st := openTestStore(t)
			// 写入历史不同账户快照，验证阻断期间绝不误合并历史快照
			if err := st.ReplaceSnapshots("999", "REAL", time.Now().UTC().Add(-5*time.Minute), []store.PositionSnapshot{
				{Code: "US.TSLA", Market: "US", Qty: 3, Currency: "USD"},
			}); err != nil {
				t.Fatal(err)
			}

			srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{})
			srv.SetWatchlistSources(&fakeM5WatchlistQuoteSource{}, nil)
			cfg := m5StaleMismatchBrokerCfg{
				accountID:     101,
				posCode:       "GOOG",
				fundsReceived: make(chan struct{}),
				releaseFunds:  make(chan struct{}),
			}
			if pending {
				cfg.secondAccountsReceived = make(chan struct{})
				cfg.releaseSecondAccounts = make(chan struct{})
			}
			t.Cleanup(func() {
				for _, c := range []chan struct{}{cfg.releaseFunds, cfg.releaseSecondAccounts} {
					if c != nil {
						select {
						case <-c:
						default:
							close(c)
						}
					}
				}
			})
			srv.SetOpenD(dialM5StaleMismatchBroker(t, cfg))
			handler := srv.Handler()

			resCh := make(chan struct {
				code int
				body string
			}, 1)
			go func() {
				rec := do(handler, http.MethodGet, "/api/v1/research/context", adminTok, "", nil)
				resCh <- struct {
					code int
					body string
				}{rec.Code, rec.Body.String()}
			}()
			select {
			case <-cfg.fundsReceived:
			case <-time.After(time.Second):
				t.Fatal("old research did not reach funds")
			}

			prewarmDone := make(chan struct{})
			go func() {
				srv.refreshRealHoldingsForPrewarm(context.Background())
				close(prewarmDone)
			}()
			select {
			case <-cfg.secondAccountsReceived:
			case <-prewarmDone:
				if pending {
					t.Fatal("expected second accounts lookup to block")
				}
			case <-time.After(time.Second):
				t.Fatal("newer prewarm neither entered accounts nor completed")
			}

			assertGOOGHeld := func() {
				t.Helper()
				resp := do(handler, http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
				var body struct {
					Items    []WatchlistSignalRow      `json:"items"`
					Coverage WatchlistHoldingsCoverage `json:"holdings_coverage"`
				}
				if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
					t.Fatalf("unmarshal watchlist: %v", err)
				}
				found := false
				for _, item := range body.Items {
					if item.Code == "US.TSLA" && item.IsHeld {
						t.Fatalf("stale historical snapshot US.TSLA must never leak")
					}
					if item.Code == "US.GOOG" {
						found = true
						if !item.IsHeld || body.Coverage.Status != "complete_for_scope" {
							t.Fatalf("expected US.GOOG held under complete_for_scope, got held=%v cov=%+v", item.IsHeld, body.Coverage)
						}
					}
				}
				if !found {
					t.Fatalf("seed US.GOOG missing")
				}
			}

			if !pending {
				assertGOOGHeld()
			}
			close(cfg.releaseFunds)
			select {
			case res := <-resCh:
				if res.code != http.StatusServiceUnavailable || !strings.Contains(res.body, "research_identity_mismatch") {
					t.Fatalf("expected 503 research_identity_mismatch, got %d %s", res.code, res.body)
				}
			case <-time.After(time.Second):
				t.Fatal("old research timed out")
			}

			if pending {
				// 在较新目录查询返回前，当前生效观察的 mismatch 必须已阻断旧快照
				blocked := do(handler, http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
				var bBody struct {
					Coverage WatchlistHoldingsCoverage `json:"holdings_coverage"`
				}
				if err := json.Unmarshal(blocked.Body.Bytes(), &bBody); err != nil {
					t.Fatal(err)
				}
				if bBody.Coverage.Status != "unavailable" || bBody.Coverage.Reason != "research_identity_mismatch" {
					t.Fatalf("expected active mismatch block before in-flight lookup finishes, got %+v", bBody.Coverage)
				}

				close(cfg.releaseSecondAccounts)
				select {
				case <-prewarmDone:
				case <-time.After(time.Second):
					t.Fatal("in-flight prewarm timed out")
				}
			}
			assertGOOGHeld()
		})
	}
}

type m5StackedSlowShockQuote struct {
	t        *testing.T
	dbPath   string
	lockDB   *sql.DB
	lockConn *sql.Conn
}

func (f *m5StackedSlowShockQuote) SecuritySnapshots(ctx context.Context, _ []string) ([]opend.BenchmarkQuote, error) {
	var err error
	f.lockDB, err = sql.Open("sqlite", "file:"+f.dbPath)
	if err != nil {
		f.t.Fatal(err)
	}
	f.lockConn, err = f.lockDB.Conn(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.lockConn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		f.t.Fatal(err)
	}
	timer := time.NewTimer(180 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	shockAt := time.Date(2026, 12, 9, 13, 15, 0, 0, time.UTC)
	pm := "-5.00"
	return []opend.BenchmarkQuote{{
		Code:      "US.GOOG",
		CurPrice:  "100.00",
		PrevClose: "100.00",
		QuoteAsOf: &shockAt,
		PreMarket: &opend.ExtendedSessionQuote{Price: "95.00", ChangePct: &pm},
	}}, nil
}

// TestM5WatchlistGetSharedEnrichmentBudgetUnder300ms 验证：
// 当慢速盘前冲击行情与 SQLite 写锁争用叠加时，GET /api/v1/watchlist 共享入口增广期限，在 < 300ms 内完成安全门钳制并返回 200 OK。
func TestM5WatchlistGetSharedEnrichmentBudgetUnder300ms(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "get_budget.db")
	st, err := store.Open(dbPath, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.EnsureDefaultWatchlistSeed(context.Background()); err != nil {
		t.Fatal(err)
	}

	srv, _, _ := newTestServerWithAuth(t, st, adminTok, ExecutorAuth{})
	srv.SetClock(func() time.Time { return time.Date(2026, 12, 9, 14, 25, 0, 0, time.UTC) })
	q := &m5StackedSlowShockQuote{t: t, dbPath: dbPath}
	defer func() {
		if q.lockConn != nil {
			_, _ = q.lockConn.ExecContext(context.Background(), "ROLLBACK")
			_ = q.lockConn.Close()
		}
		if q.lockDB != nil {
			_ = q.lockDB.Close()
		}
	}()
	srv.SetWatchlistSources(q, nil)

	start := time.Now()
	got := do(srv.Handler(), http.MethodGet, "/api/v1/watchlist", adminTok, "", nil)
	elapsed := time.Since(start)
	if got.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", got.Code, got.Body.String())
	}
	if elapsed >= 300*time.Millisecond {
		t.Fatalf("GET /api/v1/watchlist exceeded 300ms target: %s", elapsed)
	}
}
