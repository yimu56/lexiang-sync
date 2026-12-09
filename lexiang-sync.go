// lexiang-sync —— 乐享知识库目录同步工具
//
// 监控一个或多个本地目录，发现新文件或文件内容变化后，自动上传到各自
// 对应的乐享知识库位置（通过乐享 MCP 网关，三步流程：申请凭证 → PUT 直传
// COS → 提交会话）。文件更新时走版本管理，不产生重复条目。
//
// 目录与知识库的映射关系在 config.json 的 jobs 数组中配置，支持任意多组；
// 旧版单目录扁平配置格式仍然兼容。
//
// 仅依赖 Go 标准库，CGO_ENABLED=0 可直接编译：
//
//	set CGO_ENABLED=0
//	go build -ldflags "-s -w" -o lexiang-sync.exe .
//
// 运行前在同目录放置 config.json（首次运行会自动生成配置模板），然后：
//
//	lexiang-sync.exe
//	lexiang-sync.exe -config D:\path\to\config.json
package main

import (
	"container/heap"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------------------------------------------------------------------
// 配置与状态
// ---------------------------------------------------------------------------

// Job 一组"本地目录 → 知识库位置"映射关系。
type Job struct {
	Name          string `json:"name"`            // 任务名（用于日志与状态文件命名，缺省取目录名）
	WatchDir      string `json:"watch_dir"`       // 监控目录（绝对路径）
	ParentEntryID string `json:"parent_entry_id"` // 目标知识库根节点 entry_id
	SyncExisting  bool   `json:"sync_existing"`   // 启动时是否上传目录中已有文件
}

type Config struct {
	MCPURL string `json:"mcp_url"` // 乐享 MCP 网关地址
	Token  string `json:"token"`   // 访问令牌（lxmcp_ 开头）

	// 旧版单目录扁平配置（仍兼容）；配置了 jobs 时以下三项被忽略
	WatchDir      string `json:"watch_dir,omitempty"`
	ParentEntryID string `json:"parent_entry_id,omitempty"`
	SyncExisting  bool   `json:"sync_existing,omitempty"`

	Jobs         []Job  `json:"jobs,omitempty"`    // 多目录映射关系
	PollInterval int    `json:"poll_interval_sec"` // 扫描间隔（秒）
	Threads      int    `json:"transfer_threads"`  // 每个任务的并发上传线程数（默认 3，范围 1-32）
	MD5Check     bool   `json:"md5_check"`         // 开启后触发上传前先比对内容哈希，一致则跳过
	StateFile    string `json:"state_file"`        // 已上传记录文件（多任务时自动按任务名拆分）
	LogFile      string `json:"log_file"`          // 运行日志文件
}

type FileRec struct {
	EntryID   string `json:"entry_id"`
	Size      int64  `json:"size"`
	MtimeUnix int64  `json:"mtime_unix"`
	MD5       string `json:"md5,omitempty"` // 上传时的内容哈希（md5_check 开启时记录）
	UpdatedAt string `json:"updated_at"`
}

type State struct {
	Files map[string]FileRec `json:"files"`
}

func defaultConfig() Config {
	return Config{
		MCPURL:        "https://mcp.lexiang-app.com/mcp",
		PollInterval:  1,
		Threads:       3,
		MD5Check:      false,
		StateFile:     "uploaded.json",
		LogFile:       "sync.log",
		Jobs:          []Job{{Name: "示例", WatchDir: "", ParentEntryID: ""}},
		WatchDir:      "",
		ParentEntryID: "",
		Token:         "",
	}
}

// resolvedJob 校验通过、可直接运行的任务。
type resolvedJob struct {
	Job
	stateFile string
}

// resolveJobs 解析配置中的任务列表。兼容两种格式：
//  1. jobs 数组（多目录映射）
//  2. 旧版扁平字段 watch_dir + parent_entry_id（单目录）
func resolveJobs(cfg *Config) ([]resolvedJob, error) {
	if len(cfg.Jobs) > 0 {
		out := make([]resolvedJob, 0, len(cfg.Jobs))
		for i, j := range cfg.Jobs {
			if j.WatchDir == "" || j.ParentEntryID == "" {
				return nil, fmt.Errorf("jobs[%d]（%s）缺少 watch_dir 或 parent_entry_id", i, j.Name)
			}
			if j.Name == "" {
				j.Name = filepath.Base(j.WatchDir)
			}
			stateFile := cfg.StateFile
			if len(cfg.Jobs) > 1 {
				// 多任务时按任务名拆分状态文件；单任务沿用原文件名，
				// 保证从旧版扁平配置切换过来时不重复上传
				stateFile = deriveStateFile(cfg.StateFile, j.Name)
			}
			out = append(out, resolvedJob{
				Job:       j,
				stateFile: stateFile,
			})
		}
		return out, nil
	}
	// 旧版扁平格式：单目录
	if cfg.WatchDir == "" || cfg.ParentEntryID == "" {
		return nil, errors.New("缺少任务配置：请在 jobs 数组中配置目录映射，或使用旧版 watch_dir + parent_entry_id 字段")
	}
	name := filepath.Base(cfg.WatchDir)
	return []resolvedJob{{
		Job:       Job{Name: name, WatchDir: cfg.WatchDir, ParentEntryID: cfg.ParentEntryID, SyncExisting: cfg.SyncExisting},
		stateFile: cfg.StateFile,
	}}, nil
}

// deriveStateFile 多任务时按任务名拆分状态文件，避免互相覆盖：
// uploaded.json -> uploaded_<任务名>.json
func deriveStateFile(stateFile, name string) string {
	base := strings.TrimSuffix(stateFile, ".json")
	return base + "_" + sanitizeName(name) + ".json"
}

func sanitizeName(s string) string {
	return strings.Map(func(r rune) rune {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r > 127
		if ok {
			return r
		}
		return '_'
	}, s)
}

// fileMD5 计算文件内容的 MD5 哈希（十六进制小写）。
func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ---------------------------------------------------------------------------
// MCP 客户端（streamable-http，无会话模式）
// ---------------------------------------------------------------------------

type mcpClient struct {
	cfg  Config
	http *http.Client // MCP 业务调用：请求体很小，保留总超时防止线程卡死
	put  *http.Client // 预签名直传：不设总超时，改由停滞检测兜底
	seq  atomic.Int64
}

// newHTTPTransport 共享连接池。同一 host 的空闲连接上限不能停留在默认的 2，
// 否则多线程传小文件时反复握手，吞吐上不去。
func newHTTPTransport(threads int) *http.Transport {
	if threads < 1 {
		threads = 1
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          threads * 4,
		MaxIdleConnsPerHost:   threads,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   30 * time.Second,
		ExpectContinueTimeout: time.Second,
		// 只约束"请求体发送完之后等待响应头"的时间，不限制发送请求体本身
		ResponseHeaderTimeout: 60 * time.Second,
	}
}

// newClients 构造 MCP 调用与直传两个客户端，共用同一个连接池。
func newClients(threads int) (mcp, put *http.Client) {
	tr := newHTTPTransport(threads)
	mcp = &http.Client{Transport: tr, Timeout: 60 * time.Second}
	// 直传不设总超时：上传耗时与文件体积成正比，任何固定总超时都会误杀大文件
	put = &http.Client{Transport: tr}
	return mcp, put
}

// call 通过 tools/call 调用乐享业务工具。业务工具统一经 call_tool 委托。
// 返回业务层 data 字段（map），并校验业务 code。
// 可被多个上传线程并发调用：请求序号用原子计数，HTTP 客户端本身并发安全。
func (c *mcpClient) call(tool string, args map[string]any) (map[string]any, error) {
	inner := map[string]any{"tool_name": tool}
	if args != nil {
		inner["arguments"] = args
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.seq.Add(1),
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "call_tool",
			"arguments": inner,
		},
	}
	buf, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, c.cfg.MCPURL, strings.NewReader(string(buf)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("网关请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("网关返回 HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}

	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &rpc); err != nil {
		return nil, fmt.Errorf("网关响应解析失败: %w; body=%s", err, truncate(string(body), 300))
	}
	if rpc.Error != nil {
		return nil, fmt.Errorf("JSON-RPC 错误 %d: %s", rpc.Error.Code, rpc.Error.Message)
	}

	// result 里可能是 structuredContent（直接是业务返回），也可能是 content[0].text 里的 JSON 字符串
	var biz map[string]any
	var sc struct {
		StructuredContent map[string]any `json:"structuredContent"`
		Content           []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(rpc.Result, &sc); err != nil {
		return nil, fmt.Errorf("result 解析失败: %w", err)
	}
	if sc.IsError {
		if len(sc.Content) > 0 {
			return nil, errors.New(truncate(sc.Content[0].Text, 300))
		}
		return nil, errors.New("工具执行失败")
	}
	if sc.StructuredContent != nil {
		biz = sc.StructuredContent
	} else if len(sc.Content) > 0 {
		if err := json.Unmarshal([]byte(sc.Content[0].Text), &biz); err != nil {
			return nil, fmt.Errorf("业务响应解析失败: %w; text=%s", err, truncate(sc.Content[0].Text, 300))
		}
	} else {
		return nil, errors.New("工具返回为空")
	}

	// 业务层校验：{"code":0,"message":"success","data":{...}}
	if code, ok := num(biz, "code"); ok && code != 0 {
		msg, _ := biz["message"].(string)
		return nil, fmt.Errorf("业务错误 %v: %s", code, msg)
	}
	data, _ := biz["data"].(map[string]any)
	if data == nil {
		return biz, nil
	}
	return data, nil
}

// ---------------------------------------------------------------------------
// JSON 辅助（对返回结构变化保持宽容）
// ---------------------------------------------------------------------------

func num(m map[string]any, key string) (float64, bool) {
	v, ok := m[key].(float64)
	return v, ok
}

// dig 在任意嵌套结构里查找第一个 string 类型的 key（广度优先）。
func dig(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok && v != "" {
		return v
	}
	queue := []map[string]any{m}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if v, ok := cur[key].(string); ok && v != "" {
			return v
		}
		for _, vv := range cur {
			switch t := vv.(type) {
			case map[string]any:
				queue = append(queue, t)
			case []any:
				for _, item := range t {
					if mm, ok := item.(map[string]any); ok {
						queue = append(queue, mm)
					}
				}
			}
		}
	}
	return ""
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// collectCloudEntries 从 entry_list_children 的返回结构中提取「文件名 → entry_id」。
// 网关不同版本的字段命名略有差异，这里对常见命名做宽容匹配；同名条目保留第一个。
func collectCloudEntries(data map[string]any) map[string]string {
	out := map[string]string{}
	var visit func(any)
	visit = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			name := firstString(t, "name", "title", "entry_name")
			id := firstString(t, "entry_id", "entryId", "id")
			if name != "" && id != "" {
				if _, ok := out[name]; !ok {
					out[name] = id
				}
			}
			for _, vv := range t {
				visit(vv)
			}
		case []any:
			for _, item := range t {
				visit(item)
			}
		}
	}
	visit(any(data))
	return out
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// MIME 识别
// ---------------------------------------------------------------------------

var mimeByExt = map[string]string{
	".pdf":  "application/pdf",
	".doc":  "application/msword",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xls":  "application/vnd.ms-excel",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".ppt":  "application/vnd.ms-powerpoint",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".bmp":  "image/bmp",
	".svg":  "image/svg+xml",
	".md":   "text/markdown",
	".txt":  "text/plain",
	".csv":  "text/csv",
	".json": "application/json",
	".xml":  "application/xml",
	".html": "text/html",
	".htm":  "text/html",
	".zip":  "application/zip",
	".7z":   "application/x-7z-compressed",
	".rar":  "application/vnd.rar",
	".gz":   "application/gzip",
	".mp4":  "video/mp4",
	".mov":  "video/quicktime",
	".mp3":  "audio/mpeg",
	".wav":  "audio/wav",
}

func mimeOf(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if m, ok := mimeByExt[ext]; ok {
		return m
	}
	return "application/octet-stream"
}

// ---------------------------------------------------------------------------
// 上传器
// ---------------------------------------------------------------------------

type uploader struct {
	cfg Config
	mc  *mcpClient
}

// fileSnap 上传开始前的本地文件快照，用于上传后复核文件是否被改写。
type fileSnap struct {
	size  int64
	mtime int64
}

// upload 完整三步：申请凭证 → PUT 直传 → 提交。
// updateEntryID 非空表示更新已有文件条目（parent_entry_id 传条目自身 ID）。
// 返回云端条目 ID 与本次上传内容的 MD5（直传时顺带算出，供状态记录复用）。
func (u *uploader) upload(parentEntryID, localPath, name string, snap fileSnap, updateEntryID string) (string, string, error) {
	applyArgs := map[string]any{
		"parent_entry_id": parentEntryID,
		"name":            name,
		"size":            snap.size,
		"mime_type":       mimeOf(name),
		"upload_type":     "PRE_SIGNED_URL",
	}
	var fileID string
	if updateEntryID != "" {
		// 更新场景：先取条目详情，target_id 即 file_id；parent_entry_id 填条目自身
		desc, err := u.mc.call("entry_describe_entry", map[string]any{"entry_id": updateEntryID})
		if err != nil {
			return "", "", fmt.Errorf("读取条目详情失败: %w", err)
		}
		fileID = dig(desc, "target_id")
		if fileID == "" {
			return "", "", errors.New("条目详情中未找到 target_id（file_id），无法更新")
		}
		applyArgs["parent_entry_id"] = updateEntryID
		applyArgs["file_id"] = fileID
	}

	sess, err := u.mc.call("file_apply_upload", applyArgs)
	if err != nil {
		return "", "", fmt.Errorf("申请上传凭证失败: %w", err)
	}
	sessionID := dig(sess, "session_id")
	uploadURL := dig(sess, "upload_url")
	if sessionID == "" || uploadURL == "" {
		return "", "", errors.New("上传凭证响应缺少 session_id 或 upload_url")
	}

	sent, contentHash, err := u.putFile(uploadURL, localPath, mimeOf(name), snap.size)
	if err != nil {
		return "", "", fmt.Errorf("直传存储失败: %w", err)
	}
	// 声明长度与实际发出的字节数不符：请求体被截断，不能当作成功
	if sent != snap.size {
		return "", "", fmt.Errorf("直传内容不完整：声明 %d 字节，实际发送 %d 字节", snap.size, sent)
	}
	// 上传期间本地文件被改写时，云端内容与 (size, mtime) 已不对应；
	// 若此时落状态，之后就不会重传，因此整单作废交给调用方重试
	if err := verifyUnchanged(localPath, snap); err != nil {
		return "", "", err
	}

	committed, err := u.mc.call("file_commit_upload", map[string]any{"session_id": sessionID})
	if err != nil {
		return "", "", fmt.Errorf("提交上传会话失败: %w", err)
	}
	entryID := dig(committed, "entry_id")
	if entryID == "" {
		entryID = dig(committed, "id")
	}
	return entryID, contentHash, nil
}

// verifyUnchanged 上传后复核本地文件，避免把"上传中被改写"的内容记为已同步。
func verifyUnchanged(path string, snap fileSnap) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("上传后无法复核本地文件: %w", err)
	}
	if fi.Size() != snap.size || fi.ModTime().Unix() != snap.mtime {
		return fmt.Errorf("文件在上传过程中被修改（%d→%d 字节），本次结果不计入已同步", snap.size, fi.Size())
	}
	return nil
}

// 直传无进展的容忍时间与检测周期：有进展就一直传，
// 只有整段时间一个字节都没发出去才中止，避免大文件被固定总超时误杀。
// 声明为变量便于测试中缩短，正式运行时保持默认值。
var (
	uploadStallTimeout     = 120 * time.Second
	uploadStallCheckPeriod = 5 * time.Second
)

// progressReader 记录已读出的字节数，供停滞检测判断是否仍在推进。
type progressReader struct {
	r io.Reader
	n atomic.Int64
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n.Add(int64(n))
	return n, err
}

// putFile 直传到预签名 URL，返回实际发送字节数与内容 MD5。
// 不设总超时，无进展超过 uploadStallTimeout 才中止。
func (u *uploader) putFile(url, localPath, mime string, expect int64) (int64, string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pr := &progressReader{r: f}
	sum := md5.New()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, io.TeeReader(pr, sum))
	if err != nil {
		return 0, "", err
	}
	// 预签名 URL 通常将 content-length 列入签名头，必须显式带上真实长度
	req.ContentLength = expect
	req.Header.Set("Content-Type", mime)

	// 停滞看门狗：周期性检查已发送字节数，长时间没有推进就中止请求
	done := make(chan struct{})
	watchdogDone := make(chan struct{})
	go func() {
		defer close(watchdogDone)
		t := time.NewTicker(uploadStallCheckPeriod)
		defer t.Stop()
		last, lastAt := int64(0), time.Now()
		for {
			select {
			case <-done:
				return
			case now := <-t.C:
				cur := pr.n.Load()
				if cur != last {
					last, lastAt = cur, now
					continue
				}
				if now.Sub(lastAt) >= uploadStallTimeout {
					logf("直传停滞 %s 无进展（已发送 %d/%d 字节），中止本次上传",
						uploadStallTimeout, cur, expect)
					cancel()
					return
				}
			}
		}
	}()

	resp, err := u.mc.put.Do(req)
	close(done)
	<-watchdogDone
	if err != nil {
		if ctx.Err() != nil {
			return pr.n.Load(), "", fmt.Errorf("直传停滞超过 %s，本次上传中止: %w", uploadStallTimeout, err)
		}
		return pr.n.Load(), "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return pr.n.Load(), "", fmt.Errorf("存储端返回 HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	io.Copy(io.Discard, resp.Body)

	hash := hex.EncodeToString(sum.Sum(nil))
	// 存储端 ETag 为 32 位十六进制时即内容 MD5，可顺带做一次服务端校验
	if etag := strings.Trim(resp.Header.Get("ETag"), `"`); len(etag) == 32 && !strings.Contains(etag, "-") {
		if !strings.EqualFold(etag, hash) {
			return pr.n.Load(), hash, fmt.Errorf("服务端校验失败：ETag %s 与本地内容 MD5 %s 不一致", etag, hash)
		}
	}
	return pr.n.Load(), hash, nil
}

// ---------------------------------------------------------------------------
// 上传任务队列（按文件大小升序出队，小文件优先）
// ---------------------------------------------------------------------------

type task struct {
	name string
	size int64
	seq  int64 // 同尺寸时按发现顺序
}

type taskHeap []task

func (h taskHeap) Len() int { return len(h) }
func (h taskHeap) Less(i, j int) bool {
	if h[i].size != h[j].size {
		return h[i].size < h[j].size
	}
	return h[i].seq < h[j].seq
}
func (h taskHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *taskHeap) Push(x any)   { *h = append(*h, x.(task)) }
func (h *taskHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

// taskQueue 无界优先队列：入队不阻塞，多个上传线程并发按「体积最小」取任务。
type taskQueue struct {
	mu    sync.Mutex
	cond  *sync.Cond
	items taskHeap
	seq   int64
}

func newTaskQueue() *taskQueue {
	q := &taskQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *taskQueue) push(name string, size int64) {
	q.mu.Lock()
	q.seq++
	heap.Push(&q.items, task{name: name, size: size, seq: q.seq})
	q.mu.Unlock()
	q.cond.Signal()
}

// pop 阻塞取任务；队列为空时等待，直到有新任务入队。
func (q *taskQueue) pop() task {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.items.Len() == 0 {
		q.cond.Wait()
	}
	return heap.Pop(&q.items).(task)
}

// ---------------------------------------------------------------------------
// 目录监控（每个任务一个 watcher 实例）
// ---------------------------------------------------------------------------

type scanRec struct {
	size     int64
	mtime    int64
	stable   int
	baseline bool // 启动时已存在（未上传，仅作为基线）
}

type watcher struct {
	conf  Config
	job   resolvedJob
	up    *uploader
	mu    sync.Mutex // 保护 state、seen、cloud（扫描线程与上传线程共用）
	state *State
	seen  map[string]*scanRec
	cloud map[string]string // 云端已有条目：文件名 → entry_id，用于崩溃后按同名条目对账
	q     *taskQueue

	// 以下两个字段只由主循环读写
	firstScanDone bool // 只有首轮扫描成功才置位
	scanFails     int  // 首轮扫描连续失败次数
}

var excludeExts = map[string]bool{
	".tmp": true, ".temp": true, ".part": true, ".partial": true,
	".crdownload": true, ".download": true, ".swp": true, ".bak": true,
}

func isExcluded(name string) bool {
	base := filepath.Base(name)
	if strings.HasPrefix(base, "~$") || strings.HasPrefix(base, ".") {
		return true
	}
	return excludeExts[strings.ToLower(filepath.Ext(base))]
}

func (w *watcher) scan() error {
	entries, err := os.ReadDir(w.job.WatchDir)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range entries {
		if e.IsDir() || isExcluded(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		name := e.Name()
		size := info.Size()
		mtime := info.ModTime().Unix()

		rec, ok := w.seen[name]
		if !ok {
			// 第一次扫描时观察到的文件标记为启动基线；运行期间新出现的文件不算基线
			isBaseline := !w.firstScanDone
			w.seen[name] = &scanRec{size: size, mtime: mtime, stable: 0, baseline: isBaseline}
			continue
		}
		if rec.stable == -1000 { // 已入队，等待上传完成
			continue
		}
		if rec.size != size || rec.mtime != mtime {
			rec.size, rec.mtime, rec.stable = size, mtime, 0
			rec.baseline = false
			continue
		}
		rec.stable++
		if rec.stable < 2 { // 连续两轮扫描无变化，视为写入完成
			continue
		}

		prev, inState := w.state.Files[name]
		needNew := !inState
		needUpdate := inState && (prev.Size != size || prev.MtimeUnix != mtime)
		// 启动基线文件：未开启全量同步时不处理，仅作为后续变化检测的参照
		if rec.baseline && needNew && !w.job.SyncExisting {
			continue
		}
		if !needNew && !needUpdate {
			continue
		}
		rec.stable = -1000 // 防止重复入队
		w.q.push(name, size)
	}
	return nil
}

// worker 上传线程：从优先队列取任务（体积最小的先传），可多线程并发。
func (w *watcher) worker() {
	for {
		t := w.q.pop()
		w.handle(t.name)
	}
}

// initialScan 首轮扫描：只有扫描成功才置 firstScanDone。
// 网络盘未挂载等场景下扫描会失败，此时保持"未基线"状态并继续尝试，
// 否则盘恢复后所有存量文件都会被当成运行期新增，即使 sync_existing=false 也会全量上传。
func (w *watcher) initialScan() bool {
	if err := w.scan(); err != nil {
		w.scanFails++
		// 首次失败立刻记录，之后每 30 次（约 30 秒）提醒一次，避免刷屏
		if w.scanFails == 1 || w.scanFails%30 == 0 {
			logf("[%s] 首轮扫描失败（连续第 %d 次），稍后重试；基线完成前不会上传任何文件: %v",
				w.job.Name, w.scanFails, err)
		}
		return false
	}
	if w.scanFails > 0 {
		logf("[%s] 首轮扫描恢复（此前连续失败 %d 次）", w.job.Name, w.scanFails)
	}
	w.scanFails = 0
	w.firstScanDone = true
	logf("[%s] 首轮扫描完成，基线文件 %d 个", w.job.Name, len(w.seen))
	// 基线文件：该任务开启了全量同步时视为待上传任务
	if w.job.SyncExisting {
		w.mu.Lock()
		for name, rec := range w.seen {
			if _, inState := w.state.Files[name]; !inState {
				rec.stable = -1000
				w.q.push(name, rec.size)
			}
		}
		w.mu.Unlock()
	}
	return true
}

// handle 处理单个文件：校验 → 必要时跳过 → 三步上传 → 落状态。
func (w *watcher) handle(name string) {
	path := filepath.Join(w.job.WatchDir, name)
	info, err := os.Stat(path)
	if err != nil {
		logf("[%s] 跳过 %s: 本地文件已不存在", w.job.Name, name)
		// 复位观察状态：文件被删后又重建时还能重新入队，
		// 否则 stable 会永久停在 -1000（已入队标记）
		w.mu.Lock()
		if rec, ok := w.seen[name]; ok {
			rec.stable = 0
			rec.baseline = false
		}
		w.mu.Unlock()
		return
	}
	size, mtime := info.Size(), info.ModTime().Unix()
	snap := fileSnap{size: size, mtime: mtime}

	w.mu.Lock()
	prev, inState := w.state.Files[name]
	cloudID := w.cloud[name]
	w.mu.Unlock()

	// MD5 校验：开启且已上传过、记录里有哈希时，内容一致则跳过上传，
	// 同时把记录的 size/mtime 对齐到当前值，避免后续扫描反复触发
	if w.conf.MD5Check && inState && prev.MD5 != "" && prev.EntryID != "" {
		if hash, err := fileMD5(path); err == nil && hash == prev.MD5 {
			w.mu.Lock()
			rec := w.state.Files[name]
			rec.Size, rec.MtimeUnix = size, mtime
			rec.UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
			w.state.Files[name] = rec
			saveState(w.job.stateFile, w.state)
			if r, ok2 := w.seen[name]; ok2 {
				r.stable = 0
			}
			w.mu.Unlock()
			logf("[%s] ⏭️ %s 内容哈希一致（%s），跳过上传", w.job.Name, name, hash[:8])
			return
		}
	}

	mode := "新建"
	var updateID string
	if inState && prev.EntryID != "" && (prev.Size != size || prev.MtimeUnix != mtime) {
		mode = "更新版本"
		updateID = prev.EntryID
	}
	if !inState && cloudID != "" {
		// 状态文件未落盘（崩溃窗口）但云端已有同名条目：复用条目走版本更新，
		// 否则知识库里会出现两条同名文件
		mode = "对账更新"
		updateID = cloudID
	}

	var entryID, contentHash string
	ok := false
	for attempt := 1; attempt <= 3 && !ok; attempt++ {
		if attempt > 1 {
			time.Sleep(3 * time.Second)
			// 重试前重新取文件大小与时间，防止上传中途文件还在变化
			if fi, err := os.Stat(path); err == nil {
				snap = fileSnap{size: fi.Size(), mtime: fi.ModTime().Unix()}
			}
		}
		entryID, contentHash, err = w.up.upload(w.job.ParentEntryID, path, name, snap, updateID)
		if err == nil {
			ok = true
		} else {
			logf("[%s] %s 上传第 %d 次尝试失败: %v", w.job.Name, name, attempt, err)
		}
	}
	if !ok {
		logf("[%s] 放弃 %s: 连续 3 次失败，等待文件变化后重试", w.job.Name, name)
		// 重置观察状态，让下轮扫描重新判定
		w.mu.Lock()
		if rec, ok2 := w.seen[name]; ok2 {
			rec.stable = 0
			rec.baseline = false
		}
		w.mu.Unlock()
		return
	}
	w.mu.Lock()
	// 内容哈希由直传过程顺带算出，直接入库，不再为记录状态多读一遍整个文件
	w.state.Files[name] = FileRec{
		EntryID:   entryID,
		Size:      snap.size,
		MtimeUnix: snap.mtime,
		MD5:       contentHash,
		UpdatedAt: time.Now().Format("2006-01-02 15:04:05"),
	}
	if entryID != "" {
		w.cloud[name] = entryID
	}
	// 清除"已入队"标记，恢复变化检测；已入库的 size/mtime 与扫描值一致，不会重复触发
	if rec, ok2 := w.seen[name]; ok2 {
		rec.stable = 0
	}
	saveState(w.job.stateFile, w.state)
	w.mu.Unlock()
	if entryID != "" {
		logf("[%s] ✅ %s（%s，%d 字节）已上传 → %s", w.job.Name, name, mode, snap.size,
			"https://lexiangla.com/pages/"+entryID)
	} else {
		logf("[%s] ✅ %s（%s，%d 字节）已上传", w.job.Name, name, mode, snap.size)
	}
}

// ---------------------------------------------------------------------------
// 状态持久化
// ---------------------------------------------------------------------------

func loadState(path string) *State {
	s := &State{Files: map[string]FileRec{}}
	if buf, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(buf, s)
		if s.Files == nil {
			s.Files = map[string]FileRec{}
		}
	}
	return s
}

func saveState(path string, s *State) {
	buf, _ := json.MarshalIndent(s, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0644); err != nil {
		logf("状态文件写入失败: %v", err)
		return
	}
	os.Rename(tmp, path)
}

// ---------------------------------------------------------------------------
// 日志（同时输出到控制台与文件）
// ---------------------------------------------------------------------------

var logWriter *os.File

func logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	line := time.Now().Format("2006-01-02 15:04:05") + "  " + msg
	log.Println(msg)
	if logWriter != nil {
		fmt.Fprintln(logWriter, line)
	}
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

// 启动自检的尝试次数与退避基准，声明为变量便于测试缩短。
var (
	selfCheckAttempts = 3
	selfCheckBackoff  = 2 * time.Second
)

// startJob 为一个任务做启动自检（有限重试 + 退避），通过后建立 watcher 并拉起上传线程；
// 同时用云端条目列表初始化对账索引，供崩溃后按同名条目复用 entry_id。
func startJob(cfg Config, jb resolvedJob, up *uploader, threads int) (*watcher, error) {
	var lastErr error
	for attempt := 1; attempt <= selfCheckAttempts; attempt++ {
		if attempt > 1 {
			time.Sleep(time.Duration(attempt-1) * selfCheckBackoff)
		}
		data, err := up.mc.call("entry_list_children", map[string]any{"parent_id": jb.ParentEntryID})
		if err != nil {
			lastErr = err
			logf("[%s] 启动自检失败（第 %d 次尝试）: %v", jb.Name, attempt, err)
			continue
		}
		w := &watcher{
			conf:  cfg,
			job:   jb,
			up:    up,
			state: loadState(jb.stateFile),
			seen:  map[string]*scanRec{},
			cloud: collectCloudEntries(data),
			q:     newTaskQueue(),
		}
		for i := 0; i < threads; i++ {
			go w.worker()
		}
		logf("[%s] 监控已启动: %s → 知识库根节点 %s", jb.Name, jb.WatchDir, jb.ParentEntryID)
		logf("[%s] 同步已有文件: %v；上传记录: %s；并发线程: %d；云端已有条目: %d 个",
			jb.Name, jb.SyncExisting, jb.stateFile, threads, len(w.cloud))
		return w, nil
	}
	return nil, lastErr
}

func main() {
	cfgPath := flag.String("config", "config.json", "配置文件路径")
	consoleMode := flag.Bool("console", false, "保留控制台窗口，便于查看运行日志")
	flag.Parse()

	consoleModeActive = *consoleMode
	if consoleModeActive {
		attachConsole("乐享同步 · 目录同步")
	}

	absCfg, _ := filepath.Abs(*cfgPath)
	// 同一个配置文件只允许一个进程，避免窗口隐藏后再次双击产生双份上传
	if absCfg != "" && !acquireSingleInstance(absCfg) {
		notifyAlreadyRunning()
		return
	}

	cfg := defaultConfig()
	if buf, err := os.ReadFile(*cfgPath); err == nil {
		if err := json.Unmarshal(buf, &cfg); err != nil {
			reportError("配置文件解析失败", err.Error())
			os.Exit(1)
		}
		// 配置里未写 jobs 字段时清掉模板残留的默认任务，
		// 保证旧版扁平配置（watch_dir + parent_entry_id）继续生效
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(buf, &raw); err == nil {
			if _, ok := raw["jobs"]; !ok {
				cfg.Jobs = nil
			}
		}
	} else {
		// 没有配置文件时写出一份模板，便于修改
		buf, _ := json.MarshalIndent(cfg, "", "  ")
		os.WriteFile(*cfgPath, append(buf, '\n'), 0644)
		reportInfo("乐享同步", "已生成配置模板 "+*cfgPath+"\r\n\r\n填写 token 与 jobs 中的目录映射后重新运行。")
		os.Exit(0)
	}

	if cfg.Token == "" {
		reportError("配置不完整", "token 为必填项，请在 config.json 中填写后重新运行。")
		os.Exit(1)
	}
	if cfg.StateFile == "" {
		cfg.StateFile = "uploaded.json"
	}
	if cfg.LogFile == "" {
		cfg.LogFile = "sync.log"
	}
	absLog, _ := filepath.Abs(cfg.LogFile)

	lf, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err == nil {
		logWriter = lf
		defer lf.Close()
	}

	jobs, err := resolveJobs(&cfg)
	if err != nil {
		reportError("任务配置错误", err.Error())
		os.Exit(1)
	}
	// 单个任务的监控目录不可用不该拖死其它任务：跳过该任务并记录原因
	runnable := make([]resolvedJob, 0, len(jobs))
	for _, jb := range jobs {
		if _, err := os.Stat(jb.WatchDir); err != nil {
			if err := os.MkdirAll(jb.WatchDir, 0755); err != nil {
				logf("[%s] 监控目录不可用且创建失败，跳过该任务: %v", jb.Name, err)
				continue
			}
		}
		runnable = append(runnable, jb)
	}
	if len(runnable) == 0 {
		reportError("没有可运行的任务", "请检查 config.json 中 jobs 的 watch_dir 是否存在且可写。")
		os.Exit(1)
	}

	// 后台常驻：主窗口 + 托盘图标；关闭窗口时询问「退出 / 最小化到后台」
	exitCh := make(chan struct{}, 1)
	requestExit := func(reason string) {
		select {
		case exitCh <- struct{}{}:
			logf("%s，正在退出", reason)
		default:
		}
	}
	if !consoleModeActive {
		info := desktopInfo{ConfigPath: absCfg, LogPath: absLog, Jobs: len(runnable)}
		if ui := initDesktopUI(info, func() { requestExit("收到退出请求") }); ui != nil {
			defer ui.Stop()
		}
	}

	// 每个任务的并发上传线程数：配置缺省或越界时回落到安全范围
	threads := cfg.Threads
	if threads <= 0 {
		threads = 3
	}
	if threads > 32 {
		threads = 32
	}

	mcpHTTP, putHTTP := newClients(threads)
	mc := &mcpClient{cfg: cfg, http: mcpHTTP, put: putHTTP}
	up := &uploader{cfg: cfg, mc: mc}

	var activeMu sync.Mutex
	var active []*watcher
	addActive := func(w *watcher) {
		activeMu.Lock()
		active = append(active, w)
		activeMu.Unlock()
	}
	snapshot := func() []*watcher {
		activeMu.Lock()
		defer activeMu.Unlock()
		out := make([]*watcher, len(active))
		copy(out, active)
		return out
	}

	// 单个任务自检失败不再终止进程：该任务挂起，后台定期重试；
	// 网关恢复或网络盘挂载后自动接上，其它任务照常运行
	var pendingMu sync.Mutex
	var pending []resolvedJob
	for _, jb := range runnable {
		w, err := startJob(cfg, jb, up, threads)
		if err == nil {
			addActive(w)
			continue
		}
		logf("[%s] 启动自检连续失败，暂停该任务并继续其它任务；后台每 30 秒重试一次: %v", jb.Name, err)
		pendingMu.Lock()
		pending = append(pending, jb)
		pendingMu.Unlock()
	}

	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for range t.C {
			pendingMu.Lock()
			if len(pending) == 0 {
				pendingMu.Unlock()
				continue
			}
			rest := make([]resolvedJob, 0, len(pending))
			for _, jb := range pending {
				w, err := startJob(cfg, jb, up, threads)
				if err != nil {
					rest = append(rest, jb)
					continue
				}
				addActive(w)
			}
			pending = rest
			pendingMu.Unlock()
		}
	}()

	interval := time.Duration(cfg.PollInterval) * time.Second
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// 首轮扫描：只有成功才算完成基线，失败的下一轮继续尝试
	for _, w := range snapshot() {
		w.initialScan()
	}

	for {
		select {
		case <-ticker.C:
			for _, w := range snapshot() {
				if !w.firstScanDone {
					w.initialScan()
					continue
				}
				if err := w.scan(); err != nil {
					logf("[%s] 扫描失败: %v", w.job.Name, err)
				}
			}
		case <-exitCh:
			logf("已停止同步，进程退出")
			return
		}
	}
}
