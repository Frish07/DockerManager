package main

import (
	"embed"
	"flag"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

//go:embed web/*
var assets embed.FS

var runDesktop func()

func main() {
	if runDesktop != nil && len(os.Args) == 1 {
		runDesktop()
		return
	}
	flag.Bool("web", false, "start the local web panel")
	addr := flag.String("addr", "127.0.0.1:3000", "HTTP listen address")
	host := flag.String("host", "", "additional allowed HTTP host (for a private reverse proxy)")
	flag.Parse()

	ip, _, err := net.SplitHostPort(*addr)
	if err != nil {
		log.Fatal(err)
	}
	if *host == "" && ip != "localhost" && !net.ParseIP(ip).IsLoopback() {
		log.Fatal("a non-loopback listener requires -host and a private reverse proxy")
	}

	web, err := fs.Sub(assets, "web")
	if err != nil {
		log.Fatal(err)
	}
	m := &manager{jobs: make(map[string]*buildJob)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/apps", m.list)
	mux.HandleFunc("POST /api/apps", m.deploy)
	mux.HandleFunc("DELETE /api/apps/{id}", m.remove)
	mux.HandleFunc("POST /api/apps/{id}/{action}", m.action)
	mux.HandleFunc("GET /api/apps/{id}/logs", m.logs)
	mux.Handle("GET /", http.FileServerFS(web))

	server := &http.Server{
		Addr:              *addr,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       time.Minute,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestHost := r.Host
			if name, _, err := net.SplitHostPort(requestHost); err == nil {
				requestHost = name
			}
			if requestHost != "localhost" && !net.ParseIP(requestHost).IsLoopback() &&
				(*host == "" || !strings.EqualFold(requestHost, *host)) {
				http.Error(w, "Недопустимый адрес", http.StatusForbidden)
				return
			}

			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
			if strings.HasPrefix(r.URL.Path, "/api/") {
				if r.Header.Get("X-DockerManager") != "1" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
					http.Error(w, "Недопустимый запрос", http.StatusForbidden)
					return
				}
				w.Header().Set("Cache-Control", "no-store")
			}
			mux.ServeHTTP(w, r)
		}),
	}
	log.Printf("DockerManager слушает %s", *addr)
	log.Fatal(server.ListenAndServe())
}
