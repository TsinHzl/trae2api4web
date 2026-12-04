package server

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUsageStoreRingTrim(t *testing.T) {
	s := NewUsageStore()
	for i := 0; i < usageRingCapacity+5; i++ {
		s.Add(UsageRecord{Model: "glm-5.2", Status: 200, InputTokens: i})
	}
	recs := s.Recent(0)
	if len(recs) != usageRingCapacity {
		t.Fatalf("len=%d want %d", len(recs), usageRingCapacity)
	}
	if recs[0].InputTokens != usageRingCapacity+4 {
		t.Errorf("newest input_tokens=%d want %d", recs[0].InputTokens, usageRingCapacity+4)
	}
	if last := recs[len(recs)-1]; last.InputTokens != 5 {
		t.Errorf("oldest input_tokens=%d want 5", last.InputTokens)
	}
	if got := len(s.Recent(10)); got != 10 {
		t.Errorf("Recent(10) len=%d", got)
	}
	if s.Summary().Total != usageRingCapacity {
		t.Errorf("total=%d", s.Summary().Total)
	}
}

// addAt 以给定时间写入一条记录并返回写入值，便于构造时间窗口。
func addAt(s *UsageStore, t time.Time, model string, status int) {
	s.Add(UsageRecord{Time: t, Model: model, Status: status})
}

func TestUsageStoreSummarySince(t *testing.T) {
	s := NewUsageStore()
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	addAt(s, base, "a", 200)
	addAt(s, base.Add(24*time.Hour), "b", 200) // 次日 12:00
	addAt(s, base.Add(7*24*time.Hour), "c", 500)

	total := s.Summary().Total
	if total != 3 {
		t.Fatalf("total=%d want 3", total)
	}
	// since 为零值 = 全量。
	if got := s.SummarySince(time.Time{}).Total; got != total {
		t.Errorf("zero since total=%d want %d", got, total)
	}
	// since 等于 base 时（含边界）应为 3。
	if got := s.SummarySince(base).Total; got != 3 {
		t.Errorf("since=base total=%d want 3", got)
	}
	// since = 当日之后次日 12:00（含边界，取 2026-12-01 12:00:00）应剩 2（b、c）。
	since := base.Add(24 * time.Hour)
	if got := s.SummarySince(since).Total; got != 2 {
		t.Errorf("since=next day total=%d want 2", got)
	}
	// since 恰在 c(7天) 之后一层，只剩 c。
	cSince := base.Add(7*24*time.Hour)
	if got := s.SummarySince(cSince).Total; got != 1 {
		t.Errorf("since=c total=%d want 1", got)
	}
	// since 在最新之后 → 空。
	if got := s.SummarySince(cSince.Add(time.Second)).Total; got != 0 {
		t.Errorf("since beyond total=%d want 0", got)
	}
}

func TestUsageStoreRecentSince(t *testing.T) {
	s := NewUsageStore()
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	addAt(s, base, "old", 200)
	addAt(s, base.Add(24*time.Hour), "new", 200)

	// 先按时间过滤、再截断：since 取新的一天后只应剩 1 条。
	recs := s.RecentSince(base.Add(time.Hour), 0)
	if len(recs) != 1 || recs[0].Model != "new" {
		t.Fatalf("RecentSince len=%d want 1 newest model=new, got %+v", len(recs), recs)
	}
	// limit 在过滤后生效：过滤后仅 1 条，limit=5 不应扩张。
	if got := len(s.RecentSince(base.Add(time.Hour), 5)); got != 1 {
		t.Errorf("RecentSince limit=5 len=%d want 1", got)
	}
	// 零值 since = 全量，limit=1 取最新。
	if got := s.RecentSince(time.Time{}, 1); len(got) != 1 || got[0].Model != "new" {
		t.Errorf("RecentSince zero+limit=1 = %+v", got)
	}
	// since 超出全部 → 空切片。
	if got := len(s.RecentSince(base.Add(48*time.Hour), 0)); got != 0 {
		t.Errorf("RecentSince beyond len=%d want 0", got)
	}
}

func TestUsageStoreSummary(t *testing.T) {
	s := NewUsageStore()
	s.Add(UsageRecord{Status: 200, InputTokens: 10, OutputTokens: 20, FirstTokenMs: 100, firstTokenUs: 100000, DurationMs: 900, durationUs: 900000})
	s.Add(UsageRecord{Status: 200, InputTokens: 5, OutputTokens: 5, FirstTokenMs: 300, firstTokenUs: 300000, DurationMs: 1100, durationUs: 1100000})
	s.Add(UsageRecord{Status: 503, Error: "no healthy account", DurationMs: 10, durationUs: 10000})
	s.Add(UsageRecord{Status: 200, Error: "stream interrupted", DurationMs: 50, durationUs: 50000})
	sum := s.Summary()
	if sum.Total != 4 || sum.Success != 2 || sum.Failed != 2 {
		t.Fatalf("sum=%+v", sum)
	}
	if sum.InputTokens != 15 || sum.OutputTokens != 25 {
		t.Errorf("tokens=%d/%d", sum.InputTokens, sum.OutputTokens)
	}
	if sum.SuccessRate != 0.5 {
		t.Errorf("success_rate=%v", sum.SuccessRate)
	}
	if sum.AvgFirstTokenMs != 200 {
		t.Errorf("avg_first=%v", sum.AvgFirstTokenMs)
	}
	if sum.AvgDurationMs != 515 {
		t.Errorf("avg_dur=%v", sum.AvgDurationMs)
	}
}

// TestUsageStoreSummaryKeepsSubMillisecondSamples 亚毫秒样本参与均值，不被毫秒截断抹掉。
func TestUsageStoreSummaryKeepsSubMillisecondSamples(t *testing.T) {
	s := NewUsageStore()
	s.Add(UsageRecord{Status: 200, durationUs: 500})
	s.Add(UsageRecord{Status: 200, durationUs: 1500})
	if got := s.Summary().AvgDurationMs; got != 1 {
		t.Errorf("avg_dur=%v want 1", got)
	}
}

func TestUsageStoreUserAgentTruncated(t *testing.T) {
	s := NewUsageStore()
	s.Add(UsageRecord{Status: 200, UserAgent: strings.Repeat("x", maxUserAgentLen+50)})
	recs := s.Recent(1)
	if len(recs) != 1 {
		t.Fatalf("records=%d want 1", len(recs))
	}
	if len(recs[0].UserAgent) != maxUserAgentLen {
		t.Fatalf("ua len=%d want %d", len(recs[0].UserAgent), maxUserAgentLen)
	}
}

func TestUsageStorePersistRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	s, err := OpenUsageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Add(UsageRecord{Model: "m1", Status: 200, InputTokens: 1, DurationMs: 12, durationUs: 12000})
	s.Add(UsageRecord{Model: "m2", Status: 503, Error: "upstream", InputTokens: 2})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	re, err := OpenUsageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	recs := re.Recent(0)
	if len(recs) != 2 {
		t.Fatalf("len=%d want 2", len(recs))
	}
	if recs[0].Model != "m2" || recs[1].Model != "m1" {
		t.Errorf("order=%s,%s", recs[0].Model, recs[1].Model)
	}
	if recs[1].durationUs != 12000 {
		t.Errorf("durationUs=%d want 12000", recs[1].durationUs)
	}
	if got := re.Summary().Total; got != 2 {
		t.Errorf("total=%d want 2", got)
	}
}

func TestUsageStorePersistSkipsCorruptLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	content := `{"model":"ok1","status":200}` + "\n" +
		"not json\n" +
		"\n" +
		`{"model":"ok2","status":200}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenUsageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := len(s.Recent(0)); got != 2 {
		t.Fatalf("len=%d want 2", got)
	}
}

func TestUsageStorePersistCompact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	// 小容量：4 条 ring，文件超过 8 行触发压缩。
	s, err := openUsageStore(path, 4)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		s.Add(UsageRecord{Status: 200, InputTokens: i})
	}
	// Close 前：writer 仍在消费，文件行数必须保持有界。
	// 压缩触发瞬间最多比阈值多 1 行（先追加、后压缩）。
	var lines int
	for i := 0; i < 100; i++ {
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			t.Fatal(rerr)
		}
		lines = strings.Count(string(data), "\n")
		if lines >= 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if maxLines := 4*usageCompactFactor + 1; lines > maxLines {
		t.Errorf("lines=%d exceed bound %d before Close", lines, maxLines)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(data), "\n"); lines != 4 {
		t.Errorf("lines=%d want 4", lines)
	}

	re, err := openUsageStore(path, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	recs := re.Recent(0)
	if len(recs) != 4 {
		t.Fatalf("len=%d want 4", len(recs))
	}
	want := []int{19, 18, 17, 16}
	for i, rec := range recs {
		if rec.InputTokens != want[i] {
			t.Errorf("recs[%d]=%d want %d", i, rec.InputTokens, want[i])
		}
	}
}

// TestUsageStorePersistSkipsOversizedLine 超长行不得阻塞启动或影响后续有效行。
func TestUsageStorePersistSkipsOversizedLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	oversized := strings.Repeat("x", maxUsageLineBytes+1024)
	content := `{"model":"ok1","status":200}` + "\n" + oversized + "\n" + `{"model":"ok2","status":200}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenUsageStore(path)
	if err != nil {
		t.Fatalf("OpenUsageStore should not fail on oversized line: %v", err)
	}
	defer s.Close()
	recs := s.Recent(0)
	if len(recs) != 2 || recs[0].Model != "ok2" || recs[1].Model != "ok1" {
		t.Fatalf("recs=%+v", recs)
	}
}

// TestUsageTrackerDoneIdempotent 重复调用 done 只落一条记录，以首次状态为准。
func TestUsageTrackerDoneIdempotent(t *testing.T) {
	s := NewUsageStore()
	h := &Handler{usage: s}
	tr := h.newUsage("openai", "glm-5.2", false, "")
	tr.done(200)
	tr.done(500)
	if got := s.Summary().Total; got != 1 {
		t.Errorf("total=%d want 1", got)
	}
	recs := s.Recent(1)
	if len(recs) != 1 {
		t.Fatalf("records=%d want 1", len(recs))
	}
	if got := recs[0].Status; got != 200 {
		t.Errorf("status=%d want 200", got)
	}
}

// TestUsageTrackerDoneConcurrent 并发调用 done 只落一条记录（race detector 下验证无竞争）。
func TestUsageTrackerDoneConcurrent(t *testing.T) {
	s := NewUsageStore()
	h := &Handler{usage: s}
	tr := h.newUsage("openai", "glm-5.2", false, "")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(status int) {
			defer wg.Done()
			tr.done(status)
		}(200 + i)
	}
	wg.Wait()
	if got := s.Summary().Total; got != 1 {
		t.Errorf("total=%d want 1", got)
	}
}

// TestUsageStoreAddCloseRace Add 与 Close 并发不 panic；已入队记录必须落盘。
func TestUsageStoreAddCloseRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	s, err := OpenUsageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			s.Add(UsageRecord{Status: 200, InputTokens: i})
			if i == 0 {
				close(started)
			}
		}
	}()
	<-started // 至少一条已入队，避免 Close 抢先导致全部丢弃
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	re, err := OpenUsageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer re.Close()
	if got := len(re.Recent(0)); got == 0 || got > 200 {
		t.Errorf("persisted=%d want 1..200", got)
	}
}

// TestEffortFromBody 覆盖三条客户端的思考深度写法与缺省情况。
func TestEffortFromBody(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"openai 顶层 reasoning_effort", `{"model":"glm-5.2","reasoning_effort":"high"}`, "high"},
		{"anthropic output_config.effort", `{"model":"claude-x","output_config":{"effort":"max"}}`, "max"},
		{"gpt 系 reasoning.effort", `{"model":"gpt-5.6","reasoning":{"effort":"xhigh"}}`, "xhigh"},
		{"顶层优先于嵌套", `{"reasoning_effort":"low","output_config":{"effort":"high"}}`, "low"},
		{"客户端未传", `{"model":"glm-5.2"}`, ""},
		{"空字符串视为未传", `{"reasoning_effort":""}`, ""},
		{"非法 JSON", `{not json`, ""},
		{"嵌套非对象", `{"output_config":"high"}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := effortFromBody([]byte(c.body)); got != c.want {
				t.Errorf("effortFromBody=%q want %q", got, c.want)
			}
		})
	}
}

// TestUsageTrackerSetEffort 空值不得覆盖已记录档位。
func TestUsageTrackerSetEffort(t *testing.T) {
	s := NewUsageStore()
	defer s.Close()
	tr := &usageTracker{store: s}
	tr.setEffort("")
	tr.setEffort("high")
	tr.setEffort("")
	tr.done(200)
	recs := s.Recent(1)
	if len(recs) != 1 || recs[0].Effort != "high" {
		t.Fatalf("records=%+v want effort=high", recs)
	}
}

// TestUsageStoreAddAfterClose Close 之后 Add 安全降级（丢弃，不 panic/阻塞）。
func TestUsageStoreAddAfterClose(t *testing.T) {
	s, err := OpenUsageStore(filepath.Join(t.TempDir(), "usage.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.Add(UsageRecord{Status: 200})
	if err := s.Close(); err != nil { // 幂等
		t.Errorf("second Close: %v", err)
	}
}
