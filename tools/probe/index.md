# 规则探测脚本（都跑在容器 vs 里，对原程序 8083 发请求）

这些脚本是当初"把规则试出来"用的，留着便于复核；跑之前先 `sh /w/dev/cmp/run.sh`
起一份原程序。文件序号不代表执行顺序。

| 脚本 | 结论 |
|---|---|
| lt.py | 监听器字段名、ws 用 `WsConnectAddr`、dns 字段 |
| lt2–lt6 | 各 mode 的 add 字段映射；oss 会让原程序退出 |
| lt7–lt10 | ws/dns 的配置槽内容（`server=ConnectAddr`、`server=PublicDNS`、`proxy=DNSDomain`） |
| lt11–lt14 | `VerifyKey` 每行随机、同 ip:port 不重复建行 |
| lt15–lt19 | add/start 会真绑端口、重复 start/stop 的文案、edit 是整行覆盖且不重绑 |
| lt20–lt22 | `MaxDNSsize` 固定 512、edit 前先判 not found、oss/ws 的 add 校验 |
| lt23–lt27 | `client/add` 拨号失败不落库、拨通后读一次（超时 20s）→ `EOF` / `i_o timeout` |
| srv.py | 抓服务端握手帧：`3c000000` + 60 字节 |
| e2e.py | 端到端：用重建版生成的载荷连回原程序并确认上线 |
