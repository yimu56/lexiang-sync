// lexiang-config-gen —— 乐享同步配置生成器（本地 Web 版）
//
// 启动后在浏览器打开本地页面：
//   - 自动拉取当前账号可见的全部团队与知识库（通过乐享 MCP 网关）
//   - 每一行：左侧输入本地目录，右侧下拉选择云端知识库
//   - 保存时写入 lexiang-sync 使用的 config.json
//
// 仅依赖 Go 标准库：
//
//	set CGO_ENABLED=0
//	go build -ldflags "-s -w" -o lexiang-config-gen.exe ./configgen
package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

//go:embed page.html
var pageHTML []byte

const defaultMCPURL = "https://mcp.lexiang-app.com/mcp"

// ---------------------------------------------------------------------------
// 配置结构（与 lexiang-sync 保持一致）
// ---------------------------------------------------------------------------

type Job struct {
	Name          string `json:"name"`
	WatchDir      string `json:"watch_dir"`
	ParentEntryID string `json:"parent_entry_id"`
	SyncExisting  bool   `json:"sync_existing"`
}

type Config struct {
	MCPURL       string `json:"mcp_url"`
	Token        string `json:"token"`
	PollInterval int    `json:"poll_interval_sec"`
	Threads      int    `json:"transfer_threads"`
	MD5Check     bool   `json:"md5_check"`
	StateFile    string `json:"state_file"`
	LogFile      string `json:"log_file"`
	Jobs         []Job  `json:"jobs"`
}

type kbitem struct {
	Team        string `json:"team"`
	Space       string `json:"space"`
	SpaceID     string `json:"space_id"`
	RootEntryID string `json:"root_entry_id"`
}

// ---------------------------------------------------------------------------
// MCP 调用
// ---------------------------------------------------------------------------

type mcp struct {
	url   string
	token string
	seq   int
	http  *http.Client
}

func (c *mcp) call(tool string, args map[string]any) (map[string]any, error) {
	c.seq++
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.seq,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "call_tool",
			"arguments": map[string]any{
				"tool_name": tool,
				"arguments": args,
			},
		},
	}
	buf, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, c.url, strings.NewReader(string(buf)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("网关请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("网关返回 HTTP %d: %s", resp.StatusCode, clip(string(body), 200))
	}
	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &rpc); err != nil {
		return nil, fmt.Errorf("响应解析失败: %w", err)
	}
	if rpc.Error != nil {
		return nil, fmt.Errorf("鉴权或调用失败（%s），请检查 token", rpc.Error.Message)
	}
	var sc struct {
		StructuredContent map[string]any `json:"structuredContent"`
		Content           []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(rpc.Result, &sc); err != nil {
		return nil, err
	}
	if sc.IsError && len(sc.Content) > 0 {
		return nil, errors.New(clip(sc.Content[0].Text, 200))
	}
	var biz map[string]any
	if sc.StructuredContent != nil {
		biz = sc.StructuredContent
	} else if len(sc.Content) > 0 {
		if err := json.Unmarshal([]byte(sc.Content[0].Text), &biz); err != nil {
			return nil, fmt.Errorf("业务响应解析失败: %w", err)
		}
	}
	if code, ok := biz["code"].(float64); ok && code != 0 {
		msg, _ := biz["message"].(string)
		return nil, fmt.Errorf("业务错误 %v: %s", code, msg)
	}
	// structuredContent 可能已经是 data 层内容，此时没有 "data" 键，直接返回自身
	if data, ok := biz["data"].(map[string]any); ok && data != nil {
		return data, nil
	}
	return biz, nil
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// listKnowledgeBases 拉取全部团队下的全部知识库。
func (c *mcp) listKnowledgeBases() ([]kbitem, error) {
	type team struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	var teams []team
	pageToken := ""
	for i := 0; i < 20; i++ { // 分页兜底
		args := map[string]any{}
		if pageToken != "" {
			args["page_token"] = pageToken
		}
		data, err := c.call("team_list_teams", args)
		if err != nil {
			return nil, fmt.Errorf("拉取团队列表失败: %w", err)
		}
		raw, _ := data["teams"].([]any)
		added := 0
		for _, r := range raw {
			m, _ := r.(map[string]any)
			if m == nil {
				continue
			}
			id, _ := m["id"].(string)
			name, _ := m["name"].(string)
			if id == "" {
				continue
			}
			teams = append(teams, team{ID: id, Name: name})
			added++
		}
		next, _ := data["next_page_token"].(string)
		if added == 0 || next == "" || next == pageToken {
			break
		}
		pageToken = next
	}

	out := make([]kbitem, 0, len(teams))
	for _, t := range teams {
		spaces, err := c.listSpacesOfTeam(t.ID)
		if err != nil {
			// 单个团队失败不影响整体（例如无权限的团队）
			continue
		}
		for _, sp := range spaces {
			sp.Team = t.Name
			out = append(out, sp)
		}
	}
	return out, nil
}

func (c *mcp) listSpacesOfTeam(teamID string) ([]kbitem, error) {
	var out []kbitem
	pageToken := ""
	for i := 0; i < 20; i++ {
		args := map[string]any{"team_id": teamID}
		if pageToken != "" {
			args["page_token"] = pageToken
		}
		data, err := c.call("space_list_spaces", args)
		if err != nil {
			return nil, err
		}
		raw, _ := data["spaces"].([]any)
		added := 0
		for _, r := range raw {
			m, _ := r.(map[string]any)
			if m == nil {
				continue
			}
			name, _ := m["name"].(string)
			id, _ := m["id"].(string)
			root, _ := m["root_entry_id"].(string)
			if id == "" || root == "" {
				continue
			}
			out = append(out, kbitem{Space: name, SpaceID: id, RootEntryID: root})
			added++
		}
		next, _ := data["next_page_token"].(string)
		if added == 0 || next == "" || next == pageToken {
			break
		}
		pageToken = next
	}
	return out, nil
}

// entryInfo 云端条目的简要信息。知识库根节点的 entry_type 为 root，
// 目录为 folder，其余类型（文档、文件）不在选择器的可选范围内。
type entryInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	ParentID  string `json:"parent_id"`
	EntryType string `json:"entry_type"`
	SpaceID   string `json:"space_id"`
}

// listFolders 列出指定父节点下的全部子文件夹，自动翻页并按 id 去重。
func (c *mcp) listFolders(parentID string) ([]entryInfo, error) {
	out := make([]entryInfo, 0, 32)
	seen := map[string]bool{}
	pageToken := ""
	for i := 0; i < 20; i++ {
		args := map[string]any{"parent_id": parentID}
		if pageToken != "" {
			args["page_token"] = pageToken
		}
		data, err := c.call("entry_list_children", args)
		if err != nil {
			return nil, err
		}
		raw, _ := data["entries"].([]any)
		fresh := 0
		for _, item := range raw {
			m, _ := item.(map[string]any)
			if m == nil {
				continue
			}
			id, _ := m["id"].(string)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			fresh++
			if typ, _ := m["entry_type"].(string); typ != "folder" {
				continue
			}
			name, _ := m["name"].(string)
			parent, _ := m["parent_id"].(string)
			space, _ := m["space_id"].(string)
			out = append(out, entryInfo{
				ID: id, Name: name, ParentID: parent, EntryType: "folder", SpaceID: space,
			})
		}
		next, _ := data["next_page_token"].(string)
		// 分页令牌不前进或整页都是已见过的条目时结束，避免网关不认 page_token 时死循环
		if fresh == 0 || next == "" || next == pageToken {
			break
		}
		pageToken = next
	}
	return out, nil
}

// describeEntry 读取单个条目详情。
func (c *mcp) describeEntry(entryID string) (entryInfo, error) {
	data, err := c.call("entry_describe_entry", map[string]any{"entry_id": entryID})
	if err != nil {
		return entryInfo{}, err
	}
	entry, _ := data["entry"].(map[string]any)
	if entry == nil {
		entry = data
	}
	id, _ := entry["id"].(string)
	if id == "" {
		id = entryID
	}
	name, _ := entry["name"].(string)
	parent, _ := entry["parent_id"].(string)
	typ, _ := entry["entry_type"].(string)
	space, _ := entry["space_id"].(string)
	return entryInfo{ID: id, Name: name, ParentID: parent, EntryType: typ, SpaceID: space}, nil
}

// entryChain 从知识库根节点向下走到目标条目，用于还原已选文件夹的路径。
func (c *mcp) entryChain(entryID string) ([]entryInfo, error) {
	chain := make([]entryInfo, 0, 4)
	cur := entryID
	for i := 0; i < 12 && cur != ""; i++ {
		e, err := c.describeEntry(cur)
		if err != nil {
			return nil, err
		}
		chain = append([]entryInfo{e}, chain...)
		if e.EntryType == "root" || e.ParentID == "" || e.ParentID == cur {
			break
		}
		cur = e.ParentID
	}
	return chain, nil
}

// ---------------------------------------------------------------------------
// HTTP 处理
// ---------------------------------------------------------------------------

type server struct {
	configPath string
}

func (s *server) loadConfig() Config {
	var cfg Config
	if buf, err := os.ReadFile(s.configPath); err == nil {
		_ = json.Unmarshal(buf, &cfg)
	}
	if cfg.MCPURL == "" {
		cfg.MCPURL = defaultMCPURL
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = 1
	}
	if cfg.Threads <= 0 {
		cfg.Threads = 3
	}
	if cfg.StateFile == "" {
		cfg.StateFile = "uploaded.json"
	}
	if cfg.LogFile == "" {
		cfg.LogFile = "sync.log"
	}
	return cfg
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(pageHTML)
}

// GET /api/existing —— 读取现有配置，用于页面预填
func (s *server) handleExisting(w http.ResponseWriter, r *http.Request) {
	cfg := s.loadConfig()
	type row struct {
		WatchDir      string `json:"watch_dir"`
		ParentEntryID string `json:"parent_entry_id"`
		Name          string `json:"name"`
		SyncExisting  bool   `json:"sync_existing"`
	}
	rows := make([]row, 0, len(cfg.Jobs))
	for _, j := range cfg.Jobs {
		rows = append(rows, row{j.WatchDir, j.ParentEntryID, j.Name, j.SyncExisting})
	}
	writeJSON(w, 200, map[string]any{
		"config_path":      absPath(s.configPath),
		"token":            cfg.Token,
		"mcp_url":          cfg.MCPURL,
		"poll_interval":    cfg.PollInterval,
		"threads":          cfg.Threads,
		"md5_check":        cfg.MD5Check,
		"sync_existing":    len(rows) > 0 && rows[0].SyncExisting,
		"jobs":             rows,
		"legacy_watch_dir": cfg.Jobs == nil,
	})
}

// POST /api/kbs —— 拉取全部知识库
func (s *server) handleKBs(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token  string `json:"token"`
		MCPURL string `json:"mcp_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]any{"error": "请求格式错误"})
		return
	}
	if in.Token == "" {
		writeJSON(w, 400, map[string]any{"error": "请先填写访问令牌"})
		return
	}
	url := in.MCPURL
	if url == "" {
		url = defaultMCPURL
	}
	c := &mcp{url: url, token: in.Token, http: &http.Client{Timeout: 60 * time.Second}}
	items, err := c.listKnowledgeBases()
	if err != nil {
		writeJSON(w, 502, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// POST /api/entries —— 列出知识库某个节点下的子文件夹，供选择同步目标
func (s *server) handleEntries(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token    string `json:"token"`
		ParentID string `json:"parent_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]any{"error": "请求格式错误"})
		return
	}
	if in.Token == "" {
		writeJSON(w, 400, map[string]any{"error": "请先填写访问令牌"})
		return
	}
	if in.ParentID == "" {
		writeJSON(w, 400, map[string]any{"error": "缺少父节点 ID"})
		return
	}
	c := &mcp{url: defaultMCPURL, token: in.Token, http: &http.Client{Timeout: 60 * time.Second}}
	items, err := c.listFolders(in.ParentID)
	if err != nil {
		writeJSON(w, 502, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"parent_id": in.ParentID, "entries": items})
}

// POST /api/entry_path —— 还原条目的完整路径（知识库根节点 → 目标文件夹）
func (s *server) handleEntryPath(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token   string `json:"token"`
		EntryID string `json:"entry_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]any{"error": "请求格式错误"})
		return
	}
	if in.Token == "" {
		writeJSON(w, 400, map[string]any{"error": "请先填写访问令牌"})
		return
	}
	if in.EntryID == "" {
		writeJSON(w, 400, map[string]any{"error": "缺少条目 ID"})
		return
	}
	c := &mcp{url: defaultMCPURL, token: in.Token, http: &http.Client{Timeout: 60 * time.Second}}
	chain, err := c.entryChain(in.EntryID)
	if err != nil {
		writeJSON(w, 502, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"entry_id": in.EntryID, "chain": chain})
}

// dirEntry 目录浏览返回的一个条目（磁盘或子目录）。
type dirEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// listDrives 列出可用磁盘根（Windows 下从 C 开始，跳过软驱盘符）。
func listDrives() []dirEntry {
	var out []dirEntry
	if runtime.GOOS == "windows" {
		for c := 'C'; c <= 'Z'; c++ {
			root := string(c) + ":\\"
			if fi, err := os.Stat(root); err == nil && fi.IsDir() {
				out = append(out, dirEntry{Name: string(c) + ":", Path: root})
			}
		}
	}
	if len(out) == 0 {
		if home, err := os.UserHomeDir(); err == nil {
			out = append(out, dirEntry{Name: "用户目录", Path: home})
		}
		out = append(out, dirEntry{Name: "根目录", Path: string(filepath.Separator)})
	}
	return out
}

// parentOf 返回上级目录；已经是根时返回空串。
func parentOf(p string) string {
	parent := filepath.Dir(p)
	if parent == p {
		return ""
	}
	return parent
}

// GET /api/dirs —— 浏览本地目录，供页面「选择目录」使用。
// path 为空时只返回磁盘列表。
func (s *server) handleDirs(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	drives := listDrives()
	if p == "" {
		writeJSON(w, 200, map[string]any{"path": "", "parent": "", "drives": drives, "dirs": []dirEntry{}})
		return
	}
	if !filepath.IsAbs(p) {
		writeJSON(w, 400, map[string]any{"error": "需要绝对路径"})
		return
	}
	p = filepath.Clean(p)
	ents, err := os.ReadDir(p)
	if err != nil {
		writeJSON(w, 200, map[string]any{
			"path": p, "parent": parentOf(p), "drives": drives, "dirs": []dirEntry{},
			"error": "无法读取该目录：" + err.Error(),
		})
		return
	}
	dirs := make([]dirEntry, 0, len(ents))
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "$") {
			continue
		}
		dirs = append(dirs, dirEntry{Name: name, Path: filepath.Join(p, name)})
		if len(dirs) >= 500 {
			break
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name)
	})
	writeJSON(w, 200, map[string]any{
		"path": p, "parent": parentOf(p), "drives": drives, "dirs": dirs,
	})
}

// POST /api/save —— 生成并写入 config.json
func (s *server) handleSave(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token        string `json:"token"`
		MCPURL       string `json:"mcp_url"`
		PollInterval int    `json:"poll_interval"`
		Threads      int    `json:"threads"`
		MD5Check     bool   `json:"md5_check"`
		SyncExisting bool   `json:"sync_existing"`
		Jobs         []struct {
			Name          string `json:"name"`
			WatchDir      string `json:"watch_dir"`
			ParentEntryID string `json:"parent_entry_id"`
		} `json:"jobs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]any{"error": "请求格式错误"})
		return
	}
	if in.Token == "" {
		writeJSON(w, 400, map[string]any{"error": "访问令牌不能为空"})
		return
	}
	if len(in.Jobs) == 0 {
		writeJSON(w, 400, map[string]any{"error": "至少配置一组目录映射"})
		return
	}
	cfg := Config{
		MCPURL:       in.MCPURL,
		Token:        in.Token,
		PollInterval: in.PollInterval,
		Threads:      in.Threads,
		MD5Check:     in.MD5Check,
		StateFile:    "uploaded.json",
		LogFile:      "sync.log",
	}
	if cfg.MCPURL == "" {
		cfg.MCPURL = defaultMCPURL
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 1
	}
	if cfg.Threads <= 0 {
		cfg.Threads = 3
	}
	if cfg.Threads > 32 {
		cfg.Threads = 32
	}
	for i, j := range in.Jobs {
		dir := strings.TrimSpace(j.WatchDir)
		if dir == "" {
			writeJSON(w, 400, map[string]any{"error": fmt.Sprintf("第 %d 行缺少本地路径", i+1)})
			return
		}
		if j.ParentEntryID == "" {
			writeJSON(w, 400, map[string]any{"error": fmt.Sprintf("第 %d 行未选择知识库", i+1)})
			return
		}
		name := j.Name
		if name == "" {
			name = filepath.Base(dir)
		}
		cfg.Jobs = append(cfg.Jobs, Job{
			Name:          name,
			WatchDir:      dir,
			ParentEntryID: j.ParentEntryID,
			SyncExisting:  in.SyncExisting,
		})
	}

	// 已有配置文件先备份
	if _, err := os.Stat(s.configPath); err == nil {
		_ = os.WriteFile(s.configPath+".bak", mustRead(s.configPath), 0644)
	}
	buf, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(s.configPath, append(buf, '\n'), 0644); err != nil {
		writeJSON(w, 500, map[string]any{"error": "写入失败: " + err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{
		"path":    absPath(s.configPath),
		"content": string(buf),
		"count":   len(cfg.Jobs),
	})
}

func mustRead(p string) []byte {
	b, _ := os.ReadFile(p)
	return b
}

func absPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

func main() {
	addr := flag.String("addr", "127.0.0.1:8765", "监听地址")
	cfgPath := flag.String("config", "config.json", "config.json 路径（读取预填、保存写回）")
	noOpen := flag.Bool("no-open", false, "启动后不自动打开浏览器")
	flag.Parse()

	s := &server{configPath: *cfgPath}
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/existing", s.handleExisting)
	mux.HandleFunc("/api/kbs", s.handleKBs)
	mux.HandleFunc("/api/entries", s.handleEntries)
	mux.HandleFunc("/api/entry_path", s.handleEntryPath)
	mux.HandleFunc("/api/dirs", s.handleDirs)
	mux.HandleFunc("/api/save", s.handleSave)

	url := "http://" + *addr + "/"
	fmt.Printf("配置生成器已启动: %s\n", url)
	fmt.Printf("配置文件路径: %s\n", absPath(*cfgPath))
	fmt.Println("按 Ctrl+C 停止服务")

	if !*noOpen {
		go func() {
			time.Sleep(300 * time.Millisecond)
			openBrowser(url)
		}()
	}
	if err := http.ListenAndServe(*addr, mux); err != nil {
		fmt.Fprintf(os.Stderr, "服务启动失败: %v\n", err)
		os.Exit(1)
	}
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}
