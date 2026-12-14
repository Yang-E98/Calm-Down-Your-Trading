package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"google.golang.org/protobuf/encoding/protojson"
)

// runMarket 仅查询显式给定的公开样本，不从账户自动扩展代码，不订阅。
func runMarket(addr, root string, codes []string) error {
	if err := requireLoopback(addr); err != nil {
		return err
	}
	if len(codes) == 0 || len(codes) > 10 {
		return fmt.Errorf("requires 1..10 explicit US symbols")
	}
	for i := range codes {
		codes[i] = strings.TrimSpace(codes[i])
		if !strings.HasPrefix(codes[i], "US.") {
			return fmt.Errorf("US symbols only")
		}
	}
	detail, err := privateDetailPath(root)
	if err != nil {
		return err
	}
	if detail == "" {
		return fmt.Errorf("private-root required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cli, err := opend.Dial(ctx, addr, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if err != nil {
		return err
	}
	defer cli.Close()
	result := map[string]any{"codes": codes, "started_at": time.Now().UTC(), "subscription_requested": false}
	static, staticErr := cli.ProbeStaticInfo(ctx, codes)
	if staticErr != nil {
		result["static_transport_error"] = staticErr.Error()
	} else {
		raw, err := protojson.Marshal(static)
		if err != nil {
			return err
		}
		result["static_response"] = json.RawMessage(raw)
		fmt.Printf("static ret=%d rows=%d\n", static.GetRetType(), len(static.GetS2C().GetStaticInfoList()))
		for _, row := range static.GetS2C().GetStaticInfoList() {
			b := row.GetBasic()
			fmt.Printf("%s type_present=%v type=%s lot_size=%d\n", b.GetSecurity().GetCode(), b != nil && b.SecType != nil, qotcommon.SecurityType(b.GetSecType()), b.GetLotSize())
		}
	}
	result["static_retrieved_at"] = time.Now().UTC()
	snapshot, snapshotErr := cli.ProbeSecuritySnapshot(ctx, codes)
	if snapshotErr != nil {
		result["snapshot_transport_error"] = snapshotErr.Error()
	} else {
		raw, err := protojson.Marshal(snapshot)
		if err != nil {
			return err
		}
		result["snapshot_response"] = json.RawMessage(raw)
		fmt.Printf("snapshot ret=%d rows=%d\n", snapshot.GetRetType(), len(snapshot.GetS2C().GetSnapshotList()))
	}
	result["snapshot_retrieved_at"] = time.Now().UTC()
	raw, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	// 独占新文件，保留此前所有本机采样。
	path := filepath.Join(filepath.Dir(detail), "market-probe-"+time.Now().UTC().Format("20060102T150405.000000000Z")+".json")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(raw)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	fmt.Println("local_result=" + path)
	if staticErr != nil || snapshotErr != nil {
		return fmt.Errorf("transport failure; inspect local result")
	}
	if static.GetRetType() != 0 || snapshot.GetRetType() != 0 {
		return fmt.Errorf("broker rejected query; inspect local result")
	}
	return nil
}
