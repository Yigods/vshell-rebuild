package core

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// geoUnknown 是定位失败时的固定值（官方 /client/list 与通知正文里都是这个）。
const geoUnknown = "Unknown"

// geoClient 与官方同口径：5 秒超时、不复用连接（请求头带 Connection: close）。
var geoClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		DisableKeepAlives: true,
	},
}

type baiduGeoResp struct {
	Status string `json:"status"`
	Data   []struct {
		Location string `json:"location"`
	} `json:"data"`
}

// GeoLookup 查 IP 归属地（官方握手与上线通知前都会打这个接口）。
//
// 官方请求（抓包实录，逐字节）：
//
//	GET /api.php?query=127.0.0.1&co=&resource_id=6006&t=<unix秒>&ie=utf8&oe=utf8&format=json HTTP/1.1
//	Host: opendata.baidu.com
//	User-Agent: Go-http-client/1.1
//	Accept-Encoding: gzip
//	Connection: close
//
// 解析：status == "0" 且 data 非空 → data[0].location；否则 "Unknown"。
// VSSGEO=0 可关掉（离线环境/单测提速用，默认开，与官方一致）。
func GeoLookup(ip string) string {
	if ip == "" || os.Getenv("VSSGEO") == "0" {
		return geoUnknown
	}
	u := fmt.Sprintf("http://opendata.baidu.com/api.php?query=%s&co=&resource_id=6006&t=%d&ie=utf8&oe=utf8&format=json",
		ip, time.Now().Unix())
	resp, err := geoClient.Get(u)
	if err != nil {
		return geoUnknown
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return geoUnknown
	}
	var r baiduGeoResp
	if err := json.Unmarshal(b, &r); err != nil {
		return geoUnknown
	}
	if r.Status != "0" || len(r.Data) == 0 {
		return geoUnknown
	}
	return r.Data[0].Location
}
