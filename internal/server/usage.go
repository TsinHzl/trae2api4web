// usage.go 请求用量日志：固定容量 ring buffer，可持久化到 JSONL 文件。
//
// 安全约束：不记录 prompt/response 正文、不记录 API key、不记录客户端 IP；
// User-Agent 截断到 256 字符。持久化文件权限 0600，仅含 UsageRecord 元数据。
package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// usageRingCapacity 内存与磁盘共同保留的最近记录条数（超出后覆盖最旧记录）。
const usageRingCapacity = 20000

// usageCompactFactor 文件行数超过 容量×该倍数 时触发压缩重写。
const usageCompactFactor = 2

// maxUserAgentLen User-Agent 记录长度上限。
const maxUserAgentLen = 256

// maxUsageLineBytes 单行 JSON 上限；超长行跳过，避免异常文件阻塞启动。
const maxUsageLineBytes = 1 << 20

// usageWriteBuffer 后台写盘队列长度；写满时 Add 阻塞形成背压，不丢记录。
const usageWriteBuffer = 4096

// UsageRecord 单次上游请求的用量记录。
type UsageRecord struct {
	Time         time.Time `json:"time"`
	Protocol     string    `json:"protocol"` // openai | anthropic
	Model        string    `json:"model"`
	AccountUID   string    `json:"account_uid"`
	AccountName  string    `json:"account_name,omitempty"`
	InputTokens  int       `json:"input_tokens"`
	OutputTokens int       `json:"output_tokens"`
	FirstTokenMs int64     `json:"first_token_ms"` // 0 = 非流式或未测到
	DurationMs   int64     `json:"duration_ms"`
	Stream       bool      `json:"stream"`
	Status       int       `json:"status"`
	UserAgent    string    `json:"user_agent,omitempty"`
	Error        string    `json:"error,omitempty"`
	Effort       string    `json:"effort,omitempty"` // 思考深度档位，空 = 客户端未指定

	// 内部高精度计时（微秒），仅用于汇总均值，不参与 JSON 输出。
	// 毫秒字段会被截断，<1ms 的样本若只按毫秒统计会系统性拉高均值。
	firstTokenUs int64
	durationUs   int64
}

// UsageSummary 汇总统计（基于当前内存中的全部记录）。
type UsageSummary struct {
	Total           int64   `json:"total"`
	Success         int64   `json:"success"`
	Failed          int64   `json:"failed"`
	SuccessRate     float64 `json:"success_rate"`
	InputTokens     int64   `json:"input_tokens"`
	OutputTokens    int64   `json:"output_tokens"`
	AvgFirstTokenMs float64 `json:"avg_first_token_ms"`
	AvgDurationMs   float64 `json:"avg_duration_ms"`
}

// UsageStore 固定容量 ring buffer，并发安全；path 非空时异步追加到 JSONL。
type UsageStore struct {
	mu      sync.RWMutex
	records []UsageRecord
	next    int  // 下一个写入槽位
	full    bool // 是否已回绕一轮

	path string // 持久化文件路径；空 = 纯内存

	// 以下字段仅在 writer goroutine 内访问（启动阶段除外）。
	file  *os.File // 追加句柄；写失败后置 nil，降级为纯内存
	lines int      // 当前文件行数

	sendMu    sync.RWMutex  // 保护 writeCh，避免 Add 与 Close 竞态
	writeCh   chan []byte   // 写盘队列；nil = 未启用或已关闭
	compactCh chan struct{} // 压缩请求（容量 1，重复请求合并）
	done      chan struct{} // writer 退出信号
	closeErr  error         // writer 退出时的 Sync/Close 错误
}

// NewUsageStore 创建纯内存用量存储。
func NewUsageStore() *UsageStore {
	return &UsageStore{records: make([]UsageRecord, usageRingCapacity)}
}

// OpenUsageStore 打开持久化用量存储：加载最近 usageRingCapacity 条记录并启动后台 writer。
// 文件不存在时自动创建；损坏行与超长行跳过，不阻塞启动。
func OpenUsageStore(path string) (*UsageStore, error) {
	return openUsageStore(path, usageRingCapacity)
}

// openUsageStore 以指定 ring 容量打开持久化存储（小容量供测试使用）。
func openUsageStore(path string, capacity int) (*UsageStore, error) {
	s := &UsageStore{records: make([]UsageRecord, capacity), path: path}
	if err := s.load(); err != nil {
		return nil, err
	}
	if err := s.openAppend(); err != nil {
		return nil, err
	}
	s.writeCh = make(chan []byte, usageWriteBuffer)
	s.compactCh = make(chan struct{}, 1)
	s.done = make(chan struct{})
	go s.runWriter(s.writeCh, s.compactCh)
	// 旧文件可能远超容量（异常退出或历史数据），启动时异步压缩一次。
	if s.lines > capacity*usageCompactFactor {
		s.requestCompact()
	}
	return s, nil
}

// countingReader 统计已从底层文件读取的字节数，用于定位最后一个完整行的边界。
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// load 流式读取 JSONL，按时间顺序回填 ring；超长行跳过并继续。
func (s *UsageStore) load() error {
	f, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open usage log: %w", err)
	}
	defer f.Close()

	cr := &countingReader{r: f}
	r := bufio.NewReaderSize(cr, 64*1024)
	goodOffset := int64(0)
	for {
		line, tooLong, rerr := readUsageLine(r)
		if rerr == nil {
			// 完整行：推进安全边界（下次可截断到此位置）。
			goodOffset = cr.n - int64(r.Buffered())
		}
		if rerr == io.EOF && (len(line) > 0 || tooLong) {
			// 异常退出留下的无换行残行：不计数、不入 ring，并截断避免重复出现。
			if terr := os.Truncate(s.path, goodOffset); terr != nil {
				log.Printf("usage log: truncate partial line failed: %v", terr)
			}
			break
		}
		if len(line) > 0 || tooLong {
			s.lines++
		}
		if tooLong {
			log.Printf("usage log: skip oversized line (>%d bytes)", maxUsageLineBytes)
		} else if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var rec UsageRecord
			if json.Unmarshal(trimmed, &rec) == nil {
				// 毫秒字段回填微秒，保证重启后汇总均值仍参与统计。
				if rec.firstTokenUs == 0 {
					rec.firstTokenUs = rec.FirstTokenMs * 1000
				}
				if rec.durationUs == 0 {
					rec.durationUs = rec.DurationMs * 1000
				}
				s.records[s.next] = rec
				s.next = (s.next + 1) % len(s.records)
				if s.next == 0 {
					s.full = true
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("read usage log: %w", rerr)
		}
	}
	return nil
}

// readUsageLine 读取一行；超过 maxUsageLineBytes 时丢弃内容并标记 tooLong。
// 与 bufio.Scanner 不同，超长行不会中止后续行的读取。
func readUsageLine(r *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		frag, rerr := r.ReadSlice('\n')
		if !tooLong {
			if len(line)+len(frag) > maxUsageLineBytes {
				tooLong = true
				line = nil
			} else {
				line = append(line, frag...)
			}
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		return line, tooLong, rerr
	}
}

// openAppend 创建目录并以 0600 权限打开追加句柄。
func (s *UsageStore) openAppend() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("create usage dir: %w", err)
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open usage log for append: %w", err)
	}
	// OpenFile 的 perm 只对新建文件生效；历史文件可能是 0644，显式收紧。
	if cerr := os.Chmod(s.path, 0o600); cerr != nil {
		log.Printf("usage log: chmod 0600 failed: %v", cerr)
	}
	s.file = f
	return nil
}

// Add 写入一条记录；User-Agent 超长时截断。
// ring 更新与落盘解耦：序列化后投入后台队列，请求 goroutine 不等待磁盘 I/O。
func (s *UsageStore) Add(rec UsageRecord) {
	if len(rec.UserAgent) > maxUserAgentLen {
		rec.UserAgent = rec.UserAgent[:maxUserAgentLen]
	}
	s.mu.Lock()
	s.records[s.next] = rec
	s.next = (s.next + 1) % len(s.records)
	if s.next == 0 {
		s.full = true
	}
	s.mu.Unlock()

	if s.path == "" {
		return
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	s.sendMu.RLock()
	defer s.sendMu.RUnlock()
	if s.writeCh == nil {
		return // 已关闭：进程退出阶段允许丢弃
	}
	s.writeCh <- line
}

// runWriter 后台消费写盘队列；Close 关闭队列后先排空再压缩、Sync。
// channel 以参数传入：Close 会把 s.writeCh 置 nil，读字段会让 writer 永久阻塞在 nil channel。
func (s *UsageStore) runWriter(writeCh <-chan []byte, compactCh <-chan struct{}) {
	defer close(s.done)
	for {
		select {
		case line, ok := <-writeCh:
			if !ok {
				s.compactFile() // 退出前压缩到容量上限（内部判断是否必要）
				s.closeErr = s.finish()
				return
			}
			s.writeLine(line)
		case <-compactCh:
			s.compactFile()
		}
	}
}

// writeLine 追加一行 JSON；写失败时关闭句柄并降级为纯内存。
func (s *UsageStore) writeLine(line []byte) {
	if s.file == nil {
		return
	}
	if _, err := s.file.Write(append(line, '\n')); err != nil {
		log.Printf("usage log write failed, fallback to memory only: %v", err)
		_ = s.file.Close()
		s.file = nil
		return
	}
	s.lines++
	if s.lines > len(s.records)*usageCompactFactor {
		s.compactFile()
	}
}

// requestCompact 非阻塞地请求一次压缩（已有请求时合并）。
func (s *UsageStore) requestCompact() {
	select {
	case s.compactCh <- struct{}{}:
	default:
	}
}

// compactFile 原子重写文件，只保留最后 len(records) 行；仅在 writer goroutine 内调用。
func (s *UsageStore) compactFile() {
	if s.file == nil {
		return
	}
	keep := len(s.records)
	if s.lines <= keep {
		return
	}
	written, err := s.copyTail(s.lines-keep, keep)
	if err != nil {
		log.Printf("usage log compact: %v", err)
		return
	}
	s.replaceFile(written)
}

// copyTail 跳过前 skip 行，把尾部（最多 keep 行）写入 .tmp，返回写入行数。
func (s *UsageStore) copyTail(skip, keep int) (int, error) {
	src, err := os.Open(s.path)
	if err != nil {
		return 0, fmt.Errorf("open: %w", err)
	}
	defer src.Close()

	tmp := s.path + ".tmp"
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, fmt.Errorf("create tmp: %w", err)
	}
	cleanup := func() {
		_ = dst.Close()
		_ = os.Remove(tmp)
	}

	w := bufio.NewWriter(dst)
	r := bufio.NewReaderSize(src, 64*1024)
	written, idx := 0, 0
	for {
		line, tooLong, rerr := readUsageLine(r)
		if len(line) > 0 || tooLong {
			idx++
			if !tooLong && idx > skip && written < keep {
				if line[len(line)-1] != '\n' {
					line = append(line, '\n')
				}
				if _, werr := w.Write(line); werr != nil {
					cleanup()
					return 0, fmt.Errorf("write: %w", werr)
				}
				written++
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			cleanup()
			return 0, fmt.Errorf("read: %w", rerr)
		}
	}
	if err := w.Flush(); err != nil {
		cleanup()
		return 0, fmt.Errorf("flush: %w", err)
	}
	if err := dst.Sync(); err != nil {
		cleanup()
		return 0, fmt.Errorf("sync: %w", err)
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("close: %w", err)
	}
	return written, nil
}

// replaceFile 关闭旧句柄、用 .tmp 原子替换，并重新打开追加句柄。
func (s *UsageStore) replaceFile(lines int) {
	tmp := s.path + ".tmp"
	// 先关闭旧句柄再 rename（Windows 下目标被占用会导致失败）。
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		log.Printf("usage log compact rename failed: %v", err)
		s.reopen()
		return
	}
	if s.reopen() {
		s.lines = lines
	}
}

// reopen 重新打开追加句柄；返回是否成功（失败时降级为纯内存）。
func (s *UsageStore) reopen() bool {
	if err := s.openAppend(); err != nil {
		log.Printf("usage log reopen failed, fallback to memory only: %v", err)
		return false
	}
	return true
}

// finish 同步并关闭文件；仅在 writer goroutine 内调用。
func (s *UsageStore) finish() error {
	if s.file == nil {
		return nil
	}
	err := s.file.Sync()
	if cerr := s.file.Close(); err == nil {
		err = cerr
	}
	s.file = nil
	return err
}

// Close 关闭写盘队列并等待排空、压缩与 Sync 完成；纯内存模式为空操作。
func (s *UsageStore) Close() error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.writeCh == nil {
		return s.closeErr
	}
	close(s.writeCh)
	s.writeCh = nil
	<-s.done
	return s.closeErr
}

// size 返回当前有效记录数（调用方需持锁）。
func (s *UsageStore) size() int {
	if s.full {
		return len(s.records)
	}
	return s.next
}

// Recent 返回最近 limit 条记录（最新在前）；limit <= 0 或超过总数时取全部。
func (s *UsageStore) Recent(limit int) []UsageRecord {
	return s.RecentSince(time.Time{}, limit)
}

// RecentSince 返回时间 >= since 的最近 limit 条记录（最新在前）。
// 固定语义：先按时间过滤，再截断到 limit 条（最新取起）；since 为零值时不过滤（全量）。
// 若误实现为先取 limit 再过滤，短时间窗口会因最新记录恰被更多近期数据占满而丢历史数据。
func (s *UsageStore) RecentSince(since time.Time, limit int) []UsageRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	total := s.size()
	capacity := len(s.records)
	// 时间条件不可提前复用 total（total 是总记录数，非过滤后数量）。
	noFilter := since.IsZero()
	out := make([]UsageRecord, 0)
	for i := 0; i < total; i++ {
		idx := (s.next - 1 - i + 2*capacity) % capacity
		r := s.records[idx]
		if !noFilter && r.Time.Before(since) {
			continue
		}
		out = append(out, r)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// Summary 汇总当前全部记录。
func (s *UsageStore) Summary() UsageSummary {
	return s.SummarySince(time.Time{})
}

// SummarySince 汇总时间 >= since 的记录；since 为零值时汇总全部。
func (s *UsageStore) SummarySince(since time.Time) UsageSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	noFilter := since.IsZero()
	var (
		sum              UsageSummary
		firstSum, durSum int64
		firstN, durN     int64
	)
	for i := 0; i < s.size(); i++ {
		r := s.records[i]
		if !noFilter && r.Time.Before(since) {
			continue
		}
		sum.Total++
		if r.Status >= 200 && r.Status < 300 && r.Error == "" {
			sum.Success++
		} else {
			sum.Failed++
		}
		sum.InputTokens += int64(r.InputTokens)
		sum.OutputTokens += int64(r.OutputTokens)
		if r.firstTokenUs > 0 {
			firstSum += r.firstTokenUs
			firstN++
		}
		if r.durationUs > 0 {
			durSum += r.durationUs
			durN++
		}
	}
	if sum.Total > 0 {
		sum.SuccessRate = float64(sum.Success) / float64(sum.Total)
	}
	if firstN > 0 {
		sum.AvgFirstTokenMs = float64(firstSum) / float64(firstN) / 1000
	}
	if durN > 0 {
		sum.AvgDurationMs = float64(durSum) / float64(durN) / 1000
	}
	return sum
}

// usageTracker 采集单次请求的耗时与 token，请求结束时落一条记录。
type usageTracker struct {
	store    *UsageStore
	start    time.Time
	rec      UsageRecord
	first    time.Duration
	hasFirst bool
	finished bool
	mu       sync.Mutex // 回调与 done 可能跨 goroutine，串行化写入
}

// newUsage 创建用量采集器（protocol: openai | anthropic）。
func (h *Handler) newUsage(protocol, model string, stream bool, userAgent string) *usageTracker {
	return &usageTracker{
		store: h.usage,
		start: time.Now(),
		rec:   UsageRecord{Protocol: protocol, Model: model, Stream: stream, UserAgent: userAgent},
	}
}

// setAccount 记录本次实际使用的账号（轮转时以最后一次为准）。
func (t *usageTracker) setAccount(uid, nickname string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rec.AccountUID = uid
	t.rec.AccountName = nickname
}

// markFirstToken 记录首 token 延迟（仅首次生效）。
func (t *usageTracker) markFirstToken() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hasFirst {
		return
	}
	t.hasFirst = true
	t.first = time.Since(t.start)
}

// setUsage 记录上游返回的 token 用量。
func (t *usageTracker) setUsage(inputTokens, outputTokens int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// token_usage 事件可能分次到达且只带单侧字段，零值不得覆盖已记录的有效值。
	if inputTokens > 0 {
		t.rec.InputTokens = inputTokens
	}
	if outputTokens > 0 {
		t.rec.OutputTokens = outputTokens
	}
}

// setUsageFromResponse 从聚合响应（非流式）的 usage 字段提取 token 用量。
func (t *usageTracker) setUsageFromResponse(resp map[string]any) {
	usage, ok := resp["usage"].(map[string]any)
	if !ok {
		return
	}
	t.setUsage(jsonInt(usage, "prompt_tokens"), jsonInt(usage, "completion_tokens"))
}

// setError 记录简短错误标签（不得写入上游响应体等敏感内容）。
func (t *usageTracker) setError(label string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rec.Error = label
}

// setEffort 记录客户端请求的思考深度档位（空值不覆盖已记录值）。
func (t *usageTracker) setEffort(effort string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if effort != "" {
		t.rec.Effort = effort
	}
}

// done 收尾并写入存储；重复调用只记录一次（以首次状态为准）。
func (t *usageTracker) done(status int) {
	t.mu.Lock()
	if t.finished {
		t.mu.Unlock()
		return
	}
	t.finished = true
	t.rec.Time = time.Now()
	t.rec.Status = status
	t.rec.durationUs = time.Since(t.start).Microseconds()
	t.rec.DurationMs = t.rec.durationUs / 1000
	if t.hasFirst {
		t.rec.firstTokenUs = t.first.Microseconds()
		t.rec.FirstTokenMs = t.rec.firstTokenUs / 1000
	}
	rec := t.rec
	t.mu.Unlock()
	t.store.Add(rec)
}

// jsonInt 读取 JSON 数字字段，兼容解码后的多种数值形态；缺失或非法返回 0。
// effortFromBody 从原始请求体提取思考深度档位（仅记录，不改变上游行为）。
// 兼容三种客户端写法：OpenAI 顶层 reasoning_effort、Anthropic output_config.effort、
// GPT 系 reasoning.effort；均未携带时返回空串。
func effortFromBody(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return ""
	}
	if v, ok := m["reasoning_effort"].(string); ok && v != "" {
		return v
	}
	for _, key := range []string{"output_config", "reasoning"} {
		obj, ok := m[key].(map[string]any)
		if !ok {
			continue
		}
		if v, ok := obj["effort"].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func jsonInt(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	case int:
		return v
	case int64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return 0
}
