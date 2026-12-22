// Package store 提供 SQLite 存取，表结构取自还原出来的 schema.sql。
package store

import (
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	_ "modernc.org/sqlite"

	"vshell/rebuild/internal/model"
)

// Store 持有数据库句柄。
type Store struct {
	db   *sql.DB
	idmu sync.Mutex
	ids  map[string]int
}

// Open 打开（不存在则建库建表）数据文件。
func Open(path, schemaSQL string) (*Store, error) {
	if err := os.MkdirAll(dirOf(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, ids: map[string]int{}}
	// Id 由进程内计数器分配（与官方一致：失败的 add 也会消耗掉一个号）
	for _, t := range []string{"clients", "listeners", "tunnels"} {
		var max int
		if err := db.QueryRow(`SELECT COALESCE(MAX(Id),0) FROM ` + t).Scan(&max); err == nil {
			// 第 131 轮实测：官方 clients 表新建行从 MAX(Id)+1 之后再多占一位——
			// 种子库 MAX=98 时首次 add 得 100；把某行改成 200 重启后首次得 202
			// （正式库 +1、迁移库 +10，见 README 第 131 轮）；listeners/tunnels 仍是 MAX+1。
			if t == "clients" {
				s.ids[t] = max + 2
			} else {
				s.ids[t] = max + 1
			}
		}
	}
	// 逐条执行；已有库时重复建表不算错误
	for _, stmt := range strings.Split(schemaSQL, ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		stmt = strings.Replace(stmt, "CREATE TABLE ", "CREATE TABLE IF NOT EXISTS ", 1)
		if _, err := db.Exec(stmt); err != nil && !strings.Contains(err.Error(), "already exists") {
			db.Close()
			return nil, fmt.Errorf("建表失败 (%s...): %w", stmt[:24], err)
		}
	}
	return s, nil
}

func dirOf(p string) string {
	if i := strings.LastIndexByte(p, '/'); i > 0 {
		return p[:i]
	}
	return "."
}

func (s *Store) Close() error { return s.db.Close() }

// Reload 让外部（如 fake 客户端 conf 直接写库的路径）写入的行对后续读取可见。
// 当前 store 每次查询都走 SQL 直读，无需额外缓存清理；保留此函数是为了调用点
// 明确表达"以 DB 为准"的语义（第 131 轮）。
func (s *Store) Reload() {}

// ErrNotFound 由各处统一返回。
var ErrNotFound = errors.New("not found")

// ---------- client ----------

const clientCols = `Id,IsConnect,VerifyKey,Tp,Addr,Remark,Status,LocalIP,UserName,HostName,
Location,OsName,ProcessName,PingCheckTime,RateLimit,InletFlow,ExportFlow,FlowLimit,NoStore,NoDisplay,MaxConn,NowConn`

func scanClient(sc interface{ Scan(...any) error }) (*model.Client, error) {
	c := &model.Client{}
	err := sc.Scan(&c.Id, &c.IsConnect, &c.VerifyKey, &c.Tp, &c.Addr, &c.Remark, &c.Status,
		&c.LocalIP, &c.UserName, &c.HostName, &c.Location, &c.OsName, &c.ProcessName,
		&c.PingCheckTime, &c.RateLimit, &c.InletFlow, &c.ExportFlow, &c.FlowLimit,
		&c.NoStore, &c.Display, &c.MaxConn, &c.NowConn)
	return c, err
}

// Clients 分页查询。
func (s *Store) Clients(page, size int) ([]*model.Client, int, error) {
	return s.ClientsSearch(page, size, "")
}

// CountClients 客户端总数。
func (s *Store) CountClients() int {
	n, err := s.count("clients")
	if err != nil {
		return 0
	}
	return n
}

// ClientsSearch 带 search 关键字（模糊匹配 HostName/Remark/Addr/LocalIP/UserName）。
// total 反映过滤后的条数（实测原程序 search 会改变 total）。
func (s *Store) ClientsSearch(page, size int, search string) ([]*model.Client, int, error) {
	where, args := "", []any{}
	if search != "" {
		k := "%" + search + "%"
		where = ` WHERE (HostName LIKE ? OR Remark LIKE ? OR Addr LIKE ? OR LocalIP LIKE ? OR UserName LIKE ?)`
		args = []any{k, k, k, k, k}
	}
	var matched int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM clients`+where, args...).Scan(&matched); err != nil {
		return nil, 0, err
	}
	total := matched
	// pageSize<=0 时原程序不给数据（LIMIT 会是 0 或负数，SQLite 对负数按"全部"处理，
	// 接口层表现是空列表），这里直接钳成 0。
	if size < 0 {
		size = 0
	}
	rows, err := s.db.Query(`SELECT `+clientCols+` FROM clients`+where+` ORDER BY Id ASC LIMIT ? OFFSET ?`,
		append(args, size, (page-1)*size)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*model.Client
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}

// Client 按 id 取单个。
func (s *Store) Client(id int) (*model.Client, error) {
	row := s.db.QueryRow(`SELECT `+clientCols+` FROM clients WHERE Id=?`, id)
	c, err := scanClient(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// AddClient 插入客户端。
// ClientByVerifyKey 按 VerifyKey 找客户端（客户端重连时用它复用行）。
func (s *Store) ClientByVerifyKey(key string) (*model.Client, error) {
	if key == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRow(`SELECT `+clientCols+` FROM clients WHERE VerifyKey=? ORDER BY Id DESC LIMIT 1`, key)
	c, err := scanClient(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// ClientByConnKey 按"连接密钥"找客户端：客户端拿到 VerifyKey 后用
// md5(VerifyKey) 作为后续连接的客户端密钥，服务端据此认人。
func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// ClientByHostName 按主机名找最近登记过的客户端：客户端每轮 conf 都报一样的
// HostName，用它把"同一台机器"认出来，把它已经拿到的 VerifyKey 原样发回去。
func (s *Store) ClientByHostName(host string) (*model.Client, error) {
	if host == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRow(`SELECT `+clientCols+` FROM clients WHERE HostName=? AND VerifyKey<>'' ORDER BY Id DESC LIMIT 1`, host)
	c, err := scanClient(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

func (s *Store) ClientByConnKey(key string) (*model.Client, error) {
	if key == "" {
		return nil, ErrNotFound
	}
	rows, err := s.db.Query(`SELECT VerifyKey FROM clients WHERE VerifyKey <> ''`)
	if err != nil {
		return nil, err
	}
	var hit string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return nil, err
		}
		if md5hex(k) == key {
			hit = k
			break
		}
	}
	rows.Close()
	if hit == "" {
		return nil, ErrNotFound
	}
	return s.ClientByVerifyKey(hit)
}

// UpdateClientOnline 覆盖客户端的运行态字段（不动用户维护的 Remark）。
func (s *Store) UpdateClientOnline(c *model.Client) error {
	_, err := s.db.Exec(`UPDATE clients SET IsConnect=?,Tp=?,Addr=?,Status=?,LocalIP=?,UserName=?,
HostName=?,Location=?,OsName=?,ProcessName=? WHERE Id=?`,
		c.IsConnect, c.Tp, c.Addr, c.Status, c.LocalIP, c.UserName,
		c.HostName, c.Location, c.OsName, c.ProcessName, c.Id)
	return err
}

// SetClientOnline 只改在线标记。
func (s *Store) SetClientOnline(id int, on bool) error {
	_, err := s.db.Exec(`UPDATE clients SET IsConnect=? WHERE Id=?`, on, id)
	return err
}

func (s *Store) AddClient(c *model.Client) error {
	if c.Id <= 0 {
		c.Id = s.nextID("clients")
	}
	// 第 131 轮实测：NoStore/NoDisplay 开关任何路径都不落库（官方恒 0）。
	c.NoStore, c.Display = false, false
	q := `INSERT INTO clients (` + clientCols + `) VALUES (` + placeholders(22) + `)`
	args := []any{c.Id, c.IsConnect, c.VerifyKey, c.Tp, c.Addr, c.Remark, c.Status, c.LocalIP, c.UserName,
		c.HostName, c.Location, c.OsName, c.ProcessName, c.PingCheckTime, c.RateLimit,
		c.InletFlow, c.ExportFlow, c.FlowLimit, c.NoStore, c.Display, c.MaxConn, c.NowConn}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if c.Id <= 0 {
		if id, e := res.LastInsertId(); e == nil {
			c.Id = int(id)
		}
	}
	return nil
}

// DeleteClients 批量删除；id 为 0 表示全部。
func (s *Store) DeleteClients(ids []int) error {
	// 空列表 = 什么都没选，原程序不会删（实测：`{}` 之后客户端一条没少），
	// 早先这里写成 `DELETE FROM clients`，等于"点一次删除但没勾选"就把整表清了。
	if len(ids) == 0 {
		return nil
	}
	q, args := inClause(`DELETE FROM clients WHERE Id IN (%s)`, ids)
	_, err := s.db.Exec(q, args...)
	return err
}

// SetClientRemark 改备注。
func (s *Store) SetClientRemark(id int, remark string) error {
	res, err := s.db.Exec(`UPDATE clients SET Remark=? WHERE Id=?`, remark, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- listener ----------

const listenerCols = `Id,Status,ListenAddr,ConnectAddr,Remark,Mode,Vkey,EncryptSalt,
DisconnectTimeout,PingInterval,DNSDomain,PublicDNS,MaxDNSsize,OssUrl,NoStore`

func scanListener(sc interface{ Scan(...any) error }) (*model.Listener, error) {
	l := &model.Listener{}
	err := sc.Scan(&l.Id, &l.Status, &l.ListenAddr, &l.ConnectAddr, &l.Remark, &l.Mode, &l.Vkey,
		&l.EncryptSalt, &l.DisconnectTimeout, &l.PingInterval, &l.DNSDomain, &l.PublicDNS,
		&l.MaxDNSsize, &l.OssUrl, &l.NoStore)
	return l, err
}

// Listeners 分页查询。
// 搜索用 `instr(col, ?) > 0`（字面子串、大小写敏感），不用 LIKE：
// 实测官方 search='%' / '_' 不会当通配符（回 0 条），'WS' 也不匹配 'ws'
// —— SQLite 的 LIKE 默认对 ASCII 不区分大小写且认 %/_，套上去两边就对不上。

// listenerSearchSQL 是官方监听器列表的搜索条件（第 13 轮实测确认的字段）：
// Id（按文本比）、Remark、ListenAddr、ConnectAddr、Mode、Vkey、EncryptSalt。
// 不参与：DNSDomain / PublicDNS / OssUrl / MaxDNSsize。
const listenerSearchSQL = `(instr(CAST(Id AS TEXT), ?) > 0 OR instr(Remark, ?) > 0
	OR instr(ListenAddr, ?) > 0 OR instr(ConnectAddr, ?) > 0 OR instr(Mode, ?) > 0
	OR instr(Vkey, ?) > 0 OR instr(EncryptSalt, ?) > 0)`

// tunnelSearchSQL 是官方隧道列表的搜索条件：Id（文本）、Remark、Port（文本）、Password。
// 不参与：Mode / Target / Username / ClientId。
const tunnelSearchSQL = `(instr(CAST(Id AS TEXT), ?) > 0 OR instr(Remark, ?) > 0
	OR instr(CAST(Port AS TEXT), ?) > 0 OR instr(Password, ?) > 0)`

// Listeners 列出监听器；search 非空时按官方字段过滤（total 也跟着变）。
func (s *Store) Listeners(page, size int, search ...string) ([]*model.Listener, int, error) {
	if len(search) > 0 && search[0] != "" {
		return s.listenersSearch(page, size, search[0])
	}
	total, err := s.count("listeners")
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT `+listenerCols+` FROM listeners ORDER BY Id ASC LIMIT ? OFFSET ?`,
		size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*model.Listener
	for rows.Next() {
		l, err := scanListener(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, l)
	}
	return out, total, rows.Err()
}

// listenersSearch 带搜索词的监听器分页。
func (s *Store) listenersSearch(page, size int, q string) ([]*model.Listener, int, error) {
	where := ` WHERE ` + listenerSearchSQL
	args := []any{q, q, q, q, q, q, q}
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM listeners`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT `+listenerCols+` FROM listeners`+where+
		` ORDER BY Id ASC LIMIT ? OFFSET ?`, append(args, size, (page-1)*size)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*model.Listener
	for rows.Next() {
		l, err := scanListener(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, l)
	}
	return out, total, rows.Err()
}

// Listener 按 id 取单个。
func (s *Store) Listener(id int) (*model.Listener, error) {
	row := s.db.QueryRow(`SELECT `+listenerCols+` FROM listeners WHERE Id=?`, id)
	l, err := scanListener(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return l, err
}

// nextID 分配一个主键。计数器只增不减，删除过的号不会复用（线上行为：
// add 校验/绑定失败时号已经被吃掉，列表里留空号）。
func (s *Store) nextID(table string) int {
	s.idmu.Lock()
	defer s.idmu.Unlock()
	v := s.ids[table]
	if v == 0 {
		v = 1
	}
	s.ids[table] = v + 1
	return v
}

// NextID 预占一个主键（原程序在参数校验之前就取号，失败的 add 也吃掉一个号）。
func (s *Store) NextID(table string) int { return s.nextID(table) }

// AddListener 新增监听，默认值与线上的 DNSDomain/PublicDNS/MaxDNSsize 一致。
func (s *Store) AddListener(l *model.Listener) (int, error) {
	if l.MaxDNSsize == 0 {
		l.MaxDNSsize = 512
	}
	if l.Id <= 0 {
		l.Id = s.nextID("listeners")
	}
	q := `INSERT INTO listeners (` + listenerCols + `) VALUES (` + placeholders(15) + `)`
	args := []any{l.Id, l.Status, l.ListenAddr, l.ConnectAddr, l.Remark, l.Mode, l.Vkey, l.EncryptSalt,
		l.DisconnectTimeout, l.PingInterval, l.DNSDomain, l.PublicDNS, l.MaxDNSsize, l.OssUrl, l.NoStore}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return int(id), err
}

// UpdateListener 整行更新。
func (s *Store) UpdateListener(l *model.Listener) error {
	_, err := s.db.Exec(`UPDATE listeners SET Status=?,ListenAddr=?,ConnectAddr=?,Remark=?,Mode=?,
Vkey=?,EncryptSalt=?,DisconnectTimeout=?,PingInterval=?,DNSDomain=?,PublicDNS=?,MaxDNSsize=?,OssUrl=?,NoStore=?
WHERE Id=?`, l.Status, l.ListenAddr, l.ConnectAddr, l.Remark, l.Mode, l.Vkey, l.EncryptSalt,
		l.DisconnectTimeout, l.PingInterval, l.DNSDomain, l.PublicDNS, l.MaxDNSsize, l.OssUrl, l.NoStore, l.Id)
	return err
}

// SetListenerStatus 启停。
func (s *Store) SetListenerStatus(id int, on bool) error {
	_, err := s.db.Exec(`UPDATE listeners SET Status=? WHERE Id=?`, on, id)
	return err
}

// SetListenerRemark 改备注。
func (s *Store) SetListenerRemark(id int, remark string) error {
	res, err := s.db.Exec(`UPDATE listeners SET Remark=? WHERE Id=?`, remark, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteListeners 批量删除。
func (s *Store) DeleteListeners(ids []int) error {
	// 空列表 = 什么都没选，原程序不会删（实测：`{}` 之后客户端一条没少），
	// 早先这里写成 `DELETE FROM listeners`，等于"点一次删除但没勾选"就把整表清了。
	if len(ids) == 0 {
		return nil
	}
	q, args := inClause(`DELETE FROM listeners WHERE Id IN (%s)`, ids)
	_, err := s.db.Exec(q, args...)
	return err
}

// ---------- tunnel ----------

const tunnelCols = `Id,Port,ServerIp,Mode,Status,RunStatus,ClientId,Ports,InletFlow,ExportFlow,FlowLimit,
Username,Password,Remark,TargetAddr,NoStore,LocalPath,StripPre,HealthCheckTimeout,HealthMaxFail,
HealthCheckInterval,HttpHealthUrl,HealthCheckType,HealthCheckTarget`

func scanTunnel(sc interface{ Scan(...any) error }) (*model.Tunnel, error) {
	t := &model.Tunnel{}
	err := sc.Scan(&t.Id, &t.Port, &t.ServerIp, &t.Mode, &t.Status, &t.RunStatus, &t.ClientId, &t.Ports,
		&t.InletFlow, &t.ExportFlow, &t.FlowLimit, &t.Username, &t.Password, &t.Remark, &t.TargetAddr,
		&t.NoStore, &t.LocalPath, &t.StripPre, &t.HealthCheckTimeout, &t.HealthMaxFail,
		&t.HealthCheckInterval, &t.HttpHealthUrl, &t.HealthCheckType, &t.HealthCheckTarget)
	return t, err
}

// Tunnels 分页查询。
func (s *Store) Tunnels(page, size int, search ...string) ([]*model.Tunnel, int, error) {
	if len(search) > 0 && search[0] != "" {
		return s.tunnelsSearch(page, size, search[0])
	}
	total, err := s.count("tunnels")
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT `+tunnelCols+` FROM tunnels ORDER BY Id ASC LIMIT ? OFFSET ?`,
		size, (page-1)*size)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*model.Tunnel
	for rows.Next() {
		t, err := scanTunnel(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, t)
	}
	return out, total, rows.Err()
}

// tunnelsSearch 带搜索词的隧道分页。
func (s *Store) tunnelsSearch(page, size int, q string) ([]*model.Tunnel, int, error) {
	where := ` WHERE ` + tunnelSearchSQL
	args := []any{q, q, q, q}
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM tunnels`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT `+tunnelCols+` FROM tunnels`+where+
		` ORDER BY Id ASC LIMIT ? OFFSET ?`, append(args, size, (page-1)*size)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*model.Tunnel
	for rows.Next() {
		t, err := scanTunnel(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, t)
	}
	return out, total, rows.Err()
}

// Tunnel 按 id 取单个。
func (s *Store) Tunnel(id int) (*model.Tunnel, error) {
	row := s.db.QueryRow(`SELECT `+tunnelCols+` FROM tunnels WHERE Id=?`, id)
	t, err := scanTunnel(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// AddTunnel 新增隧道（线上要求 ClientId 存在）。
func (s *Store) AddTunnel(t *model.Tunnel) (int, error) {
	if t.Id <= 0 {
		t.Id = s.nextID("tunnels")
	}
	q := `INSERT INTO tunnels (` + tunnelCols + `) VALUES (` + placeholders(24) + `)`
	args := []any{t.Id, t.Port, t.ServerIp, t.Mode, t.Status, t.RunStatus, t.ClientId, t.Ports, t.InletFlow,
		t.ExportFlow, t.FlowLimit, t.Username, t.Password, t.Remark, t.TargetAddr, t.NoStore,
		t.LocalPath, t.StripPre, t.HealthCheckTimeout, t.HealthMaxFail, t.HealthCheckInterval,
		t.HttpHealthUrl, t.HealthCheckType, t.HealthCheckTarget}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return int(id), err
}

// UpdateTunnel 全量更新一条隧道记录。
func (s *Store) UpdateTunnel(t *model.Tunnel) error {
	res, err := s.db.Exec(`UPDATE tunnels SET Port=?,ServerIp=?,Mode=?,Status=?,RunStatus=?,ClientId=?,
		Ports=?,InletFlow=?,ExportFlow=?,FlowLimit=?,Username=?,Password=?,Remark=?,TargetAddr=?,
		NoStore=?,LocalPath=?,StripPre=?,HealthCheckTimeout=?,HealthMaxFail=?,HealthCheckInterval=?,
		HttpHealthUrl=?,HealthCheckType=?,HealthCheckTarget=? WHERE Id=?`,
		t.Port, t.ServerIp, t.Mode, t.Status, t.RunStatus, t.ClientId, t.Ports, t.InletFlow,
		t.ExportFlow, t.FlowLimit, t.Username, t.Password, t.Remark, t.TargetAddr, t.NoStore,
		t.LocalPath, t.StripPre, t.HealthCheckTimeout, t.HealthMaxFail, t.HealthCheckInterval,
		t.HttpHealthUrl, t.HealthCheckType, t.HealthCheckTarget, t.Id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetTunnelStatus 启停。第 129 轮实测官方两个列不是同一个值：
//
//	add → (Status=1,RunStatus=0)；stop 成功 → (0,1)；start 真正起来 → (1,0)；
//	start 时端口探测失败（已在跑/被占）→ (1,1)；edit → (1,1)。
func (s *Store) SetTunnelStatus(id int, status, runStatus bool) error {
	_, err := s.db.Exec(`UPDATE tunnels SET Status=?,RunStatus=? WHERE Id=?`, status, runStatus, id)
	return err
}

// SetTunnelRemark 改备注。
func (s *Store) SetTunnelRemark(id int, remark string) error {
	res, err := s.db.Exec(`UPDATE tunnels SET Remark=? WHERE Id=?`, remark, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteTunnels 批量删除。
func (s *Store) DeleteTunnels(ids []int) error {
	// 空列表 = 什么都没选，原程序不会删（实测：`{}` 之后客户端一条没少），
	// 早先这里写成 `DELETE FROM tunnels`，等于"点一次删除但没勾选"就把整表清了。
	if len(ids) == 0 {
		return nil
	}
	q, args := inClause(`DELETE FROM tunnels WHERE Id IN (%s)`, ids)
	_, err := s.db.Exec(q, args...)
	return err
}

// ResetRuntimeState 清除运行态字段（原程序重启后监听/隧道均为"未启动"、客户端为离线）。
func (s *Store) ResetRuntimeState() error {
	for _, q := range []string{
		`UPDATE listeners SET Status=0`,
		`UPDATE tunnels SET RunStatus=0,Status=0`,
		`UPDATE clients SET IsConnect=0,NowConn=0`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// ---------- 计数 ----------

func (s *Store) count(tbl string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + tbl).Scan(&n)
	return n, err
}

// Count 供 dashboard 用的表计数。
func (s *Store) Count(tbl string) int {
	n, err := s.count(tbl)
	if err != nil {
		return 0
	}
	return n
}

// CountOnline 统计在线客户端/已启动监听。
func (s *Store) CountOnline(tbl, col string) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM ` + tbl + ` WHERE ` + col + `=1`).Scan(&n)
	return n
}

func placeholders(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "?"
	}
	return strings.Join(parts, ",")
}

func inClause(format string, ids []int) (string, []any) {
	parts := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		parts[i] = "?"
		args[i] = id
	}
	return fmt.Sprintf(format, strings.Join(parts, ",")), args
}

// CountTunnelsByMode 供 dashboard 用：某模式的隧道**库行数**（第 129 轮实测：
// tcpC/udpCount/socks5Count 就是 SELECT count(*) WHERE Mode=?，add +1、edit 改
// Mode 会挪、del -1，stop 不减；只有小写精确匹配，无效模式留下的行不算；http 模式
// 不进 httpProxyCount（那个恒 0））。
func (s *Store) CountTunnelsByMode(mode string) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM tunnels WHERE Mode=?`, mode).Scan(&n)
	return n
}
