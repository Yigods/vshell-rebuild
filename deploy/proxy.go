// vshell 反代（TLS 终结）：标准库 httputil.ReverseProxy，保留 token 头与 WebSocket Upgrade。
package main

import (
	"flag"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

func main() {
	listen := flag.String("listen", ":443", "HTTPS 监听地址")
	redirect := flag.String("redirect", ":80", "HTTP 跳转监听地址（空=关闭）")
	cert := flag.String("cert", "/tls/server.crt", "TLS 证书")
	key := flag.String("key", "/tls/server.key", "TLS 私钥")
	backend := flag.String("backend", "http://vshell:8083", "上游 vshell 管理面")
	flag.Parse()

	u, err := url.Parse(*backend)
	if err != nil {
		log.Fatalf("bad backend %q: %v", *backend, err)
	}
	rp := httputil.NewSingleHostReverseProxy(u)
	rp.Transport = &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("proxy %s %s -> %v", r.Method, r.URL.Path, err)
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("/", rp)

	if *redirect != "" {
		go func() {
			err := http.ListenAndServe(*redirect, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target := "https://" + r.Host + r.URL.RequestURI()
				if h := r.Header.Get("X-Forwarded-Host"); h != "" {
					target = "https://" + strings.TrimSpace(strings.Split(h, ",")[0]) + r.URL.RequestURI()
				}
				http.Redirect(w, r, target, http.StatusMovedPermanently)
			}))
			if err != nil {
				log.Printf("redirect listener: %v", err)
			}
		}()
	}
	srv := &http.Server{
		Addr:              *listen,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	log.Printf("proxy listening %s -> %s (tls cert=%s)", *listen, *backend, *cert)
	log.Fatal(srv.ListenAndServeTLS(*cert, *key))
}
