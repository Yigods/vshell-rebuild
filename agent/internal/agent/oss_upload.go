package agent

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// uploadOSS 处理 RPC "OSS"（FileController.DownloadToOSS）：
// Z1=Endpoint（可带 http(s)://） Z2=AccessKeyId Z3=AccessKeySecret Z4=BucketName Z5=本地文件路径，
// 成功后返回 "1"（服务端据此回复 success）。对象名直接使用 Z5（与 aliyun-sdk-go 行为一致：
// 请求路径 /bucket/<urlencode(Z5)>；CanonicalResource=/bucket/Z5 含前导斜杠形成双斜杠）。
// 签名：阿里云 OSS V1（Authorization: OSS <AK>:base64(HMAC-SHA1(SK, VERB\nMD5\nCT\nDate\nCanonicalResource))）。
func uploadOSS(endpoint, ak, sk, bucket, localPath string) ([]byte, error) {
	if localPath == "" {
		return nil, errors.New("empty file path")
	}
	data, err := os.ReadFile(localPath)
	if err != nil {
		return nil, err
	}
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil, errors.New("empty endpoint")
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	base, err := url.Parse(endpoint)
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("bad endpoint %q", endpoint)
	}
	// 判断 path-style：IP/localhost 走 /bucket/key；域名走 bucket.host/key（与 SDK 一致）
	hostOnly := base.Hostname()
	pathStyle := net.ParseIP(hostOnly) != nil || hostOnly == "localhost"
	objectKey := localPath
	escapedKey := url.PathEscape(objectKey)

	reqURL := *base
	if pathStyle {
		reqURL.Path = "/" + bucket + "/" + objectKey
		reqURL.RawPath = "/" + url.PathEscape(bucket) + "/" + escapedKey
	} else {
		reqURL.Host = bucket + "." + base.Host
		reqURL.Path = "/" + objectKey
		reqURL.RawPath = "/" + escapedKey
	}

	ct := "application/octet-stream"
	if t := mime.TypeByExtension(strings.ToLower(filepath.Ext(localPath))); t != "" {
		if i := strings.IndexByte(t, ';'); i >= 0 {
			t = t[:i]
		}
		ct = strings.TrimSpace(t)
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	canonicalResource := "/" + bucket + "/" + objectKey
	stringToSign := "PUT\n\n" + ct + "\n" + date + "\n" + canonicalResource
	mac := hmac.New(sha1.New, []byte(sk))
	mac.Write([]byte(stringToSign))
	sig := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	req, err := http.NewRequest(http.MethodPut, reqURL.String(), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.URL = &reqURL
	req.ContentLength = int64(len(data))
	req.Host = reqURL.Host
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Date", date)
	req.Header.Set("Authorization", "OSS "+ak+":"+sig)
	req.Header.Set("User-Agent", fmt.Sprintf("aliyun-sdk-go/v3.0.2 (%s/-/%s;unknown)", runtime.GOOS, runtime.GOARCH))

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return []byte("1"), nil
	}
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	_ = xml.Unmarshal(body, &e)
	if e.Code != "" || e.Message != "" {
		return nil, fmt.Errorf("oss: service returned error: StatusCode=%d, ErrorCode=%s, ErrorMessage=%s", resp.StatusCode, e.Code, e.Message)
	}
	return nil, fmt.Errorf("oss: service returned error: StatusCode=%d, Body=%s", resp.StatusCode, strings.TrimSpace(string(body)))
}
