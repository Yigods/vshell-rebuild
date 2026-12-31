package remote

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"vshell/rebuild/internal/httpx"
	"vshell/rebuild/internal/logx"
)

// 文件管理请求信封（字段与默认值照抄抓包，未用的全是 "v"）。
type fileReq struct {
	ConnType   string `json:"ConnType"`
	Host       string `json:"Host"`
	LocalProxy bool   `json:"LocalProxy"`
	RemoteAddr string `json:"RemoteAddr"`
	Req        struct {
		Pass string `json:"Pass"`
		Type string `json:"Type"`
		File any    `json:"File"`
		Z1   string `json:"Z1"`
		Z2   string `json:"Z2"`
		Z3   string `json:"Z3"`
		Z4   string `json:"Z4"`
		Z5   string `json:"Z5"`
	} `json:"Req"`
	Option struct {
		Timeout int64 `json:"Timeout"`
	} `json:"Option"`
}

// envelope 造一个请求信封；typ 用协议里的字母（B=列目录，A=取磁盘），
// z1/z2 是客户端认的两个位置参数（抓包实录，见 README 的类型表）。
func envelope(typ, z1 string) []byte { return envelope2(typ, z1, "") }

func envelope2(typ, z1, z2 string) []byte {
	var f fileReq
	f.ConnType, f.Host, f.RemoteAddr = "v", "v", "v"
	f.Req.Pass, f.Req.Type, f.Req.Z1, f.Req.Z2 = "v", typ, z1, z2
	f.Option.Timeout = 5e9
	b, _ := json.Marshal(f)
	return b
}

// lsItem 是列表接口返回的一项。
type lsItem struct {
	Name  string `json:"name"`
	IsDir bool   `json:"isDir"`
	Time  string `json:"time"`
	Mode  string `json:"mode"`
	Size  int64  `json:"size"`
}

// diskList 是 Linux/未知响应的默认磁盘结果（官方 Linux 客户端就回这一条）。
func diskList() []lsItem {
	return []lsItem{{Name: "/", IsDir: true, Time: "0", Mode: "0", Size: 0}}
}

// parseDiskList 解析客户端对 Type=A 的应答。实测原始正文（制表符分 4 段）：
//
//	Windows: "C:\\Users\\27814\\vswin\tC:D:E:F:\twindows_amd64 Yigod\tYIGOD\\27814"
//	Linux:   "/go\t/\tlinux_amd64 <container>\troot"
//
// 第 2 段是磁盘列表：Windows 为紧凑的 `C:D:E:F:`（每盘一个冒号），Linux 为 `/`。
// 没有制表符或无法识别时（例如 fakeclient 的任意应答）回退到 `/`，保持旧的兼容行为。
func parseDiskList(body []byte) []lsItem {
	fields := strings.Split(string(body), "\t")
	if len(fields) < 2 {
		return diskList()
	}
	drives := strings.TrimSpace(fields[1])
	if drives == "" || drives == "/" {
		return diskList()
	}
	if !strings.Contains(drives, ":") {
		return diskList()
	}
	var out []lsItem
	for _, seg := range strings.Split(drives, ":") {
		seg = strings.TrimSpace(seg)
		seg = strings.Trim(seg, "\\/ ")
		if seg == "" {
			continue
		}
		name := seg
		if len(name) == 1 {
			name = strings.ToUpper(name) + ":\\"
		} else if !strings.HasSuffix(name, ":") && !strings.HasSuffix(name, ":\\") {
			name += ":\\"
		}
		out = append(out, lsItem{Name: name, IsDir: true, Time: "0", Mode: "0", Size: 0})
	}
	if len(out) == 0 {
		return diskList()
	}
	return out
}

// param 取参数 —— **只读 JSON body**（第 71 轮实测，官方 4.9.3）：
//
//	POST JSON {"id":N,"path":"/tmp"}            → 成功
//	POST ?id=N&path=/tmp（无 body）              → {'code':-1,'message':'id error'}
//	POST 表单 id=N&path=/tmp（urlencoded）       → {'code':-1,'message':'id error'}
//	POST JSON {"id":N} + ?path=/tmp（混合）      → id 认，path 不认（取到空）
//
// 官方 WebUI 所有非 GET 接口都是 `post({url, params})`（params 进 JSON body），
// 只有 `/screenshot/get` 是 `get({url, params})`（query）—— 那个接口自己读 query。
// 我们原来"body → query → form"三路回退，比官方宽松（query-only 也能过），这轮收紧。
func param(r *http.Request, name string) string {
	// 第 118/119 轮实测：官方对任意 JSON 值都按**原始 JSON 文本**转字符串
	// （gjson 口径，见 httpx.RawStr），所以 `target: []` 会真的去落一个叫 `[]`
	// 的文件，`target: [ 1 , 2 ]` 落盘的也是带空格的 `[ 1 , 2 ]`。
	return httpx.BodyStr(r, name)
}

// qparam / qid 读 URL **query**：浏览器直接访问的那几个接口（/file/downloadtobrowser）
// 是 beego 静态分流式的，只有查询串、没有 JSON body。
func qparam(r *http.Request, name string) string { return r.URL.Query().Get(name) }

func qid(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("id"))
	return n
}

// paramID 取 id（只认 JSON body；数字或字符串都可以）。
func paramID(r *http.Request) int {
	var m map[string]any
	httpx.Body(r, &m)
	switch v := m["id"].(type) {
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	case bool:
		// 第 117 轮实测：官方连 bool 也认（true → 1 → 变成"客户端不存在"的 connection error）
		if v {
			return 1
		}
		return 0
	}
	return 0
}

// parseLs 把客户端回的 "名字\t时间\t大小\t权限\n" 解析成列表。
// 目录靠名字尾部的 "/" 判断（原程序就是这么做的），返回时去掉斜杠。
func parseLs(body []byte) []lsItem {
	// 必须是 nil slice：官方空目录回的是 `"items": null`（Go 的 nil slice 序列化），
	// 用 make(...,0) 会变成 `[]`，前端和第三方调用能看出差别。
	var out []lsItem
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 4 {
			continue
		}
		it := lsItem{Name: f[0], Time: f[1], Mode: f[3]}
		if strings.HasSuffix(it.Name, "/") {
			it.Name = strings.TrimSuffix(it.Name, "/")
			it.IsDir = true
		}
		it.Size, _ = strconv.ParseInt(f[2], 10, 64)
		out = append(out, it)
	}
	return out
}

// ls 对应 /file/ls：带 path 列目录，不带 path 就等于取磁盘列表。
func (m *Module) ls(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	path := param(r, "path")
	typ := "B"
	if path == "" {
		typ = "A"
	}
	body, err := m.run.Request(id, envelope(typ, path), nil)
	if err != nil {
		httpx.Fail(w, ErrOffline)
		return
	}
	if typ == "A" {
		httpx.OK(w, parseDiskList(body))
		return
	}
	items := parseLs(body)
	// 官方 Ls 的响应是 {"items": [...], "total": N}（反汇编里两个 map 键 `items`/`total`
	// 都按 5 字节长度写入），少了 total 前端分页会算错。
	httpx.OK(w, map[string]any{"items": items, "total": len(items)})
}

// getdisk 取磁盘列表。
func (m *Module) getdisk(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	body, err := m.run.Request(id, envelope("A", ""), nil)
	if err != nil {
		httpx.Fail(w, ErrOffline)
		return
	}
	httpx.OK(w, parseDiskList(body))
}

// 客户端把结果包成 "->|...(内容)...|<-"，失败时内容是 "ERROR://<原文>"。
// 改型命令成功时内容就是单个 "1"。
const errPrefix = "ERROR:"

type opResult struct {
	text  string
	isErr bool
}

// op 发一条远端请求并把响应拆成"成功/失败 + 文本"。
func (m *Module) op(id int, req []byte) (opResult, error) {
	body, err := m.run.Request(id, req, nil)
	if err != nil {
		return opResult{}, err
	}
	if len(body) <= 80 {
		logx.Debugf("远端响应 %d 字节: %q", len(body), string(body))
	} else {
		logx.Debugf("远端响应 %d 字节: %q…", len(body), string(body[:80]))
	}
	// 客户端回帧格式（抓包 cx1）：`->|` + 正文，错误时正文是 `ERROR://<msg>`。
	// 注意成功路径**不能** TrimSpace：正文就是文件原文，
	// `hello-upload-中文\nline2\n` 会被吃掉尾换行（官方 26 字节、原来 25）。
	// 错误路径才 trim —— 客户端有时会在 msg 后带一个 `|`（如 mkdir 的
	// `ERROR://mkdir /x/sub: no such file or directory|`），官方把它原样透传出去。
	// 只有 "ERROR://" 算错误前缀：`ERROR:plain`（少斜杠）官方当普通正文（!= "1"
	// → 透传原文），我们原来用 "ERROR:" 前缀会剥成 "plain"（第 126 轮实测）。
	if p, ok := strings.CutPrefix(string(body), errPrefix+"//"); ok {
		return opResult{text: p, isErr: true}, nil
	}
	return opResult{text: string(body)}, nil
}

// simple 是"改型"接口的公共实现：成功统一回 message=success，失败把客户端的
// 原文当 message 透传（原程序就是这样，连 "mkdir /tmp/x: file exists" 都不改）。
func (m *Module) simple(id int, req []byte, w http.ResponseWriter) {
	res, err := m.op(id, req)
	if err != nil {
		httpx.Fail(w, ErrOffline)
		return
	}
	if res.isErr {
		httpx.Fail(w, res.text)
		return
	}
	// 第 67 轮实测（fakeclient 打官方）：改型接口（touch/mkdir/rm/edit/mv/
	// modifytime/wget）的客户端应答**必须**正好是 "1"，别的正文（hello/success/
	// JSON/空）官方一律回 {'code':-1,'message':'fail'}。我们原来是"只要不是
	// ERROR:// 就算成功"，比官方宽松。
	if res.text != "1" {
		httpx.Fail(w, "fail")
		return
	}
	httpx.OKMsg(w, "success")
}

// joinPath 拼 path + "/" + name（原程序不做 Clean，"/tmp"+"//opt" 就长这样）。
// 唯一例外是根路径 "/"：Windows 客户端把 "//name" 判成非法路径，UI 文件树根节点
// 正是 "/"，这里归一成 "/name"，Linux 上等价。
func joinPath(path, name string) string {
	if path == "/" {
		return "/" + name
	}
	return path + "/" + name
}

// mkdir / touch / edit / rm / rmlist / mv / modifytime / wget：
// 类型码和参数位置全部来自官方服务端的抓包（见 README）。
func (m *Module) mkdir(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	m.simple(id, envelope("J", joinPath(param(r, "path"), param(r, "target"))), w)
}

func (m *Module) touch(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	m.simple(id, envelope("D", joinPath(param(r, "path"), param(r, "target"))), w)
}

func (m *Module) edit(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	m.simple(id, envelope2("D", joinPath(param(r, "path"), param(r, "target")), param(r, "content")), w)
}

func (m *Module) rm(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	m.simple(id, envelope("E", joinPath(param(r, "path"), param(r, "target"))), w)
}

// rmlist 对每个 name 各发一条 E，最后只回一次结果。
func (m *Module) rmlist(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	path := param(r, "path")
	// 第 118 轮实测：官方只把「null/缺失」和「空数组」当空（直接 success、不发请求），
	// 其余任何值（`{}` / `5` / `true` / `"a"`）都会照常发请求 → connection error；
	// 数组则逐个元素发（元素按 httpx.RawStr 转字符串，保留原始空白）。
	var names []string
	if raw, ok := httpx.RawField(r, "name"); ok && strings.TrimSpace(string(raw)) != "null" {
		var elems []json.RawMessage
		if json.Unmarshal(raw, &elems) == nil {
			for _, e := range elems {
				names = append(names, httpx.RawStr(e))
			}
		} else {
			names = []string{httpx.RawStr(raw)}
		}
	}
	if len(names) == 0 {
		// 实测：name 是空列表时官方**直接回 success、根本不发请求**
		// （离线 id + 空列表也是 success；离线 id + 有名字才是 connection error）。
		httpx.OKMsg(w, "success")
		return
	}
	for _, name := range names {
		res, err := m.op(id, envelope("E", joinPath(path, name)))
		if err != nil {
			httpx.Fail(w, ErrOffline)
			return
		}
		if res.isErr {
			httpx.Fail(w, res.text)
			return
		}
	}
	httpx.OKMsg(w, "success")
}

func (m *Module) mv(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	path := param(r, "path")
	m.simple(id, envelope2("I", joinPath(path, param(r, "target")), joinPath(path, param(r, "to"))), w)
}

func (m *Module) modifytime(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	m.simple(id, envelope2("K", joinPath(param(r, "path"), param(r, "target")), param(r, "time")), w)
}

// wget：Z1 是 URL、Z2 是落盘路径 —— 客户端就是这么认的（抓包里把 target 当 URL
// 传过去，客户端直接报 `Get "wg.txt": unsupported protocol scheme ""`）。
func (m *Module) wget(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	target := param(r, "target")
	// 第 118 轮实测：target 缺失/为空/null 时官方**先**报 `file url error`（不再去
	// 找客户端），且 id 校验在前（id=0 → `id error`）。其余任何非空值（连 `x`、
	// `["http://a/b"]` 都算）都会照常发请求 → connection error。
	if target == "" {
		httpx.Fail(w, "file url error")
		return
	}
	// 客户端把 Z2 当**落盘路径**直接 open()（实测报错 `open /tmp/http://...: no such
	// file or directory`）。所以 target 是 URL 时，落盘名取 URL 的 basename。
	dst := target
	if u, err := url.Parse(target); err == nil && u.Scheme != "" {
		if b := path.Base(u.Path); b != "" && b != "/" && b != "." {
			dst = b
		}
	}
	m.simple(id, envelope2("L", target, joinPath(param(r, "path"), dst)), w)
}

// cat：成功回 {"content": ...}，失败把客户端原文透传。
func (m *Module) cat(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	res, err := m.op(id, envelope("C", joinPath(param(r, "path"), param(r, "target"))))
	if err != nil {
		httpx.Fail(w, ErrOffline)
		return
	}
	if res.isErr {
		httpx.Fail(w, res.text)
		return
	}
	httpx.OK(w, map[string]any{"content": res.text})
}

// install 对应 /install/install：Type=VI（卸载是 VR）。原程序先校验 Config.Name，
// 缺了直接回一句固定文案（beego 校验器的原话）。
func (m *Module) install(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id err")
		return
	}
	// 参数名实测（/tmp/instprobe.py 打官方 8083）：官方只认 JSON 里的**小写 `name`**，
	// 不看 `Config.Name`：
	//   {"Config":{"Name":"x"}} / {"Name":"x"} / {"ConfigName":"x"} → "Config.Name field is required."
	//   {"name":"x"} → 成功；form-encoded 一律 "id err"（beego 只解 JSON，没解表单）。
	// 官方前端表单字段也是扁平的 `id / name / description`（ui/assets/vBG86JV9o.js）。
	name := param(r, "name")
	// 先看客户端在不在线，再校验参数（原程序就是这个顺序）。
	if !m.run.HasClient(id) {
		httpx.Fail(w, ErrOffline)
		return
	}
	if m.installCheck && name == "" {
		httpx.Fail(w, "Config.Name field is required.")
		return
	}
	// 信封实测（抓包 ci2/ci3）：`{"Type":"VI","Z1":"capins","Z2":"desc-vs"}` ——
	// Z1 是服务名、Z2 是服务描述（描述会写进 /etc/init.d/<name> 的脚注里）。
	// variant 只留作排查用：z2/both/空。
	z1, z2 := name, param(r, "description")
	switch param(r, "variant") {
	case "z2":
		z1, z2 = "", name
	case "both":
		z1, z2 = name, name
	}
	// 成功回 `{"code":0,"message":"ok","result":"Service Install Success"}`（result 是字符串）。
	res, err := m.op(id, envelope2("VI", z1, z2))
	if err != nil {
		httpx.Fail(w, ErrOffline)
		return
	}
	if res.isErr {
		httpx.Fail(w, res.text)
		return
	}
	httpx.OK(w, "Service Install Success")
}

// remove 对应 /install/remove。
func (m *Module) remove(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		// 实测 /install/remove 缺 id 的文案是 "id err"（install 也是）
		httpx.Fail(w, "id err")
		return
	}
	name := param(r, "name")
	if !m.run.HasClient(id) {
		httpx.Fail(w, ErrOffline)
		return
	}
	// 卸载也校验名字（缺了回同一句校验文案），并且信封里 Z1=服务名 ——
	// 抓包 ci3 实录 `{"Type":"VR","Z1":"capins","Z2":""}`，客户端拿 Z1 去删
	// /etc/init.d/<name>（删不到就回 `remove /etc/init.d/x: no such file or directory`）。
	if m.installCheck && name == "" {
		httpx.Fail(w, "Config.Name field is required.")
		return
	}
	// 成功回 `{"code":0,"message":"ok","result":"Service Remove Success"}`
	// （实测：install 是 "Service Install Success"，result 是**字符串**不是对象）。
	res, err := m.op(id, envelope("VR", name))
	if err != nil {
		httpx.Fail(w, ErrOffline)
		return
	}
	if res.isErr {
		httpx.Fail(w, res.text)
		return
	}
	httpx.OK(w, "Service Remove Success")
}

// screenshot 对应 /screenshot/get。
//
// 第 70 轮实测（官方 4.9.3 + fakeclient / 真客户端）：
//
//   - **id 只从 URL query 取**：WebUI 是 `GET /screenshot/get?id=N&quality=normal`
//     （见 ui/assets/vPNC64JSn.js：`get({url:"/screenshot/get",params:{id,quality}})`）。
//     拿 POST JSON `{"id":N}` 打官方 → id 读成 0 → 立刻 `{'code':-1,'message':'connection error'}`。
//   - `quality`（big / normal / small）原样进请求信封的 `Req.Z1`（不发就是空串）。
//   - 请求类型码是 'S'（arm64 二进制里 `ScreenshotController.Get` 的字符串常量）。
//   - 成功时 **result 就是客户端回的字符串本身**（客户端给的是 base64 JPEG，UI 直接
//     `"data:image/jpeg;base64," + result`），不是 `{"image": ...}` 这种对象。
//   - 客户端一字节没回 → `{'code':-1,'message':'ERROR, null data'}`。
func (m *Module) screenshot(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, _ := strconv.Atoi(q.Get("id"))
	body, err := m.run.Request(id, envelope("S", q.Get("quality")), nil)
	if err != nil {
		httpx.Fail(w, ErrOffline)
		return
	}
	if strings.HasPrefix(string(body), errPrefix) {
		httpx.Fail(w, strings.TrimPrefix(string(body), errPrefix+"//"))
		return
	}
	if len(body) == 0 {
		httpx.Fail(w, "ERROR, null data")
		return
	}
	saveScreenshotPNG(id, string(body))
	httpx.OK(w, string(body))
}

// saveScreenshotPNG 复刻原版 Screenshot.Get 的落盘副作用：base64 解码成功时写入
// <cwd>/screenshot/<id>/<unix>.png（目录 0766、文件 0666，失败静默忽略）。
func saveScreenshotPNG(id int, b64 string) {
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return
	}
	wd, err := os.Getwd()
	if err != nil {
		return
	}
	dir := filepath.Join(wd, "screenshot", strconv.Itoa(id))
	if _, err := os.Stat(dir); err != nil {
		_ = os.MkdirAll(dir, 0o766)
	}
	name := filepath.Join(dir, strconv.FormatInt(time.Now().Unix(), 10)+".png")
	_ = os.WriteFile(name, data, 0o666)
}

// downloadDir 是服务端保存下载文件的地方：download/<客户端 id>/<远端路径>。
// 原程序只建到 download/<id> 这一层，远端路径再深就会 open 失败（连错误文案都
// 照抄：open /w/dev/run2/download/48/tmp/dl.bin: no such file or directory）。
func (m *Module) downloadDir(id int) string {
	return filepath.Join(m.dlRoot, strconv.Itoa(id))
}

// downloadToServer 对应 /file/downloadtoserver：Type=Download，Z1=远端路径，Z2="0"。
func (m *Module) downloadToServer(w http.ResponseWriter, r *http.Request) {
	// 实测：**不校验 id**。id=0 时也会建 download/0，然后 os.Create(download/0)
	// 报 `open .../download/0: is a directory`。
	id := paramID(r)
	// 第 118 轮实测：官方**没有** name 兜底（`{"id":1,"name":"x"}` 仍报
	// `open download/1: is a directory`），只认 target。
	target := param(r, "target")
	// 信封里的 Z1 是**绝对路径**：抓包 cx1（path=/tmp/xx、target=a.txt）实录
	// `"Type":"Download","Z1":"/tmp/xx/a.txt","Z2":"0"`。原来只传 target，
	// 客户端就按相对路径 open，回 `open a.txt: no such file or directory`。
	// target 本身是绝对路径（WebUI 某些调用只给 target）时不再拼。
	src := target
	if !strings.HasPrefix(target, "/") {
		src = joinPath(param(r, "path"), target)
	}
	// 顺序实测：**先** os.Create（父目录不存在就直接回文件错误），再发请求，
	// 请求失败回 connection error，最后才写内容。
	// 原程序会先建 download/<id>（实测权限 0744，目录不存在也能建出来），
	// 但**不建** target 里的多级子目录——所以 target 带子目录时仍是 no such file。
	_ = os.MkdirAll(m.downloadDir(id), 0o744)
	dst := filepath.Join(m.downloadDir(id), target)
	f, err := os.Create(dst)
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	defer f.Close()
	res, err := m.op(id, envelope2("Download", src, "0"))
	if err != nil {
		httpx.Fail(w, ErrOffline)
		return
	}
	if res.isErr {
		httpx.Fail(w, res.text)
		return
	}
	if _, err := f.Write([]byte(res.text)); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	httpx.OKMsg(w, "success")
}

// browserName 是 /file/downloadtobrowser 那对接口的路径口径（第 129 轮实测）：
//
//	target 先去掉所有 ".."，再做 **HTML 转义**（& < > ' " → &amp; &lt; &gt; &#39; &#34;）；
//	转义后的串为空（没给 target）就退回客户端 id 的十进制串。
//
// 官方确实拿这个转义后的名字去拼文件系统路径（`target=e&.txt` 找的是 `e&amp;.txt`），
// Content-Disposition 里的 filename 也是这个转义后的名字，所以照抄。
func (m *Module) browserTarget(id int, target string) (string, string) {
	name := htmlEscaper.Replace(strings.ReplaceAll(target, "..", ""))
	if name == "" {
		// 没给 target（或给了全是 ".."）：就是 download/<id> 这个目录本身。
		return m.downloadDir(id), strconv.Itoa(id)
	}
	return filepath.Join(m.downloadDir(id), name), name
}

var htmlEscaper = strings.NewReplacer(
	"&", "&amp;",
	"'", "&#39;",
	"<", "&lt;",
	">", "&gt;",
	"\"", "&#34;",
)

// dispAttachment 复刻官方 Content-Disposition 的写法：普通名字只写 `filename=NAME`；
// 名字里有需要转义的字符时（url.PathEscape 会改它）再补一个 RFC 5987 的
// `filename*=utf-8”<esc>`（官方两个都写，用分号 + 空格分开）。
func dispAttachment(name string) string {
	esc := url.PathEscape(name)
	if esc != name {
		return "attachment; filename=" + name + "; filename*=utf-8''" + esc
	}
	return "attachment; filename=" + name
}

// setDownloadHeaders 是 downloadtobrowser 成功时的那组固定头。
func setDownloadHeaders(w http.ResponseWriter, name string) {
	h := w.Header()
	h.Set("Cache-Control", "must-revalidate")
	h.Set("Content-Description", "File Transfer")
	h.Set("Content-Disposition", dispAttachment(name))
	h.Set("Content-Transfer-Encoding", "binary")
	h.Set("Pragma", "public")
	h.Set("Expires", "0")
}

// dirListHTML 逐字节复刻老版 Go net/http 的目录列表（官方就是这一份）：
//
//	<pre>\n<a href="%20sp%20"> sp </a>\n...</pre>\n
//
// 目录名后面带 "/"，href 用 url.URL{Path: name}.String() 转义，链接文字做 HTML 转义。
func dirListHTML(dir string) []byte {
	ents, _ := os.ReadDir(dir)
	var b bytes.Buffer
	b.WriteString("<pre>\n")
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		u := url.URL{Path: name}
		b.WriteString(`<a href="` + u.String() + `">` + htmlEscaper.Replace(name) + "</a>\n")
	}
	b.WriteString("</pre>\n")
	return b.Bytes()
}

// downloadToBrowser 对应 /file/downloadtobrowser/：直接把 download/<id>/<name> 吐给浏览器。
// 文件走 ServeContent（Range / If-Modified-Since 都支持）；目录给 Go 风格的列表；
// 找不到就是 Go 的 404 page not found（正文 19 字节 + nosniff）。
func (m *Module) downloadToBrowser(w http.ResponseWriter, r *http.Request) {
	id := qid(r)
	p, name := m.browserTarget(id, qparam(r, "target"))
	st, err := os.Stat(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	setDownloadHeaders(w, name)
	if st.IsDir() {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// 官方目录列表也带 Last-Modified（文件名的修改时间），实测 200 有、301 没有。
		if !st.ModTime().IsZero() {
			w.Header().Set("Last-Modified", st.ModTime().UTC().Format(http.TimeFormat))
		}
		_, _ = w.Write(dirListHTML(p))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	m.serveDownloadFile(w, r, p, st, name)
}

// serveDownloadFile 以 attachment 形式吐出 download 目录下的一个文件。
func (m *Module) serveDownloadFile(w http.ResponseWriter, r *http.Request, p string, st os.FileInfo, name string) {
	h := w.Header()
	h.Set("Cache-Control", "must-revalidate")
	h.Set("Content-Description", "File Transfer")
	h.Set("Content-Disposition", dispAttachment(name))
	h.Set("Content-Transfer-Encoding", "binary")
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Expires", "0")
	h.Set("Pragma", "public")
	f, err := os.Open(p)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer f.Close()
	// Go 1.23 起 ServeContent 的错误响应（416 invalid range / 412）会把
	// Cache-Control / Etag / Last-Modified 删掉；官方（老 Go）是**保留**的。
	// 用一层 ResponseWriter 在 >=400 时把这些头补回去。
	lm := ""
	if !st.ModTime().IsZero() {
		lm = st.ModTime().UTC().Format(http.TimeFormat)
	}
	http.ServeContent(keepErrHeaders{w, lm}, r, name, st.ModTime(), f)
}

// keepErrHeaders 把 ServeContent 错误路径删掉的 Cache-Control / Last-Modified 补回来。
type keepErrHeaders struct {
	http.ResponseWriter
	lm string
}

func (k keepErrHeaders) WriteHeader(code int) {
	if code >= 400 {
		h := k.ResponseWriter.Header()
		if h.Get("Cache-Control") == "" {
			h.Set("Cache-Control", "must-revalidate")
		}
		if h.Get("Expires") == "" {
			h.Set("Expires", "0")
		}
		if k.lm != "" && h.Get("Last-Modified") == "" {
			h.Set("Last-Modified", k.lm)
		}
	}
	k.ResponseWriter.WriteHeader(code)
}

// downloadToBrowserRedirect 是不带尾斜杠的那条路由：
//
//	文件 → 直接吐（和带斜杠一样）
//	目录 → 301 到 downloadtobrowser/（保留原始查询串），Content-Type 仍是 octet-stream
//	没有 → Go 的 404 page not found
func (m *Module) downloadToBrowserRedirect(w http.ResponseWriter, r *http.Request) {
	id := qid(r)
	p, name := m.browserTarget(id, qparam(r, "target"))
	st, err := os.Stat(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	setDownloadHeaders(w, name)
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	if st.IsDir() {
		loc := "downloadtobrowser/"
		if r.URL.RawQuery != "" {
			loc += "?" + r.URL.RawQuery
		}
		h.Set("Location", loc)
		w.WriteHeader(http.StatusMovedPermanently)
		return
	}
	m.serveDownloadFile(w, r, p, st, name)
}

// getDownloadPer 对应 /file/getdownloadper：报告 download/<id>/<target> 有没有下完。
func (m *Module) getDownloadPer(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	target := strings.ReplaceAll(param(r, "target"), "..", "")
	// size 是客户端给的总大小（`JsonGetInt("size")`）；=0 时直接 100%。
	// size≠0 时 pre = 本地已落盘大小 / size * 100（可以超过 100，官方不夹取）。
	// size 走 gjson .Int() 口径（httpx.BodyIntStrict）：number（浮点截断）/数字字符串/
	// true→1 认，其余 0。第 129 轮实测 `{"size":true}` 官方按 1 算（pre=600）。
	size := httpx.BodyIntStrict(r, "size")
	p := filepath.Join(m.downloadDir(id), target)
	per := 100
	if size != 0 {
		st, err := os.Stat(p)
		if err != nil {
			httpx.Fail(w, err.Error())
			return
		}
		per = int(float64(st.Size()) / float64(size) * 100)
	}
	httpx.OK(w, map[string]any{"pre": per})
}

// upload 对应 /file/upload：multipart（id/path/file），文件内容 base64 放进
// Req.File，Type=Upload，Z1=落盘路径；响应里带 url。
func (m *Module) uploadFile(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
		httpx.Fail(w, "request Content-Type isn't multipart/form-data")
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	// 第 126 轮实测（multipart 打官方）：
	//   · 没有 `id == 0 → "id error"` 这道校验：id 缺失/`"abc"`/`"0"`/`"-1"` 一律直接
	//     往下发（→ connection error）；`ID`/`Id` 这种大写键也不认（FormValue 精确）。
	//   · `name` 表单字段官方**完全不用**，落盘名只取 file 部件的 Filename；
	//     目标 = `path + "/" + Filename`（`/tmp/` → `/tmp//f.txt`，空 path → `/f.txt`）。
	//   · 应答正文必须正好是 `1`（同"改型"接口），否则 Fail(正文原文)。
	id, _ := strconv.Atoi(r.FormValue("id"))
	path := r.FormValue("path")
	f, hdr, err := r.FormFile("file")
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		httpx.Fail(w, err.Error())
		return
	}
	target := joinPath(path, hdr.Filename)
	// 空文件官方**不发请求**，直接回 success+url（实测：0 字节上传没有信封）。
	if len(data) == 0 {
		httpx.OKUrl(w, target)
		return
	}
	var req fileReq
	req.ConnType, req.Host, req.RemoteAddr = "v", "v", "v"
	req.Req.Pass, req.Req.Type, req.Req.Z1 = "v", "Upload", target
	req.Req.File = base64.StdEncoding.EncodeToString(data)
	req.Option.Timeout = 5e9
	js, _ := json.Marshal(req)
	res, err := m.op(id, js)
	if err != nil {
		httpx.Fail(w, ErrOffline)
		return
	}
	if res.isErr || res.text != "1" {
		httpx.Fail(w, res.text)
		return
	}
	httpx.OKUrl(w, target)
}

// downloadToOSS 对应 /file/downloadtooss：Type=OSS，Z1~Z4 是 OSS 参数、Z5 是对象路径。
//
// 依据（反汇编 `FileController.DownloadToOSS`）：它读了 6 个 JSON 字段——
// `id`、`path`、`target`，再加 4 个 OSS 参数，然后用
//
//	Pass="v"(len 1) → Type="OSS"(len 3) → 3 个字符串 → 1 个字符串变换 → path+"/"+target
//
// 依次填进请求体。`ReqBody` 的字段顺序是 Pass/Type/File/Z1..Z5，所以那 5 个值就是
// Z1..Z5：前 4 个是 OSS 参数，最后一个是拼出来的对象路径。
//
// 四个参数名都有独立证据：`AccessKeySecret`(Z3)、`BucketName`(Z4) 是从就地解码的常量
// 解出来的；`Endpoint`(Z1)、`AccessKeyId`(Z2) 由工厂函数构造、伪代码里看不到，但内嵌
// WebUI 的表单 schema 写得很清楚（`{field:"Endpoint"}`、`{field:"AccessKeyId"}`、
// `{field:"AccessKeySecret"}`、`{field:"BucketName"}`，都是 required）。键名先按官方
// 的大小写取，小写变体只作容错。
func (m *Module) downloadToOSS(w http.ResponseWriter, r *http.Request) {
	id := paramID(r)
	if id == 0 {
		httpx.Fail(w, "id error")
		return
	}
	path := param(r, "path")
	target := param(r, "target")
	var req fileReq
	req.ConnType, req.Host, req.RemoteAddr = "v", "v", "v"
	req.Req.Pass, req.Req.Type = "v", "OSS"
	req.Req.Z1 = paramAny(r, "Endpoint", "endpoint", "end_point")
	req.Req.Z2 = paramAny(r, "AccessKeyId", "accessKeyId", "access_key_id")
	req.Req.Z3 = paramAny(r, "AccessKeySecret", "accessKeySecret", "access_key_secret")
	req.Req.Z4 = paramAny(r, "BucketName", "bucketName", "bucket")
	req.Req.Z5 = ossObjectPath(path, target)
	req.Option.Timeout = 5e9
	js, _ := json.Marshal(req)
	m.simple(id, js, w)
}

// ossObjectPath 拼出 downloadtooss 的对象路径。
//
// 官方是 `path + "/" + target`（反汇编里是 concatstring3，纯拼接、**不合并**多余斜杠）。
// UI 传来的 path 是文件所在目录、target 是文件名；path 为空时才退化成 "/target"。
func ossObjectPath(path, target string) string {
	return path + "/" + target
}

// paramAny 依次尝试几个键名，返回第一个非空的值。
func paramAny(r *http.Request, names ...string) string {
	for _, n := range names {
		if v := param(r, n); v != "" {
			return v
		}
	}
	return ""
}
