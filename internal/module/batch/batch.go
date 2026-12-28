// Package batch 提供多主机批量控制：按客户端 Id 或筛选条件选中在线主机，
// 并发在每台主机上通过已有加密通道执行一条受控命令，汇总退出码与输出。
//
// 安全边界：批量控制只面向已授权、已接入的受控主机；接口要求显式 confirm，
// 限制目标数量/并发/超时/输出大小，并拒绝明显的流量攻击/泛洪类命令
// （DDoS 工具、--flood 等）。它不提供任何 DDoS/洪水攻击能力。
package batch

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"vshell/rebuild/internal/core"
	"vshell/rebuild/internal/httpx"
	"vshell/rebuild/internal/logx"
	"vshell/rebuild/internal/model"
	"vshell/rebuild/internal/store"
)

const (
	maxBatchHosts        = 128
	maxBatchCommandBytes = 16 << 10
	maxBatchTimeoutSec   = 600
	defaultBatchTimeout  = 60
	defaultConcurrency   = 8
	maxConcurrency       = 32
	maxBatchOutputBytes  = 64 << 10
	maxBatchCaptureBytes = 1 << 20
	maxBatchTailBytes    = 4 << 10
)

// Module 批量控制模块。
type Module struct {
	st  *store.Store
	au  *httpx.Auth
	run *core.Manager
}

// New 构造批量控制模块。
func New(st *store.Store, au *httpx.Auth, run *core.Manager) *Module {
	return &Module{st: st, au: au, run: run}
}

// Register 注册批量控制接口（全部 POST + JWT 鉴权）。
func (m *Module) Register(mux *http.ServeMux) {
	g := m.au.Guard
	mux.HandleFunc("/api/batch/clients", g(m.listClients))
	mux.HandleFunc("/api/batch/exec", g(m.exec))
}

type targetInfo struct {
	ID       int    `json:"id"`
	HostName string `json:"hostname"`
	OS       string `json:"os"`
	Remark   string `json:"remark"`
	Addr     string `json:"addr"`
	Location string `json:"location"`
	UserName string `json:"username"`
	Online   bool   `json:"online"`
	HasChan  bool   `json:"has_chan"`
}

type clientsResult struct {
	Items       []targetInfo `json:"items"`
	Total       int          `json:"total"`
	OnlineCount int          `json:"online_count"`
}

type clientsReq struct {
	Search string `json:"search"`
	OS     string `json:"os"`
}

// listClients 返回可用于批量控制的主机清单（含实时在线与 chan 状态）。
func (m *Module) listClients(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var req clientsReq
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			httpx.Fail(w, "invalid json: "+err.Error())
			return
		}
	}
	m.st.Reload()
	all, _, err := m.st.Clients(1, 10000)
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	online := m.run.OnlineIDs()
	search := strings.ToLower(strings.TrimSpace(req.Search))
	osFilter := strings.ToLower(strings.TrimSpace(req.OS))
	out := make([]targetInfo, 0, len(all))
	onlineCount := 0
	for _, c := range all {
		if osFilter != "" && !strings.Contains(strings.ToLower(c.OsName), osFilter) {
			continue
		}
		addr, loc := c.Addr, c.Location
		if a, l, ok := m.run.RuntimeInfo(c.Id); ok {
			addr, loc = a, l
		}
		if search != "" {
			hay := strings.ToLower(strings.Join([]string{c.HostName, c.OsName, c.Remark, addr, loc, c.UserName, c.LocalIP}, " "))
			if !strings.Contains(hay, search) {
				continue
			}
		}
		on := online[c.Id]
		if on {
			onlineCount++
		}
		out = append(out, targetInfo{
			ID: c.Id, HostName: c.HostName, OS: c.OsName, Remark: c.Remark,
			Addr: addr, Location: loc, UserName: c.UserName,
			Online: on, HasChan: m.run.HasChan(c.Id),
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	httpx.OK(w, clientsResult{Items: out, Total: len(out), OnlineCount: onlineCount})
}

type targetFilter struct {
	OS             string `json:"os"`
	Host           string `json:"host"`
	Remark         string `json:"remark"`
	Search         string `json:"search"`
	IncludeOffline bool   `json:"includeOffline"`
}

type execReq struct {
	IDs         []int         `json:"ids"`
	Filter      *targetFilter `json:"filter"`
	Command     string        `json:"command"`
	Timeout     int           `json:"timeout"`
	Concurrency int           `json:"concurrency"`
	Confirm     bool          `json:"confirm"`
	Shell       string        `json:"shell"`
}

type execTarget struct {
	ID       int
	HostName string
	OS       string
	Remark   string
	Online   bool
	Exists   bool
}

type hostResult struct {
	ClientID  int    `json:"client_id"`
	HostName  string `json:"hostname"`
	OS        string `json:"os"`
	Remark    string `json:"remark"`
	Status    string `json:"status"` // success / failed / timeout / offline / no_chan / not_found
	ExitCode  *int   `json:"exit_code"`
	Output    string `json:"output"`
	Error     string `json:"error,omitempty"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Truncated bool   `json:"truncated"`
}

type execResult struct {
	TaskID     string       `json:"task_id"`
	Command    string       `json:"command"`
	StartedAt  string       `json:"started_at"`
	FinishedAt string       `json:"finished_at"`
	ElapsedMS  int64        `json:"elapsed_ms"`
	Total      int          `json:"total"`
	Success    int          `json:"success"`
	Failed     int          `json:"failed"`
	Timeout    int          `json:"timeout"`
	Offline    int          `json:"offline"`
	Results    []hostResult `json:"results"`
}

// exec 在选中的多台主机上并发执行命令并返回每台主机结果。
func (m *Module) exec(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req execReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.Fail(w, "invalid json: "+err.Error())
		return
	}
	if !req.Confirm {
		httpx.Fail(w, "需要显式确认（confirm=true）后才能批量执行")
		return
	}
	command := strings.TrimRight(strings.ReplaceAll(strings.ReplaceAll(req.Command, "\r\n", "\n"), "\r", "\n"), "\n")
	if strings.TrimSpace(command) == "" {
		httpx.Fail(w, "command is empty")
		return
	}
	if len(command) > maxBatchCommandBytes {
		httpx.Fail(w, fmt.Sprintf("command too long (max %d bytes)", maxBatchCommandBytes))
		return
	}
	if strings.ContainsRune(command, 0) {
		httpx.Fail(w, "command contains NUL byte")
		return
	}
	if err := checkBatchCommand(command); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	style, err := resolveShellStyle(req.Shell)
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	if req.Timeout == 0 {
		req.Timeout = defaultBatchTimeout
	}
	if req.Timeout < 1 || req.Timeout > maxBatchTimeoutSec {
		httpx.Fail(w, fmt.Sprintf("timeout must be 1..%d seconds", maxBatchTimeoutSec))
		return
	}
	if req.Concurrency == 0 {
		req.Concurrency = defaultConcurrency
	}
	if req.Concurrency < 1 || req.Concurrency > maxConcurrency {
		httpx.Fail(w, fmt.Sprintf("concurrency must be 1..%d", maxConcurrency))
		return
	}

	targets, err := m.resolveTargets(req)
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	if len(targets) == 0 {
		httpx.Fail(w, "没有匹配的主机（ids 或 filter 至少要选中一台）")
		return
	}
	if len(targets) > maxBatchHosts {
		httpx.Fail(w, fmt.Sprintf("too many targets: %d (max %d)", len(targets), maxBatchHosts))
		return
	}

	taskID := newTaskID()
	start := time.Now()
	auditCommand := clipString(command, 160)
	logx.Infof("批量任务 %s 开始: 目标=%d 并发=%d 超时=%ds 命令=%q", taskID, len(targets), req.Concurrency, req.Timeout, auditCommand)

	results := make([]hostResult, len(targets))
	sem := make(chan struct{}, req.Concurrency)
	var wg sync.WaitGroup
	for i, t := range targets {
		if !t.Exists {
			results[i] = hostResult{ClientID: t.ID, HostName: t.HostName, OS: t.OS, Remark: t.Remark,
				Status: "not_found", Error: "client not found"}
			continue
		}
		if !t.Online {
			results[i] = hostResult{ClientID: t.ID, HostName: t.HostName, OS: t.OS, Remark: t.Remark,
				Status: "offline", Error: "client offline"}
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(idx int, tc execTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if rec := recover(); rec != nil {
					results[idx] = hostResult{ClientID: tc.ID, HostName: tc.HostName, OS: tc.OS, Remark: tc.Remark,
						Status: "failed", Error: fmt.Sprintf("internal error: %v", rec)}
				}
			}()
			results[idx] = m.runOnClient(tc, command, time.Duration(req.Timeout)*time.Second, style)
		}(i, t)
	}
	wg.Wait()

	res := execResult{
		TaskID: taskID, Command: command,
		StartedAt: start.Format(time.RFC3339Nano), FinishedAt: time.Now().Format(time.RFC3339Nano),
		ElapsedMS: time.Since(start).Milliseconds(), Total: len(results), Results: results,
	}
	for _, hr := range results {
		switch hr.Status {
		case "success":
			res.Success++
		case "timeout":
			res.Timeout++
		case "offline":
			res.Offline++
		default:
			res.Failed++
		}
	}
	logx.Infof("批量任务 %s 完成: 总数=%d 成功=%d 失败=%d 超时=%d 离线=%d 耗时=%dms",
		taskID, res.Total, res.Success, res.Failed, res.Timeout, res.Offline, res.ElapsedMS)
	httpx.OK(w, res)
}

// resolveTargets 解析显式 ids 或 filter 选中的主机。显式 ids 优先；
// 保持用户给出的顺序，去重；不存在的 id 会生成 not_found 结果而不是整单失败。
func (m *Module) resolveTargets(req execReq) ([]execTarget, error) {
	m.st.Reload()
	online := m.run.OnlineIDs()
	if len(req.IDs) > 0 {
		seen := map[int]bool{}
		var out []execTarget
		for _, id := range req.IDs {
			if id <= 0 || seen[id] {
				continue
			}
			seen[id] = true
			c, err := m.st.Client(id)
			if err != nil {
				out = append(out, execTarget{ID: id, HostName: "not found", Exists: false})
				continue
			}
			out = append(out, targetFromClient(c, online[c.Id]))
		}
		return out, nil
	}
	if req.Filter == nil {
		return nil, errors.New("ids or filter required")
	}
	all, _, err := m.st.Clients(1, 10000)
	if err != nil {
		return nil, err
	}
	f := req.Filter
	osF := strings.ToLower(strings.TrimSpace(f.OS))
	hostF := strings.ToLower(strings.TrimSpace(f.Host))
	remarkF := strings.ToLower(strings.TrimSpace(f.Remark))
	searchF := strings.ToLower(strings.TrimSpace(f.Search))
	var out []execTarget
	for _, c := range all {
		if osF != "" && !strings.Contains(strings.ToLower(c.OsName), osF) {
			continue
		}
		if hostF != "" && !strings.Contains(strings.ToLower(c.HostName), hostF) {
			continue
		}
		if remarkF != "" && !strings.Contains(strings.ToLower(c.Remark), remarkF) {
			continue
		}
		if searchF != "" {
			hay := strings.ToLower(strings.Join([]string{c.HostName, c.OsName, c.Remark, c.Addr, c.UserName, c.LocalIP}, " "))
			if !strings.Contains(hay, searchF) {
				continue
			}
		}
		on := online[c.Id]
		if !on && !f.IncludeOffline {
			continue
		}
		out = append(out, targetFromClient(c, on))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func targetFromClient(c *model.Client, online bool) execTarget {
	return execTarget{ID: c.Id, HostName: c.HostName, OS: c.OsName, Remark: c.Remark, Online: online, Exists: true}
}

func newTaskID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "b-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("b-%d", time.Now().UnixNano())
}

func clipString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
